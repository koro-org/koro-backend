//go:build integration

package migrations_test

import (
	"testing"
	"uuid"

	"koro/internal/platform/db"
	"koro/internal/platform/testutil"
)

// TestSchema_ClubInquiries (BE-289, migration 000223): a company's inquiries
// to clubs and universities and their messages. The sender is a company,
// the host a club or university (composite FKs); one open inquiry per
// event and one per host without an event, the closed ones out of the way;
// every status has its complete CHECK (06 H-37); a deleted event leaves
// the inquiry with its snapshot; the messages go with their inquiry; app_rw
// may not edit a message but its sender (the KVKK erasure). The down
// migration drops the tables and the policy.
func TestSchema_ClubInquiries(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	check := func(t *testing.T) {
		t.Helper()
		uni, uniOrg := w.university()
		club, company, other, by := w.club(uni), w.org("company"), w.org("company"), w.user()
		event := w.event(club, by, nil)
		byEvent, byHost, gone := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
		const ins = `INSERT INTO club_inquiries (id, org_id, host_org_id, host_org_kind, event_id, event_title_snapshot, topic, subject,
			sender_user_id, expires_at, last_activity_at) VALUES ($1, $2, $3, $4, $5, $6, 'booth', 'Stant', $7, now() + interval '30 days', now())`
		const msg = `INSERT INTO club_inquiry_messages (inquiry_id, sender_side, sender_user_id, body) VALUES ($1, $2, $3, $4)`
		expectOK(t, w.d.Pool, []p1aCase{
			{name: "about an event", sql: ins, args: []any{byEvent, company, club, "club", event, "Kariyer Günü", by}},
			{name: "another company about the event", sql: ins, args: []any{uuid.NewV7(), other, club, "club", event, "Kariyer Günü", by}},
			{name: "to the club itself", sql: ins, args: []any{byHost, company, club, "club", nil, nil, by}},
			{name: "a deleted event's next to it", sql: ins, args: []any{gone, company, club, "club", nil, "Silinen", by}},
			{name: "to a university", sql: ins, args: []any{uuid.NewV7(), company, uniOrg, "university", nil, nil, nil}},
			{name: "seen", sql: `UPDATE club_inquiries SET status = 'seen' WHERE id = $1`, args: []any{byHost}},
			{name: "declined", sql: `UPDATE club_inquiries SET status = 'declined', responded_by_user_id = $2, responded_at = now(), closed_at = now()
				WHERE id = $1`, args: []any{byHost, by}},
			{name: "a new one after the decline", sql: ins, args: []any{uuid.NewV7(), company, club, "club", nil, nil, by}},
			{name: "accepted by an erased account", sql: `UPDATE club_inquiries SET status = 'accepted', responded_at = now() WHERE id = $1`, args: []any{byEvent}},
			{name: "a message", sql: msg, args: []any{byEvent, "host", by, "Merhaba"}},
			{name: "the erasure clears the sender", sql: `UPDATE club_inquiry_messages SET sender_user_id = NULL WHERE inquiry_id = $1`, args: []any{byEvent}},
		})
		chk, fk, uq := db.CodeCheckViolation, db.CodeForeignKeyViolation, db.CodeUniqueViolation
		expectFail(t, w.d.Pool, []p1aCase{
			{name: "a second about the event, next to an accepted one", sql: ins, args: []any{uuid.NewV7(), company, club, "club", event, "x", by},
				state: uq, constraint: "club_inquiries_open_event_uq"},
			{name: "a second to the club", sql: ins, args: []any{uuid.NewV7(), company, club, "club", nil, nil, by}, state: uq,
				constraint: "club_inquiries_open_host_uq"},
			{name: "a club's inquiry", sql: ins, args: []any{uuid.NewV7(), club, uniOrg, "university", nil, nil, by}, state: fk,
				constraint: "club_inquiries_org_id_org_kind_fkey"},
			{name: "a company as host", sql: ins, args: []any{uuid.NewV7(), company, other, "club", nil, nil, by}, state: fk,
				constraint: "club_inquiries_host_org_id_host_org_kind_fkey"},
			{name: "a company kind of host", sql: ins, args: []any{uuid.NewV7(), company, other, "company", nil, nil, by}, state: chk,
				constraint: "club_inquiries_host_org_kind_chk"},
			{name: "an event without its snapshot", sql: ins, args: []any{uuid.NewV7(), other, club, "club", w.event(club, by, nil), nil, by},
				state: chk, constraint: "club_inquiries_snapshot_chk"},
			{name: "waiting with an answer", sql: `UPDATE club_inquiries SET responded_at = now() WHERE id = $1`, args: []any{gone}, state: chk,
				constraint: "club_inquiries_waiting_chk"},
			{name: "accepted without its time", sql: `UPDATE club_inquiries SET status = 'accepted' WHERE id = $1`, args: []any{gone}, state: chk,
				constraint: "club_inquiries_accepted_chk"},
			{name: "accepted and closed", sql: `UPDATE club_inquiries SET closed_at = now() WHERE id = $1`, args: []any{byEvent}, state: chk,
				constraint: "club_inquiries_accepted_chk"},
			{name: "declined but open", sql: `UPDATE club_inquiries SET status = 'declined', responded_at = now() WHERE id = $1`, args: []any{gone},
				state: chk, constraint: "club_inquiries_declined_chk"},
			{name: "expired but open", sql: `UPDATE club_inquiries SET status = 'expired' WHERE id = $1`, args: []any{gone}, state: chk,
				constraint: "club_inquiries_ended_chk"},
			{name: "withdrawn with an answer", sql: `UPDATE club_inquiries SET status = 'withdrawn', closed_at = now(), responded_at = now() WHERE id = $1`,
				args: []any{gone}, state: chk, constraint: "club_inquiries_ended_chk"},
			{name: "an unknown status", sql: `UPDATE club_inquiries SET status = 'maybe' WHERE id = $1`, args: []any{gone}, state: chk,
				constraint: "club_inquiries_status_chk"},
			{name: "an unknown topic", sql: `UPDATE club_inquiries SET topic = 'chat' WHERE id = $1`, args: []any{gone}, state: chk,
				constraint: "club_inquiries_topic_chk"},
			{name: "a short subject", sql: `UPDATE club_inquiries SET subject = 'ab' WHERE id = $1`, args: []any{gone}, state: chk,
				constraint: "club_inquiries_subject_chk"},
			{name: "a negative count", sql: `UPDATE club_inquiries SET host_unread = -1 WHERE id = $1`, args: []any{gone}, state: chk,
				constraint: "club_inquiries_host_unread_chk"},
			{name: "a message of an unknown side", sql: msg, args: []any{byEvent, "student", by, "x"}, state: chk,
				constraint: "club_inquiry_messages_sender_side_chk"},
			{name: "an empty message", sql: msg, args: []any{byEvent, "host", by, ""}, state: chk, constraint: "club_inquiry_messages_body_chk"},
			{name: "a message of no inquiry", sql: msg, args: []any{uuid.NewV7(), "host", by, "x"}, state: fk,
				constraint: "club_inquiry_messages_inquiry_id_fkey"},
		})
		// app_rw: a message never changes.
		if _, err := w.d.Pool.Exec(t.Context(), `UPDATE club_inquiry_messages SET body = 'x' WHERE inquiry_id = $1`, byEvent); db.SQLState(err) != "42501" {
			t.Errorf("a message's edit: %v, want insufficient_privilege", err)
		}
		// A deleted event (only a draft may go: events_draft_delete_only) leaves the inquiry and its snapshot, next to
		// the open one to the club itself.
		draft, drafted := w.event(club, by, map[string]string{"status": "'draft'", "published_at": "NULL"}), uuid.NewV7()
		w.exec(ins, drafted, company, club, "club", draft, "Taslak", by)
		w.exec(`DELETE FROM events WHERE id = $1`, draft)
		if n := w.count(`SELECT count(*) FROM club_inquiries WHERE id = $1 AND event_id IS NULL AND event_title_snapshot = 'Taslak'`, drafted); n != 1 {
			t.Errorf("the event's deletion: %d inquiries keep the snapshot", n)
		}
		w.exec(`DELETE FROM club_inquiries WHERE id = $1`, byEvent)
		if n := w.count(`SELECT count(*) FROM club_inquiry_messages WHERE inquiry_id = $1`, byEvent); n != 0 {
			t.Errorf("%d messages outlived their inquiry", n)
		}
	}
	check(t)
	if n := w.count(`SELECT count(*) FROM retention_policies WHERE code = 'club_inquiry_closed' AND owner_module = 'messaging'
		AND target = 'club_inquiries' AND retention = interval '12 months' AND method = 'hard_delete' AND NOT legal_approved`); n != 1 {
		t.Fatalf("retention policy = %d, want 1", n)
	}

	owner := testutil.OwnerConn(t, w.d)
	if _, err := owner.Exec(t.Context(), mustRead(t, "000223_create_club_inquiries.down.sql")); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM pg_tables WHERE schemaname = 'public' AND tablename LIKE 'club\_inquir%'`); n != 0 {
		t.Fatalf("%d inquiry tables after the down migration", n)
	}
	if n := w.count(`SELECT count(*) FROM retention_policies WHERE code = 'club_inquiry_closed'`); n != 0 {
		t.Fatal("the policy is there after the down migration")
	}
	if _, err := owner.Exec(t.Context(), mustRead(t, "000223_create_club_inquiries.up.sql")); err != nil {
		t.Fatal(err)
	}
	check(t)
}
