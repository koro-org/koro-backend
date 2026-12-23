package identity_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/gin-gonic/gin"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/db"
	"koro/internal/platform/httpx"
	"koro/internal/platform/obs"
	"koro/internal/platform/problem"
	"koro/internal/platform/problem/problemtest"
	"koro/internal/platform/ratelimit"
)

// BE-272 (T-464, Q-115): auth_login_fail counts the failed sign-ins of a
// client IP, and nothing else.

const wrongPassword = "Yanlis-Parola-Deneme-1"

// failedFrom returns how many failed sign-ins the limiter holds against ip.
func (e *env) failedFrom(ip string) int {
	return e.lim.Taken(identity.RuleSignInFailed, ratelimit.IPKey(ip))
}

// spendSignIns leaves ip without a failed sign-in for the rest of the
// minute.
func (e *env) spendSignIns(t *testing.T, ip string) {
	t.Helper()
	for range identity.RuleSignInFailed.Rate {
		if _, err := e.lim.Allow(t.Context(), identity.RuleSignInFailed, ratelimit.IPKey(ip)); err != nil {
			t.Fatal(err)
		}
	}
}

// signInFromIP runs createSession from ip.
func (e *env) signInFromIP(ctx context.Context, ip, address, password string) (identity.LoginResult, error) {
	return e.svc.CreateSession(httpx.WithClientIP(ctx, ip), authz.Anonymous(),
		identity.Login{Email: address, Password: password, Client: identity.ClientMobile})
}

// signInStates registers one account per state a sign-in can meet and
// returns the sign-ins createSession refuses, each with its own address.
func (e *env) signInStates(t *testing.T) map[string]identity.Login {
	t.Helper()
	for _, a := range []string{"active@example.com", "suspended@example.com", "locked@example.com", "nopassword@example.com"} {
		e.activeUser(t, a)
	}
	e.mustRegister(t, e.registration("pending@example.com"))
	now := e.clk.Now()
	until := now.Add(time.Hour)
	for a, change := range map[string]func(*identity.User){
		"suspended@example.com":  func(u *identity.User) { u.Status, u.SuspendedAt = identity.StatusSuspended, &now },
		"locked@example.com":     func(u *identity.User) { u.FailedLogins, u.LockedUntil = 5, &until },
		"nopassword@example.com": func(u *identity.User) { u.PasswordHash = "" },
	} {
		u := e.accountOf(t, a)
		change(&u)
		if err := e.store.UpdateUser(t.Context(), u); err != nil {
			t.Fatal(err)
		}
	}
	return map[string]identity.Login{
		"unknown address":            {Email: "nobody@example.com", Password: goodPassword},
		"not an address":             {Email: "not an address", Password: goodPassword},
		"wrong password":             {Email: "active@example.com", Password: wrongPassword},
		"unverified, right password": {Email: "pending@example.com", Password: goodPassword},
		"unverified, wrong password": {Email: "pending@example.com", Password: wrongPassword},
		"without a password":         {Email: "nopassword@example.com", Password: goodPassword},
		"suspended, right password":  {Email: "suspended@example.com", Password: goodPassword},
		"locked, right password":     {Email: "locked@example.com", Password: goodPassword},
	}
}

// TestSignInLimit_EveryRefusalCostsOneUnit: whatever the state of the
// account, a refused password costs the IP one failed sign-in and the same
// calls to the limiter, so counting one's own attempts up to the 429 tells
// nothing the 401 hides. An IPv6 /64 counts as one address.
func TestSignInLimit_EveryRefusalCostsOneUnit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	refused := e.signInStates(t)
	i := 0
	for name, in := range refused {
		i++
		ip := fmt.Sprintf("203.0.113.%d", i)
		before := len(e.lim.Calls())
		_, err := e.signInFromIP(t.Context(), ip, in.Email, in.Password)
		problemtest.WantErr(t, err, identity.ErrInvalidCredentials)
		if got := e.failedFrom(ip); got != 1 {
			t.Errorf("%s: %d units, want 1", name, got)
		}
		if calls := e.lim.Calls()[before:]; len(calls) != 1 || calls[0] != "auth_login_fail|ip:"+ip {
			t.Errorf("%s: limiter calls %q, want the one unit", name, calls)
		}
	}
	for i := range 3 {
		_, err := e.signInFromIP(t.Context(), fmt.Sprintf("2001:db8:1:2::%d", i+1), "nobody@example.com", goodPassword)
		problemtest.WantErr(t, err, identity.ErrInvalidCredentials)
	}
	if got := e.failedFrom("2001:db8:1:2:ffff::9"); got != 3 {
		t.Errorf("the /64 has %d units, want 3", got)
	}
}

// TestSignInLimit_SecondStepCountsToo: a refused second step costs a unit
// of the same bucket whatever was wrong with it — the code (TOTP, recovery,
// SMS), the challenge, a factor the account does not have — and one that
// opens the session none. A malformed body is not an attempt.
func TestSignInLimit_SecondStepCountsToo(t *testing.T) {
	t.Parallel()
	e, f := smsEnv(t)
	_, _, secret, codes := e.mfaUser(t, "totp@example.com")
	e.smsMFAUser(t, f, "sms@example.com", testPhone)
	const ip = "203.0.113.7"
	ctx := httpx.WithClientIP(t.Context(), ip)
	complete := func(in identity.MFALogin) error {
		_, err := e.svc.CompleteMFALogin(ctx, authz.Anonymous(), in)
		return err
	}
	challenge := func(address string) string {
		t.Helper()
		res, err := e.signInFromIP(t.Context(), ip, address, goodPassword)
		if err != nil || !res.MFARequired {
			t.Fatalf("password step of %s = %+v, %v", address, res, err)
		}
		return res.Challenge.ID
	}

	byTOTP, bySMS := challenge("totp@example.com"), challenge("sms@example.com")
	if got := e.failedFrom(ip); got != 0 {
		t.Fatalf("two right passwords of accounts with a second step cost %d units", got)
	}
	if _, err := e.svc.SendMFALoginSMS(ctx, authz.Anonymous(), bySMS); err != nil {
		t.Fatal(err)
	}
	e.sendSMS(t)
	code := lastSMSCode(t, f, testPhone)
	wrongSMS := string(rune('0'+(code[0]-'0'+1)%10)) + code[1:]
	for i, c := range []struct {
		name string
		in   identity.MFALogin
	}{
		{"unknown challenge", identity.MFALogin{ChallengeID: uuid.NewV4().String(), TOTPCode: "123456"}},
		{"wrong TOTP code", identity.MFALogin{ChallengeID: byTOTP, TOTPCode: "12345x"}},
		{"wrong recovery code", identity.MFALogin{ChallengeID: byTOTP, RecoveryCode: "AAAA-AAAA-AAAA"}},
		{"a factor the account lacks", identity.MFALogin{ChallengeID: byTOTP, SMSCode: code}},
		{"wrong SMS code", identity.MFALogin{ChallengeID: bySMS, SMSCode: wrongSMS}},
	} {
		problemtest.WantErr(t, complete(c.in), identity.ErrMFALoginFailed)
		if got := e.failedFrom(ip); got != i+1 {
			t.Fatalf("after %s: %d units, want %d", c.name, got, i+1)
		}
	}
	before := len(e.lim.Calls())
	problemtest.WantErr(t, complete(identity.MFALogin{ChallengeID: byTOTP}), problem.ErrValidation)
	if calls := e.lim.Calls()[before:]; len(calls) != 0 {
		t.Fatalf("a malformed body was counted: %q", calls)
	}

	// The bucket spent: 429 before the challenge is taken, so it still
	// opens the session a minute later.
	e.spendSignIns(t, ip)
	problemtest.WantErr(t, complete(identity.MFALogin{ChallengeID: byTOTP, RecoveryCode: codes[0]}), problem.ErrRateLimited)
	e.clk.Advance(time.Minute)
	if err := complete(identity.MFALogin{ChallengeID: byTOTP, TOTPCode: e.nextCode(t, secret)}); err != nil {
		t.Fatalf("the challenge after the 429: %v", err)
	}
	if err := complete(identity.MFALogin{ChallengeID: bySMS, SMSCode: code}); err != nil {
		t.Fatalf("the right SMS code: %v", err)
	}
	if got := e.failedFrom(ip); got != 0 {
		t.Fatalf("two completed sign-ins cost %d units", got)
	}
}

// TestSignInLimit_SuccessEmptiesNothing: signing in to one's own account
// between guesses gives back that sign-in's unit only.
func TestSignInLimit_SuccessEmptiesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.activeUser(t, "own@example.com")
	const ip = "203.0.113.7"
	for i := range identity.RuleSignInFailed.Rate {
		if _, err := e.signInFromIP(t.Context(), ip, "own@example.com", goodPassword); err != nil {
			t.Fatalf("own sign-in after %d failures: %v", i, err)
		}
		_, err := e.signInFromIP(t.Context(), ip, fmt.Sprintf("other%02d@example.com", i), wrongPassword)
		problemtest.WantErr(t, err, identity.ErrInvalidCredentials)
		if got := e.failedFrom(ip); got != i+1 {
			t.Fatalf("%d units after %d failures", got, i+1)
		}
	}
	_, err := e.signInFromIP(t.Context(), ip, "own@example.com", goodPassword)
	problemtest.WantErr(t, err, problem.ErrRateLimited)
}

// TestSignInLimit_RefusalKnowsNoAccount: past the limit every sign-in gets
// the same 429 with the same wait, whatever the account and the password;
// nothing is looked up, compared, counted or recorded for it.
func TestSignInLimit_RefusalKnowsNoAccount(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	attempts := e.signInStates(t)
	attempts["active, right password"] = identity.Login{Email: "active@example.com", Password: goodPassword}
	const ip = "203.0.113.7"
	e.spendSignIns(t, ip)
	e.clk.Advance(20 * time.Second)
	hashes, trace := e.hasher.argon2(), e.answerTrace(nil)
	for name, in := range attempts {
		_, err := e.signInFromIP(t.Context(), ip, in.Email, in.Password)
		problemtest.WantErr(t, err, problem.ErrRateLimited)
		pe, ok := errors.AsType[*problem.Error](err)
		if !ok || pe.RetryAfter() != 40*time.Second || len(pe.Fields()) != 0 {
			t.Errorf("%s: %+v, want a plain 429 with the bucket's 40s", name, err)
		}
	}
	if n := e.hasher.argon2() - hashes; n != 0 {
		t.Errorf("%d passwords compared past the limit", n)
	}
	if got := e.answerTrace(nil).minus(trace); got != (answerTrace{}) {
		t.Errorf("refusals left %+v", got)
	}
	if u := e.accountOf(t, "active@example.com"); u.FailedLogins != 0 {
		t.Errorf("%d failures counted against the account", u.FailedLogins)
	}
}

// gateHasher holds every comparison until open is closed.
type gateHasher struct {
	identity.PasswordHasher
	open chan struct{}
}

func (h gateHasher) Verify(ctx context.Context, pw, enc string) (ok, rehash bool, err error) {
	<-h.open
	return h.PasswordHasher.Verify(ctx, pw, enc)
}

func (h gateHasher) VerifyDummy(ctx context.Context, pw string) error {
	<-h.open
	return h.PasswordHasher.VerifyDummy(ctx, pw)
}

// TestSignInLimit_AttemptsInFlight: attempts sent together do not pass on
// the same free bucket. While none has an answer yet, no more than the rule
// allows are let through; the failures keep their units, the successes
// give them back.
func TestSignInLimit_AttemptsInFlight(t *testing.T) {
	t.Parallel()
	goodPasswordHash() // outside the bubble
	const ip = "203.0.113.7"
	for name, c := range map[string]struct {
		password string
		left     int // units taken once all are answered
	}{
		"failures":  {wrongPassword, identity.RuleSignInFailed.Rate},
		"successes": {goodPassword, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				gate := make(chan struct{})
				release := sync.OnceFunc(func() { close(gate) })
				defer release() // a failed check leaves no attempt behind
				e := newEnv(t, func(d *identity.Deps) { d.Hasher = gateHasher{PasswordHasher: d.Hasher, open: gate} })
				now := e.clk.Now()
				u := identity.User{ID: uuid.NewV7(), Status: identity.StatusActive, Email: "a@example.com", EmailNormalized: "a@example.com",
					EmailVerifiedAt: &now, PasswordHash: goodPasswordHash(), FirstName: "Ada", LastName: "Yılmaz",
					Persona: identity.PersonaCompany, Locale: identity.LocaleTR}
				if err := e.store.InsertUser(t.Context(), u); err != nil {
					t.Fatal(err)
				}
				rate := identity.RuleSignInFailed.Rate
				answers := make(chan error, 3*rate)
				for range 3 * rate {
					go func() {
						_, err := e.signInFromIP(t.Context(), ip, "a@example.com", c.password)
						answers <- err
					}()
				}
				synctest.Wait()
				if n := len(answers); n != 2*rate {
					t.Fatalf("%d of %d attempts refused while the others are in flight, want %d", n, 3*rate, 2*rate)
				}
				for range 2 * rate {
					problemtest.WantErr(t, <-answers, problem.ErrRateLimited)
				}
				release()
				for range rate {
					err := <-answers
					if c.password == goodPassword && err != nil {
						t.Fatalf("right password = %v", err)
					}
					if c.password != goodPassword {
						problemtest.WantErr(t, err, identity.ErrInvalidCredentials)
					}
				}
				if got := e.failedFrom(ip); got != c.left {
					t.Fatalf("%d units taken after the answers, want %d", got, c.left)
				}
			})
		})
	}
}

// liveLimiter is a limiter that needs a context that has not ended, as a
// Redis call does; refund, when set, is the error of Refund.
type liveLimiter struct {
	identity.Limiter
	refund error
}

func (l liveLimiter) Allow(ctx context.Context, rule ratelimit.Rule, key string) (ratelimit.Result, error) {
	if err := ctx.Err(); err != nil {
		return ratelimit.Result{}, err
	}
	return l.Limiter.Allow(ctx, rule, key)
}

func (l liveLimiter) Refund(ctx context.Context, rule ratelimit.Rule, key string) error {
	if err := errors.Join(ctx.Err(), l.refund); err != nil {
		return err
	}
	return l.Limiter.Refund(ctx, rule, key)
}

// TestSignInLimit_NoVerdictCostsNothing: a sign-in the server could not
// decide (an overloaded hasher, the request out of time) is no failure, for
// a known and an unknown address alike. The unit comes back although the
// request is over.
func TestSignInLimit_NoVerdictCostsNothing(t *testing.T) {
	t.Parallel()
	sharedHasher() // outside the bubble
	const ip = "203.0.113.7"
	synctest.Test(t, func(t *testing.T) {
		late := &lateHasher{inner: sharedHasher()}
		e := newEnv(t, func(d *identity.Deps) { d.Hasher, d.Limiter = late, liveLimiter{Limiter: d.Limiter} })
		e.activeUser(t, "known@example.com")
		late.late = map[string]bool{"verify": true, "dummy": true}
		for _, address := range []string{"known@example.com", "nobody@example.com"} {
			_, err := e.signInFromIP(request(t), ip, address, goodPassword)
			wantOverload(t, err)
			if got := e.failedFrom(ip); got != 0 {
				t.Fatalf("%s: an overload cost %d units", address, got)
			}
		}
	})
}

// TestSignInLimit_WithoutTheLimiter: like auth_login, the rule fails closed
// (503, no password compared). A unit that cannot be given back stays
// counted and changes nothing in the answer.
func TestSignInLimit_WithoutTheLimiter(t *testing.T) {
	t.Parallel()
	const ip = "203.0.113.7"
	if !identity.RuleSignInFailed.Strict {
		t.Fatal("auth_login_fail is not strict")
	}
	down := newEnv(t, func(d *identity.Deps) { d.Limiter = rulesDown{Limiter: d.Limiter, prefix: "auth_login_fail"} })
	_, err := down.signInFromIP(t.Context(), ip, "nobody@example.com", goodPassword)
	problemtest.WantErr(t, err, problem.ErrUnavailable)
	_, err = down.svc.CompleteMFALogin(t.Context(), authz.Anonymous(), identity.MFALogin{ChallengeID: uuid.NewV4().String(), TOTPCode: "123456"})
	problemtest.WantErr(t, err, problem.ErrUnavailable)
	if n := down.hasher.argon2(); n != 0 {
		t.Fatalf("%d passwords compared without the limiter", n)
	}

	e := newEnv(t, func(d *identity.Deps) { d.Limiter = liveLimiter{Limiter: d.Limiter, refund: ratelimit.ErrUnavailable} })
	e.activeUser(t, "ok@example.com")
	if res, err := e.signInFromIP(t.Context(), ip, "ok@example.com", goodPassword); err != nil || res.Token == "" {
		t.Fatalf("sign-in with a failing refund = %+v, %v", res, err)
	}
	if got := e.failedFrom(ip); got != 1 {
		t.Fatalf("%d units, want the one not given back", got)
	}
}

// TestSignInLimit_RefusalIsCounted: the service's 429 reaches the operator
// like a class's: a log line and koro_ratelimit_rejected_total, by rule and
// action, without the address tried.
func TestSignInLimit_RefusalIsCounted(t *testing.T) {
	t.Parallel()
	logs := &strings.Builder{}
	e := newEnv(t, func(d *identity.Deps) { d.Log = obs.NewLogger(logs, obs.LoggerOptions{}) })
	m := obs.NewMetrics()
	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Metrics: m, Actors: sessionActors{svc: e.svc},
		Middleware: []gin.HandlerFunc{ratelimit.GlobalIP(e.lim, obs.Discard(), "", ratelimit.WebKeys{})}})
	if err != nil {
		t.Fatal(err)
	}
	app.API.UseMiddleware(ratelimit.Middleware(app.API, e.lim, obs.Discard()))
	identity.Register(app.V1, e.svc)
	e.spendSignIns(t, campusIP)
	wantRateLimited(t, "sign-in past the limit", campusCall(t, app.Handler(), http.MethodPost, "/auth/sessions", campusIP, "",
		map[string]string{"email": "tried@example.com", "password": goodPassword}))

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, obs.MetricsPath, nil))
	b, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	if want := `koro_ratelimit_rejected_total{action="identity.session.create",rule="auth_login_fail"} 1`; !strings.Contains(string(b), want) {
		t.Fatalf("metrics lack %s", want)
	}
	if out := logs.String(); !strings.Contains(out, `"rate limited"`) || !strings.Contains(out, "auth_login_fail") || !strings.Contains(out, "WARN") {
		t.Fatalf("log %q, want a WARN line with the rule", out)
	}
	hasNoSecret(t, "log", logs.String(), "tried@example.com")
}

// liveTx begins no transaction once the context has ended, like a database.
type liveTx struct{ db.TxManager }

func (x liveTx) WithTx(ctx context.Context, fn func(ctx context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return x.TxManager.WithTx(ctx, fn)
}

// hangUp ends a request right after its password or code was compared: the
// client went away before the answer.
type hangUp struct {
	identity.PasswordHasher
	identity.Store
	end context.CancelFunc // nil: nobody hangs up
}

func (h *hangUp) now() {
	if h.end != nil {
		h.end()
	}
}

func (h *hangUp) Verify(ctx context.Context, pw, enc string) (ok, rehash bool, err error) {
	defer h.now()
	return h.PasswordHasher.Verify(ctx, pw, enc)
}

func (h *hangUp) TOTP(ctx context.Context, userID uuid.UUID) (identity.TOTP, bool, error) {
	defer h.now()
	return h.Store.TOTP(ctx, userID)
}

func (h *hangUp) UseRecoveryCode(ctx context.Context, userID uuid.UUID, hash []byte, at time.Time) (bool, error) {
	defer h.now()
	return h.Store.UseRecoveryCode(ctx, userID, hash, at)
}

// TestSignInLimit_HangUpAfterTheComparison: a client that goes away once its
// password or code was compared leaves the same trace as one that waits for
// the answer: the unit stays taken, the failure counts towards the lockout
// and is on record. The right password opens no session and keeps its unit
// too: hanging up does not tell which it was.
func TestSignInLimit_HangUpAfterTheComparison(t *testing.T) {
	t.Parallel()
	const ip, address = "203.0.113.7", "ada@example.com"
	password := func(pw string) func(*testing.T, *env) func(context.Context) error {
		return func(_ *testing.T, e *env) func(context.Context) error {
			return func(ctx context.Context) error {
				_, err := e.signInFromIP(ctx, ip, address, pw)
				return err
			}
		}
	}
	code := func(in identity.MFALogin) func(*testing.T, *env) func(context.Context) error {
		return func(t *testing.T, e *env) func(context.Context) error {
			in.ChallengeID = e.passwordStep(t, address, identity.ClientMobile).ID
			return func(ctx context.Context) error {
				_, err := e.svc.CompleteMFALogin(httpx.WithClientIP(ctx, ip), authz.Anonymous(), in)
				return err
			}
		}
	}
	for name, c := range map[string]struct {
		mfa     bool
		pending bool
		attempt func(*testing.T, *env) func(context.Context) error
		failed  int    // the lockout count it leaves
		reason  string // the record it leaves ("": none)
	}{
		"wrong password":             {attempt: password(wrongPassword), failed: 1, reason: "invalid_credentials"},
		"right password, unverified": {pending: true, attempt: password(goodPassword), reason: "email_not_verified"},
		"right password":             {attempt: password(goodPassword)},
		"right password, two steps":  {mfa: true, attempt: password(goodPassword)},
		"wrong TOTP code":            {mfa: true, attempt: code(identity.MFALogin{TOTPCode: "000000"}), failed: 1, reason: "invalid_mfa_code"},
		"wrong recovery code":        {mfa: true, attempt: code(identity.MFALogin{RecoveryCode: "aaaa-bbbb-cccc-dddd"}), failed: 1, reason: "invalid_mfa_code"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := &hangUp{}
			e := newEnv(t, func(d *identity.Deps) {
				h.PasswordHasher, h.Store = d.Hasher, d.Store
				d.Hasher, d.Store, d.Tx, d.Limiter = h, h, liveTx{d.Tx}, liveLimiter{Limiter: d.Limiter}
			})
			switch {
			case c.mfa:
				e.mfaUser(t, address)
			case c.pending:
				e.mustRegister(t, e.registration(address))
			default:
				e.activeUser(t, address)
			}
			attempt := c.attempt(t, e)
			u := e.accountOf(t, address)
			live, challenges := e.liveSessions(t, u.ID), e.chal.Len()
			records := len(e.audit.of(string(authz.IdentitySessionCreate)))

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			h.end = cancel
			if err := attempt(ctx); err == nil {
				t.Fatal("the attempt succeeded")
			}
			if ctx.Err() == nil {
				t.Fatal("nobody hung up")
			}
			h.end = nil
			if got := e.failedFrom(ip); got != 1 {
				t.Errorf("%d units taken, want 1", got)
			}
			if got := e.accountOf(t, address).FailedLogins; got != c.failed {
				t.Errorf("lockout count %d, want %d", got, c.failed)
			}
			evs := e.audit.of(string(authz.IdentitySessionCreate))[records:]
			if c.reason == "" && len(evs) != 0 {
				t.Errorf("records %+v, want none", evs)
			}
			if c.reason != "" && (len(evs) != 1 || evs[0].Outcome != audit.Denied || evs[0].Reason != c.reason) {
				t.Errorf("records %+v, want one refusal for %s", evs, c.reason)
			}
			if n := e.liveSessions(t, u.ID); n != live || e.chal.Len() > challenges {
				t.Errorf("%d sessions (%d before), %d challenges (%d before)", n, live, e.chal.Len(), challenges)
			}
		})
	}
}

// liveAudit writes no record once the context has ended, like a database.
type liveAudit struct{ identity.AuditLogger }

func (x liveAudit) Log(ctx context.Context, e audit.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return x.AuditLogger.Log(ctx, e)
}

// TestReauth_HangUpAfterTheComparison (BE-276): a client that goes away once
// its wrong re-authentication proof was compared leaves the trace of one that
// waits: the lockout counts it and the operation's denied record is written.
func TestReauth_HangUpAfterTheComparison(t *testing.T) {
	t.Parallel()
	const address = "ada@example.com"
	for name, c := range map[string]struct {
		mfa   bool
		proof identity.ReauthProof
	}{
		"password": {proof: identity.ReauthProof{Password: wrongPassword}},
		"TOTP":     {mfa: true, proof: identity.ReauthProof{TOTPCode: "000000"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := &hangUp{}
			e := newEnv(t, func(d *identity.Deps) {
				h.PasswordHasher, h.Store = d.Hasher, d.Store
				d.Hasher, d.Store, d.Audit = h, h, liveAudit{d.Audit}
				d.Tx, d.Limiter = liveTx{d.Tx}, liveLimiter{Limiter: d.Limiter}
			})
			var a authz.Actor
			if c.mfa {
				_, a, _, _ = e.mfaUser(t, address)
			} else {
				e.activeUser(t, address)
				_, a = e.login(t, address, identity.ClientMobile)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			h.end = cancel
			problemtest.WantErr(t, e.svc.RequestEmailChange(ctx, a, "yeni@example.com", c.proof, ""), identity.ErrReauthFailed)
			if ctx.Err() == nil {
				t.Fatal("nobody hung up")
			}
			h.end = nil
			if got := e.accountOf(t, address).FailedLogins; got != 1 {
				t.Errorf("lockout count %d, want 1", got)
			}
			evs := e.audit.of(string(authz.IdentityEmailChangeRequest))
			if len(evs) != 1 || evs[0].Outcome != audit.Denied || evs[0].Reason != audit.ReasonReauthFailed {
				t.Errorf("records %+v, want the operation's denied record", evs)
			}
		})
	}
}

// TestSignIn_LockedMeanwhile: guesses sent together with the right password
// or code count under the row's lock before it. Once they locked the
// account the right one is refused as on any locked account, in one step and
// in two, and the lock stays (BE-272).
func TestSignIn_LockedMeanwhile(t *testing.T) {
	t.Parallel()
	const address = "ada@example.com"
	guesses := func(t *testing.T, e *env) func() {
		return func() {
			for range 5 {
				if err := e.signIn(t, address, wrongPassword); !errors.Is(err, identity.ErrInvalidCredentials) {
					t.Errorf("guess = %v", err)
				}
			}
		}
	}
	// refused checks that nothing opened and the lock is still there after
	// failures attempts; the last record is reason's.
	refused := func(t *testing.T, e *env, sessions, failures int, reason string) {
		t.Helper()
		u := e.accountOf(t, address)
		if u.LockedUntil == nil || !e.clk.Now().Before(*u.LockedUntil) || u.FailedLogins != failures {
			t.Errorf("locked until %v after %d failures, want the lock of %d", u.LockedUntil, u.FailedLogins, failures)
		}
		if n := e.liveSessions(t, u.ID); n != sessions {
			t.Errorf("%d sessions, want %d", n, sessions)
		}
		evs := e.audit.of(string(authz.IdentitySessionCreate))
		if last := evs[len(evs)-1]; last.Outcome != audit.Denied || last.Reason != reason {
			t.Errorf("last record %+v, want a refusal for %s", last, reason)
		}
	}

	t.Run("password", func(t *testing.T) {
		t.Parallel()
		e, rs := raceEnv(t)
		e.activeUser(t, address)
		rs.arm(guesses(t, e))
		problemtest.WantErr(t, e.signIn(t, address, goodPassword), identity.ErrInvalidCredentials)
		refused(t, e, 0, 6, "locked")
	})
	t.Run("password of two steps", func(t *testing.T) {
		t.Parallel()
		e, rs := raceEnv(t)
		e.mfaUser(t, address)
		rs.arm(guesses(t, e))
		problemtest.WantErr(t, e.signIn(t, address, goodPassword), identity.ErrInvalidCredentials)
		refused(t, e, 1, 6, "locked")
		if n := e.chal.Len(); n != 0 {
			t.Errorf("%d challenges tell that the password was right", n)
		}
	})
	t.Run("code", func(t *testing.T) {
		t.Parallel()
		us := &userRaceStore{}
		e := newEnv(t, func(d *identity.Deps) { us.Store = d.Store; d.Store = us })
		_, _, secret, _ := e.mfaUser(t, address)
		in := identity.MFALogin{ChallengeID: e.passwordStep(t, address, identity.ClientWeb).ID, TOTPCode: e.nextCode(t, secret)}
		us.mu.Lock()
		us.next = guesses(t, e)
		us.mu.Unlock()
		_, err := e.svc.CompleteMFALogin(t.Context(), authz.Anonymous(), in)
		problemtest.WantErr(t, err, identity.ErrMFALoginFailed)
		refused(t, e, 1, 5, "invalid_credentials")
	})
	t.Run("SMS code asked for", func(t *testing.T) {
		t.Parallel()
		e := newReauthEnv(t)
		e.smsMFAUser(t, e.sms, address, testPhone)
		ch := e.passwordStep(t, address, identity.ClientWeb)
		tasks := len(e.q.Tasks())
		e.lock.arm(guesses(t, e.env))
		_, err := e.svc.SendMFALoginSMS(t.Context(), authz.Anonymous(), ch.ID)
		problemtest.WantErr(t, err, identity.ErrMFALoginFailed)
		if len(e.q.Tasks()) != tasks {
			t.Error("a sign-in code was queued")
		}
	})
	t.Run("step-up of a session", func(t *testing.T) {
		t.Parallel()
		e := newReauthEnv(t)
		_, a, secret, _ := e.mfaUser(t, address)
		code := e.nextCode(t, secret)
		e.lock.arm(guesses(t, e.env))
		problemtest.WantErr(t, renewErr(e.svc.VerifyMFA(t.Context(), a, code)), problem.ErrRateLimited)
		refused(t, e.env, 1, 5, "invalid_credentials")
	})
}
