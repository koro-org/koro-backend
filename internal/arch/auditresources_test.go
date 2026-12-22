package arch_test

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"

	"koro/internal/audit"
)

// The contract lists the resource types of the audit log
// (audit.ResourceTypes, x-koro-audit-resource-types; BE-312): the clients
// show a name per type. The rule finds the types the code writes and
// compares them with the list, so a new type cannot reach the log unlisted.
//
// It is syntactic, like the other rules. The sources are the values given to
// a field named ResourceType (audit.Event, parties.Revealed), in a literal
// or an assignment. A value is followed through constants, local variables
// and the parameters of helpers to the arguments of their callers. What it
// cannot follow is a violation, or is named in resourceTypeDynamic.

// resourceTypeDynamic are the values the rule cannot follow, "<file> <func>
// <expression>", with the types they take.
var resourceTypeDynamic = map[string][]string{
	// The resource of a refused write on the org's own surface.
	"internal/orgs/party.go partyDenied r.Type": {"org", "org_member", "org_invitation"},
	// moderation_actions.target_type: a report on a message has no action.
	"internal/feed/moderation.go moderationAudit m.TargetType": {"post", "org"},
}

// resourceTypeRetired are listed types the code no longer writes: events that
// carry them stay in the log, so the clients still need their names.
var resourceTypeRetired = map[string]bool{}

// resourceTypeScan resolves the resource types of one tree.
type resourceTypeScan struct {
	files   []goFile
	consts  map[string]constDef // "<package dir>.<name>"
	dynamic map[string][]string
	types   map[string]bool
	used    map[string]bool // entries of dynamic that matched
	params  map[string]bool // "<package dir>.<func>#<index>" already followed
	v       []string
}

type constDef struct {
	f goFile
	e ast.Expr
}

func scanResourceTypes(files []goFile, dynamic map[string][]string) *resourceTypeScan {
	s := &resourceTypeScan{consts: map[string]constDef{}, dynamic: dynamic, types: map[string]bool{},
		used: map[string]bool{}, params: map[string]bool{}}
	for _, f := range files {
		if f.test || ownTestPackage(f) {
			continue
		}
		s.files = append(s.files, f)
		for _, d := range f.ast.Decls {
			if gd, ok := d.(*ast.GenDecl); ok && gd.Tok == token.CONST {
				for _, sp := range gd.Specs {
					vs := sp.(*ast.ValueSpec)
					for i, n := range vs.Names {
						if i < len(vs.Values) {
							s.consts[path.Dir(f.rel)+"."+n.Name] = constDef{f: f, e: vs.Values[i]}
						}
					}
				}
			}
		}
	}
	for _, f := range s.files {
		if f.rel == "internal/audit/store_gorm.go" {
			continue // copies rows
		}
		for _, d := range f.ast.Decls {
			ast.Inspect(d, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.KeyValueExpr:
					if isIdent(x.Key, "ResourceType") {
						s.follow(f, d, x.Value)
					}
				case *ast.AssignStmt:
					for i, l := range x.Lhs {
						if sel, ok := l.(*ast.SelectorExpr); ok && sel.Sel.Name == "ResourceType" && len(x.Rhs) == len(x.Lhs) {
							s.follow(f, d, x.Rhs[i])
						}
					}
				}
				return true
			})
		}
	}
	return s
}

// follow adds the values e takes in the declaration d of f.
func (s *resourceTypeScan) follow(f goFile, d ast.Decl, e ast.Expr) {
	dir := path.Dir(f.rel)
	switch x := e.(type) {
	case *ast.BasicLit:
		if t, err := strconv.Unquote(x.Value); err == nil && t != "" {
			s.types[t] = true
		}
		return
	case *ast.CallExpr: // string(x)
		if isIdent(x.Fun, "string") && len(x.Args) == 1 {
			s.follow(f, d, x.Args[0])
			return
		}
	case *ast.SelectorExpr:
		if x.Sel.Name == "ResourceType" {
			return // a copy of a field that is a source itself
		}
		if id, ok := x.X.(*ast.Ident); ok {
			for _, p := range imports(f) {
				sub, own := strings.CutPrefix(p, "koro/")
				if c, ok := s.consts[sub+"."+x.Sel.Name]; own && ok && importName(f, p) == id.Name {
					s.follow(c.f, nil, c.e)
					return
				}
			}
		}
	case *ast.Ident:
		if fd, ok := d.(*ast.FuncDecl); ok && s.followLocal(f, fd, x.Name) {
			return
		}
		if c, ok := s.consts[dir+"."+x.Name]; ok {
			s.follow(c.f, nil, c.e)
			return
		}
	}
	key := f.rel + " " + declName(d) + " " + types.ExprString(e)
	if ts, ok := s.dynamic[key]; ok {
		s.used[key] = true
		for _, t := range ts {
			s.types[t] = true
		}
		return
	}
	s.v = append(s.v, key+": cannot tell the audit resource type: use a constant or list its values in resourceTypeDynamic (BE-312)")
}

// followLocal follows the variable or parameter name of fd; false when fd
// has none.
func (s *resourceTypeScan) followLocal(f goFile, fd *ast.FuncDecl, name string) bool {
	found := false
	if fd.Body != nil {
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if as, ok := n.(*ast.AssignStmt); ok && len(as.Lhs) == len(as.Rhs) {
				for i, l := range as.Lhs {
					if isIdent(l, name) {
						found = true
						s.follow(f, fd, as.Rhs[i])
					}
				}
			}
			return true
		})
	}
	i := 0
	for _, p := range fd.Type.Params.List {
		for _, n := range p.Names {
			if n.Name == name {
				s.followArgs(f, fd, i)
				return true
			}
			i++
		}
		if len(p.Names) == 0 {
			i++
		}
	}
	return found
}

// followArgs follows argument i of every call of fd: by name in its package,
// and in the others when it is exported.
func (s *resourceTypeScan) followArgs(def goFile, fd *ast.FuncDecl, i int) {
	dir, called := path.Dir(def.rel), false
	key := fmt.Sprintf("%s.%s#%d", dir, fd.Name.Name, i)
	if s.params[key] {
		return
	}
	s.params[key] = true
	for _, f := range s.files {
		if path.Dir(f.rel) != dir && !fd.Name.IsExported() {
			continue
		}
		for _, d := range f.ast.Decls {
			ast.Inspect(d, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if ok && name(call.Fun) == fd.Name.Name && len(call.Args) == fd.Type.Params.NumFields() {
					called = true
					s.follow(f, d, call.Args[i])
				}
				return true
			})
		}
	}
	if !called {
		s.v = append(s.v, fmt.Sprintf("%s %s: takes an audit resource type but no call of it was found (BE-312)", def.rel, fd.Name.Name))
	}
}

func TestArch_AuditResourceTypesListed(t *testing.T) {
	t.Parallel()
	s := scanResourceTypes(parseTree(t, repoRoot), resourceTypeDynamic)
	if len(s.v) > 0 {
		t.Errorf("the audit resource types must be known:\n%s", strings.Join(s.v, "\n"))
	}
	for key := range resourceTypeDynamic {
		if !s.used[key] {
			t.Errorf("resourceTypeDynamic entry %q matches nothing: remove it", key)
		}
	}
	written, listed := slices.Sorted(maps.Keys(s.types)), audit.ResourceTypes()
	if !slices.IsSorted(listed) || len(slices.Compact(slices.Clone(listed))) != len(listed) {
		t.Errorf("audit.ResourceTypes is not sorted and unique: %q", listed)
	}
	for _, typ := range written {
		if !slices.Contains(listed, typ) {
			t.Errorf("resource type %q is written to the audit log but not listed: add it to "+
				"internal/audit/resource_types.go and run make openapi", typ)
		}
	}
	for _, typ := range listed {
		if s.types[typ] == resourceTypeRetired[typ] {
			t.Errorf("audit resource type %q: a listed type is either written by the code or in resourceTypeRetired", typ)
		}
	}

	got := scanResourceTypes(parseTree(t, violationsRoot), nil)
	if types, want := slices.Sorted(maps.Keys(got.types)), []string{"by_assignment", "by_constant", "by_helper", "by_import", "by_literal", "by_local", "event"}; !slices.Equal(types, want) {
		t.Errorf("types of %s:\n got  %q\n want %q", violationsRoot, types, want)
	}
	const file = "internal/students/audit_resources.go "
	want := []string{
		file + "auditDynamic r.kind: cannot tell the audit resource type: use a constant or list its values in resourceTypeDynamic (BE-312)",
		file + "auditUncalled: takes an audit resource type but no call of it was found (BE-312)",
	}
	slices.Sort(got.v)
	if !slices.Equal(got.v, want) {
		t.Errorf("rule on %s:\n got  %q\n want %q", violationsRoot, got.v, want)
	}
}
