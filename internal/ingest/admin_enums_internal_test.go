package ingest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// declaredValues reads the package's source for the string constants
// declared with the named type: a new constant is seen without a list to
// keep.
func declaredValues(t *testing.T, typeName string) []string {
	t.Helper()
	pkgs, err := parser.ParseDir(token.NewFileSet(), ".", //nolint:staticcheck // one package, no build tags to resolve
		func(f fs.FileInfo) bool { return !strings.HasSuffix(f.Name(), "_test.go") }, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	ast.Inspect(pkgs["ingest"], func(n ast.Node) bool {
		v, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		if id, ok := v.Type.(*ast.Ident); !ok || id.Name != typeName {
			return true
		}
		for _, x := range v.Values {
			if l, ok := x.(*ast.BasicLit); ok && l.Kind == token.STRING {
				s, err := strconv.Unquote(l.Value)
				if err != nil {
					t.Fatal(err)
				}
				out = append(out, s)
			}
		}
		return true
	})
	slices.Sort(out)
	return out
}

// TestAdminSourceAndRunEnumsAreTheDomains (BE-244): the enums of the
// admin's source and run contract list every constant of their domain type,
// so a new kind, outcome, pause reason or health cannot be answered outside
// the contract (IngestRunSourceDTO.kind had no social).
func TestAdminSourceAndRunEnumsAreTheDomains(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		dto    reflect.Type
		field  string
		domain reflect.Type
	}{
		{reflect.TypeFor[IngestRunSourceDTO](), "Kind", reflect.TypeFor[Kind]()},
		{reflect.TypeFor[IngestSourceDTO](), "Kind", reflect.TypeFor[Kind]()},
		{reflect.TypeFor[IngestSourceDTO](), "PausedReason", reflect.TypeFor[PausedReason]()},
		{reflect.TypeFor[IngestSourceDTO](), "Health", reflect.TypeFor[SourceHealth]()},
		{reflect.TypeFor[IngestRunDTO](), "Outcome", reflect.TypeFor[Outcome]()},
	} {
		t.Run(tc.dto.Name()+"."+tc.field, func(t *testing.T) {
			t.Parallel()
			f, ok := tc.dto.FieldByName(tc.field)
			if !ok {
				t.Fatal("no such field")
			}
			want := declaredValues(t, tc.domain.Name())
			if len(want) == 0 {
				t.Fatalf("no constants of %s found", tc.domain.Name())
			}
			got := strings.Split(f.Tag.Get("enum"), ",")
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Fatalf("enum = %v, want %v", got, want)
			}
		})
	}
}
