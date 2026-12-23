package identity_test

import (
	"context"
	"sync"
	"testing"
	"uuid"

	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/problem/problemtest"
)

// BE-269: a sign-in ends with the password that began it.

// liveSessions counts the live sessions of user.
func (e *env) liveSessions(t *testing.T, user uuid.UUID) int {
	t.Helper()
	all, err := e.store.SessionsOf(t.Context(), user)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, s := range all {
		if s.RevokedAt == nil {
			n++
		}
	}
	return n
}

// TestCompleteMFALogin_EndsWithThePassword: a challenge opened with a
// password is worthless once the password is another one, however it
// changed and although the second factor is right: the code of the holder's
// TOTP, or of one enrolled since. Neither completeMfaLogin nor
// sendMfaLoginSms accepts it, and a challenge of the new password works.
func TestCompleteMFALogin_EndsWithThePassword(t *testing.T) {
	t.Parallel()
	const address = "ada@koro.test"
	reset := func(t *testing.T, e *env) {
		t.Helper()
		if err := e.svc.RequestPasswordReset(t.Context(), authz.Anonymous(), address); err != nil {
			t.Fatal(err)
		}
		if err := e.svc.ConfirmPasswordReset(t.Context(), authz.Anonymous(), e.lastToken(t, "identity.password_reset"), otherPassword); err != nil {
			t.Fatal(err)
		}
	}
	for name, change := range map[string]func(t *testing.T, e *env, a authz.Actor, secret string) string{
		"password reset": func(t *testing.T, e *env, _ authz.Actor, secret string) string {
			reset(t, e)
			return secret
		},
		"password change": func(t *testing.T, e *env, a authz.Actor, secret string) string {
			if err := renewErr(e.svc.ChangePassword(t.Context(), a, identity.PasswordChange{CurrentPassword: goodPassword, NewPassword: otherPassword,
				TOTPCode: e.nextCode(t, secret)})); err != nil {
				t.Fatal(err)
			}
			return secret
		},
		"promotion by the operator": func(t *testing.T, e *env, a authz.Actor, _ string) string {
			seeds := bootstrapSeeds()
			seeds[0].PromoteReason = promoteReason
			if _, err := newBootstrapper(t, e).Run(t.Context(), seeds); err != nil {
				t.Fatal(err)
			}
			reset(t, e) // the holder sets the account up again, all within the challenge's lifetime
			res, err := e.svc.CreateSession(t.Context(), authz.Anonymous(), identity.Login{Email: address, Password: otherPassword, Client: identity.ClientWeb})
			if err != nil || res.MFARequired {
				t.Fatalf("sign-in after the promotion = %+v, %v", res, err)
			}
			a.SessionID = res.Session.ID
			enr, err := e.svc.EnrollTOTP(t.Context(), a, identity.ReauthProof{Password: otherPassword})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := e.svc.ConfirmTOTP(t.Context(), a, totpCode(t, enr.Secret, e.clk.Now()), identity.ReauthProof{Password: otherPassword}, ""); err != nil {
				t.Fatal(err)
			}
			return enr.Secret
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, _ := smsEnv(t)
			ctx, anon := t.Context(), authz.Anonymous()
			u := e.activeUser(t, address)
			_, a := e.login(t, address, identity.ClientWeb)
			secret, _ := e.enableMFA(t, a)
			begin := func(password string) string {
				t.Helper()
				res, err := e.svc.CreateSession(ctx, anon, identity.Login{Email: address, Password: password, Client: identity.ClientWeb})
				if err != nil || !res.MFARequired {
					t.Fatalf("password step = %+v, %v; want a challenge", res, err)
				}
				return res.Challenge.ID
			}
			old, oldForSMS := begin(goodPassword), begin(goodPassword)
			secret = change(t, e, a, secret)
			live := e.liveSessions(t, u.ID)

			_, err := e.svc.CompleteMFALogin(ctx, anon, identity.MFALogin{ChallengeID: old, TOTPCode: e.nextCode(t, secret)})
			problemtest.WantErr(t, err, identity.ErrMFALoginFailed)
			_, err = e.svc.SendMFALoginSMS(ctx, anon, oldForSMS)
			problemtest.WantErr(t, err, identity.ErrMFALoginFailed)
			if n := e.liveSessions(t, u.ID); n != live {
				t.Fatalf("%d sessions after the old challenge, want %d", n, live)
			}
			if _, err := e.svc.CompleteMFALogin(ctx, anon, identity.MFALogin{ChallengeID: begin(otherPassword), TOTPCode: e.nextCode(t, secret)}); err != nil {
				t.Fatalf("a challenge of the new password: %v", err)
			}
		})
	}
}

// userRaceStore runs the armed function between a read of an account by ID
// and the use of its answer.
type userRaceStore struct {
	identity.Store
	mu   sync.Mutex
	next func()
}

func (s *userRaceStore) User(ctx context.Context, id uuid.UUID) (identity.User, error) {
	u, err := s.Store.User(ctx, id)
	s.mu.Lock()
	f := s.next
	s.next = nil
	s.mu.Unlock()
	if f != nil {
		f()
	}
	return u, err
}

// TestSignIn_AccountChangedMeanwhile: the account is read again under its
// lock right before the session opens. One whose password changed, or that
// is no longer active, since the password was compared gets none, in one
// step and in two.
func TestSignIn_AccountChangedMeanwhile(t *testing.T) {
	t.Parallel()
	const address = "ada@koro.test"
	for name, change := range accountChanges {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			apply := func(e *env) func() {
				return func() {
					u := e.accountOf(t, address)
					change(&u)
					if err := e.store.UpdateUser(t.Context(), u); err != nil {
						t.Error(err)
					}
				}
			}
			// One step: changed between the lookup and the session.
			e, rs := raceEnv(t)
			u := e.activeUser(t, address)
			rs.arm(apply(e))
			problemtest.WantErr(t, e.signIn(t, address, goodPassword), identity.ErrInvalidCredentials)
			if n := e.liveSessions(t, u.ID); n != 0 {
				t.Fatalf("%d sessions", n)
			}

			// Two steps: changed between the challenge's check and the session.
			us := &userRaceStore{}
			e = newEnv(t, func(d *identity.Deps) { us.Store = d.Store; d.Store = us })
			u = e.activeUser(t, address)
			_, a := e.login(t, address, identity.ClientWeb)
			secret, _ := e.enableMFA(t, a)
			res, err := e.svc.CreateSession(t.Context(), authz.Anonymous(), identity.Login{Email: address, Password: goodPassword})
			if err != nil || !res.MFARequired {
				t.Fatalf("password step = %+v, %v", res, err)
			}
			live, code := e.liveSessions(t, u.ID), e.nextCode(t, secret)
			us.mu.Lock()
			us.next = apply(e)
			us.mu.Unlock()
			_, err = e.svc.CompleteMFALogin(t.Context(), authz.Anonymous(), identity.MFALogin{ChallengeID: res.Challenge.ID, TOTPCode: code})
			problemtest.WantErr(t, err, identity.ErrMFALoginFailed)
			if n := e.liveSessions(t, u.ID); n != live {
				t.Fatalf("%d sessions, want %d", n, live)
			}
		})
	}
}
