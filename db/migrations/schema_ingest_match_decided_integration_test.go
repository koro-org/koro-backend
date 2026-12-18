//go:build integration

package migrations_test

import (
	"testing"
	"uuid"

	"koro/internal/platform/testutil"
)

// TestSchema_IngestMatchDecided (BE-273, migration 000215): no source's match
// is an admin's own decision unless the column says so; the up migration takes
// the refused matches of 000214 for such decisions, and no other.
func TestSchema_IngestMatchDecided(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	owner := testutil.OwnerConn(t, w.d)
	uni, _ := w.university()
	club := w.club(uni)
	const judged = `INSERT INTO ingest_sources (id, kind, adapter, url, host, label, university_id, club_org_id,
		interval_seconds, enabled, club_verified, club_match_refused) VALUES ($1, 'events', 'htmlpage', $2, 'p.example.org',
		'Sayfa', $3, $4, 86400, false, $5, $6)`
	page := func() string { return "https://p" + w.n() + ".example.org/" }
	expectOK(t, w.d.Pool, []p1aCase{
		{name: "a source nobody judged", sql: judged, args: []any{uuid.NewV7(), page(), uni, club, false, false}},
		{name: "a verified match", sql: judged, args: []any{uuid.NewV7(), page(), uni, club, true, false}},
		{name: "a withdrawn match", sql: judged, args: []any{uuid.NewV7(), page(), uni, club, false, true}},
	})
	if n := w.count(`SELECT count(*) FROM ingest_sources WHERE club_match_decided`); n != 0 {
		t.Fatalf("decided matches = %d, want none by default", n)
	}
	for _, f := range []string{"000215_ingest_match_decided.down.sql", "000215_ingest_match_decided.up.sql"} {
		if _, err := owner.Exec(t.Context(), mustRead(t, f)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	if n := w.count(`SELECT count(*) FROM ingest_sources WHERE club_match_decided AND club_match_refused`); n != 1 {
		t.Fatalf("decided after up = %d, want the withdrawn one", n)
	}
	if n := w.count(`SELECT count(*) FROM ingest_sources WHERE club_match_decided`); n != 1 {
		t.Fatalf("decided after up = %d, want only the withdrawn one", n)
	}
}
