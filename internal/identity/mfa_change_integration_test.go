//go:build integration

package identity_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/problem"
)

// pgChange is an account with TOTP on and one open session, over PostgreSQL.
type pgChange struct {
	*pgSessions
	secret string
	codes  identity.RecoveryCodes
}

func newPGChange(t *testing.T) *pgChange {
	t.Helper()
	s := newPGSessions(t)
	enr, err := s.svc.EnrollTOTP(t.Context(), s.a, pwProof)
	if err != nil {
		t.Fatal(err)
	}
	codes, _, err := s.svc.ConfirmTOTP(t.Context(), s.a, totpCode(t, enr.Secret, s.clk.Now()), pwProof, "")
	if err != nil {
		t.Fatal(err)
	}
	s.clk.Advance(time.Minute)
	return &pgChange{pgSessions: s, secret: enr.Secret, codes: codes}
}

// TestTOTPChange_Postgres (BE-311): the change of the authenticator app on
// PostgreSQL and its transactions.
func TestTOTPChange_Postgres(t *testing.T) {
	t.Parallel()

	t.Run("the new app takes the old one's place", func(t *testing.T) {
		t.Parallel()
		s := newPGChange(t)
		ctx := t.Context()
		c, err := s.svc.StartTOTPChange(ctx, s.a, byRecovery(s.codes[0]))
		if err != nil {
			t.Fatal(err)
		}
		if n := s.count(t, `SELECT count(*) FROM mfa_recovery_codes WHERE user_id = $1 AND used_at IS NULL`, s.a.UserID); n != 9 {
			t.Fatalf("%d unused recovery codes after the start, want 9", n)
		}
		if err := renewErr(s.svc.VerifyMFA(ctx, s.a, totpCode(t, s.secret, s.clk.Now()))); err != nil {
			t.Fatalf("the app in use: %v", err)
		}
		codes, r, err := s.svc.ConfirmTOTPChange(ctx, s.a, totpCode(t, c.Secret, s.clk.Now()), pwProof)
		if err != nil || len(codes) != 10 || r.Token == "" {
			t.Fatalf("ConfirmTOTPChange = %d codes, %v", len(codes), err)
		}
		if n := s.count(t, `SELECT count(*) FROM mfa_recovery_codes WHERE user_id = $1 AND used_at IS NULL`, s.a.UserID); n != 10 {
			t.Fatalf("%d recovery codes, want the ten new ones", n)
		}
		if n := s.count(t, `SELECT count(*) FROM users u JOIN mfa_totp m ON m.user_id = u.id WHERE u.id = $1 AND u.mfa_enabled AND m.confirmed_at IS NOT NULL
			AND position(convert_to($2, 'UTF8') in m.secret_enc) = 0`, s.a.UserID, c.Secret); n != 1 {
			t.Fatal("the account does not have the new authenticator, sealed")
		}
		s.clk.Advance(30 * time.Second)
		if err := renewErr(s.svc.VerifyMFA(ctx, s.a, totpCode(t, s.secret, s.clk.Now()))); !errors.Is(err, identity.ErrInvalidMFACode) {
			t.Fatalf("the old app = %v", err)
		}
		if err := renewErr(s.svc.VerifyMFA(ctx, s.a, totpCode(t, c.Secret, s.clk.Now()))); err != nil {
			t.Fatalf("the new app: %v", err)
		}
	})

	// The recovery code and the record of a start go with its transaction.
	t.Run("a start that fails leaves the recovery code", func(t *testing.T) {
		t.Parallel()
		s := newPGChange(t)
		failing := s.build(t, nil, func(d *identity.Deps) { d.Challenges = failingChallenges{d.Challenges} })
		if c, err := failing.StartTOTPChange(t.Context(), s.a, byRecovery(s.codes[0])); err == nil || c.Secret != "" {
			t.Fatalf("StartTOTPChange with its store down = %v", err)
		}
		if n := s.count(t, `SELECT count(*) FROM mfa_recovery_codes WHERE user_id = $1 AND used_at IS NULL`, s.a.UserID); n != 10 {
			t.Fatalf("%d unused recovery codes, want all ten", n)
		}
		if n := s.count(t, `SELECT count(*) FROM audit_events WHERE actor_user_id = $1 AND action = 'identity.mfa_change.request'`, s.a.UserID); n != 0 {
			t.Fatalf("%d records of a change that did not start", n)
		}
		if _, err := s.svc.StartTOTPChange(t.Context(), s.a, byRecovery(s.codes[0])); err != nil {
			t.Fatalf("the same code afterwards: %v", err)
		}
	})

	t.Run("one recovery code, many starts at once", func(t *testing.T) {
		t.Parallel()
		s := newPGChange(t)
		var (
			mu   sync.Mutex
			won  []identity.TOTPChange
			wg   sync.WaitGroup
			errs []error
		)
		for range 6 {
			wg.Go(func() {
				c, err := s.svc.StartTOTPChange(t.Context(), s.a, byRecovery(s.codes[0]))
				mu.Lock()
				defer mu.Unlock()
				if err == nil {
					won = append(won, c)
				} else {
					errs = append(errs, err)
				}
			})
		}
		wg.Wait()
		for _, err := range errs { // used by the time it was looked up or spent, or too many wrong ones by then
			if !errors.Is(err, identity.ErrReauthFailed) && !errors.Is(err, problem.ErrRateLimited) {
				t.Errorf("a losing start = %v", err)
			}
		}
		if len(won) != 1 {
			t.Fatalf("%d changes started with one code", len(won))
		}
		if n := s.count(t, `SELECT count(*) FROM audit_events WHERE actor_user_id = $1 AND action = 'identity.mfa_change.request' AND outcome = 'success'`, s.a.UserID); n != 1 {
			t.Fatalf("%d records, want one", n)
		}
	})

	t.Run("one change, many confirmations at once", func(t *testing.T) {
		t.Parallel()
		s := newPGChange(t)
		c, err := s.svc.StartTOTPChange(t.Context(), s.a, byCode(totpCode(t, s.secret, s.clk.Now())))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.signInRecovery(t); err != nil {
			t.Fatal(err)
		}
		code := totpCode(t, c.Secret, s.clk.Now())
		var (
			mu     sync.Mutex
			codes  []identity.RecoveryCodes
			tokens []string
			wg     sync.WaitGroup
		)
		for range 6 {
			wg.Go(func() {
				got, r, err := s.svc.ConfirmTOTPChange(t.Context(), s.a, code, pwProof)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					codes, tokens = append(codes, got), append(tokens, r.Token)
				case !errors.Is(err, identity.ErrMFANotEnrolled):
					t.Errorf("a losing confirmation = %v", err)
				}
			})
		}
		wg.Wait()
		if len(codes) != 1 || len(tokens) != 1 || s.live(t) != 1 {
			t.Fatalf("%d confirmations, %d live sessions; want one of each", len(codes), s.live(t))
		}
		if n := s.count(t, `SELECT count(*) FROM audit_events WHERE actor_user_id = $1 AND action = 'identity.mfa_change.confirm' AND outcome = 'success'`, s.a.UserID); n != 1 {
			t.Fatalf("%d records, want one", n)
		}
	})

	// The session of the request ends between the proof and the write: the new
	// secret, the codes and the records go with the transaction.
	t.Run("a confirmation by an ended session leaves nothing", func(t *testing.T) {
		t.Parallel()
		s := newPGChange(t)
		ctx := t.Context()
		c, err := s.svc.StartTOTPChange(ctx, s.a, byCode(totpCode(t, s.secret, s.clk.Now())))
		if err != nil {
			t.Fatal(err)
		}
		s.lock.arm(func() {
			if _, err := s.d.Pool.Exec(ctx, `UPDATE sessions SET revoked_at = now(), revoke_reason = 'logout' WHERE id = $1`, s.a.SessionID); err != nil {
				t.Error(err)
			}
		})
		if _, r, err := s.svc.ConfirmTOTPChange(ctx, s.a, totpCode(t, c.Secret, s.clk.Now()), pwProof); !errors.Is(err, identity.ErrUnauthenticated) || r.Token != "" {
			t.Fatalf("ConfirmTOTPChange = %v, want 401", err)
		}
		s.clk.Advance(30 * time.Second)
		if err := s.signInRecovery(t); err != nil {
			t.Fatalf("an old recovery code: %v", err)
		}
		if n := s.count(t, `SELECT count(*) FROM audit_events WHERE actor_user_id = $1 AND action = 'identity.mfa_change.confirm'`, s.a.UserID); n != 0 {
			t.Fatalf("%d records of the refused change", n)
		}
	})
}

// signInRecovery opens another session with the account's last recovery code.
func (s *pgChange) signInRecovery(t *testing.T) error {
	t.Helper()
	res, err := s.svc.CreateSession(t.Context(), authz.Anonymous(), identity.Login{Email: s.email, Password: goodPassword, Client: identity.ClientMobile})
	if err != nil || !res.MFARequired {
		t.Fatalf("password step = %v, %v", res.MFARequired, err)
	}
	_, err = s.svc.CompleteMFALogin(t.Context(), authz.Anonymous(), identity.MFALogin{ChallengeID: res.Challenge.ID, RecoveryCode: s.codes[9]})
	return err
}
