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
	"koro/internal/platform/sms/smsfake"
)

// pausedStore runs pause in the transaction that turns the SMS step on, which
// holds the account by then, before the step is written.
type pausedStore struct {
	identity.Store
	pause func()
}

func (s pausedStore) SetSMSMFA(ctx context.Context, userID uuid.UUID, at *time.Time) (bool, error) {
	s.pause()
	return s.Store.SetSMSMFA(ctx, userID, at)
}

// TestSecondStep_Postgres_EndsTheEmailChange (BE-319): on PostgreSQL, the
// unconfirmed change of the address ends in the transaction that turns the
// second step on, and a confirmation at the same time waits for that one.
func TestSecondStep_Postgres_EndsTheEmailChange(t *testing.T) {
	t.Parallel()
	const (
		moved     = "pg-moved@example.com"
		openLinks = `SELECT count(*) FROM email_tokens WHERE user_id = $1 AND purpose = 'email_change' AND consumed_at IS NULL`
		stepsOn   = `SELECT count(*) FROM users u JOIN user_phones p ON p.user_id = u.id
			WHERE u.id = $1 AND (u.mfa_enabled OR p.sms_mfa_enabled_at IS NOT NULL)`
	)
	// setup is an account without a second step and the link it asked for.
	setup := func(t *testing.T) (*pgSessions, string) {
		t.Helper()
		s := newPGSessions(t)
		if err := s.svc.RequestEmailChange(t.Context(), s.a, moved, pwProof, ""); err != nil {
			t.Fatal(err)
		}
		return s, s.openLink(t.Context(), t, s.a.UserID, identity.PurposeEmailChange)
	}
	wantAddress := func(t *testing.T, s *pgSessions, want string) {
		t.Helper()
		if n := s.count(t, `SELECT count(*) FROM users WHERE id = $1 AND email_normalized = $2`, s.a.UserID, want); n != 1 {
			t.Fatalf("the address is not %s", want)
		}
	}

	for name, step := range map[string]func(t *testing.T, s *pgSessions) func(context.Context, identity.Service) error{
		"SMS step": func(_ *testing.T, s *pgSessions) func(context.Context, identity.Service) error {
			return func(ctx context.Context, svc identity.Service) error {
				return renewErr(svc.EnableSMSMFA(ctx, s.a, pwProof))
			}
		},
		"authenticator": func(t *testing.T, s *pgSessions) func(context.Context, identity.Service) error {
			t.Helper()
			enr, err := s.svc.EnrollTOTP(t.Context(), s.a, pwProof)
			if err != nil {
				t.Fatal(err)
			}
			return func(ctx context.Context, svc identity.Service) error {
				_, r, err := svc.ConfirmTOTP(ctx, s.a, totpCode(t, enr.Secret, s.clk.Now()), pwProof, "")
				return renewErr(r, err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, link := setup(t)
			ctx := t.Context()
			turnOn := step(t, s)
			failing := s.build(t, nil, func(d *identity.Deps) { d.SMS, d.Audit = smsfake.New(), noAudit{} })
			if err := turnOn(ctx, failing); !errors.Is(err, errAuditDown) {
				t.Fatalf("a change that is not committed = %v", err)
			}
			if links, on := s.count(t, openLinks, s.a.UserID), s.count(t, stepsOn, s.a.UserID); links != 1 || on != 0 {
				t.Fatalf("after the rollback: %d open links, %d second steps; want 1 and 0", links, on)
			}
			if err := turnOn(ctx, s.svc); err != nil {
				t.Fatal(err)
			}
			if links, on := s.count(t, openLinks, s.a.UserID), s.count(t, stepsOn, s.a.UserID); links != 0 || on != 1 {
				t.Fatalf("after the change: %d open links, %d second steps; want 0 and 1", links, on)
			}
			if err := s.svc.ConfirmEmailChange(ctx, authz.Anonymous(), link); !errors.Is(err, identity.ErrInvalidToken) {
				t.Fatalf("ConfirmEmailChange = %v, want a refusal", err)
			}
			wantAddress(t, s, s.email)
		})
	}

	// The confirmation found the link open and waits for the account, which
	// the change of the second step holds.
	t.Run("a confirmation that waits for the step", func(t *testing.T) {
		t.Parallel()
		s, link := setup(t)
		ctx := t.Context()
		confirmed := make(chan error, 1)
		svc := s.build(t, nil, func(d *identity.Deps) {
			d.SMS = smsfake.New()
			d.Store = pausedStore{d.Store, func() {
				go func() { confirmed <- s.svc.ConfirmEmailChange(t.Context(), authz.Anonymous(), link) }()
				s.waitForLock(t, "ConfirmEmailChange", confirmed)
			}}
		})
		if _, err := svc.EnableSMSMFA(ctx, s.a, pwProof); err != nil {
			t.Fatal(err)
		}
		if err := <-confirmed; !errors.Is(err, identity.ErrInvalidToken) {
			t.Fatalf("ConfirmEmailChange = %v, want a refusal", err)
		}
		wantAddress(t, s, s.email)
	})

	// The address changes after the proof of the second step was accepted and
	// before its transaction reads the account.
	t.Run("the address first", func(t *testing.T) {
		t.Parallel()
		s, link := setup(t)
		ctx := t.Context()
		s.lock.armAfter(1, func() {
			if err := s.svc.ConfirmEmailChange(ctx, authz.Anonymous(), link); err != nil {
				t.Error(err)
			}
		})
		if _, err := s.svc.EnableSMSMFA(ctx, s.a, pwProof); err != nil {
			t.Fatal(err)
		}
		if n := s.count(t, stepsOn, s.a.UserID); n != 1 {
			t.Fatal("the second step is not on")
		}
		wantAddress(t, s, moved)
	})
}
