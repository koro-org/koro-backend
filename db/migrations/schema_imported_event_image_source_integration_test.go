//go:build integration

package migrations_test

import (
	"testing"
	"uuid"

	"koro/internal/platform/db"
	"koro/internal/platform/testutil"
)

// TestSchema_ImportedEventImageSource (BE-257, migration 000207): the source a
// poster was copied from.
//   - it exists, and need not be the event's; deleting it, or the event's own,
//     keeps the event and the poster; deleting the file keeps the event;
//   - the down migration keeps the posters, the up one finds them of an
//     unknown source.
func TestSchema_ImportedEventImageSource(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	uni, _ := w.university()
	source := func() uuid.UUID {
		t.Helper()
		id := uuid.NewV7()
		w.exec(`INSERT INTO ingest_sources (id, kind, adapter, url, host, label, university_id, interval_seconds)
			VALUES ($1, 'events', 'rss', $2, 'k.example.org', 'Takvim', $3, 21600)`, id, "https://k"+w.n()+".example.org/", uni)
		return id
	}
	const event = `INSERT INTO imported_events (id, source_id, image_file_id, image_source_id, university_id, title, starts_at,
		source_url, evidence, confidence, fingerprint, expires_at, last_seen_at) VALUES ($1, $2, $3, $4, $5, 'Atölye',
		now() + interval '1 day', 'https://e.example.org/1', 'Atölye 1 Ocak', 0.9, $6, now() + interval '9 days', now())`
	const state = `SELECT concat_ws(' ', 'event', 'of ' || source_id, 'poster ' || image_file_id, 'from ' || image_source_id)
		FROM imported_events WHERE id = $1`
	check := func(t *testing.T) uuid.UUID {
		t.Helper()
		site, account, file, id := source(), source(), w.file("ingest_poster"), uuid.NewV7()
		expectOK(t, w.d.Pool, []p1aCase{{name: "another source's poster", sql: event,
			args: []any{id, site, file, account, uni, bytes32(w.n())}}})
		expectFail(t, w.d.Pool, []p1aCase{{name: "a poster of no source", sql: event,
			args:  []any{uuid.NewV7(), site, file, uuid.NewV7(), uni, bytes32(w.n())},
			state: db.CodeForeignKeyViolation, constraint: "imported_events_image_source_id_fkey"}})
		for _, step := range []struct {
			sql  string
			id   uuid.UUID
			want string
		}{
			{`DELETE FROM ingest_sources WHERE id = $1`, site, "event poster " + file.String() + " from " + account.String()},
			{`DELETE FROM files WHERE id = $1`, file, "event from " + account.String()},
			{`DELETE FROM ingest_sources WHERE id = $1`, account, "event"},
		} {
			w.exec(step.sql, step.id)
			if got := queryString(t, w.d, state, id); got != step.want {
				t.Fatalf("after %s: %s, want %s", step.sql, got, step.want)
			}
		}
		kept := uuid.NewV7()
		w.exec(event, kept, nil, w.file("ingest_poster"), source(), uni, bytes32(w.n()))
		return kept
	}
	kept := check(t)

	owner := testutil.OwnerConn(t, w.d)
	if _, err := owner.Exec(t.Context(), mustRead(t, "000207_imported_event_image_source.down.sql")); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(t.Context(), mustRead(t, "000207_imported_event_image_source.up.sql")); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM imported_events WHERE id = $1 AND image_file_id IS NOT NULL AND image_source_id IS NULL`, kept); n != 1 {
		t.Fatal("down and up: the poster is gone, or its source is known")
	}
	check(t)
}
