package identity_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/httpx"
	"koro/internal/platform/httpx/op"
	"koro/internal/platform/obs"
	"koro/internal/platform/problem"
	"koro/internal/platform/problem/problemtest"
	"koro/internal/platform/ratelimit"
)

// BE-264 (T-463, Q-115): what a campus network still met after BE-263 —
// one IP for every student — on sign-in, on every signed-in request and on
// the student verification by university e-mail.

// sessionActors resolves real sessions through identity (the production
// resolver without the student status and memberships).
type sessionActors struct{ svc identity.Service }

func (r sessionActors) Resolve(ctx context.Context, cred httpx.Credential) (context.Context, error) {
	p, err := r.svc.Authenticate(ctx, cred)
	if err != nil {
		return nil, err
	}
	return authz.WithActor(ctx, authz.Actor{Kind: authz.KindUser, UserID: p.UserID, SessionID: p.SessionID,
		Credential: authz.NewCredentialDigest(cred.TokenHash), StudentStatus: authz.StudentNone}), nil
}

// tokenActors resolves test tokens to fixed actors (no session rows).
type tokenActors map[[sha256.Size]byte]authz.Actor

func (m tokenActors) Resolve(ctx context.Context, cred httpx.Credential) (context.Context, error) {
	a, ok := m[cred.TokenHash]
	if !ok {
		return nil, problem.ErrUnauthenticated
	}
	return authz.WithActor(ctx, a), nil
}

// newCampusApp serves identity's operations behind the production rate
// limits (GlobalIP and the class middleware, both on e.lim) with actors.
func newCampusApp(t *testing.T, e *env, actors httpx.ActorResolver) http.Handler {
	t.Helper()
	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: actors,
		Middleware: []gin.HandlerFunc{ratelimit.GlobalIP(e.lim, obs.Discard(), "", ratelimit.WebKeys{})}})
	if err != nil {
		t.Fatal(err)
	}
	app.API.UseMiddleware(ratelimit.Middleware(app.API, e.lim, obs.Discard()))
	identity.Register(app.V1, e.svc)
	return app.Handler()
}

// campusCall sends method /api/v1+path from ip with a bearer token (none
// when empty), the mobile client header and body as JSON (none when nil).
func campusCall(t *testing.T, h http.Handler, method, path, ip, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var r *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	} else {
		r = bytes.NewReader(nil)
	}
	req := httptest.NewRequestWithContext(t.Context(), method, "/api/v1"+path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Koro-Client", "mobile")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.RemoteAddr = ip + ":40000"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// countLimits counts the limiter calls by "rule|key".
func countLimits(calls []string) map[string]int {
	n := map[string]int{}
	for _, c := range calls {
		n[c]++
	}
	return n
}

// TestCampus_SignInAndBrowse: forty students sign in from one campus IP
// within the same minute, more than that IP may fail (BE-272), and then
// send more signed-in requests than global_ip allows an address (300 a
// minute); none is refused. Their requests count per account; the campus IP
// keeps its anonymous budget, has spent none of its failed sign-ins and
// still has a ceiling on the sign-in requests of a minute.
func TestCampus_SignInAndBrowse(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	h := newCampusApp(t, e, sessionActors{svc: e.svc})
	const n = 40
	if n <= identity.RuleSignInFailed.Rate {
		t.Fatalf("%d sign-ins prove nothing about a limit of %d failures", n, identity.RuleSignInFailed.Rate)
	}
	var tokens []string
	ids := map[string]bool{}
	for i := range n {
		u := e.activeUser(t, fmt.Sprintf("stand%02d@example.com", i))
		ids[u.ID.String()] = true
	}
	setup := len(e.lim.Calls()) // the accounts' own registrations
	for i := range n {
		rec := campusCall(t, h, http.MethodPost, "/auth/sessions", campusIP, "",
			map[string]string{"email": fmt.Sprintf("stand%02d@example.com", i), "password": goodPassword})
		var out struct {
			Token string `json:"token"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.Token == "" {
			t.Fatalf("sign-in %d = %d %s", i+1, rec.Code, rec.Body)
		}
		tokens = append(tokens, out.Token)
	}
	if got := e.lim.Taken(identity.RuleSignInFailed, "ip:"+campusIP); got != 0 {
		t.Fatalf("%d of %d successful sign-ins count as failed", got, n)
	}
	// The ceiling on the sign-in requests of an IP stays: past it a request
	// is refused before any password is checked.
	login := ratelimit.Rules()[op.RateAuthLogin]
	for range login.Rate - n {
		if _, err := e.lim.Allow(t.Context(), login, "ip:"+campusIP); err != nil {
			t.Fatal(err)
		}
	}
	hashes := e.hasher.argon2()
	wantRateLimited(t, "a sign-in request past the campus's ceiling",
		campusCall(t, h, http.MethodPost, "/auth/sessions", campusIP, "", map[string]string{"email": "late@example.com", "password": goodPassword}))
	if e.hasher.argon2() != hashes {
		t.Fatal("a refused sign-in attempt checked a password")
	}

	const reads = 9 // 360 signed-in requests from the campus IP in a minute
	for range reads {
		for i, tok := range tokens {
			if rec := campusCall(t, h, http.MethodGet, "/me/sessions", campusIP, tok, nil); rec.Code != http.StatusOK {
				t.Fatalf("student %d: listMySessions = %d %s", i+1, rec.Code, rec.Body)
			}
		}
	}
	counted := countLimits(e.lim.Calls()[setup:])
	if got := counted["global_ip|ip:"+campusIP]; got != n+1 { // the anonymous sign-in requests only
		t.Fatalf("global_ip counted the campus IP %d times, want %d", got, n+1)
	}
	if got := counted["session_ip|ip:"+campusIP]; got != n*reads {
		t.Fatalf("session_ip counted %d, want %d", got, n*reads)
	}
	perAccount := 0
	for c, k := range counted {
		if id, ok := strings.CutPrefix(c, "global_ip|user:"); ok {
			if !ids[id] || k != reads {
				t.Fatalf("%s counted %d times, want %d for a student", c, k, reads)
			}
			perAccount++
		}
	}
	if perAccount != n {
		t.Fatalf("%d accounts counted in global_ip, want %d", perAccount, n)
	}
}

// TestCampus_LoginGuessingBounds pins what bounds password guessing while
// a campus IP may send 120 sign-in requests a minute: the lockout is per
// account, whatever the IPs (5 failures, then 1 minute doubling up to an
// hour; a correct password is refused while locked), and one IP trying one
// password on many accounts stops at 30 failures a minute, as before
// BE-272. Past them that IP signs nobody in until units come back (one
// every two seconds in Redis, a minute's window at once in memory); other
// networks do.
func TestCampus_LoginGuessingBounds(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	h := newCampusApp(t, e, sessionActors{svc: e.svc})
	e.activeUser(t, "target@example.com")
	login := func(ip, email, password string) *httptest.ResponseRecorder {
		return campusCall(t, h, http.MethodPost, "/auth/sessions", ip, "", map[string]string{"email": email, "password": password})
	}
	wantCode := func(what string, rec *httptest.ResponseRecorder, status int, code string) {
		t.Helper()
		if rec.Code != status || !strings.Contains(rec.Body.String(), `"code":"`+code+`"`) {
			t.Fatalf("%s = %d %s, want %d %s", what, rec.Code, rec.Body, status, code)
		}
	}

	// Five wrong passwords from five networks lock the account; the right
	// one from a sixth network is refused like a wrong one.
	for i := range 5 {
		wantCode("wrong password", login(fmt.Sprintf("203.0.113.%d", i+1), "target@example.com", fmt.Sprintf("Yanlis-Parola-%d", i)),
			http.StatusUnauthorized, "identity.invalid_credentials")
	}
	wantCode("right password on the locked account", login("203.0.113.99", "target@example.com", goodPassword),
		http.StatusUnauthorized, "identity.invalid_credentials")
	e.clk.Advance(2*time.Minute + time.Second) // the sixth failure locked it for 2 minutes
	if rec := login("203.0.113.100", "target@example.com", goodPassword); rec.Code != http.StatusOK {
		t.Fatalf("after the lock = %d %s", rec.Code, rec.Body)
	}

	// One password on many addresses from one IP. No account sees more than
	// one failure; the IP stops at its failed sign-ins.
	for i := range identity.RuleSignInFailed.Rate {
		wantCode("sprayed attempt", login(campusIP, fmt.Sprintf("victim%02d@example.com", i), "Ortak-Parola-2026"),
			http.StatusUnauthorized, "identity.invalid_credentials")
	}
	hashes := e.hasher.argon2()
	wantRateLimited(t, "attempt past the failed sign-ins", login(campusIP, "victim99@example.com", "Ortak-Parola-2026"))
	wantRateLimited(t, "right password from the same IP", login(campusIP, "target@example.com", goodPassword))
	if e.hasher.argon2() != hashes {
		t.Fatal("a refused sign-in attempt checked a password")
	}
	if rec := login("203.0.113.101", "target@example.com", goodPassword); rec.Code != http.StatusOK {
		t.Fatalf("another network = %d %s", rec.Code, rec.Body)
	}
	e.clk.Advance(time.Minute)
	if rec := login(campusIP, "target@example.com", goodPassword); rec.Code != http.StatusOK {
		t.Fatalf("a minute later = %d %s", rec.Code, rec.Body)
	}
}

// TestCampus_EduVerificationNoPerIPLimit: twenty-five signed-in students on
// one campus IP each verify a university address — more starts than
// auth_email allowed an IP (3 an hour) and more confirmations than
// token_confirm did (20 an hour) — half of them opening the link without
// a session. Nothing counts the IP alone: the start's limits key the
// account and the address.
func TestCampus_EduVerificationNoPerIPLimit(t *testing.T) {
	t.Parallel()
	e := newEduEnv(t)
	actors := tokenActors{}
	const n = 25
	for i := range n {
		_, a := e.student(t, fmt.Sprintf("kampus%02d@example.com", i))
		actors[sha256.Sum256([]byte(fmt.Sprintf("edu-token-%02d", i)))] = a
	}
	h := newCampusApp(t, e.env, actors)
	setup := len(e.lim.Calls()) // the accounts' own registrations
	for i := range n {
		rec := campusCall(t, h, http.MethodPost, "/me/edu-verifications", campusIP, fmt.Sprintf("edu-token-%02d", i),
			map[string]string{"edu_email": fmt.Sprintf("ogrenci%02d@ogr.uni.edu.tr", i)})
		if rec.Code != http.StatusAccepted {
			t.Fatalf("start %d = %d %s", i+1, rec.Code, rec.Body)
		}
	}
	e.deliver(t)
	tokens := map[string]string{}
	for _, m := range e.mail.sent() {
		if m.Template == "identity.edu_verify" {
			tokens[m.ToEmail] = m.Data["token"].(string)
		}
	}
	if len(tokens) != n {
		t.Fatalf("%d verification e-mails, want %d", len(tokens), n)
	}
	for i := range n {
		session := "" // the link opened in a browser without a session…
		if i%2 == 0 {
			session = fmt.Sprintf("edu-token-%02d", i) // …or in the signed-in app
		}
		rec := campusCall(t, h, http.MethodPost, "/auth/edu-verifications/confirm", campusIP, session,
			map[string]string{"token": tokens[fmt.Sprintf("ogrenci%02d@ogr.uni.edu.tr", i)]})
		if rec.Code != http.StatusNoContent {
			t.Fatalf("confirmation %d = %d %s", i+1, rec.Code, rec.Body)
		}
	}
	for _, a := range actors {
		rows := e.eduRows(t, a.UserID)
		if len(rows) != 1 || rows[0].Status != identity.EduVerified {
			t.Fatalf("student %s: %+v", a.UserID, rows)
		}
	}
	calls := e.lim.Calls()[setup:]
	for _, c := range calls {
		rule, key, _ := strings.Cut(c, "|")
		switch rule {
		case "global_ip", "session_ip", "write_default": // the general ceilings
		case "auth_email": // the start's own limits: per account, per address, per (IP, address)
			perAccount := strings.HasPrefix(key, "user:") && strings.HasSuffix(key, ":edu")
			allowed := strings.HasPrefix(key, "edu:email:") || strings.HasPrefix(key, "ip:"+campusIP+"|edu:email:") || perAccount
			if !allowed {
				t.Errorf("auth_email counted %q", key)
			}
		default:
			t.Errorf("unexpected rate limit count %q", c)
		}
	}
	counted := countLimits(calls)
	// Signed-in starts and confirmations count their account; only the
	// anonymous confirmations count the campus IP.
	if got, want := counted["write_default|ip:"+campusIP], n/2; got != want {
		t.Fatalf("write_default counted the campus IP %d times, want %d", got, want)
	}
}

// TestCampus_EduVerificationLimitsStay: what protects an inbox and bounds
// an account stays in the service, whatever the IP, and fails closed: 3
// starts an hour per account and per university address. A confirmation
// needs no limiter (256 random bits).
func TestCampus_EduVerificationLimitsStay(t *testing.T) {
	t.Parallel()
	e := newEduEnv(t)
	actors := tokenActors{}
	for i := range 5 {
		_, a := e.student(t, fmt.Sprintf("sinir%d@example.com", i))
		actors[sha256.Sum256([]byte(fmt.Sprintf("tok-%d", i)))] = a
	}
	h := newCampusApp(t, e.env, actors)
	start := func(ip, token, address string) *httptest.ResponseRecorder {
		return campusCall(t, h, http.MethodPost, "/me/edu-verifications", ip, token, map[string]string{"edu_email": address})
	}
	ipOf := func(i int) string { return fmt.Sprintf("203.0.113.%d", i+1) }

	// One account: three starts an hour, from any network.
	for i := range 3 {
		if rec := start(ipOf(i), "tok-0", fmt.Sprintf("hesap%d@ogr.uni.edu.tr", i)); rec.Code != http.StatusAccepted {
			t.Fatalf("start %d of one account = %d %s", i+1, rec.Code, rec.Body)
		}
	}
	wantRateLimited(t, "4th start of one account", start(ipOf(3), "tok-0", "hesap3@ogr.uni.edu.tr"))

	// One address: three starts an hour, whichever accounts and networks.
	for i := 1; i <= 3; i++ {
		if rec := start(ipOf(i+10), fmt.Sprintf("tok-%d", i), "ortak@ogr.uni.edu.tr"); rec.Code != http.StatusAccepted {
			t.Fatalf("start %d of one address = %d %s", i, rec.Code, rec.Body)
		}
	}
	wantRateLimited(t, "4th start of one address", start(ipOf(20), "tok-4", "ortak@ogr.uni.edu.tr"))

	// Limiter down: a start fails closed, a confirmation still works.
	tok := e.lastToken(t, "identity.edu_verify")
	e.lim.Fail(ratelimit.ErrUnavailable)
	if rec := start(campusIP, "tok-4", "yeni@ogr.uni.edu.tr"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("start without the limiter = %d %s, want 503", rec.Code, rec.Body)
	}
	if rec := campusCall(t, h, http.MethodPost, "/auth/edu-verifications/confirm", campusIP, "", map[string]string{"token": tok}); rec.Code != http.StatusNoContent {
		t.Fatalf("confirmation without the limiter = %d %s", rec.Code, rec.Body)
	}
	// The keys never hold an address.
	for _, c := range e.lim.Calls() {
		hasNoSecret(t, "rate limit key", strings.ToLower(c), "ortak@ogr.uni.edu.tr", "hesap0@ogr.uni.edu.tr", "yeni@ogr.uni.edu.tr")
	}
}

// TestCampus_EduStartsSpendOnlyTheirOwnBuckets: with no per-IP class, one
// account must not use up other people's e-mail limits. It is counted
// first (its 4th start costs no address anything), and the student
// verification counts addresses in buckets of its own: an address whose
// edu starts are spent still gets its sign-up e-mail again and can still
// be the target of an address change.
func TestCampus_EduStartsSpendOnlyTheirOwnBuckets(t *testing.T) {
	t.Parallel()
	e := newEduEnv(t)
	ctx := t.Context()
	_, attacker := e.student(t, "saldirgan@example.com")
	_, other := e.student(t, "baska@example.com")
	_, third := e.student(t, "ucuncu@example.com")
	changer, _ := e.student(t, "degistiren@example.com")
	_, changerActor := e.login(t, changer.Email, identity.ClientWeb)
	start := func(a authz.Actor, address string) error {
		return e.svc.StartEduVerification(ctx, a, identity.EduStart{Email: address})
	}

	// Three starts against one student's address spend its edu bucket.
	for range 3 {
		if err := start(attacker, "kurban@ogr.uni.edu.tr"); err != nil {
			t.Fatal(err)
		}
	}
	problemtest.WantErr(t, start(other, "kurban@ogr.uni.edu.tr"), problem.ErrRateLimited)
	// The account is spent too, and its 4th start costs the next address
	// nothing: another account still has all three.
	problemtest.WantErr(t, start(attacker, "sonraki@ogr.uni.edu.tr"), problem.ErrRateLimited)
	for range 3 {
		if err := start(third, "sonraki@ogr.uni.edu.tr"); err != nil {
			t.Fatalf("another account on a fresh address: %v", err)
		}
	}
	// The spent edu bucket leaves the address's other e-mail limits whole.
	for range 3 {
		if err := e.svc.ResendVerification(ctx, authz.Anonymous(), "kurban@ogr.uni.edu.tr"); err != nil {
			t.Fatalf("resend to the address: %v", err)
		}
	}
	if err := e.svc.RequestEmailChange(ctx, changerActor, "kurban@ogr.uni.edu.tr", identity.ReauthProof{Password: goodPassword}, ""); err != nil {
		t.Fatalf("address change to the address: %v", err)
	}
	// And the other way round: resends spent, the edu start still goes.
	problemtest.WantErr(t, e.svc.ResendVerification(ctx, authz.Anonymous(), "kurban@ogr.uni.edu.tr"), problem.ErrRateLimited)
	e.clk.Advance(time.Hour)
	for range 3 {
		if err := e.svc.ResendVerification(ctx, authz.Anonymous(), "yeni@ogr.uni.edu.tr"); err != nil {
			t.Fatal(err)
		}
	}
	if err := start(other, "yeni@ogr.uni.edu.tr"); err != nil {
		t.Fatalf("edu start after the address's resends: %v", err)
	}
}
