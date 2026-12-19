//go:build integration

package migrations_test

import (
	"testing"
	"uuid"

	"koro/internal/platform/db"
	"koro/internal/platform/testutil"
)

// TestSchema_IngestXFacebook (BE-224, migration 000218): a Facebook page has two
// social sources, its posts and its hosted events, under one account name; a
// social source keeps its account's numeric ID, no other source does. The down
// migration drops the event pages and the IDs; the up one brings them back.
func TestSchema_IngestXFacebook(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	owner := testutil.OwnerConn(t, w.d)
	uni, _ := w.university()
	club := w.club(uni)
	const social = `INSERT INTO ingest_sources (id, kind, adapter, url, host, label, university_id, club_org_id,
		interval_seconds, enabled, handle, platform_account_id) VALUES ($1, $2, $3, $4, 'www.example.org', 'Hesap', $5, $6, 72000,
		false, $7, $8)`
	page, x := "kulup"+w.n(), "kulup_"+w.n()
	url := func(tail string) string { return "https://www.example.org/" + tail }
	expectOK(t, w.d.Pool, []p1aCase{
		{name: "a page's posts", sql: social, args: []any{uuid.NewV7(), "social", "facebook_public", url(page), uni, club, page, nil}},
		{name: "a page's events", sql: social, args: []any{uuid.NewV7(), "social", "facebook_events", url(page + "/e"), uni, club, page, nil}},
		{name: "an X account with its ID", sql: social, args: []any{uuid.NewV7(), "social", "x_public", url(x), uni, club, x, "1234567890123456789"}},
	})
	chk := db.CodeCheckViolation
	expectFail(t, w.d.Pool, []p1aCase{
		{name: "an ID that is no number", sql: social, args: []any{uuid.NewV7(), "social", "x_public", url("a" + x), uni, club, "a" + x, "@" + x},
			state: chk, constraint: "ingest_sources_platform_account_id_chk"},
		{name: "an ID of a web page", sql: social, args: []any{uuid.NewV7(), "events", "htmlpage", url("b" + x), uni, club, nil, "123"},
			state: chk, constraint: "ingest_sources_platform_account_social_chk"},
	})

	if _, err := owner.Exec(t.Context(), mustRead(t, "000218_ingest_x_facebook.down.sql")); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM ingest_sources WHERE handle = '` + page + `'`); n != 1 {
		t.Fatalf("sources of the page after down = %d, want its posts alone", n)
	}
	if _, err := owner.Exec(t.Context(), mustRead(t, "000218_ingest_x_facebook.up.sql")); err != nil {
		t.Fatal(err)
	}
	expectOK(t, w.d.Pool, []p1aCase{{name: "a page's events after up", sql: social,
		args: []any{uuid.NewV7(), "social", "facebook_events", url(page + "/e"), uni, club, page, nil}}})
}
