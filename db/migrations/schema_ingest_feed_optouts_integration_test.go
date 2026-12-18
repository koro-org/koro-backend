//go:build integration

package migrations_test

import (
	"testing"

	"koro/internal/platform/db"
	"koro/internal/platform/testutil"
)

// TestSchema_IngestFeedOptouts (BE-225, migration 000200): the owner of a
// feed (YouTube, Luma, Meetup) can opt out; the down migration drops those
// opt-outs and keeps the social ones, the up one brings the platforms back.
func TestSchema_IngestFeedOptouts(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	owner := testutil.OwnerConn(t, w.d)
	const optout = `INSERT INTO ingest_social_optouts (platform, handle) VALUES ($1, $2)`
	const name = "ingest_social_optouts_platform_chk"
	feeds := func(handle string) []p1aCase {
		var out []p1aCase
		for _, p := range []string{"youtube", "luma", "meetup"} {
			out = append(out, p1aCase{name: p, sql: optout, args: []any{p, handle}})
		}
		return out
	}
	expectOK(t, w.d.Pool, append(feeds("ornek"), p1aCase{name: "instagram", sql: optout, args: []any{"instagram", "ornek"}}))
	expectFail(t, w.d.Pool, []p1aCase{{name: "another platform", sql: optout, args: []any{"kommunity", "ornek"},
		state: db.CodeCheckViolation, constraint: name}})

	if _, err := owner.Exec(t.Context(), mustRead(t, "000200_ingest_feed_optouts.down.sql")); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM ingest_social_optouts`); n != 1 {
		t.Fatalf("opt-outs after down = %d, want the social one", n)
	}
	expectFail(t, w.d.Pool, []p1aCase{{name: "a feed after down", sql: optout, args: []any{"luma", "ornek"},
		state: db.CodeCheckViolation, constraint: name}})
	if _, err := owner.Exec(t.Context(), mustRead(t, "000200_ingest_feed_optouts.up.sql")); err != nil {
		t.Fatal(err)
	}
	expectOK(t, w.d.Pool, feeds("ornek2"))
}
