//go:build integration

package migrations_test

import (
	"testing"

	"koro/internal/platform/testutil"
)

// TestSchema_OrganizationsSuspension (BE-252, migration 000202): an org holds
// the time of its suspension and, with it, the staff's reason written for the
// org (3–500 characters). An org suspended before the migration has neither.
// The down migration drops both columns; the up one brings them back.
func TestSchema_OrganizationsSuspension(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	check := func(t *testing.T) {
		t.Helper()
		org, plain := w.org("club"), w.org("company")
		expectOK(t, w.d.Pool, []p1aCase{
			{"suspended before the columns", `UPDATE organizations SET status = 'suspended' WHERE id = $1`, []any{org}, "", ""},
			{"a suspension without a reason", `UPDATE organizations SET suspended_at = now() WHERE id = $1`, []any{org}, "", ""},
			{"a suspension with its reason", `UPDATE organizations SET suspension_reason = 'Yanıltıcı profil' WHERE id = $1`,
				[]any{org}, "", ""},
			{"the reason at its bounds", `UPDATE organizations SET suspension_reason = $2 WHERE id = $1`,
				[]any{org, repeat("ğ", 500)}, "", ""},
			{"the previous release reactivates", `UPDATE organizations SET status = 'active' WHERE id = $1`, []any{org}, "", ""},
			{"a reactivation clears it", `UPDATE organizations SET suspended_at = NULL, suspension_reason = NULL WHERE id = $1`,
				[]any{org}, "", ""},
		})
		expectFail(t, w.d.Pool, []p1aCase{
			{"a reason too short", `UPDATE organizations SET suspended_at = now(), suspension_reason = 'ab' WHERE id = $1`,
				[]any{plain}, "23514", "organizations_suspension_reason_chk"},
			{"a reason too long", `UPDATE organizations SET suspended_at = now(), suspension_reason = $2 WHERE id = $1`,
				[]any{plain, repeat("a", 501)}, "23514", "organizations_suspension_reason_chk"},
			{"a reason without its time", `UPDATE organizations SET suspension_reason = 'Gerekçe' WHERE id = $1`,
				[]any{plain}, "23514", "organizations_suspension_reason_at_chk"},
		})
	}
	check(t)

	owner := testutil.OwnerConn(t, w.d)
	if _, err := owner.Exec(t.Context(), mustRead(t, "000202_organizations_suspension.down.sql")); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'organizations'
		AND column_name IN ('suspended_at', 'suspension_reason')`); n != 0 {
		t.Fatalf("down kept %d suspension columns", n)
	}
	if _, err := owner.Exec(t.Context(), mustRead(t, "000202_organizations_suspension.up.sql")); err != nil {
		t.Fatal(err)
	}
	check(t)
}
