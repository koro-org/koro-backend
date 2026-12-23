//go:build integration

package ledger_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/ledger"
	"koro/internal/platform/crypto"
	"koro/internal/platform/db"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/obs"
	"koro/internal/platform/outbox"
	"koro/internal/platform/passwd"
	"koro/internal/platform/queue"
	"koro/internal/platform/ratelimit"
)

// Ports of the real identity module that a password change and a proof do
// not reach (a call would panic).
type (
	nopConsents struct{ identity.ConsentRecorder }
	nopTerms    struct{ identity.TermsLedger }
	nopNotices  struct{ identity.NoticeLookup }
	nopMailer   struct{ identity.Mailer }
)

// betweenReauth is identity's real re-authentication; then, when set, is
// what another request does right after it accepted a proof, before the
// payout's transaction starts. It runs once.
type betweenReauth struct {
	identity.Service
	then func(ctx context.Context) error
}

func (r *betweenReauth) Verify(ctx context.Context, a authz.Actor, p identity.ReauthProof) (audit.Proven, error) {
	proven, err := r.Service.Verify(ctx, a, p)
	if err != nil || r.then == nil {
		return proven, err
	}
	then := r.then
	r.then = nil
	return proven, then(ctx)
}

// newBetweenReauth builds identity over d with its GORM store and argon2id;
// its audit records go to the env's recorder.
func newBetweenReauth(t *testing.T, e *payoutEnv, d *db.DB, hasher *passwd.Hasher) *betweenReauth {
	t.Helper()
	der, err := crypto.NewDeriver([]crypto.Key{{ID: "k1", Secret: []byte("ledger-integration-token-key-ledger-integration")}})
	if err != nil {
		t.Fatal(err)
	}
	mod, err := identity.New(identity.Deps{
		Store: identity.NewGormStore(d.ORM), Tx: d.Tx, Outbox: outbox.NewMem(e.clk), Queue: queue.NewMem(), Audit: e.audit,
		Clock: e.clk, Log: obs.Discard(), Limiter: ratelimit.NewMem(e.clk), Deriver: der, Hasher: hasher,
		Consent: nopConsents{}, Terms: nopTerms{}, Notices: nopNotices{}, Mailer: nopMailer{}, LinkBaseURL: "https://app.koro.test",
	})
	if err != nil {
		t.Fatal(err)
	}
	return &betweenReauth{Service: mod.Service}
}

// TestApprovePayout_PasswordChangedBeforeTheWrite_Postgres (BE-277): the
// second eye proves the password, and before the approval is written the
// password changes (identity's own changeMyPassword, committed on
// PostgreSQL). The approval is refused like a wrong proof: the payout waits
// as before, no payout.approved leaves, the Idempotency-Key stays unused and
// the one record is the denied one. The same key with the new password then
// approves the payout once.
func TestApprovePayout_PasswordChangedBeforeTheWrite_Postgres(t *testing.T) {
	t.Parallel()
	const newPassword = "Yeni-Ve-Uzun-Parola-4821"
	hasher, err := passwd.New([]byte("ledger-integration-pepper-ledger-integration"), 2)
	if err != nil {
		t.Fatal(err)
	}
	var reauth *betweenReauth
	e := newPgPayoutEnvWith(t, func(e *payoutEnv, d *db.DB) ledger.Reauthenticator {
		reauth = newBetweenReauth(t, e, d, hasher)
		return reauth
	})
	payee := e.w.payee()
	e.paidLine(t, payee)
	a, b := e.finance(t), e.finance(t)
	hash, err := hasher.Hash(t.Context(), reauthPassword)
	if err != nil {
		t.Fatal(err)
	}
	e.w.exec(`UPDATE users SET password_hash = $2 WHERE id = $1`, b.UserID, hash)
	// b's one session: the password change goes on in it (BE-320), and an
	// approval needs it open (BE-322).
	credential := sha256.Sum256(b.UserID[:])
	b.SessionID, b.Credential = uuid.NewV7(), authz.NewCredentialDigest(credential)
	e.w.exec(`INSERT INTO sessions (id, user_id, token_hash, client_kind, idle_expires_at, absolute_expires_at)
		VALUES ($1, $2, $3, 'web', now() + interval '1 hour', now() + interval '2 hours')`, b.SessionID, b.UserID, credential[:])
	p, err := e.svc.AdminCreatePayout(ctxOf(t, a), a, ledger.CreatePayoutInput{PayeeID: payee})
	if err != nil {
		t.Fatal(err)
	}
	const scope = "payout-approve-password-changed"
	ctx := idempotency.WithKey(ctxOf(t, b), idempotency.Key{Scope: scope, Value: "approve-1", Status: 200})
	want := func(step, status string, events, keys, denied, approved int) {
		t.Helper()
		if n := e.w.count(`SELECT count(*) FROM payouts WHERE id = $1 AND status = $2`, p.ID, status); n != 1 {
			t.Fatalf("%s: the payout is not %s", step, status)
		}
		if n := e.w.count(`SELECT count(*) FROM outbox WHERE topic = $1 AND aggregate_id = $2`, domainevent.TopicPayoutApproved, p.ID); n != events {
			t.Fatalf("%s: %d payout.approved events, want %d", step, n, events)
		}
		if n := e.w.count(`SELECT count(*) FROM idempotency_keys WHERE scope = $1`, scope); n != keys {
			t.Fatalf("%s: %d idempotency keys, want %d", step, n, keys)
		}
		d, s := e.audit.OfOutcome(authz.LedgerPayoutApprove, audit.Denied), e.audit.OfOutcome(authz.LedgerPayoutApprove, audit.Success)
		if len(d) != denied || len(s) != approved {
			t.Fatalf("%s: %d denied and %d success records, want %d and %d", step, len(d), len(s), denied, approved)
		}
	}

	reauth.then = func(ctx context.Context) error {
		_, err := reauth.ChangePassword(ctx, b, identity.PasswordChange{CurrentPassword: reauthPassword, NewPassword: newPassword})
		return err
	}
	if _, err := e.svc.AdminApprovePayout(ctx, b, p.ID, identity.ReauthProof{Password: reauthPassword}); !errors.Is(err, identity.ErrReauthFailed) {
		t.Fatalf("approval after the password changed: %v, want %v", err, identity.ErrReauthFailed)
	}
	if reauth.then != nil || e.w.count(`SELECT count(*) FROM users WHERE id = $1 AND password_hash <> $2 AND failed_login_count = 0`, b.UserID, hash) != 1 {
		t.Fatal("the password did not change between the proof and the write, or the proof counted as a wrong one")
	}
	want("refused", "pending_approval", 0, 0, 1, 0)

	for _, step := range []string{"approved", "replayed"} {
		v, err := e.svc.AdminApprovePayout(ctx, b, p.ID, identity.ReauthProof{Password: newPassword})
		if err != nil || v.Status != ledger.StatusApproved || v.ApprovedBy == nil || *v.ApprovedBy != b.UserID {
			t.Fatalf("%s with the new password: %+v, %v", step, v.Payout, err)
		}
		want(step, "approved", 1, 1, 1, 1)
	}
}
