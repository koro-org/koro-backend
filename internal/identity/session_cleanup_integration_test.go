//go:build integration

package identity_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/sms/smsfake"
)

// pgSessions is an account with a verified number and two open sessions, a's
// and b's, over PostgreSQL.
type pgSessions struct {
	*pgIdentity
	svc   identity.Service
	lock  *lockRaceStore
	email string
	a, b  authz.Actor
}

func newPGSessions(t *testing.T) *pgSessions {
	t.Helper()
	s := &pgSessions{pgIdentity: newPGIdentity(t), lock: &lockRaceStore{}, email: "pg-sessions@example.com"}
	s.svc = s.build(t, nil, func(d *identity.Deps) {
		d.SMS = smsfake.New()
		s.lock.Store, d.Store = d.Store, s.lock
	})
	u := s.pgUser(t, identity.NewGormStore(s.d.ORM), s.email)
	if _, err := s.d.Pool.Exec(t.Context(), `INSERT INTO user_phones (user_id, phone_e164, verified_at) VALUES ($1, $2, now())`, u.UserID, testPhone); err != nil {
		t.Fatal(err)
	}
	s.a, s.b = s.signIn(t, authz.Anonymous()), s.signIn(t, authz.Anonymous())
	return s
}

// signIn opens a session by a request that carries caller's.
func (s *pgSessions) signIn(t *testing.T, caller authz.Actor) authz.Actor {
	t.Helper()
	res, err := s.svc.CreateSession(t.Context(), caller, identity.Login{Email: s.email, Password: goodPassword, Client: identity.ClientWeb})
	if err != nil || res.MFARequired {
		t.Fatalf("sign-in = mfa %v, %v", res.MFARequired, err)
	}
	return authz.Actor{Kind: authz.KindUser, UserID: res.Session.UserID, SessionID: res.Session.ID, StudentStatus: authz.StudentNone}
}

func (s *pgSessions) live(t *testing.T) int {
	t.Helper()
	return s.count(t, `SELECT count(*) FROM sessions WHERE user_id = $1 AND revoked_at IS NULL`, s.a.UserID)
}

// TestSessionCleanup_Postgres (BE-302): the changes that end sessions, on
// PostgreSQL and its transactions.
func TestSessionCleanup_Postgres(t *testing.T) {
	t.Parallel()

	t.Run("a sign-in replaces the session it came with", func(t *testing.T) {
		t.Parallel()
		s := newPGSessions(t)
		old := s.a
		s.a = s.signIn(t, old)
		if n := s.count(t, `SELECT count(*) FROM sessions WHERE id = $1 AND revoke_reason = 'replaced' AND revoked_at IS NOT NULL`, old.SessionID); n != 1 || s.live(t) != 2 {
			t.Fatalf("replaced %d, live %d; want 1 and 2", n, s.live(t))
		}
	})

	// The request's session ends after its proof was accepted: everything the
	// change wrote goes with the transaction.
	t.Run("a change by an ended session leaves nothing", func(t *testing.T) {
		t.Parallel()
		s := newPGSessions(t)
		ctx := t.Context()
		enr, err := s.svc.EnrollTOTP(ctx, s.a, pwProof)
		if err != nil {
			t.Fatal(err)
		}
		s.lock.armAfter(1, func() {
			if _, err := s.d.Pool.Exec(ctx, `UPDATE sessions SET revoked_at = now(), revoke_reason = 'logout' WHERE id = $1`, s.a.SessionID); err != nil {
				t.Error(err)
			}
		})
		if _, r, err := s.svc.ConfirmTOTP(ctx, s.a, totpCode(t, enr.Secret, s.clk.Now()), pwProof, ""); !errors.Is(err, identity.ErrUnauthenticated) || r.Token != "" {
			t.Fatalf("ConfirmTOTP = %v, want 401", err)
		}
		for what, sql := range map[string]string{
			"accounts with MFA":     `SELECT count(*) FROM users WHERE id = $1 AND mfa_enabled`,
			"confirmed secrets":     `SELECT count(*) FROM mfa_totp WHERE user_id = $1 AND confirmed_at IS NOT NULL`,
			"recovery codes":        `SELECT count(*) FROM mfa_recovery_codes WHERE user_id = $1`,
			"records of the change": `SELECT count(*) FROM audit_events WHERE actor_user_id = $1 AND action = 'identity.mfa.confirm' AND outcome = 'success'`,
			"sessions it closed":    `SELECT count(*) FROM sessions WHERE user_id = $1 AND revoke_reason = 'mfa_change'`,
		} {
			if n := s.count(t, sql, s.a.UserID); n != 0 {
				t.Errorf("%d %s after the refused change", n, what)
			}
		}
		if n := s.live(t); n != 1 {
			t.Fatalf("%d live sessions, want the other one", n)
		}
	})

	// The change commits after the sign-in's password was accepted and before
	// its transaction reads the account.
	t.Run("a sign-in under way when the step goes on", func(t *testing.T) {
		t.Parallel()
		s := newPGSessions(t)
		s.lock.arm(func() {
			if _, err := s.svc.EnableSMSMFA(t.Context(), s.a, pwProof); err != nil {
				t.Error(err)
			}
		})
		_, err := s.svc.CreateSession(t.Context(), s.b, identity.Login{Email: s.email, Password: goodPassword, Client: identity.ClientWeb})
		if !errors.Is(err, identity.ErrInvalidCredentials) {
			t.Fatalf("sign-in = %v, want a refusal", err)
		}
		if n := s.count(t, `SELECT count(*) FROM sessions WHERE id = $1 AND revoked_at IS NULL`, s.a.SessionID); n != 1 || s.live(t) != 1 {
			t.Fatalf("live sessions %d, the changing one %d; want that one alone", s.live(t), n)
		}
	})

	// Two devices end each other's sessions at once: one wins and its session
	// is the only one left, whatever the order. The other one is told that its
	// session, or its proof, no longer counts.
	for name, second := range map[string]func(ctx context.Context, s *pgSessions) error{
		"turns the step on too": func(ctx context.Context, s *pgSessions) error {
			_, err := s.svc.EnableSMSMFA(ctx, s.b, pwProof)
			return err
		},
		"closes the others": func(ctx context.Context, s *pgSessions) error { return s.svc.RevokeMyOtherSessions(ctx, s.b, pwProof) },
		"removes the number": func(ctx context.Context, s *pgSessions) error {
			_, err := s.svc.RemovePhone(ctx, s.b, pwProof, "")
			return err
		},
	} {
		t.Run("one device turns the step on, the other "+name, func(t *testing.T) {
			t.Parallel()
			s := newPGSessions(t)
			for range 5 { // more sessions, so whoever wins has some to close
				s.signIn(t, authz.Anonymous())
			}
			ctx := t.Context()
			var (
				wg         sync.WaitGroup
				errA, errB error
			)
			wg.Go(func() { _, errA = s.svc.EnableSMSMFA(ctx, s.a, pwProof) })
			wg.Go(func() { errB = second(ctx, s) })
			wg.Wait()
			liveA := s.count(t, `SELECT count(*) FROM sessions WHERE id = $1 AND revoked_at IS NULL`, s.a.SessionID)
			liveB := s.count(t, `SELECT count(*) FROM sessions WHERE id = $1 AND revoked_at IS NULL`, s.b.SessionID)
			switch {
			case errA == nil && liveA == 1 && s.live(t) == 1:
			case errB == nil && liveB == 1 && s.live(t) == 1:
			// The number went first, without the step: nobody's session ends.
			case name == "removes the number" && errB == nil && errors.Is(errA, identity.ErrPhoneNotVerified) && s.live(t) == 7:
			default:
				t.Fatalf("A = %v (live %d), B = %v (live %d), %d live in all", errA, liveA, errB, liveB, s.live(t))
			}
		})
	}

	// Two devices name each other's session at once (BE-321): one closes the
	// other's, which then stands for nothing.
	t.Run("two devices close each other", func(t *testing.T) {
		t.Parallel()
		s := newPGSessions(t)
		ctx := t.Context()
		var (
			wg         sync.WaitGroup
			errA, errB error
		)
		wg.Go(func() { errA = s.svc.RevokeMySession(ctx, s.a, s.b.SessionID, pwProof) })
		wg.Go(func() { errB = s.svc.RevokeMySession(ctx, s.b, s.a.SessionID, pwProof) })
		wg.Wait()
		winner, lost := s.a, errB
		if errA != nil {
			winner, lost = s.b, errA
			if errB != nil {
				t.Fatalf("A = %v, B = %v; want one of them to close the other", errA, errB)
			}
		}
		if n := s.count(t, `SELECT count(*) FROM sessions WHERE id = $1 AND revoked_at IS NULL`, winner.SessionID); n != 1 || s.live(t) != 1 ||
			!errors.Is(lost, identity.ErrUnauthenticated) {
			t.Fatalf("live sessions %d, the winner's %d, the other device got %v; want the winner's alone and 401", s.live(t), n, lost)
		}
	})

	// Sign-ins that race with the change either come before it and are closed,
	// or after it and get a challenge or a refusal.
	t.Run("sign-ins next to the change", func(t *testing.T) {
		t.Parallel()
		s := newPGSessions(t)
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		var wg sync.WaitGroup
		for range 6 {
			wg.Go(func() {
				_, err := s.svc.CreateSession(ctx, authz.Anonymous(), identity.Login{Email: s.email, Password: goodPassword, Client: identity.ClientMobile})
				if err != nil && !errors.Is(err, identity.ErrInvalidCredentials) {
					t.Errorf("sign-in = %v", err)
				}
			})
		}
		wg.Go(func() {
			if _, err := s.svc.EnableSMSMFA(ctx, s.a, pwProof); err != nil {
				t.Errorf("EnableSMSMFA = %v", err)
			}
		})
		wg.Wait()
		if n := s.live(t); n != 1 {
			t.Fatalf("%d live sessions after the change, want the one that made it", n)
		}
	})
}
