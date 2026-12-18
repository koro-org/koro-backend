//go:build integration

package identity_test

import (
	"errors"
	"testing"

	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/problem/problemtest"
)

// TestRegister_Postgres_SupersedesUnverifiedAccount (BE-268): over
// PostgreSQL with the real consent and audit modules, a new registration
// of an unverified address turns the old account into a tombstone
// (users_erased_chk) and opens a new one without a password for the same
// address (users_email_uq, users_live_chk) in one transaction. The old
// account's links are deleted, its consent and terms acceptance stay under
// its ID and its waiting İYS submission is cancelled (BE-267); the new
// account has its own acceptance, no consent and one open link that sets
// its password. A registration that fails after the cancellation rolls
// back all of it and still voids the password of the unverified account.
func TestRegister_Postgres_SupersedesUnverifiedAccount(t *testing.T) {
	t.Parallel()
	p := newPGIdentity(t)
	holds := &flakyHolds{IYSHolds: p.consent}
	svc := p.build(t, nil, func(d *identity.Deps) { d.IYSHolds = holds })
	ctx := t.Context()
	const address = "pg.owner@example.com"
	first := p.registration(address)
	first.Password, first.FirstName = otherPassword, "Deniz"
	if err := svc.Register(ctx, authz.Anonymous(), first); err != nil {
		t.Fatal(err)
	}
	old, ok, err := svc.FindByEmail(ctx, address)
	if err != nil || !ok {
		t.Fatalf("first account missing: %v", err)
	}
	const submissions = `SELECT count(*) FROM iys_submissions s JOIN consents c ON c.id = s.consent_id WHERE c.user_id = $1 AND s.status = $2`
	if err := svc.Register(ctx, authz.Anonymous(), p.registration(address)); err != nil {
		t.Fatal(err)
	}
	cur, ok, err := svc.FindByEmail(ctx, address)
	if err != nil || !ok || cur == old {
		t.Fatalf("FindByEmail = %s, %v, %v; want a new account", cur, ok, err)
	}
	for _, c := range []struct {
		what, sql string
		args      []any
		want      int
	}{
		{"tombstone", `SELECT count(*) FROM users WHERE id = $1 AND status = 'erased' AND email IS NULL AND email_normalized IS NULL
			AND password_hash IS NULL AND first_name IS NULL AND last_name IS NULL AND birth_date IS NULL AND erased_at IS NOT NULL`, []any{old}, 1},
		{"new account", `SELECT count(*) FROM users WHERE id = $1 AND status = 'pending_email' AND email_normalized = $2
			AND password_hash IS NULL AND first_name = 'Ada' AND email_verified_at IS NULL`, []any{cur, address}, 1},
		{"old links", `SELECT count(*) FROM email_tokens WHERE user_id = $1`, []any{old}, 0},
		{"new link", `SELECT count(*) FROM email_tokens WHERE user_id = $1 AND purpose = 'password_reset' AND consumed_at IS NULL`, []any{cur}, 1},
		{"old consent", `SELECT count(*) FROM consents WHERE user_id = $1 AND action = 'granted'`, []any{old}, 1},
		{"cancelled submission", submissions, []any{old, "cancelled"}, 1},
		{"waiting submission", submissions, []any{old, "held"}, 0},
		{"new consents", `SELECT count(*) FROM consents WHERE user_id = $1`, []any{cur}, 0},
		{"old acceptance", `SELECT count(*) FROM terms_acceptances WHERE user_id = $1`, []any{old}, 1},
		{"new acceptance", `SELECT count(*) FROM terms_acceptances WHERE user_id = $1 AND notice_version_id = $2`, []any{cur, p.terms.ID}, 1},
		{"superseded record", `SELECT count(*) FROM audit_events WHERE action = 'identity.account.register' AND resource_id = $1
			AND metadata->>'result' = 'superseded' AND metadata->>'superseded_by' = $2`, []any{old, cur.String()}, 1},
		{"new account record", `SELECT count(*) FROM audit_events WHERE action = 'identity.account.register' AND resource_id = $1
			AND actor_user_id = $1 AND metadata->>'supersedes' = $2`, []any{cur, old.String()}, 1},
	} {
		if n := p.count(t, c.sql, c.args...); n != c.want {
			t.Errorf("%s: %d rows, want %d", c.what, n, c.want)
		}
	}
	_, err = svc.CreateSession(ctx, authz.Anonymous(), identity.Login{Email: address, Password: otherPassword, Client: identity.ClientWeb})
	problemtest.WantErr(t, err, identity.ErrInvalidCredentials)

	const failed = "pg.failed@example.com"
	if err := svc.Register(ctx, authz.Anonymous(), p.registration(failed)); err != nil {
		t.Fatal(err)
	}
	kept, _, err := svc.FindByEmail(ctx, failed)
	if err != nil {
		t.Fatal(err)
	}
	down := errors.New("the registration failed after the cancellation")
	holds.mu.Lock()
	holds.err = down
	holds.mu.Unlock()
	if err := svc.Register(ctx, authz.Anonymous(), p.registration(failed)); !errors.Is(err, down) {
		t.Fatalf("Register = %v, want the failure after the cancellation", err)
	}
	if same, ok, err := svc.FindByEmail(ctx, failed); err != nil || !ok || same != kept || p.count(t, submissions, kept, "held") != 1 {
		t.Fatalf("after the rollback the address names %s (%v, %v), want %s with its submission waiting", same, ok, err, kept)
	}
	if p.count(t, `SELECT count(*) FROM users WHERE id = $1 AND status = 'pending_email' AND password_hash IS NULL`, kept) != 1 ||
		p.count(t, `SELECT count(*) FROM email_tokens WHERE user_id = $1 AND consumed_at IS NULL`, kept) != 1 {
		t.Fatal("after the failed registration the account keeps its password or lost its link")
	}
}

// TestRegister_Postgres_ConcurrentFirstRegistrations (BE-268): registrations
// that race for a new address all answer 202 and leave one account
// without a password, whichever wrote first (users_email_uq refuses the
// others, which start over on what they find).
func TestRegister_Postgres_ConcurrentFirstRegistrations(t *testing.T) {
	t.Parallel()
	p := newPGIdentity(t)
	svc := p.build(t, nil, func(d *identity.Deps) { d.IYSHolds = p.consent })
	const address, n = "pg.race@example.com", 4
	start, errs := make(chan struct{}), make(chan error, n)
	for range n {
		go func() {
			<-start
			errs <- svc.Register(t.Context(), authz.Anonymous(), p.registration(address))
		}()
	}
	close(start)
	for range n {
		if err := <-errs; err != nil {
			t.Errorf("Register = %v, want nil (202)", err)
		}
	}
	if live := p.count(t, `SELECT count(*) FROM users WHERE email_normalized = $1`, address); live != 1 {
		t.Fatalf("%d accounts of the address", live)
	}
	if p.count(t, `SELECT count(*) FROM users WHERE email_normalized = $1 AND status = 'pending_email' AND password_hash IS NULL`, address) != 1 {
		t.Fatal("the account the race left has the password of a form")
	}
}
