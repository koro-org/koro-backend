package arch_test

import (
	"fmt"
	"go/ast"
	"slices"
	"strings"
	"testing"
)

// An accepted re-authentication proof is checked again in the transaction
// that writes (03 §6.2; BE-269, BE-277): the password may be reset and the
// account suspended or locked out between the two. audit.Proven runs that
// check when an operation writes through it (WithTx, audit.DoProven); the
// rule keeps an R operation from reading only the proof's kind and writing
// in a transaction of its own.
//
// The rule is syntactic and follows the proof by name: whoever gets one (the
// result of a proof check or of a module function that returns one, or a
// parameter) must
//
//   - write through it: proven.WithTx(…) or audit.DoProven(ctx, proven, …),
//   - pass it on to a function of the module that takes one, or
//   - return it (a module's reauth helper),
//
// and, unless it returns it, open no other transaction (idempotency.Do,
// s.d.Tx.WithTx, s.inTx). identity's own operations do the same with its
// own type (proven, written through whileProven).

// provenDirect are the deliberate exceptions, "<file> <func>", with the
// reason.
var provenDirect = map[string]string{
	"internal/identity/account.go whileProven": "identity's own write: it builds the audit.Proven it writes through",
}

// noProofSteps are the functions that may write with audit.NoProof, "<file>
// <func>", with the reason: steps without R that share the writing helper of
// an R operation, and operations that need a proof only for some input. An R
// operation that is not listed here cannot leave its proof out.
var noProofSteps = map[string]string{
	"internal/kvkk/service.go CreateMine":                        "only an erasure request is R (03 k31)",
	"internal/orgs/admin.go AdminVerifyOrg":                      "verifying an org is not R; suspend and reactivate are",
	"internal/orgs/manage.go taxChangeProof":                     "updateOrg is R for a new tax identifier only (BE-183)",
	"internal/orgs/tax_review.go AdminApproveTaxIDChange":        "approving is not R; the rejection suspends and is",
	"internal/payments/evidence.go AdminReplacePaymentEvidence":  "not R; the receipt of a return is",
	"internal/payments/evidence.go AdminReplaceRefundReceipt":    "not R; the receipt of a return is",
	"internal/payments/evidence.go AdminReplaceTransferReceipt":  "not R; the receipt of a return is",
	"internal/payments/evidence.go ReplaceRefundRequestEvidence": "not R: the buyer's own evidence",
	"internal/payments/refunds.go RejectRefund":                  "no money moves; approve, cancel and mark failed are R",
}

// noProofViolations finds the uses of audit.NoProof outside the functions in
// allow and those of audit.NewProven outside identity: the two ways to write
// through an audit.Proven nobody gave a proof for. used lists the entries of
// allow that matched.
func noProofViolations(files []goFile, allow map[string]string) (v, used []string) {
	for _, f := range files {
		auditName := importName(f, auditPkg)
		if f.test || f.top == "audit" || auditName == "" {
			continue // audit declares them, audittest is for tests
		}
		for _, d := range f.ast.Decls {
			key := f.rel
			if fd, ok := d.(*ast.FuncDecl); ok {
				key += " " + fd.Name.Name
			}
			ast.Inspect(d, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok || !isIdent(sel.X, auditName) {
					return true
				}
				_, allowed := allow[key]
				switch {
				case sel.Sel.Name == "NoProof" && allowed:
					used = append(used, key)
				case sel.Sel.Name == "NoProof":
					v = append(v, key+": writes with audit.NoProof: a step without R is listed in noProofSteps with the reason (03 §6.2, BE-277)")
				case sel.Sel.Name == "NewProven" && f.top != "identity":
					v = append(v, key+": makes its own audit.Proven: only identity accepts a proof (03 §6.2, BE-277)")
				}
				return true
			})
		}
	}
	return v, used
}

// moduleCallee is the name of the module's own function or method call calls
// (g(…), s.m(…)); "" for a port's (s.d.Port.M(…)) and another package's.
func moduleCallee(f goFile, call *ast.CallExpr) string {
	switch fun := call.Fun.(type) {
	case *ast.SelectorExpr:
		x, ok := fun.X.(*ast.Ident)
		if ok && !slices.ContainsFunc(imports(f), func(p string) bool { return importName(f, p) == x.Name }) {
			return fun.Sel.Name
		}
	case *ast.Ident:
		return fun.Name
	}
	return ""
}

// mentions reports whether n contains the identifier name.
func mentions(n ast.Node, name string) bool {
	found := false
	ast.Inspect(n, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == name {
			found = true
		}
		return !found
	})
	return found
}

// provenFuncs are the functions of each module that return an accepted
// proof (gives) and those that take one (takes), by name.
type provenFuncs struct{ gives, takes map[string]bool }

// isProven reports whether e is the type of an accepted proof.
func isProven(f goFile, e ast.Expr) bool {
	if sel, ok := e.(*ast.SelectorExpr); ok {
		return sel.Sel.Name == "Proven" && isIdent(sel.X, importName(f, auditPkg))
	}
	return f.top == "identity" && isIdent(e, "proven")
}

func provenFuncsOf(files []goFile) provenFuncs {
	fs := provenFuncs{gives: map[string]bool{}, takes: map[string]bool{}}
	has := func(f goFile, l *ast.FieldList) bool {
		return l != nil && slices.ContainsFunc(l.List, func(p *ast.Field) bool { return isProven(f, p.Type) })
	}
	for _, f := range files {
		for _, d := range f.ast.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && !f.test {
				fs.gives[f.top+"."+fd.Name.Name] = fs.gives[f.top+"."+fd.Name.Name] || has(f, fd.Type.Results)
				fs.takes[f.top+"."+fd.Name.Name] = fs.takes[f.top+"."+fd.Name.Name] || has(f, fd.Type.Params)
			}
		}
	}
	return fs
}

// opensOtherTx reports whether call opens a transaction that checks no proof.
func opensOtherTx(f goFile, call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	on, isField := sel.X.(*ast.SelectorExpr)
	switch sel.Sel.Name {
	case "Do":
		return isIdent(sel.X, importName(f, modPath+"platform/idempotency"))
	case "WithTx", "WithSerializableTx":
		return isField && on.Sel.Name == "Tx"
	}
	return sel.Sel.Name == "inTx"
}

// provenViolations is the rule on the non-test files of the feature
// modules; used lists the provenDirect entries that matched.
func provenViolations(files []goFile, allow map[string]string) (v, used []string) {
	fs := provenFuncsOf(files)
	for _, f := range files {
		if f.test || layers[f.top] == 0 || f.top == "audit" {
			continue // audit declares the type
		}
		for _, d := range f.ast.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			fail := func(format string, args ...any) {
				key := f.rel + " " + fd.Name.Name
				if _, ok := allow[key]; ok {
					used = append(used, key)
					return
				}
				v = append(v, fmt.Sprintf("%s: %s: ", f.rel, fd.Name.Name)+fmt.Sprintf(format, args...)+" (03 §6.2, BE-277)")
			}
			gives := fs.gives[f.top+"."+fd.Name.Name]
			names := provenNames(f, fs, fd, gives, fail)
			for _, name := range names {
				if !usesProven(f, fs, fd, gives, name) {
					fail("writes without the proof %s: use %s.WithTx or audit.DoProven", name, name)
				}
			}
			if len(names) == 0 || gives {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok && opensOtherTx(f, call) {
					fail("opens a transaction besides the proof's")
				}
				return true
			})
		}
	}
	return v, used
}

// provenNames returns the names fd holds accepted proofs under: its
// parameters and the results of the calls that return one. A proof that is
// given no name is a violation, unless fd returns the call itself.
func provenNames(f goFile, fs provenFuncs, fd *ast.FuncDecl, gives bool, fail func(string, ...any)) []string {
	var names []string
	for _, p := range fd.Type.Params.List {
		if isProven(f, p.Type) {
			for _, n := range p.Names {
				names = append(names, n.Name)
			}
		}
	}
	source := func(e ast.Expr) bool {
		call, ok := e.(*ast.CallExpr)
		return ok && (reauthCallee(f.top, call) != "" || fs.gives[f.top+"."+moduleCallee(f, call)])
	}
	kept := map[ast.Expr]bool{}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			if len(x.Rhs) == 1 && source(x.Rhs[0]) {
				if id, ok := x.Lhs[0].(*ast.Ident); ok && id.Name != "_" {
					kept[x.Rhs[0]] = true
					if !slices.Contains(names, id.Name) {
						names = append(names, id.Name)
					}
				}
			}
		case *ast.ReturnStmt:
			for _, r := range x.Results {
				kept[r] = gives
			}
		case ast.Expr:
			if source(x) && !kept[x] {
				fail("drops an accepted proof")
			}
		}
		return true
	})
	return names
}

// usesProven reports whether fd writes through the proof name, passes it on
// or returns it.
func usesProven(f goFile, fs provenFuncs, fd *ast.FuncDecl, gives bool, name string) bool {
	used := false
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.ReturnStmt:
			used = used || gives && mentions(x, name)
		case *ast.CallExpr:
			sel, isSel := x.Fun.(*ast.SelectorExpr)
			through := isSel && sel.Sel.Name == "WithTx" && isIdent(sel.X, name)
			to := isSel && sel.Sel.Name == "DoProven" && isIdent(sel.X, importName(f, auditPkg)) || fs.takes[f.top+"."+moduleCallee(f, x)]
			used = used || through || to && slices.ContainsFunc(x.Args, func(a ast.Expr) bool { return isIdent(a, name) })
		}
		return !used
	})
	return used
}

func TestArch_ProofHeldByTheWrite(t *testing.T) {
	t.Parallel()
	files := parseTree(t, repoRoot)
	v, used := provenViolations(files, provenDirect)
	if len(v) > 0 {
		t.Errorf("an R operation must write through its accepted proof:\n%s", strings.Join(v, "\n"))
	}
	for key := range provenDirect {
		if !slices.Contains(used, key) {
			t.Errorf("provenDirect entry %q matches nothing: remove it", key)
		}
	}
	// The rule still sees the proofs of the modules with R operations.
	fs := provenFuncsOf(files)
	for _, name := range []string{"identity.verify", "identity.reauth", "consent.reauth", "kvkk.reauth", "orgs.reauth", "parties.reauth",
		"catalog.reauth", "payments.reauth"} {
		if !fs.gives[name] {
			t.Errorf("%s returns no accepted proof: the rule no longer matches it", name)
		}
	}

	got, _ := provenViolations(parseTree(t, violationsRoot), nil)
	const (
		tail    = " (03 §6.2, BE-277)"
		drops   = "drops an accepted proof" + tail
		another = "opens a transaction besides the proof's" + tail
	)
	without := func(name string) string {
		return "writes without the proof " + name + ": use " + name + ".WithTx or audit.DoProven" + tail
	}
	want := []string{
		"internal/events/export.go: CreateExport: " + without("kind"),
		"internal/events/export.go: ExportClosure: " + drops,
		"internal/events/export.go: ExportDirect: " + drops,
		"internal/events/export.go: ExportDropped: " + drops,
		"internal/events/export.go: ExportInit: " + drops,
		"internal/events/export.go: ExportLater: " + drops,
		"internal/events/export.go: ExportOtherErr: " + drops,
		"internal/events/export.go: ExportPartly: " + drops,
		"internal/events/export.go: ExportRouted: " + without("kind"),
		"internal/feed/reauth.go: Pin: " + drops,
		"internal/identity/account.go: Verify: " + drops,
		"internal/identity/mfa.go: DisableTOTP: " + without("kind"),
		"internal/identity/mfa.go: reauth: " + without("kind"),
		"internal/feed/proven.go: Dropped: " + drops,
		"internal/feed/proven.go: KindOnly: " + another,
		"internal/feed/proven.go: KindOnly: " + without("proven"),
		"internal/feed/proven.go: Twice: " + another,
		"internal/feed/proven.go: writeUnheld: " + another,
		"internal/feed/proven.go: writeUnheld: " + without("p"),
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("rule on %s:\n got  %q\n want %q", violationsRoot, got, want)
	}
}

func TestArch_NoProofIsListed(t *testing.T) {
	t.Parallel()
	v, used := noProofViolations(parseTree(t, repoRoot), noProofSteps)
	if len(v) > 0 {
		t.Errorf("an accepted proof comes from identity, and a write without one is listed:\n%s", strings.Join(v, "\n"))
	}
	for key := range noProofSteps {
		if !slices.Contains(used, key) {
			t.Errorf("noProofSteps entry %q matches nothing: remove it", key)
		}
	}

	got, _ := noProofViolations(parseTree(t, violationsRoot), map[string]string{"internal/feed/proven.go Listed": "a step without R"})
	want := []string{
		"internal/feed/proven.go Forged: makes its own audit.Proven: only identity accepts a proof (03 §6.2, BE-277)",
		"internal/feed/proven.go Unlisted: writes with audit.NoProof: a step without R is listed in noProofSteps with the reason (03 §6.2, BE-277)",
		"internal/feed/proven.go: writes with audit.NoProof: a step without R is listed in noProofSteps with the reason (03 §6.2, BE-277)",
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("rule on %s:\n got  %q\n want %q", violationsRoot, got, want)
	}
}
