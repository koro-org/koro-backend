package identity_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/obs"
	"koro/internal/platform/passwd"
	"koro/internal/platform/problem/problemtest"
)

// The pepper rotation of BE-313 as identity sees it: rotatedHasher after the
// new pepper became the active one, retiredHasher once the old one is gone.
// sharedHasher (helpers_test.go) is the time before.
var (
	rotatedHasher = sync.OnceValue(func() *passwd.Hasher { return pepperHasher("p2", unitPepper, unitPepper2) })
	retiredHasher = sync.OnceValue(func() *passwd.Hasher { return pepperHasher("p2", unitPepper2) })
	unitPepper    = passwd.Pepper{Secret: []byte("identity-unit-test-pepper-identity-unit")}
	unitPepper2   = passwd.Pepper{ID: "p2", Secret: []byte("identity-unit-test-second-pepper-identity")}
)

func pepperHasher(active string, peppers ...passwd.Pepper) *passwd.Hasher {
	h, err := passwd.NewRotating(peppers, active, 8)
	if err != nil {
		panic(err)
	}
	return h
}

// deployed is a hasher whose configuration a test changes, as a deploy does.
type deployed struct {
	h     atomic.Pointer[passwd.Hasher]
	after func() // runs once, right after the next Verify
	mu    sync.Mutex
}

func (d *deployed) Hash(ctx context.Context, pw string) (string, error) {
	return d.h.Load().Hash(ctx, pw)
}

func (d *deployed) Verify(ctx context.Context, pw, enc string) (ok, rehash bool, err error) {
	ok, rehash, err = d.h.Load().Verify(ctx, pw, enc)
	d.mu.Lock()
	f := d.after
	d.after = nil
	d.mu.Unlock()
	if f != nil {
		f()
	}
	return ok, rehash, err
}

func (d *deployed) VerifyDummy(ctx context.Context, pw string) error {
	return d.h.Load().VerifyDummy(ctx, pw)
}

// meanwhile runs f once, between the next comparison and what follows it.
func (d *deployed) meanwhile(f func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.after = f
}

func deployedEnv(t *testing.T, opts ...func(*identity.Deps)) (*env, *deployed) {
	t.Helper()
	d := &deployed{}
	d.h.Store(sharedHasher())
	return newEnv(t, append([]func(*identity.Deps){func(x *identity.Deps) { x.Hasher = d }}, opts...)...), d
}

// pepperOf is the pepper the stored hash of address names.
func (e *env) pepperOf(t *testing.T, address string) string {
	t.Helper()
	id, err := passwd.PepperID(e.accountOf(t, address).PasswordHash)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// TestPepperRotation_SignInRenewsTheHash: once another pepper is active the
// next sign-in stores a hash made with it, in one step and in two (then with
// the password step already), and later sign-ins leave it alone. A wrong
// password changes nothing. Undone, the hashes go back the same way.
func TestPepperRotation_SignInRenewsTheHash(t *testing.T) {
	t.Parallel()
	e, d := deployedEnv(t)
	const one, two = "one@example.com", "two@example.com"
	e.activeUser(t, one)
	_, _, secret, _ := e.mfaUser(t, two)
	first := e.accountOf(t, one).PasswordHash
	e.login(t, one, identity.ClientWeb)
	if got := e.accountOf(t, one).PasswordHash; got != first {
		t.Fatal("a sign-in with the one pepper replaced the hash")
	}

	d.h.Store(rotatedHasher())
	problemtest.WantErr(t, e.signIn(t, one, wrongPassword), identity.ErrInvalidCredentials)
	if got := e.accountOf(t, one).PasswordHash; got != first {
		t.Fatal("a wrong password replaced the hash")
	}
	e.login(t, one, identity.ClientWeb)
	ch := e.passwordStep(t, two, identity.ClientWeb)
	for _, a := range []string{one, two} {
		if got := e.pepperOf(t, a); got != "p2" {
			t.Errorf("%s: the hash names pepper %q after a sign-in, want p2", a, got)
		}
	}
	if _, err := e.svc.CompleteMFALogin(t.Context(), authz.Anonymous(),
		identity.MFALogin{ChallengeID: ch.ID, TOTPCode: e.nextCode(t, secret)}); err != nil {
		t.Errorf("the second step after the fresh hash = %v", err)
	}
	renewed := e.accountOf(t, one).PasswordHash
	e.login(t, one, identity.ClientWeb)
	if got := e.accountOf(t, one).PasswordHash; got != renewed {
		t.Error("the second sign-in replaced the fresh hash again")
	}

	d.h.Store(pepperHasher("", unitPepper, unitPepper2)) // undone: the old one is active again
	e.login(t, one, identity.ClientWeb)
	if got := e.pepperOf(t, one); got != "" {
		t.Errorf("undone: the hash names pepper %q, want none", got)
	}
}

// TestPepperRotation_SignInsTogether: of two sign-ins that both compared the
// password with the old hash the first one stores a fresh hash; the other one
// opens its session (or its challenge) too and leaves that hash. When the
// password itself changed meanwhile the other one is refused as before.
func TestPepperRotation_SignInsTogether(t *testing.T) {
	t.Parallel()
	const address = "ada@example.com"
	t.Run("one step", func(t *testing.T) {
		t.Parallel()
		e, d := deployedEnv(t)
		u := e.activeUser(t, address)
		d.h.Store(rotatedHasher())
		var winner string
		d.meanwhile(func() {
			e.login(t, address, identity.ClientMobile)
			winner = e.accountOf(t, address).PasswordHash
		})
		e.login(t, address, identity.ClientWeb)
		if n := e.liveSessions(t, u.ID); n != 2 {
			t.Errorf("%d sessions, want both", n)
		}
		if got := e.accountOf(t, address); got.PasswordHash != winner || got.FailedLogins != 0 {
			t.Error("the second sign-in replaced the fresh hash or counted a failure")
		}
	})
	t.Run("two steps", func(t *testing.T) {
		t.Parallel()
		e, d := deployedEnv(t)
		_, _, secret, _ := e.mfaUser(t, address)
		d.h.Store(rotatedHasher())
		d.meanwhile(func() { e.passwordStep(t, address, identity.ClientMobile) })
		ch := e.passwordStep(t, address, identity.ClientWeb)
		if _, err := e.svc.CompleteMFALogin(t.Context(), authz.Anonymous(),
			identity.MFALogin{ChallengeID: ch.ID, TOTPCode: e.nextCode(t, secret)}); err != nil {
			t.Errorf("the second step of the later sign-in = %v", err)
		}
	})
	t.Run("another password meanwhile", func(t *testing.T) {
		t.Parallel()
		e, d := deployedEnv(t)
		u := e.activeUser(t, address)
		d.h.Store(rotatedHasher())
		d.meanwhile(func() {
			if err := e.svc.RequestPasswordReset(t.Context(), authz.Anonymous(), address); err != nil {
				t.Error(err)
			}
			if err := e.svc.ConfirmPasswordReset(t.Context(), authz.Anonymous(), e.lastToken(t, "identity.password_reset"), otherPassword); err != nil {
				t.Error(err)
			}
		})
		e.wantCounted(t, "the password before", "password/account_changed", func() {
			problemtest.WantErr(t, e.signIn(t, address, goodPassword), identity.ErrInvalidCredentials)
		})
		if n := e.liveSessions(t, u.ID); n != 0 {
			t.Errorf("%d sessions opened with the password before", n)
		}
	})
	t.Run("suspended meanwhile", func(t *testing.T) {
		t.Parallel()
		e, d := deployedEnv(t)
		e.activeUser(t, address)
		d.h.Store(rotatedHasher())
		d.meanwhile(func() {
			e.login(t, address, identity.ClientMobile) // the fresh hash
			u, now := e.accountOf(t, address), e.clk.Now()
			u.Status, u.SuspendedAt = identity.StatusSuspended, &now
			if err := e.store.UpdateUser(t.Context(), u); err != nil {
				t.Error(err)
			}
		})
		problemtest.WantErr(t, e.signIn(t, address, goodPassword), identity.ErrInvalidCredentials)
	})
}

// TestPepperRotation_Retired: once the old pepper is gone an account still on
// it cannot sign in or confirm an operation with its password; the refused
// sign-in is no wrong password (nothing counts towards the lockout, nothing
// is on record). A password reset brings the account back with a hash of the
// new pepper.
func TestPepperRotation_Retired(t *testing.T) {
	t.Parallel()
	const address = "ada@example.com"
	logs := &strings.Builder{}
	e, d := deployedEnv(t, func(x *identity.Deps) { x.Log = obs.NewLogger(logs, obs.LoggerOptions{}) })
	e.activeUser(t, address)
	_, a := e.login(t, address, identity.ClientMobile)
	d.h.Store(retiredHasher())

	records := len(e.audit.of(string(authz.IdentitySessionCreate)))
	e.wantCounted(t, "the right password", "password/unknown_account", func() {
		problemtest.WantErr(t, e.signIn(t, address, goodPassword), identity.ErrInvalidCredentials)
	})
	if u := e.accountOf(t, address); u.FailedLogins != 0 || u.LockedUntil != nil {
		t.Errorf("%d failures, locked until %v; want none", u.FailedLogins, u.LockedUntil)
	}
	if n := len(e.audit.of(string(authz.IdentitySessionCreate))) - records; n != 0 {
		t.Errorf("%d records of the refused sign-in, want none", n)
	}
	problemtest.WantErr(t, e.svc.RequestEmailChange(t.Context(), a, "yeni@example.com", identity.ReauthProof{Password: goodPassword}, ""),
		identity.ErrReauthFailed)
	if !strings.Contains(logs.String(), "needs a password reset") {
		t.Error("no log line tells the operator")
	}
	hasNoSecret(t, "log", logs.String(), address, goodPassword)

	if err := e.svc.RequestPasswordReset(t.Context(), authz.Anonymous(), address); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.ConfirmPasswordReset(t.Context(), authz.Anonymous(), e.lastToken(t, "identity.password_reset"), otherPassword); err != nil {
		t.Fatal(err)
	}
	if got := e.pepperOf(t, address); got != "p2" {
		t.Errorf("the hash of the reset names pepper %q, want p2", got)
	}
	if err := e.signIn(t, address, otherPassword); err != nil {
		t.Errorf("sign-in after the reset = %v", err)
	}
}

// TestPepperRotation_AnswersAlike: while a rotation runs createSession refuses
// an unknown address, an account on the old pepper, one on the new pepper and
// one whose pepper is gone with the same answer after the same time: one
// comparison, then AnswerFloor (the production timer, in a synctest bubble).
func TestPepperRotation_AnswersAlike(t *testing.T) {
	t.Parallel()
	sharedHasher() // outside the bubble: the hashers' semaphores must not belong to it
	rotatedHasher()
	const verifyTime = 200 * time.Millisecond
	gone := pepperHasher("p0", passwd.Pepper{ID: "p0", Secret: []byte("identity-unit-test-retired-pepper-identity")})
	synctest.Test(t, func(t *testing.T) {
		e, d := deployedEnv(t, func(x *identity.Deps) {
			x.Pace = nil // the production timer
			x.Hasher = slowVerifier{PasswordHasher: x.Hasher, d: verifyTime}
		})
		e.activeUser(t, "old@example.com")
		d.h.Store(gone)
		e.activeUser(t, "gone@example.com")
		d.h.Store(rotatedHasher())
		e.activeUser(t, "new@example.com")
		answers := map[string]bool{}
		for _, c := range []struct {
			name, address, password, pepper string
			want                            answerTrace
		}{
			{"unknown address", "nobody@example.com", goodPassword, "", answerTrace{}},
			{"old pepper, wrong password", "old@example.com", wrongPassword, "", answerTrace{audits: 1}},
			{"new pepper, wrong password", "new@example.com", wrongPassword, "p2", answerTrace{audits: 1}},
			{"retired pepper, right password", "gone@example.com", goodPassword, "p0", answerTrace{}},
			{"retired pepper, wrong password", "gone@example.com", wrongPassword, "p0", answerTrace{}},
		} {
			if c.address != "nobody@example.com" {
				if got := e.pepperOf(t, c.address); got != c.pepper {
					t.Fatalf("%s: pepper %q, want %q", c.name, got, c.pepper)
				}
			}
			got, took, err := heldAnswer(t, e, nil, verifyTime, func(ctx context.Context) error {
				_, err := e.svc.CreateSession(ctx, authz.Anonymous(), identity.Login{Email: c.address, Password: c.password})
				return err
			})
			if !errors.Is(err, identity.ErrInvalidCredentials) {
				t.Errorf("%s = %v", c.name, err)
				continue
			}
			answers[err.Error()] = true
			if took != verifyTime+identity.AnswerFloor || got != c.want {
				t.Errorf("%s: after %v, left %+v; want %v and %+v", c.name, took, got, verifyTime+identity.AnswerFloor, c.want)
			}
		}
		if len(answers) != 1 {
			t.Errorf("the answers differ: %v", answers)
		}
	})
}
