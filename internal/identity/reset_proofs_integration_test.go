//go:build integration

package identity_test

import (
	"context"
	"encoding/base32"
	"errors"
	"fmt"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/sms/smsfake"
	"koro/internal/platform/token"
)

// pgProofs are the open reset proofs of one account, seeded with known
// values: the e-mail link's token, the SMS code and the reset grant's token.
type pgProofs struct {
	actor             authz.Actor
	email             string
	link, code, grant string
}

// resetProofs is an account that may reset by SMS (number: +90555 and n) with
// one open proof of each kind.
func (p *pgIdentity) resetProofs(t *testing.T, store identity.Store, n int) pgProofs {
	t.Helper()
	ctx := t.Context()
	out := pgProofs{email: fmt.Sprintf("pg-proofs-%d@example.com", n), code: "123456"}
	out.actor = p.pgUser(t, store, out.email)
	user, number := out.actor.UserID, fmt.Sprintf("+90555%07d", n)
	now := p.clk.Now()
	on := now.Add(-identity.SMSResetWait)
	if err := store.PutPhone(ctx, identity.Phone{UserID: user, Number: number, VerifiedAt: on, SMSResetEnabledAt: &on}); err != nil {
		t.Fatal(err)
	}

	raw, hash, err := token.New()
	if err != nil {
		t.Fatal(err)
	}
	out.link = base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(hash)
	if err := store.InsertEmailToken(ctx, identity.EmailToken{ID: uuid.NewV7(), UserID: user, Purpose: identity.PurposePasswordReset,
		KeyID: "k1", TokenHash: token.Hash(out.link), ExpiresAt: now.Add(30 * time.Minute), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	code := identity.SMSCode{ID: uuid.NewV7(), UserID: user, Purpose: identity.SMSPasswordReset, Number: number, KeyID: "k1",
		ExpiresAt: now.Add(10 * time.Minute), CreatedAt: now}
	if code.CodeHash, err = identity.SMSCodeMAC(p.der, code.KeyID, code.ID, out.code); err != nil {
		t.Fatal(err)
	}
	out.grant = raw
	grant := identity.SMSCode{ID: uuid.NewV7(), UserID: user, Purpose: identity.SMSResetGrant, Number: number, KeyID: "k1",
		CodeHash: hash, ExpiresAt: now.Add(identity.SMSResetGrantTTL), CreatedAt: now}
	for _, c := range []identity.SMSCode{code, grant} {
		if err := store.InsertSMSCode(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	if got := p.openProofs(t, user); got != 3 {
		t.Fatalf("%d open proofs seeded, want 3", got)
	}
	return out
}

// openProofs counts the open reset proofs of user.
func (p *pgIdentity) openProofs(t *testing.T, user uuid.UUID) int {
	t.Helper()
	return p.count(t, `SELECT (SELECT count(*) FROM email_tokens WHERE user_id = $1 AND purpose = 'password_reset' AND consumed_at IS NULL)
		+ (SELECT count(*) FROM sms_codes WHERE user_id = $1 AND purpose IN ('password_reset', 'password_reset_grant')
			AND consumed_at IS NULL)`, user)
}

// noAudit fails every record: the last write of a password change.
type noAudit struct{}

func (noAudit) Log(context.Context, audit.Event) error { return errAuditDown }

// TestSetPassword_Postgres_ProofsCloseWithThePassword (BE-241): the password
// and the end of the account's reset proofs are one transaction: both happen
// or neither does, and another account's proofs stay open.
func TestSetPassword_Postgres_ProofsCloseWithThePassword(t *testing.T) {
	t.Parallel()
	p := newPGIdentity(t)
	store := identity.NewGormStore(p.d.ORM)
	ctx := t.Context()
	mine, neighbour := p.resetProofs(t, store, 1), p.resetProofs(t, store, 2)
	change := identity.PasswordChange{CurrentPassword: goodPassword, NewPassword: "Baska-Bir-Uzun-Parola-31"}
	passwordHash := func() string {
		t.Helper()
		u, err := store.User(ctx, mine.actor.UserID)
		if err != nil {
			t.Fatal(err)
		}
		return u.PasswordHash
	}

	before := passwordHash()
	failing := p.build(t, nil, func(d *identity.Deps) { d.Audit = noAudit{} })
	if err := failing.ChangePassword(ctx, mine.actor, change); !errors.Is(err, errAuditDown) {
		t.Fatalf("ChangePassword = %v, want the audit failure", err)
	}
	if n := p.openProofs(t, mine.actor.UserID); n != 3 || passwordHash() != before {
		t.Fatalf("after the rollback: %d open proofs (want 3), password changed %v", n, passwordHash() != before)
	}

	if err := p.build(t, nil).ChangePassword(ctx, mine.actor, change); err != nil {
		t.Fatal(err)
	}
	if n := p.openProofs(t, mine.actor.UserID); n != 0 || passwordHash() == before {
		t.Fatalf("after the change: %d open proofs (want 0), password changed %v", n, passwordHash() != before)
	}
	if n := p.openProofs(t, neighbour.actor.UserID); n != 3 {
		t.Fatalf("%d open proofs of another account, want 3", n)
	}
}

// TestConfirmEmailChange_Postgres_ProofsCloseWithTheAddress (BE-241, T-455):
// the new address and the end of the reset proofs sent to the old one are one
// transaction: both happen or neither does, and another account's proofs stay
// open.
func TestConfirmEmailChange_Postgres_ProofsCloseWithTheAddress(t *testing.T) {
	t.Parallel()
	p := newPGIdentity(t)
	store := identity.NewGormStore(p.d.ORM)
	ctx := t.Context()
	mine, neighbour := p.resetProofs(t, store, 1), p.resetProofs(t, store, 2)
	const newMail = "pg-new-address@example.com"
	now := p.clk.Now()
	change := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(token.Hash(newMail))
	if err := store.InsertEmailToken(ctx, identity.EmailToken{ID: uuid.NewV7(), UserID: mine.actor.UserID,
		Purpose: identity.PurposeEmailChange, TargetEmail: newMail, KeyID: "k1", TokenHash: token.Hash(change),
		ExpiresAt: now.Add(time.Hour), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	address := func() string {
		t.Helper()
		u, err := store.User(ctx, mine.actor.UserID)
		if err != nil {
			t.Fatal(err)
		}
		return u.EmailNormalized
	}

	failing := p.build(t, nil, func(d *identity.Deps) { d.Audit = noAudit{} })
	if err := failing.ConfirmEmailChange(ctx, authz.Anonymous(), change); !errors.Is(err, errAuditDown) {
		t.Fatalf("ConfirmEmailChange = %v, want the audit failure", err)
	}
	if n := p.openProofs(t, mine.actor.UserID); n != 3 || address() != mine.email {
		t.Fatalf("after the rollback: %d open proofs (want 3), address %s", n, address())
	}
	if err := p.build(t, nil).ConfirmEmailChange(ctx, authz.Anonymous(), change); err != nil {
		t.Fatal(err)
	}
	if n := p.openProofs(t, mine.actor.UserID); n != 0 || address() != newMail {
		t.Fatalf("after the change: %d open proofs (want 0), address %s", n, address())
	}
	if n := p.openProofs(t, neighbour.actor.UserID); n != 3 {
		t.Fatalf("%d open proofs of another account, want 3", n)
	}
}

// TestResetProofs_Postgres_AccountLockedFirst (BE-241) pins the lock order of
// closeResetProofs. A password change holds the account's row; an operation
// that opens or spends a proof of the same account waits for that row and
// holds no proof meanwhile, so the change closes every proof without a
// deadlock. Once it commits, a proof spent meanwhile is refused and a new
// request opens its own.
func TestResetProofs_Postgres_AccountLockedFirst(t *testing.T) {
	t.Parallel()
	p := newPGIdentity(t)
	svc := p.build(t, nil, func(d *identity.Deps) { d.SMS = smsfake.New() })
	store := identity.NewGormStore(p.d.ORM)
	const newPassword = "Yepyeni-Uzun-Parola-2026"
	anyone := authz.Anonymous()
	// One after the other, not subtests: the wait for the lock looks at the
	// whole database, and each case needs three of the pool's connections.
	for i, tc := range []struct {
		name string
		run  func(ctx context.Context, pr pgProofs) error
		want error // nil: a new proof is open afterwards
	}{
		{"request the link", func(ctx context.Context, pr pgProofs) error {
			return svc.RequestPasswordReset(ctx, anyone, pr.email)
		}, nil},
		{"request the code", func(ctx context.Context, pr pgProofs) error {
			return svc.RequestPasswordResetSMS(ctx, anyone, pr.email)
		}, nil},
		{"use the link", func(ctx context.Context, pr pgProofs) error {
			return svc.ConfirmPasswordReset(ctx, anyone, pr.link, newPassword)
		}, identity.ErrInvalidToken},
		{"use the code in one step", func(ctx context.Context, pr pgProofs) error {
			return svc.ConfirmPasswordResetSMS(ctx, anyone, identity.PasswordResetSMS{Email: pr.email, Code: pr.code, NewPassword: newPassword})
		}, identity.ErrInvalidSMSCode},
		{"verify the code", func(ctx context.Context, pr pgProofs) error {
			_, err := svc.VerifyPasswordResetSMS(ctx, anyone, identity.PasswordResetSMSCode{Email: pr.email, Code: pr.code})
			return err
		}, identity.ErrInvalidSMSCode},
		{"use the grant", func(ctx context.Context, pr pgProofs) error {
			return svc.CompletePasswordResetSMS(ctx, anyone, identity.PasswordResetSMSGrant{Token: pr.grant, NewPassword: newPassword})
		}, identity.ErrInvalidToken},
	} {
		pr := p.resetProofs(t, store, 100+i)
		err := p.duringPasswordChange(t, tc.name, pr.actor.UserID, func(ctx context.Context) error { return tc.run(ctx, pr) })
		open := p.openProofs(t, pr.actor.UserID)
		if tc.want == nil && (err != nil || open != 1) {
			t.Errorf("%s = %v with %d open proofs, want its own", tc.name, err, open)
		}
		if tc.want != nil && (!errors.Is(err, tc.want) || open != 0) {
			t.Errorf("%s = %v with %d open proofs, want %v and none", tc.name, err, open, tc.want)
		}
	}
}

// duringPasswordChange runs op while another transaction, as a password
// change does, holds user's row: once op waits for it, that transaction
// closes user's open proofs (a proof op had locked would time it out) and
// commits. It returns op's answer.
func (p *pgIdentity) duringPasswordChange(t *testing.T, name string, user uuid.UUID, op func(context.Context) error) error {
	t.Helper()
	ctx := t.Context()
	change, err := p.d.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = change.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := change.Exec(ctx, `SET LOCAL lock_timeout = '2s'`); err != nil {
		t.Fatal(err)
	}
	if _, err := change.Exec(ctx, `SELECT id FROM users WHERE id = $1 FOR UPDATE`, user); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- op(ctx) }()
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
	for _, q := range []string{
		`UPDATE email_tokens SET consumed_at = now() WHERE user_id = $1 AND purpose = 'password_reset' AND consumed_at IS NULL`,
		`UPDATE sms_codes SET consumed_at = now() WHERE user_id = $1 AND purpose IN ('password_reset', 'password_reset_grant')
			AND consumed_at IS NULL`,
	} {
		if _, err := change.Exec(ctx, q, user); err != nil {
			t.Fatalf("%s: close the proofs while it waits: %v", name, err)
		}
	}
	if err := change.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return <-done
}
