//go:build integration

package migrations_test

import (
	"strings"
	"testing"
	"uuid"

	"koro/internal/platform/db"
	"koro/internal/platform/testutil"
)

// TestSchema_IYSSubmissionsHeld (BE-267, migration 000211): a submission
// waits (held) until its recipient verifies the address and ends cancelled
// when the account is erased first; neither carries İYS's answer. The
// partial index serves consent.iys_reconcile's paging. The down migration
// turns both into skipped (never delivered by the earlier release) and
// restores the old CHECK; the up one brings the statuses back.
func TestSchema_IYSSubmissionsHeld(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	u := w.user()
	notice := w.notice("commercial_email", "2026.12.18")
	newConsent := func() uuid.UUID {
		id := uuid.NewV7()
		w.exec(`INSERT INTO consents (id, user_id, purpose_code, action, notice_version_id, text_sha256, channel)
			VALUES ($1, $2, 'commercial_email', 'granted', $3, $4, 'web')`, id, u, notice, sha("Metin"))
		return id
	}
	check := func(t *testing.T) (held, cancelled uuid.UUID) {
		t.Helper()
		held, cancelled, other := newConsent(), newConsent(), newConsent()
		expectOK(t, w.d.Pool, []p1aCase{
			{"a held submission", `INSERT INTO iys_submissions (consent_id, channel, status) VALUES ($1, 'email', 'held')`,
				[]any{held}, "", ""},
			{"a cancelled one with its reason", `INSERT INTO iys_submissions (consent_id, channel, status, last_error)
				VALUES ($1, 'email', 'cancelled', 'cancelled: erased')`, []any{cancelled}, "", ""},
			{"released: held → pending", `INSERT INTO iys_submissions (consent_id, channel, status) VALUES ($1, 'email', 'held')`,
				[]any{other}, "", ""},
			{"the release", `UPDATE iys_submissions SET status = 'pending' WHERE consent_id = $1`, []any{other}, "", ""},
		})
		expectFail(t, w.d.Pool, []p1aCase{
			{"held with İYS's transaction", `UPDATE iys_submissions SET iys_transaction_id = 'tx-1' WHERE consent_id = $1`,
				[]any{held}, db.CodeCheckViolation, "iys_submissions_held_chk"},
			{"held with sent_at", `UPDATE iys_submissions SET sent_at = now() WHERE consent_id = $1`,
				[]any{held}, db.CodeCheckViolation, "iys_submissions_held_chk"},
			{"cancelled with sent_at", `UPDATE iys_submissions SET sent_at = now() WHERE consent_id = $1`,
				[]any{cancelled}, db.CodeCheckViolation, "iys_submissions_cancelled_chk"},
			{"cancelled with İYS's transaction", `UPDATE iys_submissions SET iys_transaction_id = 'tx-2' WHERE consent_id = $1`,
				[]any{cancelled}, db.CodeCheckViolation, "iys_submissions_cancelled_chk"},
			{"an unknown status", `UPDATE iys_submissions SET status = 'waiting' WHERE consent_id = $1`,
				[]any{held}, db.CodeCheckViolation, "iys_submissions_status_chk"},
		})
		def := queryString(t, w.d, `SELECT pg_get_indexdef('iys_submissions_held_idx'::regclass)`)
		if !strings.Contains(def, "(id)") || !strings.Contains(def, "'held'") {
			t.Errorf("iys_submissions_held_idx = %s", def)
		}
		return held, cancelled
	}
	held, cancelled := check(t)

	owner := testutil.OwnerConn(t, w.d)
	if _, err := owner.Exec(t.Context(), mustRead(t, "000211_iys_submissions_held.down.sql")); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM iys_submissions WHERE consent_id IN ($1, $2) AND status = 'skipped'`, held, cancelled); n != 2 {
		t.Fatalf("down left %d of the held and cancelled submissions skipped, want 2", n)
	}
	expectFail(t, w.d.Pool, []p1aCase{
		{"held without the migration", `INSERT INTO iys_submissions (consent_id, channel, status) VALUES ($1, 'email', 'held')`,
			[]any{newConsent()}, db.CodeCheckViolation, "iys_submissions_status_chk"},
	})
	if _, err := owner.Exec(t.Context(), mustRead(t, "000211_iys_submissions_held.up.sql")); err != nil {
		t.Fatal(err)
	}
	check(t)
}
