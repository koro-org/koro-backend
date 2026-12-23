//go:build integration

package identity_test

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/token"
)

var errNoSession = errors.New("no session today")

// noSessionStore is the identity store when no session can be opened.
type noSessionStore struct{ identity.Store }

func (noSessionStore) InsertSession(context.Context, identity.Session) error { return errNoSession }

// putChangeCode opens a code of a's current number: 123456.
func (s *pgSessions) putChangeCode(t *testing.T, a authz.Actor) uuid.UUID {
	t.Helper()
	now := s.clk.Now()
	c := identity.SMSCode{ID: uuid.NewV7(), UserID: a.UserID, Purpose: identity.SMSPhoneChange, Number: testPhone, KeyID: "k1",
		ExpiresAt: now.Add(10 * time.Minute), CreatedAt: now}
	var err error
	if c.CodeHash, err = identity.SMSCodeMAC(s.der, c.KeyID, c.ID, "123456"); err != nil {
		t.Fatal(err)
	}
	if err := identity.NewGormStore(s.d.ORM).InsertSMSCode(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	return c.ID
}

// TestSecondStepSetup_Postgres (BE-314): what a change of the second step
// spends goes and stays with its transaction, on PostgreSQL.
func TestSecondStepSetup_Postgres(t *testing.T) {
	t.Parallel()
	const unusedSMS = `SELECT count(*) FROM sms_codes WHERE id = $1 AND consumed_at IS NULL`

	t.Run("the code of the current number and the authenticator", func(t *testing.T) {
		t.Parallel()
		s := newPGSessions(t)
		ctx := t.Context()
		s.exec(t, `UPDATE user_phones SET sms_mfa_enabled_at = now() WHERE user_id = $1`, s.a.UserID)
		first, err := s.svc.EnrollTOTP(ctx, s.a, pwProof)
		if err != nil {
			t.Fatal(err)
		}
		right := totpCode(t, first.Secret, s.clk.Now())
		if _, _, err := s.svc.ConfirmTOTP(ctx, s.a, right, pwProof, ""); !errors.Is(err, identity.ErrPhoneCodeRequired) {
			t.Fatalf("without the code = %v", err)
		}
		// Another enrollment replaces the secret after its code was checked:
		// the confirmation is refused and gives the SMS code back.
		code := s.putChangeCode(t, s.a)
		s.exec(t, `UPDATE users SET failed_login_count = 2 WHERE id = $1`, s.a.UserID)
		var second identity.TOTPEnrollment
		s.lock.arm(func() {
			var err error
			if second, err = s.svc.EnrollTOTP(ctx, s.b, pwProof); err != nil {
				t.Error(err)
			}
		})
		if _, _, err := s.svc.ConfirmTOTP(ctx, s.a, right, pwProof, "123456"); !errors.Is(err, identity.ErrMFANotEnrolled) {
			t.Fatalf("the replaced secret = %v", err)
		}
		if n := s.count(t, unusedSMS, code); n != 1 {
			t.Fatal("the refused confirmation spent the code")
		}
		if n := s.count(t, `SELECT failed_login_count FROM users WHERE id = $1`, s.a.UserID); n != 2 {
			t.Fatalf("the refused confirmation left %d failures, want 2", n)
		}
		if _, _, err := s.svc.ConfirmTOTP(ctx, s.a, totpCode(t, second.Secret, s.clk.Now()), pwProof, "123456"); err != nil {
			t.Fatalf("ConfirmTOTP: %v", err)
		}
		if n := s.count(t, unusedSMS, code); n != 0 {
			t.Fatal("the code was not spent")
		}
		if n := s.count(t, `SELECT count(*) FROM users u JOIN user_phones p ON p.user_id = u.id
			WHERE u.id = $1 AND u.mfa_enabled AND u.failed_login_count = 0 AND p.sms_mfa_enabled_at IS NOT NULL`, s.a.UserID); n != 1 {
			t.Fatal("want both second steps on and no failures")
		}
	})

	t.Run("the authenticator goes and the session is no longer verified", func(t *testing.T) {
		t.Parallel()
		c := newPGChange(t)
		if n := c.count(t, `SELECT count(*) FROM sessions WHERE id = $1 AND mfa_verified_at IS NOT NULL`, c.a.SessionID); n != 1 {
			t.Fatal("the session is not verified after the setup")
		}
		if _, err := c.svc.DisableTOTP(t.Context(), c.a, c.byTOTP(t)); err != nil {
			t.Fatal(err)
		}
		if n := c.count(t, `SELECT count(*) FROM sessions WHERE id = $1 AND mfa_verified_at IS NULL AND revoked_at IS NULL`, c.a.SessionID); n != 1 {
			t.Fatal("the session is still verified")
		}
	})

	t.Run("a recovery code and the session it opens", func(t *testing.T) {
		t.Parallel()
		c := newPGChange(t)
		const unused = `SELECT count(*) FROM mfa_recovery_codes WHERE user_id = $1 AND used_at IS NULL`
		store := c.lock.Store
		c.lock.Store = noSessionStore{store}
		if err := c.signInRecovery(t); !errors.Is(err, errNoSession) {
			t.Fatalf("a sign-in that opens no session = %v", err)
		}
		if n := c.count(t, unused, c.a.UserID); n != 10 {
			t.Fatalf("%d unused codes after a sign-in that opened no session, want 10", n)
		}
		c.lock.Store = store
		if err := c.signInRecovery(t); err != nil {
			t.Fatalf("the same code: %v", err)
		}
		if n := c.count(t, unused, c.a.UserID); n != 9 {
			t.Fatalf("%d unused codes after the sign-in, want 9", n)
		}
	})

	t.Run("a renewal that arrives with the earlier credential", func(t *testing.T) {
		t.Parallel()
		c := newPGChange(t)
		ctx := t.Context()
		store := identity.NewGormStore(c.d.ORM)
		came, err := store.Session(ctx, c.a.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		_, r, err := c.svc.RegenerateRecoveryCodes(ctx, c.a, c.byTOTP(t))
		if err != nil {
			t.Fatal(err)
		}
		c.clk.Advance(30 * time.Second)
		proof := c.byTOTP(t)
		if _, late, err := c.svc.RegenerateRecoveryCodes(withCredential(ctx, came), c.a, proof); !errors.Is(err, identity.ErrUnauthenticated) || late.Token != "" {
			t.Fatalf("the earlier credential = %v", err)
		}
		if n := c.count(t, `SELECT count(*) FROM sessions WHERE id = $1 AND token_hash = $2 AND revoked_at IS NULL`, c.a.SessionID, token.Hash(r.Token)); n != 1 {
			t.Fatal("the renewed credential is not the session's any more")
		}
		// The proof was good: it still serves the session's own credential.
		if _, _, err := c.svc.RegenerateRecoveryCodes(ctx, c.a, proof); err != nil {
			t.Fatalf("the same proof with the session's credential: %v", err)
		}
	})
}

// TestSecurityChangeCode_Postgres (BE-318): with the SMS step on, the code of
// the current number goes with the change of the password or of the e-mail
// address and stays when the transaction does not commit, on PostgreSQL.
func TestSecurityChangeCode_Postgres(t *testing.T) {
	t.Parallel()
	const (
		unusedSMS   = `SELECT count(*) FROM sms_codes WHERE id = $1 AND consumed_at IS NULL`
		openChanges = `SELECT count(*) FROM email_tokens WHERE user_id = $1 AND purpose = 'email_change' AND consumed_at IS NULL`
		failures    = `SELECT failed_login_count FROM users WHERE id = $1`
	)
	for name, tc := range map[string]struct {
		change func(ctx context.Context, svc identity.Service, a authz.Actor, phoneCode string) error
		// done counts the change: 1 once it is written.
		done func(t *testing.T, s *pgSessions) int
	}{
		"password": {
			func(ctx context.Context, svc identity.Service, a authz.Actor, phoneCode string) error {
				return renewErr(svc.ChangePassword(ctx, a, identity.PasswordChange{CurrentPassword: goodPassword, NewPassword: otherPassword, PhoneCode: phoneCode}))
			},
			func(t *testing.T, s *pgSessions) int {
				return s.count(t, `SELECT count(*) FROM sessions WHERE id = $1 AND revoke_reason = 'password_change'`, s.b.SessionID)
			},
		},
		"e-mail address": {
			func(ctx context.Context, svc identity.Service, a authz.Actor, phoneCode string) error {
				return svc.RequestEmailChange(ctx, a, "pg-new@example.com", pwProof, phoneCode)
			},
			func(t *testing.T, s *pgSessions) int { return s.count(t, openChanges, s.a.UserID) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newPGSessions(t)
			ctx := t.Context()
			s.exec(t, `UPDATE user_phones SET sms_mfa_enabled_at = now() WHERE user_id = $1`, s.a.UserID)
			s.exec(t, `UPDATE users SET failed_login_count = 2 WHERE id = $1`, s.a.UserID)
			code := s.putChangeCode(t, s.a)
			if err := tc.change(ctx, s.svc, s.a, ""); !errors.Is(err, identity.ErrPhoneCodeRequired) {
				t.Fatalf("without the code = %v", err)
			}

			failing := s.build(t, nil, func(d *identity.Deps) { d.Audit = noAudit{} })
			if err := tc.change(ctx, failing, s.a, "123456"); !errors.Is(err, errAuditDown) {
				t.Fatalf("a change that is not committed = %v", err)
			}
			if n, left := s.count(t, unusedSMS, code), s.count(t, failures, s.a.UserID); n != 1 || left != 2 || tc.done(t, s) != 0 {
				t.Fatalf("after the rollback: %d unused codes, %d failures, %d changes; want 1, 2 and 0", n, left, tc.done(t, s))
			}

			if err := tc.change(ctx, s.svc, s.a, "123456"); err != nil {
				t.Fatalf("the same code: %v", err)
			}
			if n, left := s.count(t, unusedSMS, code), s.count(t, failures, s.a.UserID); n != 0 || left != 0 || tc.done(t, s) != 1 {
				t.Fatalf("after the change: %d unused codes, %d failures, %d changes; want 0, 0 and 1", n, left, tc.done(t, s))
			}
		})
	}
}

// byTOTP is the proof of an account with the app on: its code now. A step
// serves once, so the clock moves on between two proofs.
func (s *pgChange) byTOTP(t *testing.T) identity.ReauthProof {
	t.Helper()
	return identity.ReauthProof{TOTPCode: totpCode(t, s.secret, s.clk.Now())}
}

func (p *pgIdentity) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := p.d.Pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}
