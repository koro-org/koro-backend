//go:build integration

package migrations_test

import (
	"testing"
	"uuid"

	"koro/internal/platform/db"
	"koro/internal/platform/testutil"
)

// TestSchema_IngestEventRecords (BE-250, migration 000203): what each source
// last said of an event.
//   - a record per kind and key, its facts bounded as the event's; gone with
//     the event and with the source;
//   - an event may be hidden by its source and wait because it changed;
//   - the down migration makes neither public, the up one brings it all back.
func TestSchema_IngestEventRecords(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	uni, _ := w.university()
	const event = `INSERT INTO imported_events (id, university_id, status, hidden_reason, review_reasons, title, starts_at,
		source_url, evidence, confidence, fingerprint, expires_at, last_seen_at) VALUES ($1, $2, $3, $4, $5::text[], 'Atölye',
		now() + interval '1 day', 'https://e.example.org/1', 'Atölye 1 Ocak', 0.9, $6, now() + interval '9 days', now())`
	source := func() uuid.UUID {
		t.Helper()
		id := uuid.NewV7()
		w.exec(`INSERT INTO ingest_sources (id, kind, adapter, url, host, label, university_id, interval_seconds)
			VALUES ($1, 'events', 'rss', $2, 'k.example.org', 'Takvim', $3, 21600)`, id, "https://k"+w.n()+".example.org/", uni)
		return id
	}
	const record = `INSERT INTO imported_event_records (record_key, kind, source_id, imported_event_id, group_key, title, starts_at,
		location_text, seen_at) VALUES ($1, $2, $3, $4, $5, $6, now(), $7, now())`
	chk := db.CodeCheckViolation
	check := func(t *testing.T) {
		t.Helper()
		src, public, hidden, waiting := source(), uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
		key := bytes32(w.n())
		expectOK(t, w.d.Pool, []p1aCase{
			{name: "a public event", sql: event, args: []any{public, uni, "imported", nil, []string{}, bytes32(w.n())}},
			{name: "one its source withdrew", sql: event, args: []any{hidden, uni, "hidden", "source_withdrawn", []string{}, bytes32(w.n())}},
			{name: "one its source changed", sql: event, args: []any{waiting, uni, "pending_review", nil, []string{"source_changed"}, bytes32(w.n())}},
			{name: "a record", sql: record, args: []any{key, "record", src, public, bytes32(w.n()), "Atölye", "A Salonu"}},
			{name: "a former fingerprint of the same bytes", sql: record, args: []any{key, "former", src, hidden, nil, "Atölye", nil}},
		})
		expectFail(t, w.d.Pool, []p1aCase{
			{name: "a record twice", sql: record, args: []any{key, "record", src, hidden, nil, "Atölye", nil},
				state: db.CodeUniqueViolation, constraint: "imported_event_records_pkey"},
			{name: "a short key", sql: record, args: []any{make([]byte, 16), "record", src, public, nil, "Atölye", nil},
				state: chk, constraint: "imported_event_records_record_key_chk"},
			{name: "an unknown kind", sql: record, args: []any{bytes32(w.n()), "other", src, public, nil, "Atölye", nil},
				state: chk, constraint: "imported_event_records_kind_chk"},
			{name: "a short series key", sql: record, args: []any{bytes32(w.n()), "record", src, public, make([]byte, 16), "Atölye", nil},
				state: chk, constraint: "imported_event_records_group_key_chk"},
			{name: "a short title", sql: record, args: []any{bytes32(w.n()), "record", src, public, nil, "A", nil},
				state: chk, constraint: "imported_event_records_title_chk"},
			{name: "an empty place", sql: record, args: []any{bytes32(w.n()), "record", src, public, nil, "Atölye", ""},
				state: chk, constraint: "imported_event_records_location_text_chk"},
			{name: "no such event", sql: record, args: []any{bytes32(w.n()), "record", src, uuid.NewV7(), nil, "Atölye", nil},
				state: db.CodeForeignKeyViolation, constraint: "imported_event_records_imported_event_id_fkey"},
		})
		w.exec(`DELETE FROM imported_events WHERE id = $1`, public)
		if n := w.count(`SELECT count(*) FROM imported_event_records WHERE imported_event_id = $1`, public); n != 0 {
			t.Fatal("the event's records outlived it")
		}
		w.exec(`DELETE FROM ingest_sources WHERE id = $1`, src)
		if n := w.count(`SELECT count(*) FROM imported_event_records WHERE source_id = $1`, src); n != 0 {
			t.Fatal("the source's records outlived it")
		}
	}
	check(t)

	owner := testutil.OwnerConn(t, w.d)
	if _, err := owner.Exec(t.Context(), mustRead(t, "000203_ingest_event_records.down.sql")); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM imported_events WHERE status = 'imported'`); n != 0 {
		t.Fatalf("down made %d events public", n)
	}
	if got := queryString(t, w.d, `SELECT string_agg(coalesce(hidden_reason, review_reasons::text), ' ' ORDER BY status)
		FROM imported_events WHERE university_id = $1`, uni); got != "admin {low_confidence}" {
		t.Fatalf("after down = %s", got)
	}
	if _, err := owner.Exec(t.Context(), mustRead(t, "000203_ingest_event_records.up.sql")); err != nil {
		t.Fatal(err)
	}
	check(t)
}
