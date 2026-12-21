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
	for _, f := range []string{"000224_extend_club_inquiries.down.sql", "000223_create_club_inquiries.down.sql"} { // 000224 extends the table
		if _, err := owner.Exec(t.Context(), mustRead(t, f)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	if n := w.count(`SELECT count(*) FROM pg_tables WHERE schemaname = 'public' AND tablename LIKE 'club\_inquir%'`); n != 0 {
		t.Fatalf("%d inquiry tables after the down migration", n)
	}
	if n := w.count(`SELECT count(*) FROM retention_policies WHERE code = 'club_inquiry_closed'`); n != 0 {
		t.Fatal("the policy is there after the down migration")
	}
	for _, f := range []string{"000223_create_club_inquiries.up.sql", "000224_extend_club_inquiries.up.sql"} {
		if _, err := owner.Exec(t.Context(), mustRead(t, f)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	check(t)
}

// TestSchema_ClubInquiriesManaged (BE-292, migration 000224): an accepted
// inquiry is ended with its time and side together and leaves its place; a
// block names a club or university and a company, once; a report's copy
// points at a report on its own inquiry message (composite FK), is never
// changed by app_rw, outlives the inquiry and goes with the report. The down
// migration drops it all, declines the ended inquiries and brings 000223's
// rules back.
func TestSchema_ClubInquiriesManaged(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	const ins = `INSERT INTO club_inquiries (id, org_id, host_org_id, host_org_kind, topic, subject, status, responded_at, closed_at, ended_by_side,
		expires_at, last_activity_at) VALUES ($1, $2, $3, 'club', 'booth', 'Stant', $4, $5, $6, $7, now() + interval '30 days', now())`
	check := func(t *testing.T) (ended uuid.UUID) {
		t.Helper()
		uni, uniOrg := w.university()
		club, company, other, by := w.club(uni), w.org("company"), w.org("company"), w.user()
		ended = uuid.NewV7()
		now := "2026-12-21T10:00:00Z"
		chk, fk, uq := db.CodeCheckViolation, db.CodeForeignKeyViolation, db.CodeUniqueViolation
		expectOK(t, w.d.Pool, []p1aCase{
			{name: "an ended correspondence", sql: ins, args: []any{ended, company, club, "accepted", now, now, "host"}},
			{name: "a new one next to it", sql: ins, args: []any{uuid.NewV7(), company, club, "accepted", now, nil, nil}},
			{name: "a declined one", sql: ins, args: []any{uuid.NewV7(), company, club, "declined", now, now, nil}},
		})
		expectFail(t, w.d.Pool, []p1aCase{
			{name: "a second open one", sql: ins, args: []any{uuid.NewV7(), company, club, "sent", nil, nil, nil}, state: uq, constraint: "club_inquiries_open_host_uq"},
			{name: "closed without a side", sql: ins, args: []any{uuid.NewV7(), other, club, "accepted", now, now, nil}, state: chk, constraint: "club_inquiries_accepted_chk"},
			{name: "a side without a time", sql: ins, args: []any{uuid.NewV7(), other, club, "accepted", now, nil, "host"}, state: chk, constraint: "club_inquiries_accepted_chk"},
			{name: "a declined one ended", sql: ins, args: []any{uuid.NewV7(), other, club, "declined", now, now, "host"}, state: chk, constraint: "club_inquiries_ended_by_status_chk"},
			{name: "a waiting one ended", sql: ins, args: []any{uuid.NewV7(), other, club, "seen", nil, nil, "company"}, state: chk, constraint: "club_inquiries_ended_by_status_chk"},
			{name: "ended by nobody known", sql: ins, args: []any{uuid.NewV7(), other, club, "accepted", now, now, "platform"}, state: chk, constraint: "club_inquiries_ended_by_side_chk"},
		})

		const block = `INSERT INTO club_inquiry_blocks (host_org_id, host_org_kind, company_org_id) VALUES ($1, $2, $3)`
		expectOK(t, w.d.Pool, []p1aCase{
			{name: "a club's block", sql: block, args: []any{club, "club", company}},
			{name: "a university's block", sql: block, args: []any{uniOrg, "university", company}},
		})
		expectFail(t, w.d.Pool, []p1aCase{
			{name: "the same block", sql: block, args: []any{club, "club", company}, state: uq, constraint: "club_inquiry_blocks_pkey"},
			{name: "a company as host", sql: block, args: []any{other, "company", company}, state: chk, constraint: "club_inquiry_blocks_host_org_kind_chk"},
			{name: "a university named a club", sql: block, args: []any{uniOrg, "club", other}, state: fk, constraint: "club_inquiry_blocks_host_fkey"},
			{name: "a blocked club", sql: block, args: []any{uniOrg, "university", club}, state: fk, constraint: "club_inquiry_blocks_company_fkey"},
			{name: "a block is never changed", sql: `UPDATE club_inquiry_blocks SET created_at = now() WHERE host_org_id = $1`, args: []any{club}, state: db.CodeInsufficientPriv},
		})

		msg := uuid.NewV7()
		w.exec(`INSERT INTO club_inquiry_messages (id, inquiry_id, sender_side, sender_user_id, body) VALUES ($1, $2, 'company', $3, 'Israr')`, msg, ended, by)
		const report = `INSERT INTO content_reports (id, reporter_user_id, target_type, target_id, reason) VALUES ($1, $2, $3, $4, 'harassment')`
		rep, conversation := uuid.NewV7(), uuid.NewV7()
		w.exec(report, rep, by, "club_inquiry_message", msg)
		w.exec(report, conversation, by, "message", msg)
		const row = `INSERT INTO club_inquiry_reports (report_id, message_id, inquiry_id, org_id, host_org_id, reported_side, subject, taken_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, now())`
		const kept = `INSERT INTO club_inquiry_report_messages (report_id, message_id, sender_side, sender_user_id, body, sent_at)
			VALUES ($1, $2, $3, $4, $5, now())`
		expectOK(t, w.d.Pool, []p1aCase{
			{name: "the copy of a report", sql: row, args: []any{rep, msg, ended, company, club, "company", "Stant"}},
			{name: "the reported message", sql: kept, args: []any{rep, msg, "company", by, "Israr"}},
			{name: "a message of an erased writer", sql: kept, args: []any{rep, uuid.NewV7(), "host", nil, "Merhaba"}},
		})
		expectFail(t, w.d.Pool, []p1aCase{
			{name: "a conversation's report", sql: row, args: []any{conversation, msg, ended, company, club, "company", "Stant"}, state: fk,
				constraint: "club_inquiry_reports_report_fkey"},
			{name: "an unknown side", sql: row, args: []any{rep, msg, ended, company, club, "student", "Stant"}, state: chk, constraint: "club_inquiry_reports_reported_side_chk"},
			{name: "an empty message", sql: kept, args: []any{rep, uuid.NewV7(), "host", by, ""}, state: chk, constraint: "club_inquiry_report_messages_body_chk"},
			{name: "a message without its copy", sql: kept, args: []any{conversation, uuid.NewV7(), "host", by, "x"}, state: fk,
				constraint: "club_inquiry_report_messages_report_id_fkey"},
			{name: "a copy is never changed", sql: `UPDATE club_inquiry_reports SET subject = 'Başka' WHERE report_id = $1`, args: []any{rep}, state: db.CodeInsufficientPriv},
			{name: "a kept message is never changed", sql: `UPDATE club_inquiry_report_messages SET body = 'x' WHERE report_id = $1`, args: []any{rep},
				state: db.CodeInsufficientPriv},
		})
		w.exec(`DELETE FROM club_inquiries WHERE id = $1`, ended)
		if n := w.count(`SELECT count(*) FROM club_inquiry_report_messages WHERE report_id = $1`, rep); n != 2 {
			t.Fatalf("%d kept messages after the inquiry's deletion, want 2", n)
		}
		w.exec(`DELETE FROM content_reports WHERE id = $1`, rep)
		if n := w.count(`SELECT count(*) FROM club_inquiry_reports WHERE report_id = $1`, rep) +
			w.count(`SELECT count(*) FROM club_inquiry_report_messages WHERE report_id = $1`, rep); n != 0 {
			t.Fatalf("%d rows outlived their report", n)
		}
		// For the down migration: a report and an ended inquiry next to a waiting one.
		w.exec(report, uuid.NewV7(), by, "club_inquiry_message", uuid.NewV7())
		ended = uuid.NewV7()
		w.exec(ins, ended, other, club, "accepted", now, now, "company")
		w.exec(ins, uuid.NewV7(), other, club, "sent", nil, nil, nil)
		return ended
	}
	ended := check(t)

	owner := testutil.OwnerConn(t, w.d)
	if _, err := owner.Exec(t.Context(), mustRead(t, "000224_extend_club_inquiries.down.sql")); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM pg_tables WHERE tablename LIKE 'club\_inquiry\_%' AND tablename <> 'club_inquiry_messages'`) +
		w.count(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'club_inquiries' AND column_name = 'ended_by_side'`) +
		w.count(`SELECT count(*) FROM content_reports WHERE target_type = 'club_inquiry_message'`); n != 0 {
		t.Fatalf("down left %d objects of 000224", n)
	}
	if n := w.count(`SELECT count(*) FROM club_inquiries WHERE id = $1 AND status = 'declined' AND closed_at IS NOT NULL`, ended); n != 1 {
		t.Fatal("an ended inquiry did not stay closed")
	}
	if _, err := owner.Exec(t.Context(), mustRead(t, "000224_extend_club_inquiries.up.sql")); err != nil {
		t.Fatal(err)
	}
	check(t)
}
