//go:build integration

package migrations_test

import (
	"testing"
	"uuid"

	"koro/internal/platform/db"
	"koro/internal/platform/testutil"
)

// TestSchema_IngestMatchRefused (BE-270, migration 000214): a source's match
// is not refused unless an admin says so, and never both verified and
// refused. The down migration drops the column, the up one brings it back.
func TestSchema_IngestMatchRefused(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	owner := testutil.OwnerConn(t, w.d)
	uni, _ := w.university()
	club := w.club(uni)
	const plain = `INSERT INTO ingest_sources (id, kind, adapter, url, host, label, university_id, club_org_id,
		interval_seconds, enabled) VALUES ($1, 'events', 'htmlpage', $2, 'p.example.org', 'Sayfa', $3, $4, 86400, false)`
	const judged = `INSERT INTO ingest_sources (id, kind, adapter, url, host, label, university_id, club_org_id,
		interval_seconds, enabled, club_verified, club_match_refused) VALUES ($1, 'events', 'htmlpage', $2, 'p.example.org',
		'Sayfa', $3, $4, 86400, false, $5, $6)`
	page := func() string { return "https://p" + w.n() + ".example.org/" }
	expectOK(t, w.d.Pool, []p1aCase{
		{name: "a source nobody judged", sql: plain, args: []any{uuid.NewV7(), page(), uni, club}},
		{name: "a withdrawn match", sql: judged, args: []any{uuid.NewV7(), page(), uni, club, false, true}},
	})
	if n := w.count(`SELECT count(*) FROM ingest_sources WHERE club_match_refused`); n != 1 {
		t.Fatalf("refused matches = %d, want the withdrawn one", n)
	}
	expectFail(t, w.d.Pool, []p1aCase{
		{name: "verified and refused", sql: judged, args: []any{uuid.NewV7(), page(), uni, club, true, true},
			state: db.CodeCheckViolation, constraint: "ingest_sources_club_match_refused_chk"},
	})
	for _, f := range []string{"000214_ingest_match_refused.down.sql", "000214_ingest_match_refused.up.sql"} {
		if _, err := owner.Exec(t.Context(), mustRead(t, f)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	expectOK(t, w.d.Pool, []p1aCase{
		{name: "a withdrawn match after up", sql: judged, args: []any{uuid.NewV7(), page(), uni, club, false, true}},
	})
}
