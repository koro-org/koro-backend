//go:build integration

package identity_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/db"
	"koro/internal/platform/obs"
	"koro/internal/platform/problem"
)

// TestVerify_HoldsTheAccount_Postgres (BE-277): an R operation of another
// module writes through the proof identity accepted, in its own transaction
// on PostgreSQL. While it writes, nobody can change the account, but the
// operation blocks neither another one of the same actor nor the foreign key
// check of a row that names them. A password change that held the row first
// is seen after it commits: nothing is written but the one denied record,
// outside the rolled back transaction.
func TestVerify_HoldsTheAccount_Postgres(t *testing.T) {
	t.Parallel()
	p := newPGIdentity(t)
	svc := p.build(t, nil)
	au := audit.New(audit.Deps{Store: audit.NewGormStore(p.d.ORM), Tx: p.d.Tx, Clock: p.clk, Log: obs.Discard()}).Service
	a := p.pgUser(t, identity.NewGormStore(p.d.ORM), "held@example.com")
	p.openSession(t, a)
	records := func(outcome audit.Outcome) int {
		return p.count(t, `SELECT count(*) FROM audit_events WHERE action = $1 AND actor_user_id = $2 AND outcome = $3`,
			string(authz.BillingIntegrationManage), a.UserID, string(outcome))
	}
	ev := audit.Event{Action: string(authz.BillingIntegrationManage), ResourceType: "integration"}.By(a)
	operation := func(ctx context.Context, during func(ctx context.Context) error) error {
		proven, err := svc.Verify(ctx, a, identity.ReauthProof{Password: goodPassword})
		if err != nil {
			return err
		}
		return proven.DeniedAs(au, obs.Discard(), ev).WithTx(ctx, p.d.Tx, func(ctx context.Context) error {
			done := ev
			done.Outcome, done.Metadata = audit.Success, map[string]any{audit.MetaReauth: proven.Kind()}
			if err := au.Log(ctx, done); err != nil {
				return err
			}
			return during(ctx)
		})
	}

	err := operation(t.Context(), func(ctx context.Context) error {
		for strength, free := range map[string]bool{"UPDATE": false, "NO KEY UPDATE": false, "SHARE": true, "KEY SHARE": true} {
			_, err := p.d.Pool.Exec(ctx, `SELECT id FROM users WHERE id = $1 FOR `+strength+` NOWAIT`, a.UserID)
			if free != (err == nil) || !free && db.SQLState(err) != "55P03" {
				t.Errorf("FOR %s while the operation writes: %v, want free = %v", strength, err, free)
			}
		}
		return nil
	})
	if err != nil || records(audit.Success) != 1 {
		t.Fatalf("operation = %v with %d records, want one", err, records(audit.Success))
	}

	for i, tc := range []struct {
		name, change string
		want         error
	}{
		{"locked out", `UPDATE users SET failed_login_count = 5, locked_until = $2 WHERE id = $1`, problem.ErrRateLimited},
		{"another password", `UPDATE users SET password_hash = 'another', failed_login_count = 0, locked_until = NULL, updated_at = $2 WHERE id = $1`,
			identity.ErrReauthFailed},
	} {
		// The change holds the account before the operation's transaction and
		// commits while it waits.
		change, err := p.d.Pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = change.Rollback(context.WithoutCancel(t.Context())) })
		proven, err := svc.Verify(t.Context(), a, identity.ReauthProof{Password: goodPassword})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if _, err := change.Exec(t.Context(), tc.change, a.UserID, p.clk.Now().Add(time.Hour)); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		done := make(chan error, 1)
		go func() {
			done <- proven.DeniedAs(au, obs.Discard(), ev).WithTx(t.Context(), p.d.Tx, func(context.Context) error {
				return errors.New("wrote after the account changed")
			})
		}()
		p.waitForLock(t, tc.name, done)
		if err := change.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, tc.want) {
			t.Fatalf("%s: %v, want %v", tc.name, err, tc.want)
		}
		if n := records(audit.Denied); n != i+1 {
			t.Fatalf("%s: %d denied records, want %d", tc.name, n, i+1)
		}
		if errors.Is(tc.want, problem.ErrRateLimited) {
			if _, err := p.d.Pool.Exec(t.Context(), `UPDATE users SET failed_login_count = 0, locked_until = NULL WHERE id = $1`, a.UserID); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// waitForLock waits until a statement of the test database waits for a lock;
// done is the answer of name, the operation that should.
func (p *pgIdentity) waitForLock(t *testing.T, name string, done <-chan error) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for p.count(t, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
		AND pid <> pg_backend_pid() AND wait_event_type = 'Lock'`) == 0 {
		select {
		case err := <-done:
			t.Fatalf("%s: ended (%v) without waiting for the account", name, err)
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: never waited for the account", name)
		}
	}
}
