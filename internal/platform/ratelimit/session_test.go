package ratelimit_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/danielgtaylor/huma/v2"
	"github.com/gin-gonic/gin"

	"koro/internal/authz"
	"koro/internal/platform/clock"
	"koro/internal/platform/httpx"
	"koro/internal/platform/httpx/op"
	"koro/internal/platform/obs"
	"koro/internal/platform/problem"
	"koro/internal/platform/ratelimit"
)

// BE-264 (T-463, Q-115): a campus network reaches the API from one
// address. global_ip counts a signed-in request per account, a request
// without a usable credential per IP; session_ip bounds what one address
// sends with credentials before any of them is looked up.

const (
	campusBucket  = "global_ip|ip:192.0.2.1" // httptest's peer address
	sessionBucket = "session_ip|ip:192.0.2.1"
)

// tokenResolver knows the sessions of tokens: any other credential is
// rejected, as identity rejects an unknown token. calls counts the
// lookups a forged credential costs.
type tokenResolver struct {
	users map[[sha256.Size]byte]uuid.UUID
	calls atomic.Int64
}

func newTokenResolver(tokens ...string) *tokenResolver {
	r := &tokenResolver{users: map[[sha256.Size]byte]uuid.UUID{}}
	for _, tok := range tokens {
		r.users[sha256.Sum256([]byte(tok))] = uuid.NewV7()
	}
	return r
}

func (r *tokenResolver) Resolve(ctx context.Context, cred httpx.Credential) (context.Context, error) {
	r.calls.Add(1)
	id, ok := r.users[cred.TokenHash]
	if !ok {
		return nil, problem.ErrUnauthenticated
	}
	return authz.WithActor(ctx, authz.Actor{Kind: authz.KindUser, UserID: id}), nil
}

func (r *tokenResolver) user(tok string) uuid.UUID { return r.users[sha256.Sum256([]byte(tok))] }

// newCampusApp is `koro api`'s chain: GlobalIP (gin) and the class
// middleware (huma) on one limiter, a public read and a protected read.
func newCampusApp(t *testing.T, l ratelimit.Limiter, r httpx.ActorResolver, log *slog.Logger, m *obs.Metrics) http.Handler {
	t.Helper()
	app, err := httpx.New(httpx.Deps{Log: log, Metrics: m, Actors: r,
		Middleware: []gin.HandlerFunc{ratelimit.GlobalIP(l, log, "urn:koro:problem:", ratelimit.WebKeys{})}})
	if err != nil {
		t.Fatal(err)
	}
	app.API.UseMiddleware(ratelimit.Middleware(app.API, l, log))
	h := func(context.Context, *empty) (*empty, error) { return &empty{}, nil }
	reg := func(id, path string, s op.Surface) {
		huma.Register(app.V1, op.Koro(huma.Operation{OperationID: id, Method: http.MethodGet, Path: path, Tags: []string{"directory"}},
			op.Meta{Action: "directory.thing.read", Surface: s}), h)
	}
	reg("getThing", "/things", op.SurfacePublic)
	reg("listMyThings", "/me/things", op.SurfaceSelf)
	return app.Handler()
}

// bearer sends a request with a bearer token (forged or not).
func bearer(t *testing.T, h http.Handler, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	return anon(t, h, http.MethodGet, path, http.Header{"Authorization": {"Bearer " + token}})
}

// countCalls counts the limiter calls by "rule|key".
func countCalls(calls []string) map[string]int {
	n := map[string]int{}
	for _, c := range calls {
		n[c]++
	}
	return n
}

// TestGlobalIP_SignedInCountedPerAccount: sixty signed-in students behind
// one address send twice what global_ip allows an address in a minute and
// none is refused: each counts against their own account. The address's
// anonymous bucket is untouched by them and still stops anonymous
// requests at 300; one account alone still stops at 300.
func TestGlobalIP_SignedInCountedPerAccount(t *testing.T) {
	t.Parallel()
	clk := clock.NewFake(time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC))
	mem := ratelimit.NewMem(clk)
	var tokens []string
	for i := range 60 {
		tokens = append(tokens, fmt.Sprintf("student-token-%02d", i))
	}
	res := newTokenResolver(tokens...)
	h := newCampusApp(t, mem, res, obs.Discard(), nil)

	for range 10 {
		for _, tok := range tokens {
			if rec := bearer(t, h, "/api/v1/me/things", tok); rec.Code != http.StatusNoContent {
				t.Fatalf("signed-in read = %d %s", rec.Code, rec.Body)
			}
		}
	}
	n := countCalls(mem.Calls())
	if n[sessionBucket] != 600 || n[campusBucket] != 0 {
		t.Fatalf("session_ip %d (want 600), global_ip by IP %d (want 0): %v", n[sessionBucket], n[campusBucket], n)
	}
	for _, tok := range tokens {
		if k := "global_ip|user:" + res.user(tok).String(); n[k] != 10 {
			t.Fatalf("%s counted %d times, want 10", k, n[k])
		}
	}

	// The address's anonymous bucket is whole: 300, then 429.
	for i := range 300 {
		if rec := anon(t, h, http.MethodGet, "/api/v1/things", nil); rec.Code != http.StatusNoContent {
			t.Fatalf("anonymous read %d = %d", i+1, rec.Code)
		}
	}
	wantGlobal429(t, "anonymous read 301", anon(t, h, http.MethodGet, "/api/v1/things", nil))
	if rec := bearer(t, h, "/api/v1/me/things", tokens[1]); rec.Code != http.StatusNoContent {
		t.Fatalf("signed-in read with the anonymous bucket full = %d", rec.Code)
	}

	// One account stops at 300 a minute like an address; the others don't.
	for i := 11; i <= 300; i++ {
		if rec := bearer(t, h, "/api/v1/me/things", tokens[0]); rec.Code != http.StatusNoContent {
			t.Fatalf("read %d of one account = %d", i, rec.Code)
		}
	}
	wantGlobal429(t, "read 301 of one account", bearer(t, h, "/api/v1/me/things", tokens[0]))
	if rec := bearer(t, h, "/api/v1/me/things", tokens[2]); rec.Code != http.StatusNoContent {
		t.Fatalf("another account = %d", rec.Code)
	}
	clk.Advance(time.Minute)
	if rec := bearer(t, h, "/api/v1/me/things", tokens[0]); rec.Code != http.StatusNoContent {
		t.Fatalf("next minute = %d", rec.Code)
	}
}

func wantGlobal429(t *testing.T, what string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" ||
		!strings.Contains(rec.Body.String(), `"code":"rate_limited"`) {
		t.Fatalf("%s = %d %s, want 429 rate_limited with Retry-After", what, rec.Code, rec.Body)
	}
}

// TestGlobalIP_ForgedCredentialCountsPerIP: a credential that resolves to
// nobody buys nothing. On a public operation the request runs anonymously
// and counts in the IP's global_ip bucket; a protected operation's 401
// and an unknown route are counted there once answered. When the bucket is
// full, the forged request is refused like an anonymous one, a real
// account is not.
func TestGlobalIP_ForgedCredentialCountsPerIP(t *testing.T) {
	t.Parallel()
	mem := ratelimit.NewMem(clock.NewFake(time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)))
	res := newTokenResolver("real-token")
	h := newCampusApp(t, mem, res, obs.Discard(), nil)

	if rec := bearer(t, h, "/api/v1/things", "forged-token"); rec.Code != http.StatusNoContent {
		t.Fatalf("public read with a forged credential = %d", rec.Code)
	}
	if rec := bearer(t, h, "/api/v1/me/things", "forged-token"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("protected read with a forged credential = %d", rec.Code)
	}
	if rec := bearer(t, h, "/api/v1/nothing", "forged-token"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown route = %d", rec.Code)
	}
	want := []string{
		sessionBucket, campusBucket, "read_default|ip:192.0.2.1", // public: anonymous after authentication
		sessionBucket, campusBucket, // protected: 401 before the class middleware, counted once answered
		sessionBucket, campusBucket, // unknown route: no operation at all
	}
	if got := mem.Calls(); !slices.Equal(got, want) {
		t.Fatalf("limiter calls:\n got  %q\n want %q", got, want)
	}

	// The IP bucket fills (3 counted above): forged and anonymous requests
	// stop alike, the real account goes on.
	for i := 4; i <= 300; i++ {
		if rec := bearer(t, h, "/api/v1/me/things", fmt.Sprintf("forged-%d", i)); rec.Code != http.StatusUnauthorized {
			t.Fatalf("forged %d = %d", i, rec.Code)
		}
	}
	wantGlobal429(t, "forged credential on a public read", bearer(t, h, "/api/v1/things", "forged-token"))
	wantGlobal429(t, "anonymous read", anon(t, h, http.MethodGet, "/api/v1/things", nil))
	if rec := bearer(t, h, "/api/v1/me/things", "real-token"); rec.Code != http.StatusNoContent {
		t.Fatalf("real account with the IP bucket full = %d", rec.Code)
	}
	if rec := bearer(t, h, "/api/v1/things", "real-token"); rec.Code != http.StatusNoContent {
		t.Fatalf("real account on a public read with the IP bucket full = %d", rec.Code)
	}
}

// TestGlobalIP_SessionIPBoundsLookups: session_ip is the bound on what an
// address sends with credentials before authentication. Past 6000 a
// minute the request is refused before its credential is looked up (the
// lookup is the cost of a forged credential); the refusal is a WARN line
// and a koro_ratelimit_rejected_total sample (an operator tunes the bound
// from them). Anonymous requests do not use it.
func TestGlobalIP_SessionIPBoundsLookups(t *testing.T) {
	t.Parallel()
	clk := clock.NewFake(time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC))
	mem := ratelimit.NewMem(clk)
	res := newTokenResolver("real-token")
	logs := &syncBuffer{}
	log := obs.NewLogger(logs, obs.LoggerOptions{Level: slog.LevelDebug})
	m := obs.NewMetrics()
	h := newCampusApp(t, mem, res, log, m)

	limit := ratelimit.SessionIPRule().Rate
	for i := range limit {
		if rec := bearer(t, h, "/api/v1/me/things", fmt.Sprintf("forged-%d", i)); rec.Code != http.StatusUnauthorized {
			t.Fatalf("forged %d = %d", i+1, rec.Code)
		}
	}
	if got := res.calls.Load(); got != int64(limit) {
		t.Fatalf("%d lookups, want %d", got, limit)
	}
	wantGlobal429(t, "credential past session_ip", bearer(t, h, "/api/v1/me/things", "forged-x"))
	wantGlobal429(t, "real credential past session_ip", bearer(t, h, "/api/v1/me/things", "real-token"))
	if got := res.calls.Load(); got != int64(limit) {
		t.Fatalf("%d lookups after the bound, want %d", got, limit)
	}
	// Anonymous requests have their own bucket; it took the forged 401s
	// (counted once answered), so it is full as well.
	if n := countCalls(mem.Calls())[campusBucket]; n != limit {
		t.Fatalf("global_ip by IP counted %d, want %d", n, limit)
	}
	clk.Advance(time.Minute)
	if rec := bearer(t, h, "/api/v1/me/things", "real-token"); rec.Code != http.StatusNoContent {
		t.Fatalf("next minute = %d", rec.Code)
	}

	var refusals []string
	for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
		var r map[string]any
		if json.Unmarshal([]byte(line), &r) == nil && r["msg"] == "rate limited" {
			refusals = append(refusals, r["level"].(string)+" "+r["rule"].(string)+" "+r["action"].(string))
		}
	}
	if want := []string{"WARN session_ip unknown", "WARN session_ip unknown"}; !slices.Equal(refusals, want) {
		t.Fatalf("rate limited logs %q, want %q", refusals, want)
	}
	mrec := httptest.NewRecorder()
	m.Handler().ServeHTTP(mrec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, obs.MetricsPath, nil))
	metrics, _ := io.ReadAll(mrec.Body)
	if !strings.Contains(string(metrics), `koro_ratelimit_rejected_total{action="unknown",rule="session_ip"} 2`) {
		t.Errorf("metrics lack the session_ip refusals")
	}
	if strings.Contains(logs.String(), "real-token") || strings.Contains(logs.String(), "forged-") {
		t.Fatal("a credential reached the logs")
	}
}

// TestGlobalIP_CredentialedFailsOpen: like global_ip, the credentialed
// counts fail open when the limiter is down (the strict classes still fail
// closed, TestRateLimit_StrictWithoutRedis_503).
func TestGlobalIP_CredentialedFailsOpen(t *testing.T) {
	t.Parallel()
	mem := ratelimit.NewMem(clock.Real())
	mem.Fail(ratelimit.ErrUnavailable)
	h := newCampusApp(t, mem, newTokenResolver("real-token"), obs.Discard(), nil)
	if rec := bearer(t, h, "/api/v1/me/things", "real-token"); rec.Code != http.StatusNoContent {
		t.Fatalf("signed-in read without the limiter = %d", rec.Code)
	}
	if rec := bearer(t, h, "/api/v1/me/things", "forged-token"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("forged credential without the limiter = %d", rec.Code)
	}
	if rec := bearer(t, h, "/api/v1/things", "forged-token"); rec.Code != http.StatusNoContent {
		t.Fatalf("public read with a forged credential without the limiter = %d", rec.Code)
	}
}

// TestSessionIPRule_IsNotAnOperationClass: session_ip is a bucket of
// GlobalIP only, fail open, wider than global_ip.
func TestSessionIPRule_IsNotAnOperationClass(t *testing.T) {
	t.Parallel()
	r := ratelimit.SessionIPRule()
	global := ratelimit.Rules()[op.RateGlobalIP]
	if r.Name != "session_ip" || r.Key != ratelimit.KeyIP || r.Strict || r.Per != time.Minute || r.Rate != 6000 || r.Rate <= global.Rate {
		t.Fatalf("SessionIPRule() = %+v", r)
	}
	if slices.Contains(op.RateLimits(), op.RateLimit(r.Name)) {
		t.Fatal("session_ip is an operation class")
	}
	for _, rule := range ratelimit.Rules() {
		if rule.Name == r.Name {
			t.Fatalf("Rules() holds session_ip: %+v", rule)
		}
	}
}

// TestGlobalIP_WebSocketHandshakeCountedPerIP: a WebSocket handshake
// authenticates, subscribes and admits outside the class middleware, so it
// keeps the old rule: global_ip per IP before any of that work, with a
// valid credential too; nothing counts it in session_ip or afterwards.
func TestGlobalIP_WebSocketHandshakeCountedPerIP(t *testing.T) {
	t.Parallel()
	mem := ratelimit.NewMem(clock.NewFake(time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)))
	res := newTokenResolver("real-token")
	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: res,
		Middleware: []gin.HandlerFunc{ratelimit.GlobalIP(mem, obs.Discard(), "urn:koro:problem:", ratelimit.WebKeys{})}})
	if err != nil {
		t.Fatal(err)
	}
	app.API.UseMiddleware(ratelimit.Middleware(app.API, mem, obs.Discard()))
	var work atomic.Int64 // what realtime does after the limit: resolve, open, admit
	app.API.Adapter().Handle(&huma.Operation{Method: http.MethodGet, Path: "/api/v1/live"}, func(hctx huma.Context) {
		work.Add(1)
		hctx.SetStatus(http.StatusNoContent)
	})
	h := app.Handler()
	handshake := func(token string) *httptest.ResponseRecorder {
		hdr := http.Header{"Upgrade": {"websocket"}, "Connection": {"Upgrade"}}
		if token != "" {
			hdr.Set("Authorization", "Bearer "+token)
		}
		return anon(t, h, http.MethodGet, "/api/v1/live", hdr)
	}
	for i := range 300 {
		token := "real-token"
		if i%2 == 1 {
			token = "forged-token"
		}
		if rec := handshake(token); rec.Code != http.StatusNoContent {
			t.Fatalf("handshake %d = %d", i+1, rec.Code)
		}
	}
	wantGlobal429(t, "handshake 301 with a valid credential", handshake("real-token"))
	if work.Load() != 300 {
		t.Fatalf("%d handshakes did work, want 300", work.Load())
	}
	if n := countCalls(mem.Calls()); len(n) != 1 || n[campusBucket] != 301 {
		t.Fatalf("limiter calls %v, want only %s ×301", n, campusBucket)
	}
}

// panicResolver fails the way a broken resolver would.
type panicResolver struct{}

func (panicResolver) Resolve(context.Context, httpx.Credential) (context.Context, error) {
	panic("resolver broke")
}

// TestGlobalIP_PanicBeforeMiddlewareCountedPerIP: a credentialed request
// whose authentication panics never reaches the class middleware; it is
// still counted in the IP's global_ip bucket while the panic unwinds to
// the recovery middleware (500).
func TestGlobalIP_PanicBeforeMiddlewareCountedPerIP(t *testing.T) {
	t.Parallel()
	mem := ratelimit.NewMem(clock.Real())
	h := newCampusApp(t, mem, panicResolver{}, obs.Discard(), nil)
	if rec := bearer(t, h, "/api/v1/me/things", "any-token"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("panicking resolver = %d %s", rec.Code, rec.Body)
	}
	if got, want := mem.Calls(), []string{sessionBucket, campusBucket}; !slices.Equal(got, want) {
		t.Fatalf("limiter calls %q, want %q", got, want)
	}
}
