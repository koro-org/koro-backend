//go:build integration

package migrations_test

import (
	"testing"
	"uuid"

	"koro/internal/platform/db"
	"koro/internal/platform/testutil"
)

// TestSchema_Pipeline (BE-286, migration 000222): a company's follow-up
// records, their notes and history. The counterpart is a club or university
// and the owner a company (composite FKs); one record per event and one
// club-level record per counterpart; every state has its complete CHECK
// (06 H-37); a deleted event leaves the record with its snapshot; notes and
// history go with the record; app_rw may not edit a note nor a history row
// but its user references (the KVKK erasure); updated_at moves only with an
// editable column. The down migration drops the tables and the policies.
func TestSchema_Pipeline(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	check := func(t *testing.T) {
		t.Helper()
		uni, uniOrg := w.university()
		club, company, other, by := w.club(uni), w.org("company"), w.org("company"), w.user()
		event := w.event(club, by, nil)
		item, clubLevel, gone := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
		const ins = `INSERT INTO pipeline_items (id, org_id, host_org_id, host_org_kind, event_id, event_title_snapshot, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`
		expectOK(t, w.d.Pool, []p1aCase{
			{name: "an event's record", sql: ins, args: []any{item, company, club, "club", event, "Kariyer Günü", by}},
			{name: "another company's record of the event", sql: ins, args: []any{uuid.NewV7(), other, club, "club", event, "Kariyer Günü", by}},
			{name: "a club-level record", sql: ins, args: []any{clubLevel, company, club, "club", nil, nil, by}},
			{name: "a deleted event's record next to it", sql: ins, args: []any{gone, company, club, "club", nil, "Silinen", by}},
			{name: "a university's record", sql: ins, args: []any{uuid.NewV7(), company, uniOrg, "university", nil, nil, nil}},
			{name: "won", sql: `UPDATE pipeline_items SET stage = 'won', closed_at = now() WHERE id = $1`, args: []any{clubLevel}},
			{name: "lost with a reason", sql: `UPDATE pipeline_items SET stage = 'lost', lost_reason = 'timing' WHERE id = $1`, args: []any{clubLevel}},
			{name: "a note", sql: `INSERT INTO pipeline_notes (item_id, org_id, author_user_id, kind, body, occurred_on)
				VALUES ($1, $2, $3, 'call', 'Görüştük', current_date)`, args: []any{item, company, by}},
			{name: "a history row", sql: `INSERT INTO pipeline_activities (item_id, org_id, actor_user_id, kind, to_value, ref_id)
				VALUES ($1, $2, $3, 'assigned', NULL, $3)`, args: []any{item, company, by}},
			{name: "the erasure clears the references", sql: `UPDATE pipeline_activities SET actor_user_id = NULL, ref_id = NULL WHERE item_id = $1`,
				args: []any{item}},
		})
		chk, fk, uq := db.CodeCheckViolation, db.CodeForeignKeyViolation, db.CodeUniqueViolation
		expectFail(t, w.d.Pool, []p1aCase{
			{name: "second record of the event", sql: ins, args: []any{uuid.NewV7(), company, club, "club", event, "x", by}, state: uq,
				constraint: "pipeline_items_event_uq"},
			{name: "second club-level record", sql: ins, args: []any{uuid.NewV7(), company, club, "club", nil, nil, by}, state: uq,
				constraint: "pipeline_items_host_uq"},
			{name: "a club's record", sql: ins, args: []any{uuid.NewV7(), club, uniOrg, "university", nil, nil, by}, state: fk,
				constraint: "pipeline_items_org_id_org_kind_fkey"},
			{name: "a company as counterpart", sql: ins, args: []any{uuid.NewV7(), company, other, "club", nil, nil, by}, state: fk,
				constraint: "pipeline_items_host_org_id_host_org_kind_fkey"},
			{name: "a company kind of counterpart", sql: ins, args: []any{uuid.NewV7(), company, other, "company", nil, nil, by}, state: chk,
				constraint: "pipeline_items_host_org_kind_chk"},
			{name: "an event without its snapshot", sql: ins, args: []any{uuid.NewV7(), other, club, "club", w.event(club, by, nil), nil, by},
				state: chk, constraint: "pipeline_items_snapshot_chk"},
			{name: "won without closed_at", sql: `UPDATE pipeline_items SET stage = 'won' WHERE id = $1`, args: []any{item}, state: chk,
				constraint: "pipeline_items_closed_chk"},
			{name: "open with closed_at", sql: `UPDATE pipeline_items SET closed_at = now() WHERE id = $1`, args: []any{item}, state: chk,
				constraint: "pipeline_items_open_chk"},
			{name: "a reason off lost", sql: `UPDATE pipeline_items SET lost_reason = 'budget' WHERE id = $1`, args: []any{item}, state: chk,
				constraint: "pipeline_items_lost_reason_chk"},
			{name: "an unknown reason", sql: `UPDATE pipeline_items SET lost_reason = 'weather' WHERE id = $1`, args: []any{clubLevel}, state: chk,
				constraint: "pipeline_items_lost_reason_value_chk"},
			{name: "an unknown stage", sql: `UPDATE pipeline_items SET stage = 'maybe' WHERE id = $1`, args: []any{item}, state: chk,
				constraint: "pipeline_items_stage_chk"},
			{name: "an empty next step", sql: `UPDATE pipeline_items SET next_step = '' WHERE id = $1`, args: []any{item}, state: chk,
				constraint: "pipeline_items_next_step_chk"},
			{name: "a next step over 200", sql: `UPDATE pipeline_items SET next_step = repeat('a', 201) WHERE id = $1`, args: []any{item},
				state: chk, constraint: "pipeline_items_next_step_chk"},
			{name: "a note over 2000", sql: `INSERT INTO pipeline_notes (item_id, org_id, kind, body) VALUES ($1, $2, 'note', repeat('a', 2001))`,
				args: []any{item, company}, state: chk, constraint: "pipeline_notes_body_chk"},
			{name: "an unknown note kind", sql: `INSERT INTO pipeline_notes (item_id, org_id, kind, body) VALUES ($1, $2, 'sms', 'x')`,
				args: []any{item, company}, state: chk, constraint: "pipeline_notes_kind_chk"},
			{name: "a history value over 40", sql: `INSERT INTO pipeline_activities (item_id, org_id, kind, to_value) VALUES ($1, $2, 'created', repeat('a', 41))`,
				args: []any{item, company}, state: chk, constraint: "pipeline_activities_to_value_chk"},
			{name: "an unknown history kind", sql: `INSERT INTO pipeline_activities (item_id, org_id, kind) VALUES ($1, $2, 'commented')`,
				args: []any{item, company}, state: chk, constraint: "pipeline_activities_kind_chk"},
		})
		// app_rw: a note and a history row's codes never change.
		for _, sql := range []string{`UPDATE pipeline_notes SET body = 'x' WHERE item_id = $1`, `UPDATE pipeline_activities SET kind = 'created' WHERE item_id = $1`} {
			if _, err := w.d.Pool.Exec(t.Context(), sql, item); db.SQLState(err) != "42501" {
				t.Errorf("%s: %v, want insufficient_privilege", sql, err)
			}
		}
		// updated_at moves with an editable column only.
		var before, touched, edited string
		read := func(dst *string) {
			if err := w.d.Pool.QueryRow(t.Context(), `SELECT updated_at::text FROM pipeline_items WHERE id = $1`, item).Scan(dst); err != nil {
				t.Fatal(err)
			}
		}
		read(&before)
		w.exec(`UPDATE pipeline_items SET last_activity_at = now() + interval '1 hour' WHERE id = $1`, item)
		read(&touched)
		w.exec(`UPDATE pipeline_items SET next_step = 'Ara' WHERE id = $1`, item)
		read(&edited)
		if touched != before || edited == before {
			t.Errorf("updated_at: %s, after a touch %s, after an edit %s", before, touched, edited)
		}
		// A deleted event (only a draft may go: events_draft_delete_only) leaves the record and its
		// snapshot; the record takes its notes and history.
		draft, drafted := w.event(club, by, map[string]string{"status": "'draft'", "published_at": "NULL"}), uuid.NewV7()
		w.exec(ins, drafted, company, club, "club", draft, "Taslak", by)
		w.exec(`DELETE FROM events WHERE id = $1`, draft)
		if n := w.count(`SELECT count(*) FROM pipeline_items WHERE id = $1 AND event_id IS NULL AND event_title_snapshot = 'Taslak'`, drafted); n != 1 {
			t.Errorf("the event's deletion: %d records keep the snapshot", n)
		}
		w.exec(`DELETE FROM pipeline_items WHERE id = $1`, item)
		if n := w.count(`SELECT (SELECT count(*) FROM pipeline_notes WHERE item_id = $1) + (SELECT count(*) FROM pipeline_activities WHERE item_id = $1)`, item); n != 0 {
			t.Errorf("%d notes and history rows outlived their record", n)
		}
	}
	check(t)
	if n := w.count(`SELECT count(*) FROM retention_policies WHERE code IN ('pipeline_item_closed', 'pipeline_item_stale')
		AND owner_module = 'pipeline' AND target = 'pipeline_items' AND retention = interval '24 months' AND method = 'hard_delete'
		AND NOT legal_approved`); n != 2 {
		t.Fatalf("retention policies = %d, want 2", n)
	}

	owner := testutil.OwnerConn(t, w.d)
	if _, err := owner.Exec(t.Context(), mustRead(t, "000222_create_pipeline.down.sql")); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM pg_tables WHERE schemaname = 'public' AND tablename LIKE 'pipeline\_%'`); n != 0 {
		t.Fatalf("%d pipeline tables after the down migration", n)
	}
	if n := w.count(`SELECT count(*) FROM retention_policies WHERE code LIKE 'pipeline\_%'`); n != 0 {
		t.Fatalf("%d pipeline policies after the down migration", n)
	}
	if _, err := owner.Exec(t.Context(), mustRead(t, "000222_create_pipeline.up.sql")); err != nil {
		t.Fatal(err)
	}
	check(t)
}
