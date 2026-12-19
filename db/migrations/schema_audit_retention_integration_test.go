//go:build integration

package migrations_test

import (
	"testing"

	"github.com/jackc/pgx/v5"

	"koro/internal/platform/testutil"
)

// Tests of 000220 (BE-278): the audit log is kept 10 years.

const (
	auditRetentionUp   = "000220_audit_events_retention_10_years.up.sql"
	auditRetentionDown = "000220_audit_events_retention_10_years.down.sql"

	auditPolicySQL = `SELECT retention::text || ' ' || anchor || ' ' || method || ' ' || enabled::text || ' ' || legal_approved::text
		FROM retention_policies WHERE code = 'audit_events'`
	auditPolicyNew = "10 years created_at hard_delete true false"
	auditPolicyOld = "2 years created_at hard_delete true false"
)

// TestSchema_AuditRetentionPolicyTenYears: the migration changes the seeded
// row only (period and legal basis), its down restores it, and neither
// touches a row that was legally approved or that an admin has edited,
// whatever period the edit left.
func TestSchema_AuditRetentionPolicyTenYears(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	owner := testutil.OwnerConn(t, w.d)
	policies := w.count(`SELECT count(*) FROM retention_policies`)
	run := func(name string) {
		t.Helper()
		if _, err := owner.Exec(t.Context(), mustRead(t, name)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	check := func(step, want string) {
		t.Helper()
		if got := queryString(t, w.d, auditPolicySQL); got != want {
			t.Fatalf("%s: audit_events = %q, want %q", step, got, want)
		}
	}
	basis := func() string {
		t.Helper()
		return queryString(t, w.d, `SELECT legal_basis FROM retention_policies WHERE code = 'audit_events'`)
	}
	const oldBasis = "Teknik rapor §8.3; hukukçu" // 000090

	check("after up", auditPolicyNew)
	newBasis := basis()
	if newBasis == oldBasis {
		t.Fatalf("the legal basis still names the 2-year source: %q", newBasis)
	}
	run(auditRetentionUp) // a second run changes nothing
	check("second up", auditPolicyNew)
	run(auditRetentionDown)
	check("down", auditPolicyOld)
	if got := basis(); got != oldBasis {
		t.Fatalf("legal basis after down = %q, want %q", got, oldBasis)
	}

	// An admin's edit stays, the one that left (an equal of) the seeded
	// period included: PostgreSQL holds '720 days' = '2 years'.
	admin := w.user()
	for _, period := range []string{"2 years", "720 days", "5 years"} {
		w.exec(`UPDATE retention_policies SET retention = $1::interval, updated_by = $2 WHERE code = 'audit_events'`, period, admin)
		run(auditRetentionUp)
		check("up over an edited "+period, period+" created_at hard_delete true false")
	}
	w.exec(`UPDATE retention_policies SET retention = interval '10 years', updated_by = $1 WHERE code = 'audit_events'`, admin)
	run(auditRetentionDown)
	check("down over an edited 10 years", auditPolicyNew)

	// An approval is of a period: neither direction changes an approved row.
	w.exec(`UPDATE retention_policies SET retention = interval '2 years', updated_by = NULL, legal_approved = true,
		approved_ref = 'BE-278 test' WHERE code = 'audit_events'`)
	run(auditRetentionUp)
	check("up over an approved 2 years", "2 years created_at hard_delete true true")
	w.exec(`UPDATE retention_policies SET retention = interval '10 years' WHERE code = 'audit_events'`)
	run(auditRetentionDown)
	check("down over an approved 10 years", "10 years created_at hard_delete true true")

	if n := w.count(`SELECT count(*) FROM retention_policies`); n != policies {
		t.Fatalf("policies = %d, want %d (rows are updated, none added)", n, policies)
	}
}

// TestSchema_AuditPurgeWindowTenYears: audit_purge_until refuses a day with
// a root inside the 10 years and purges one past them; without the policy
// row its own fallback is 10 years too; the down migration brings back the
// 2 years of 000008, and either version keeps the grants.
func TestSchema_AuditPurgeWindowTenYears(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	owner := testutil.OwnerConn(t, w.d)
	asOwner := func(sql string, args ...any) {
		t.Helper()
		if _, err := owner.Exec(t.Context(), sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	// One chained row per root: 11, 9 and 3 years old.
	for i, years := range []int{11, 9, 3} {
		seq := int64(i + 1)
		asOwner(`INSERT INTO audit_events (actor_kind, system_job, action, outcome, chain_seq, prev_hash, row_hash, chained_at)
			VALUES ('system', 'test', 'test.event.write', 'success', $1, $2, $2, now())`, seq, bytes32("row"))
		w.exec(`INSERT INTO audit_daily_roots (day, last_chain_seq, root_hash, signature, key_id, external_ref)
			VALUES ((current_date - make_interval(years => $1::int))::date, $2, $3, '\x00', 'k1', 'roots/' || $1::text)`, years, seq, bytes32("row"))
	}
	// purge runs the function in a transaction it rolls back.
	purge := func(years int) (n int64, state string) {
		t.Helper()
		inTx(t, w.d, func(tx pgx.Tx) {
			const sql = `SELECT audit_purge_until((current_date - make_interval(years => $1::int))::date)`
			if state = execState(t, tx, sql, years); state == "" {
				if err := tx.QueryRow(t.Context(), `SELECT 3 - count(*) FROM audit_events`).Scan(&n); err != nil {
					t.Fatal(err)
				}
			}
		})
		return n, state
	}
	const refused = "22023"
	check := func(step string, years int, wantRows int64, wantState string) {
		t.Helper()
		if n, state := purge(years); n != wantRows || state != wantState {
			t.Errorf("%s: purge of %d years ago = %d rows, SQLSTATE %q; want %d, %q", step, years, n, state, wantRows, wantState)
		}
	}
	check("seeded policy", 11, 1, "")
	check("seeded policy", 9, 0, refused)
	check("seeded policy", 3, 0, refused)

	// The policy row is never deleted by the application (no grant); if it
	// is missing all the same, the function falls back to the same period.
	asOwner(`DELETE FROM retention_policies WHERE code = 'audit_events'`)
	check("no policy row", 11, 1, "")
	check("no policy row", 9, 0, refused)
	asOwner(mustRead(t, auditRetentionDown))
	check("no policy row, after down", 3, 3, "")
	asOwner(mustRead(t, auditRetentionUp))
	check("no policy row, after up", 3, 0, refused)
}
