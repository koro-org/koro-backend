//go:build integration

package migrations_test

import (
	"strconv"
	"testing"
	"uuid"

	"koro/internal/platform/db"
	"koro/internal/platform/testutil"
)

// TestSchema_IngestSocial (BE-221, migration 000196): the social collection.
//   - a social source is a club's, names its account (lower case) on a
//     social adapter, one per adapter and account; other kinds carry no
//     handle, hint or cursor; optout pauses;
//   - a processed post: a known platform, a key, a 32-byte caption hash, a
//     known outcome; gone with its source;
//   - an event's other source: gone with the event or the source;
//   - an opt-out once per platform and account;
//   - an event may wait as a possible copy (review_reasons, BE-233);
//   - app_rw may not update an opt-out; the down migration drops it all
//     (a possible copy keeps waiting), the up one brings it back.
func TestSchema_IngestSocial(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	check := func(t *testing.T) {
		t.Helper()
		uni, _ := w.university()
		club := w.club(uni)
		const source = `INSERT INTO ingest_sources (id, kind, adapter, url, host, label, university_id, club_org_id,
			interval_seconds, enabled, paused_reason, handle, provider_hint) VALUES ($1, $2, $3, $4, $5, 'Hesap', $6, $7, 21600,
			false, $8, $9, $10)`
		h := func() string { return "kulup_" + w.n() }
		ig := func(handle string) string { return "https://www.instagram.com/" + handle + "/" }
		sid, taken := uuid.NewV7(), h()
		expectOK(t, w.d.Pool, []p1aCase{
			{name: "a club's account", sql: source, args: []any{sid, "social", "instagram_public", ig(taken), "www.instagram.com", uni, club, nil, taken, "apify"}},
			{name: "an opted-out account", sql: source, args: []any{uuid.NewV7(), "social", "x_public", "https://x.com/" + taken, "x.com", uni, club, "optout", taken, nil}},
		})
		chk := db.CodeCheckViolation
		other := h()
		expectFail(t, w.d.Pool, []p1aCase{
			{name: "the account twice", sql: source, args: []any{uuid.NewV7(), "social", "instagram_public", "https://instagram.com/" + taken + "/", "instagram.com", uni, club, nil, taken, nil},
				state: db.CodeUniqueViolation, constraint: "ingest_sources_handle_uq"},
			{name: "no handle", sql: source, args: []any{uuid.NewV7(), "social", "instagram_public", ig(other), "www.instagram.com", uni, club, nil, nil, nil},
				state: chk, constraint: "ingest_sources_social_handle_chk"},
			{name: "an upper-case handle", sql: source, args: []any{uuid.NewV7(), "social", "instagram_public", ig(other), "www.instagram.com", uni, club, nil, "Kulup", nil},
				state: chk, constraint: "ingest_sources_handle_chk"},
			{name: "not a club's", sql: source, args: []any{uuid.NewV7(), "social", "instagram_public", ig(other), "www.instagram.com", uni, nil, nil, other, nil},
				state: chk, constraint: "ingest_sources_social_club_chk"},
			{name: "a page adapter", sql: source, args: []any{uuid.NewV7(), "social", "htmlpage", ig(other), "www.instagram.com", uni, club, nil, other, nil},
				state: chk, constraint: "ingest_sources_social_adapter_chk"},
			{name: "a page with a handle", sql: source, args: []any{uuid.NewV7(), "events", "htmlpage", "https://p" + w.n() + ".example.org/", "p.example.org", uni, club, nil, other, nil},
				state: chk, constraint: "ingest_sources_social_only_chk"},
			{name: "a bad hint", sql: source, args: []any{uuid.NewV7(), "social", "instagram_public", ig(other), "www.instagram.com", uni, club, nil, other, "Apify!"},
				state: chk, constraint: "ingest_sources_provider_hint_chk"},
		})

		const post = `INSERT INTO ingest_social_posts (platform, external_id, source_id, posted_at, caption_sha256, processed_at, outcome)
			VALUES ($1, $2, $3, now(), decode(repeat('ab', $4::int), 'hex'), now(), $5)`
		code := "C" + w.n()
		expectOK(t, w.d.Pool, []p1aCase{
			{name: "a post", sql: post, args: []any{"instagram", code, sid, 32, "imported"}},
			{name: "the same key on another platform", sql: post, args: []any{"x", code, sid, 32, "filtered"}},
		})
		expectFail(t, w.d.Pool, []p1aCase{
			{name: "a post twice", sql: post, args: []any{"instagram", code, sid, 32, "merged"},
				state: db.CodeUniqueViolation, constraint: "ingest_social_posts_pkey"},
			{name: "an unknown platform", sql: post, args: []any{"myspace", "C" + w.n(), sid, 32, "imported"},
				state: chk, constraint: "ingest_social_posts_platform_chk"},
			{name: "a path as a key", sql: post, args: []any{"instagram", "../p", sid, 32, "imported"},
				state: chk, constraint: "ingest_social_posts_external_id_chk"},
			{name: "a short hash", sql: post, args: []any{"instagram", "C" + w.n(), sid, 16, "imported"},
				state: chk, constraint: "ingest_social_posts_caption_sha256_chk"},
			{name: "an unknown outcome", sql: post, args: []any{"instagram", "C" + w.n(), sid, 32, "maybe"},
				state: chk, constraint: "ingest_social_posts_outcome_chk"},
		})

		ev := uuid.NewV7()
		w.exec(`INSERT INTO imported_events (id, university_id, club_org_id, title, starts_at, source_url, evidence, confidence,
			fingerprint, expires_at, last_seen_at) VALUES ($1, $2, $3, 'Atölye', now() + interval '1 day', 'https://e.example.org/1',
			'Atölye 1 Ocak', 0.9, decode(repeat('cd', 32), 'hex'), now() + interval '9 days', now())`, ev, uni, club)
		const seen = `INSERT INTO imported_event_sources (imported_event_id, source_id, url, seen_at) VALUES ($1, $2, $3, now())`
		expectOK(t, w.d.Pool, []p1aCase{{name: "another source", sql: seen, args: []any{ev, sid, "https://www.instagram.com/p/A1/"}}})
		expectFail(t, w.d.Pool, []p1aCase{{name: "a javascript link", sql: seen, args: []any{ev, uuid.NewV7(), "javascript:alert(1)"},
			state: chk, constraint: "imported_event_sources_url_chk"}})
		const waiting = `INSERT INTO imported_events (id, university_id, club_org_id, status, title, starts_at, source_url, evidence,
			confidence, fingerprint, expires_at, last_seen_at, review_reasons) VALUES ($1, $2, $3, 'pending_review', 'Atölye',
			now() + interval '1 day', 'https://e.example.org/2', 'Atölye 1 Ocak', 0.6, $4, now() + interval '9 days', now(), $5::text[])`
		expectOK(t, w.d.Pool, []p1aCase{{name: "a possible copy", sql: waiting,
			args: []any{uuid.NewV7(), uni, club, bytes32(w.n()), []string{"low_confidence", "person_in_title", "possible_duplicate"}}}})
		expectFail(t, w.d.Pool, []p1aCase{{name: "an unknown review reason", sql: waiting,
			args: []any{uuid.NewV7(), uni, club, bytes32(w.n()), []string{"possible_copy"}}, state: chk,
			constraint: "imported_events_review_reasons_chk"}})
		w.exec(`DELETE FROM imported_events WHERE id = $1`, ev)
		if n := w.count(`SELECT count(*) FROM imported_event_sources WHERE imported_event_id = $1`, ev); n != 0 {
			t.Fatal("the event's other sources outlived it")
		}
		w.exec(`DELETE FROM ingest_sources WHERE id = $1`, sid)
		if n := w.count(`SELECT count(*) FROM ingest_social_posts WHERE source_id = $1`, sid); n != 0 {
			t.Fatal("the source's posts outlived it")
		}

		const optout = `INSERT INTO ingest_social_optouts (platform, handle) VALUES ($1, $2)`
		gone := h()
		expectOK(t, w.d.Pool, []p1aCase{{name: "an opt-out", sql: optout, args: []any{"instagram", gone}}})
		expectFail(t, w.d.Pool, []p1aCase{
			{name: "an opt-out twice", sql: optout, args: []any{"instagram", gone}, state: db.CodeUniqueViolation, constraint: "ingest_social_optouts_pkey"},
			{name: "an upper-case handle", sql: optout, args: []any{"instagram", "Gone"}, state: chk, constraint: "ingest_social_optouts_handle_chk"},
		})
		for priv, want := range map[string]bool{"SELECT": true, "INSERT": true, "UPDATE": false, "DELETE": true} {
			if got := queryString(t, w.d, `SELECT has_table_privilege('app_rw', 'ingest_social_optouts', $1)::text`, priv); got != strconv.FormatBool(want) {
				t.Errorf("app_rw %s on ingest_social_optouts = %s, want %v", priv, got, want)
			}
		}
	}
	check(t)

	// A possible copy alone keeps waiting after the down migration.
	uni, _ := w.university()
	copyID := uuid.NewV7()
	w.exec(`INSERT INTO imported_events (id, university_id, status, title, starts_at, source_url, evidence, confidence,
		fingerprint, expires_at, last_seen_at, review_reasons) VALUES ($1, $2, 'pending_review', 'Atölye',
		now() + interval '1 day', 'https://e.example.org/3', 'Atölye 1 Ocak', 0.9, $3, now() + interval '9 days', now(),
		ARRAY['possible_duplicate'])`, copyID, uni, bytes32(w.n()))
	owner := testutil.OwnerConn(t, w.d)
	if _, err := owner.Exec(t.Context(), mustRead(t, "000196_ingest_social.down.sql")); err != nil {
		t.Fatal(err)
	}
	if got := queryString(t, w.d, `SELECT status || ' ' || review_reasons::text FROM imported_events WHERE id = $1`,
		copyID); got != "pending_review {low_confidence}" {
		t.Fatalf("a possible copy after down = %s", got)
	}
	if n := w.count(`SELECT count(*) FROM information_schema.tables WHERE table_name IN
		('ingest_social_posts','imported_event_sources','ingest_social_optouts')`); n != 0 {
		t.Fatal("down kept the social tables")
	}
	if _, err := owner.Exec(t.Context(), mustRead(t, "000196_ingest_social.up.sql")); err != nil {
		t.Fatal(err)
	}
	check(t)
}
