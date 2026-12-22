package arch_test

import (
	"fmt"
	"go/ast"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const clientPackage = modPath + "platform/httpclient"

// clientExceptions are the files that do not use platform/httpclient, with
// the reason.
var clientExceptions = map[string]string{
	"internal/ingest/fetch.go": "reads public pages and media without a credential and follows redirects; " +
		"every hop passes checkURL, the robots.txt of its host and the guarded dialer (TestFetch_RedirectHopDialGuard)",
	"internal/platform/storage/s3.go": "S3 redirects a request to the bucket's region; the SDK follows 307 and 308 only, without the " +
		"signature on another host (TestS3_RedirectsCarryNoCredentialAndNoObject)",
}

// stockClients are the names of net/http that send with a client that
// follows redirects.
var stockClients = map[string]bool{"Client": true, "DefaultClient": true, "Get": true, "Head": true, "Post": true, "PostForm": true}

// sdkClients are the constructors, by import path, that build an HTTP client
// of their own unless they are given one. The function calling one has to use
// platform/httpclient.
var sdkClients = map[string]string{
	"github.com/anthropics/anthropic-sdk-go/v2":                       "NewClient",
	"github.com/aws/aws-sdk-go-v2/aws/transport/http":                 "NewBuildableClient",
	"github.com/getsentry/sentry-go":                                  "NewClient",
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp": "New",
}

// importNames maps the local package names of f to their import paths. A
// path without an alias is known by its last element ("/v2" skipped; the
// "-go" and "-sdk-go" of a repository name are not part of the name).
func importNames(f goFile) map[string]string {
	out := map[string]string{}
	for _, imp := range f.ast.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		name := path.Base(p)
		if name == "v2" {
			name = path.Base(path.Dir(p))
		}
		name = strings.TrimSuffix(strings.TrimSuffix(name, "-go"), "-sdk")
		if imp.Name != nil {
			name = imp.Name.Name
		}
		out[name] = p
	}
	return out
}

// clientViolations reports an outbound HTTP client that platform/httpclient
// did not build. "*http.Client" as a type is fine: a client handed in.
// Tests and the test-helper packages (<name>test) talk to local servers. It
// returns the exceptions met, too.
func clientViolations(files []goFile, exceptions map[string]string) (v, used []string) {
	for _, f := range files {
		if f.test || f.top == "arch" || strings.HasSuffix(path.Dir(f.rel), "test") || path.Dir(f.rel) == "internal/platform/httpclient" {
			continue
		}
		names := importNames(f)
		for _, d := range f.ast.Decls {
			var found, sdks []string
			guarded := false
			pointers := map[ast.Expr]bool{} // the X of *X: a type, not a client
			ast.Inspect(d, func(n ast.Node) bool {
				if star, ok := n.(*ast.StarExpr); ok {
					pointers[star.X] = true
				}
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if sel.Sel.Name == "CheckRedirect" {
					found = append(found, "sets CheckRedirect")
				}
				x, ok := sel.X.(*ast.Ident)
				if !ok {
					return true
				}
				switch p := names[x.Name]; {
				case p == clientPackage:
					guarded = true
				case p == "net/http" && stockClients[sel.Sel.Name] && !pointers[sel]:
					found = append(found, "uses http."+sel.Sel.Name)
				case p != "" && sdkClients[p] == sel.Sel.Name:
					sdks = append(sdks, "calls "+x.Name+"."+sel.Sel.Name+" without a client")
				}
				return true
			})
			if !guarded {
				found = append(found, sdks...)
			}
			if len(found) == 0 {
				continue
			}
			if _, ok := exceptions[f.rel]; ok {
				used = append(used, f.rel)
				continue
			}
			for _, what := range found {
				v = append(v, fmt.Sprintf("%s: %s: %s: build it with platform/httpclient (BE-303)", f.rel, declName(d), what))
			}
		}
	}
	return v, used
}

// declName names a top-level declaration ("?" for a var or const block).
func declName(d ast.Decl) string {
	if fd, ok := d.(*ast.FuncDecl); ok {
		return fd.Name.Name
	}
	return "?"
}

// TestArch_OutboundClients (BE-303, ASVS 15.3.2): a new outbound client is
// built by platform/httpclient or is an exception with its reason.
func TestArch_OutboundClients(t *testing.T) {
	t.Parallel()
	v, used := clientViolations(parseTree(t, repoRoot), clientExceptions)
	if len(v) > 0 {
		t.Errorf("an outbound HTTP client follows redirects:\n%s", strings.Join(v, "\n"))
	}
	for file := range clientExceptions {
		if !slices.Contains(used, file) {
			t.Errorf("clientExceptions entry %q matches no client: remove it", file)
		}
	}
	// The rule still sees the SDKs' constructors: a renamed import must not
	// silently empty it.
	sdkFiles := map[string]bool{}
	for _, f := range parseTree(t, repoRoot) {
		for _, p := range importNames(f) {
			if !f.test && sdkClients[p] != "" {
				sdkFiles[p] = true
			}
		}
	}
	if len(sdkFiles) != 4 {
		t.Errorf("SDKs with a client of their own in the tree = %v, want the four known", sdkFiles)
	}

	const tail = ": build it with platform/httpclient (BE-303)"
	got, listed := clientViolations(parseTree(t, violationsRoot), map[string]string{"internal/feed/clients_listed.go": "listed"})
	want := []string{
		"internal/feed/clients.go: ?: uses http.DefaultClient" + tail,
		"internal/feed/clients.go: literal: uses http.Client" + tail,
		"internal/feed/clients.go: made: uses http.Client" + tail,
		"internal/feed/clients.go: ownPolicy: sets CheckRedirect" + tail,
		"internal/feed/clients.go: ping: uses http.Get" + tail,
		"internal/feed/clients.go: sdk: calls anthropic.NewClient without a client" + tail,
		"internal/feed/clients.go: tracker: calls errs.NewClient without a client" + tail,
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("rule on %s:\n got  %q\n want %q", violationsRoot, got, want)
	}
	if !slices.Equal(listed, []string{"internal/feed/clients_listed.go"}) {
		t.Errorf("exceptions met = %q", listed)
	}
}
