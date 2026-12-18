//go:build integration

package migrations_test

import (
	"testing"
	"uuid"

	"koro/internal/platform/db"
	"koro/internal/platform/testutil"
)

// TestSchema_ImportedEventPostOwner (BE-260, migration 000208): the key of the
// account a shared post belongs to, on the event and beside its poster.
//   - both are 32 bytes or nothing, each without the other;
//   - the down migration keeps the events, the up one finds them without a key.
func TestSchema_ImportedEventPostOwner(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	uni, _ := w.university()
	const event = `INSERT INTO imported_events (id, owner_key, image_owner_key, university_id, title, starts_at, source_url, evidence,
		confidence, fingerprint, expires_at, last_seen_at) VALUES ($1, $2, $3, $4, 'Atölye', now() + interval '1 day',
		'https://e.example.org/1', 'Atölye 1 Ocak', 0.9, $5, now() + interval '9 days', now())`
	row := func(owner, image []byte) []any { return []any{uuid.NewV7(), owner, image, uni, bytes32(w.n())} }
	check := func(t *testing.T) {
		t.Helper()
		key := bytes32("owner")
		expectOK(t, w.d.Pool, []p1aCase{
			{name: "the source's own post", sql: event, args: row(nil, nil)},
			{name: "another account's post", sql: event, args: row(key, nil)},
			{name: "another account's poster", sql: event, args: row(nil, key)},
		})
		expectFail(t, w.d.Pool, []p1aCase{
			{name: "a name as the owner", sql: event, args: row([]byte("ortak_kulup"), nil),
				state: db.CodeCheckViolation, constraint: "imported_events_owner_key_chk"},
			{name: "a name as the poster's owner", sql: event, args: row(nil, []byte("ortak_kulup")),
				state: db.CodeCheckViolation, constraint: "imported_events_image_owner_key_chk"},
		})
	}
	check(t)

	events := w.count(`SELECT count(*) FROM imported_events`)
	owner := testutil.OwnerConn(t, w.d)
	for _, file := range []string{"000208_imported_event_post_owner.down.sql", "000208_imported_event_post_owner.up.sql"} {
		if _, err := owner.Exec(t.Context(), mustRead(t, file)); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
	}
	if n := w.count(`SELECT count(*) FROM imported_events WHERE owner_key IS NULL AND image_owner_key IS NULL`); n != events {
		t.Fatalf("down and up: %d events without a key, want all %d", n, events)
	}
	check(t)
}
