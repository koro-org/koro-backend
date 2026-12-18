//go:build integration

package migrations_test

import (
	"testing"
	"uuid"

	"koro/internal/platform/db"
	"koro/internal/platform/testutil"
)

// TestSchema_IngestSocialDiscovery (BE-223, migration 000213): a club's
// Linktree page is a one-off events source of the linktree adapter; a
// discovered source keeps its path and a 0-100 score (a club's only) and may
// wait for its match (match_review). The down migration drops the Linktree
// pages, turns a waiting match into an admin's pause and drops the columns;
// the up one brings them back.
func TestSchema_IngestSocialDiscovery(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	owner := testutil.OwnerConn(t, w.d)
	uni, _ := w.university()
	club := w.club(uni)
	const page = `INSERT INTO ingest_sources (id, kind, adapter, url, host, label, university_id, club_org_id,
		interval_seconds, enabled) VALUES ($1, 'events', 'linktree', $2, 'linktr.ee', 'Linktree', $3, $4, $5, false)`
	const social = `INSERT INTO ingest_sources (id, kind, adapter, url, host, label, university_id, club_org_id,
		interval_seconds, enabled, paused_reason, handle, found_via, club_match_score) VALUES ($1, 'social', 'instagram_public',
		$2, 'www.instagram.com', 'Hesap', $3, $4, 21600, false, $5, $6, $7, $8)`
	const scored = `INSERT INTO ingest_sources (id, kind, adapter, url, host, label, university_id, club_org_id,
		interval_seconds, enabled, club_match_score) VALUES ($1, 'events', 'htmlpage', $2, 'p.example.org', 'Sayfa', $3, $4,
		86400, false, $5)`
	tree := func() string { return "https://linktr.ee/kulup" + w.n() }
	h := func() string { return "kulup_" + w.n() }
	ig := func(handle string) string { return "https://www.instagram.com/" + handle + "/" }
	waiting := h()
	expectOK(t, w.d.Pool, []p1aCase{
		{name: "a club's Linktree page", sql: page, args: []any{uuid.NewV7(), tree(), uni, club, 0}},
		{name: "an account waiting for its match", sql: social, args: []any{uuid.NewV7(), ig(waiting), uni, club, "match_review", waiting, "club_site", 60}},
		{name: "an imported account", sql: social, args: []any{uuid.NewV7(), ig("x" + h()), uni, club, nil, "x" + h(), "import", 0}},
	})
	chk := db.CodeCheckViolation
	other := h()
	expectFail(t, w.d.Pool, []p1aCase{
		{name: "a Linktree read again", sql: page, args: []any{uuid.NewV7(), tree(), uni, club, 86400},
			state: chk, constraint: "ingest_sources_linktree_chk"},
		{name: "a Linktree of no club", sql: page, args: []any{uuid.NewV7(), tree(), uni, nil, 0},
			state: chk, constraint: "ingest_sources_linktree_chk"},
		{name: "an unknown path", sql: social, args: []any{uuid.NewV7(), ig(other), uni, club, nil, other, "rumour", 10},
			state: chk, constraint: "ingest_sources_found_via_chk"},
		{name: "a score over 100", sql: social, args: []any{uuid.NewV7(), ig(other), uni, club, nil, other, "import", 101},
			state: chk, constraint: "ingest_sources_club_match_score_chk"},
		{name: "a score of no club", sql: scored, args: []any{uuid.NewV7(), "https://p" + w.n() + ".example.org/", uni, nil, 10},
			state: chk, constraint: "ingest_sources_club_match_score_club_chk"},
	})

	if _, err := owner.Exec(t.Context(), mustRead(t, "000213_ingest_social_discovery.down.sql")); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM ingest_sources WHERE adapter = 'linktree'`); n != 0 {
		t.Fatalf("linktree pages after down = %d", n)
	}
	if n := w.count(`SELECT count(*) FROM ingest_sources WHERE handle = '` + waiting + `' AND paused_reason = 'admin'`); n != 1 {
		t.Fatalf("the waiting account after down = %d, want paused by admin", n)
	}
	if _, err := owner.Exec(t.Context(), mustRead(t, "000213_ingest_social_discovery.up.sql")); err != nil {
		t.Fatal(err)
	}
	expectOK(t, w.d.Pool, []p1aCase{{name: "a Linktree after up", sql: page, args: []any{uuid.NewV7(), tree(), uni, club, 0}}})
}
