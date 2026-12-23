package pipeline_test

import (
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/events"
	"koro/internal/orders"
	"koro/internal/orgs"
	"koro/internal/pipeline"
	"koro/internal/platform/civil"
	"koro/internal/platform/clock"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/outbox"
)

// ---- delivery

// deliver runs every pipeline subscription of p's topic on a new envelope
// and returns it (for a redelivery).
func (e *env) deliver(t *testing.T, p domainevent.Payload) domainevent.Envelope {
	t.Helper()
	env, err := domainevent.New(p, "test", uuid.NewV7())
	if err != nil {
		t.Fatal(err)
	}
	env.ID, env.OccurredAt = uuid.NewV7(), e.clk.Now()
	if err := e.run(t, env); err != nil {
		t.Fatalf("%s: %v", p.Topic(), err)
	}
	return env
}

// run runs the pipeline subscriptions of env's topic.
func (e *env) run(t *testing.T, env domainevent.Envelope) error {
	t.Helper()
	r := outbox.NewRegistry()
	e.mod.Subscribe(r)
	if err := r.Err(); err != nil {
		t.Fatal(err)
	}
	subs := r.For(env.Topic)
	if len(subs) == 0 {
		t.Fatalf("pipeline does not subscribe to %s", env.Topic)
	}
	var errs []error
	for _, s := range subs {
		errs = append(errs, s.Handle(t.Context(), env))
	}
	return errors.Join(errs...)
}

// order stores an order of buyer placed by placer with lines (event, seller).
func (e *env) order(buyer uuid.UUID, kind orgs.Kind, placer uuid.UUID, lines ...orders.Line) uuid.UUID {
	id := uuid.NewV7()
	for i := range lines {
		lines[i].ID, lines[i].OrderID, lines[i].OrgID = uuid.NewV7(), id, buyer
	}
	e.orders.put(orders.Order{ID: id, OrderNo: "KR0000000" + string(rune('A'+len(e.orders.rows)%20)), OrgID: buyer,
		OrgKind: string(kind), PlacedByUserID: placer, Status: orders.StatusAwaitingPayment, Currency: "TRY",
		TotalAmount: 120000, PlacedAt: e.clk.Now()}, lines...)
	return id
}

func eventLine(event, seller uuid.UUID) orders.Line {
	return orders.Line{EventID: new(event), SellerOrgID: seller}
}

func clubLine(seller uuid.UUID) orders.Line { return orders.Line{SellerOrgID: seller} }

// record returns the company's records by event (or the club-level one).
func (e *env) record(t *testing.T, org uuid.UUID, event *uuid.UUID, host uuid.UUID) (pipeline.Item, bool) {
	t.Helper()
	p, err := e.svc.ListItems(t.Context(), owner, org, pipeline.ListQuery{Limit: 100})
	if org != companyA {
		p, err = e.svc.ListItems(t.Context(), otherCo, org, pipeline.ListQuery{Limit: 100})
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range p.Items {
		it := v.Item
		if event != nil && it.EventID != nil && *it.EventID == *event || event == nil && it.EventID == nil && it.HostOrgID == host {
			return it, true
		}
	}
	return pipeline.Item{}, false
}

// systemKinds lists Koro's own timeline lines, newest first.
func systemKinds(es []pipeline.EntryView) []string {
	var out []string
	for _, en := range es {
		if en.ActorUserID == nil {
			out = append(out, en.Kind)
		}
	}
	return out
}

func count(ss []string, s string) int {
	n := 0
	for _, v := range ss {
		if v == s {
			n++
		}
	}
	return n
}

// ---- order.placed

// TestLinks_OrderPlacedOpensRecordAtNegotiating (design §4.4): without a
// record, an order opens one per event and per seller of its lines
// without an event, at negotiating, created by the placer and assigned to
// them, the host from the event's row (06 H-38); Koro writes the lines
// and audits the creation as the system.
func TestLinks_OrderPlacedOpensRecordAtNegotiating(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	oid := e.order(companyA, orgs.KindCompany, admin.UserID, eventLine(eventA, clubA), eventLine(eventA, clubA), clubLine(clubB))
	e.deliver(t, domainevent.OrderPlaced{OrderID: oid, OrgID: companyA, ModelCode: "A"})

	it, ok := e.record(t, companyA, &eventA, clubA)
	if !ok {
		t.Fatal("no record of the event")
	}
	if it.Stage != pipeline.StageNegotiating || it.HostOrgID != clubA || it.HostOrgKind != pipeline.HostClub ||
		it.CreatedBy == nil || *it.CreatedBy != admin.UserID || it.AssigneeUserID == nil || *it.AssigneeUserID != admin.UserID ||
		it.EventTitleSnapshot == nil || *it.EventTitleSnapshot != "Kariyer Günü" {
		t.Fatalf("record %+v", it)
	}
	tl := e.timeline(t, owner, companyA, it.ID)
	if got := systemKinds(tl); !slices.Equal(got, []string{"order_placed", "assigned", "created"}) {
		t.Fatalf("timeline %v", got)
	}
	if ref := tl[0].RefID; ref == nil || *ref != oid {
		t.Fatalf("order_placed ref %v, want the order", ref)
	}
	club, ok := e.record(t, companyA, nil, clubB)
	if !ok || club.Stage != pipeline.StageNegotiating || club.EventTitleSnapshot != nil {
		t.Fatalf("club-level record %+v (%v)", club, ok)
	}
	rows := e.audit.Of(authz.PipelineItemCreate)
	if len(rows) != 2 {
		t.Fatalf("%d create audits, want 2", len(rows))
	}
	for _, r := range rows {
		if r.ActorUserID != nil || r.SystemJob != pipeline.LinkOrderPlacedTaskName || r.Metadata["order_id"] != oid.String() {
			t.Fatalf("audit %+v", r)
		}
	}
}

// TestLinks_OrderPlacedMovesStageOnlyForwards: interested and contacted
// move to negotiating; negotiating, won and lost stay (Koro never closes
// nor reopens); a redelivered event writes nothing twice.
func TestLinks_OrderPlacedMovesStageOnlyForwards(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ from, want pipeline.Stage }{
		{pipeline.StageInterested, pipeline.StageNegotiating},
		{pipeline.StageContacted, pipeline.StageNegotiating},
		{pipeline.StageNegotiating, pipeline.StageNegotiating},
		{pipeline.StageWon, pipeline.StageWon},
		{pipeline.StageLost, pipeline.StageLost},
	} {
		t.Run(string(tc.from), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			v := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: &eventA, Stage: tc.from})
			oid := e.order(companyA, orgs.KindCompany, admin.UserID, eventLine(eventA, clubA))
			env := e.deliver(t, domainevent.OrderPlaced{OrderID: oid, OrgID: companyA})
			if err := e.run(t, env); err != nil {
				t.Fatal(err)
			}
			it, _ := e.record(t, companyA, &eventA, clubA)
			if it.Stage != tc.want || (it.ClosedAt != nil) != tc.want.Closed() {
				t.Fatalf("stage %s closed %v, want %s", it.Stage, it.ClosedAt, tc.want)
			}
			if it.CreatedBy == nil || *it.CreatedBy != recruiter.UserID {
				t.Fatal("the record's creator changed")
			}
			ks := systemKinds(e.timeline(t, owner, companyA, v.Item.ID))
			if count(ks, "order_placed") != 1 {
				t.Fatalf("timeline %v: want one order_placed", ks)
			}
			moved := tc.from != tc.want
			if (count(ks, "stage_changed") == 1) != moved || (len(e.audit.Of(authz.PipelineItemUpdate)) == 1) != moved {
				t.Fatalf("timeline %v, moved %v", ks, moved)
			}
		})
	}
}

// TestLinks_OrderPlacedIgnoresOtherBuyersAndSellers: a club's purchase, an
// unknown order and a platform package (no club or university) open
// nothing; a closed company's order neither.
func TestLinks_OrderPlacedIgnoresOtherBuyersAndSellers(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	byClub := e.order(clubA, orgs.KindClub, clubAdmin.UserID, eventLine(eventB, clubB))
	platform := e.order(companyA, orgs.KindCompany, admin.UserID, clubLine(platformID))
	for _, id := range []uuid.UUID{byClub, platform, uuid.NewV7()} {
		e.deliver(t, domainevent.OrderPlaced{OrderID: id})
	}
	e.orgs.set(companyB, orgs.KindCompany, orgs.StatusClosed)
	closed := e.order(companyB, orgs.KindCompany, otherCo.UserID, eventLine(eventA, clubA))
	e.deliver(t, domainevent.OrderPlaced{OrderID: closed})
	if n := len(e.audit.Of(authz.PipelineItemCreate)); n != 0 {
		t.Fatalf("%d records opened, want none", n)
	}
	if _, ok := e.record(t, companyA, nil, platformID); ok {
		t.Fatal("a record of the platform's package")
	}
}

// ---- order.cancelled, order.expired

// TestLinks_OrderCancelledAndExpiredWriteLineOnly: an existing record gets
// order_cancelled (cancelled | expired), once; the stage stays; no record
// is opened for a target without one.
func TestLinks_OrderCancelledAndExpiredWriteLineOnly(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	v := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: &eventA, Stage: pipeline.StageContacted})
	cancelled := e.order(companyA, orgs.KindCompany, admin.UserID, eventLine(eventA, clubA), eventLine(eventB, clubB))
	expired := e.order(companyA, orgs.KindCompany, admin.UserID, eventLine(eventA, clubA))
	env := e.deliver(t, domainevent.OrderCancelled{OrderID: cancelled, Reason: "buyer"})
	if err := e.run(t, env); err != nil {
		t.Fatal(err)
	}
	e.deliver(t, domainevent.OrderExpired{OrderID: expired})

	tl := e.timeline(t, owner, companyA, v.Item.ID)
	var codes []string
	for _, en := range tl {
		if en.Kind == "order_cancelled" {
			codes = append(codes, *en.ToValue)
		}
	}
	if !slices.Equal(codes, []string{"expired", "cancelled"}) {
		t.Fatalf("order_cancelled lines %v", codes)
	}
	it, _ := e.record(t, companyA, &eventA, clubA)
	if it.Stage != pipeline.StageContacted {
		t.Fatalf("stage %s, want contacted", it.Stage)
	}
	if _, ok := e.record(t, companyA, &eventB, clubB); ok {
		t.Fatal("a cancellation opened a record")
	}
}

// ---- event.cancelled

// TestLinks_EventCancelledNotifiesAssigneeOrAdmins: every company's record
// of the event gets event_cancelled; the assignee hears of it, a record
// without one tells the company's admins, a lost record tells nobody; the
// stage stays and nothing closes; a redelivery writes and sends nothing.
func TestLinks_EventCancelledNotifiesAssigneeOrAdmins(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: &eventA, Stage: pipeline.StageNegotiating})
	b := e.follow(t, otherCo, companyB, pipeline.CreateInput{EventID: &eventA, AssigneeNone: true})
	ev, _ := e.events.get(eventA)
	ev.Status = events.StatusCancelled
	e.events.put(ev)
	env := e.deliver(t, domainevent.EventCancelled{EventID: eventA, OrgID: clubA})
	if err := e.run(t, env); err != nil {
		t.Fatal(err)
	}
	if got := e.sender.to("pipeline.event_cancelled"); !slices.Equal(got, []uuid.UUID{recruiter.UserID, otherCo.UserID}) &&
		!slices.Equal(got, []uuid.UUID{otherCo.UserID, recruiter.UserID}) {
		t.Fatalf("notified %v, want the assignee and company_b's admin", got)
	}
	for _, x := range []struct {
		who  authz.Actor
		org  uuid.UUID
		item uuid.UUID
	}{{owner, companyA, a.Item.ID}, {otherCo, companyB, b.Item.ID}} {
		if ks := systemKinds(e.timeline(t, x.who, x.org, x.item)); count(ks, "event_cancelled") != 1 {
			t.Fatalf("timeline %v", ks)
		}
	}
	it, _ := e.record(t, companyA, &eventA, clubA)
	if it.Stage != pipeline.StageNegotiating || it.ClosedAt != nil {
		t.Fatalf("record %s closed %v", it.Stage, it.ClosedAt)
	}
	for _, m := range e.sender.sent {
		if m.Data["item_id"] == nil || m.LinkPath.IsZero() || m.Category != "transactional" {
			t.Fatalf("notice %+v", m)
		}
	}
}

// TestLinks_EventCancelledLostAndStalePayload: a lost record gets the line
// but no notice; an event that is not cancelled changes nothing.
func TestLinks_EventCancelledLostAndStalePayload(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	v := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: &eventA, Stage: pipeline.StageLost})
	e.deliver(t, domainevent.EventCancelled{EventID: eventA, OrgID: clubA}) // still published: stale
	if ks := systemKinds(e.timeline(t, owner, companyA, v.Item.ID)); count(ks, "event_cancelled") != 0 {
		t.Fatalf("stale payload wrote %v", ks)
	}
	ev, _ := e.events.get(eventA)
	ev.Status = events.StatusCancelled
	e.events.put(ev)
	e.deliver(t, domainevent.EventCancelled{EventID: eventA, OrgID: clubA})
	if ks := systemKinds(e.timeline(t, owner, companyA, v.Item.ID)); count(ks, "event_cancelled") != 1 {
		t.Fatalf("timeline %v", ks)
	}
	if len(e.sender.sent) != 0 {
		t.Fatal("a lost record's follower was notified")
	}
}

// TestLinks_EventCancelledRetriesAfterFailedNotice: the notice goes
// before the line, so a failed send leaves no line and the retry sends it.
func TestLinks_EventCancelledRetriesAfterFailedNotice(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	v := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: &eventA})
	ev, _ := e.events.get(eventA)
	ev.Status = events.StatusCancelled
	e.events.put(ev)
	env, err := domainevent.New(domainevent.EventCancelled{EventID: eventA, OrgID: clubA}, "event", eventA)
	if err != nil {
		t.Fatal(err)
	}
	env.ID = uuid.NewV7()
	e.sender.fail = errors.New("smtp down")
	if err := e.run(t, env); err == nil {
		t.Fatal("a failed notice did not fail the task")
	}
	if ks := systemKinds(e.timeline(t, owner, companyA, v.Item.ID)); count(ks, "event_cancelled") != 0 {
		t.Fatal("the line was written before its notice")
	}
	if err := e.run(t, env); err != nil {
		t.Fatal(err)
	}
	if got := e.sender.to("pipeline.event_cancelled"); len(got) != 1 {
		t.Fatalf("notices %v", got)
	}
	if ks := systemKinds(e.timeline(t, owner, companyA, v.Item.ID)); count(ks, "event_cancelled") != 1 {
		t.Fatalf("timeline %v", ks)
	}
}

// ---- event.schedule_changed, event.updated

// TestLinks_EventRescheduledRefreshesSnapshotAndTellsAssignee: a new start
// writes event_rescheduled (the former and the new start), refreshes the
// snapshot and tells the assignee, once; a change that keeps the start
// (the place) writes nothing.
func TestLinks_EventRescheduledRefreshesSnapshotAndTellsAssignee(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	v := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: &eventA})
	e.deliver(t, domainevent.EventScheduleChanged{EventID: eventA, OrgID: clubA, Fields: []string{"location"}})
	if len(e.sender.sent) != 0 || count(systemKinds(e.timeline(t, owner, companyA, v.Item.ID)), "event_rescheduled") != 0 {
		t.Fatal("a place change was told as a new date")
	}
	ev, _ := e.events.get(eventA)
	old := ev.StartsAt
	ev.StartsAt, ev.EndsAt = old.Add(48*time.Hour), ev.EndsAt.Add(48*time.Hour)
	e.events.put(ev)
	env := e.deliver(t, domainevent.EventScheduleChanged{EventID: eventA, OrgID: clubA, Fields: []string{"starts_at", "ends_at"}})
	if err := e.run(t, env); err != nil {
		t.Fatal(err)
	}
	var lines []pipeline.EntryView
	for _, en := range e.timeline(t, owner, companyA, v.Item.ID) {
		if en.Kind == "event_rescheduled" {
			lines = append(lines, en)
		}
	}
	if len(lines) != 1 || *lines[0].FromValue != old.UTC().Format(time.RFC3339) ||
		*lines[0].ToValue != ev.StartsAt.UTC().Format(time.RFC3339) {
		t.Fatalf("event_rescheduled lines %+v", lines)
	}
	it, _ := e.record(t, companyA, &eventA, clubA)
	if !it.EventStartsAtSnapshot.Equal(ev.StartsAt) {
		t.Fatalf("snapshot %v, want %v", it.EventStartsAtSnapshot, ev.StartsAt)
	}
	if got := e.sender.to("pipeline.event_rescheduled"); !slices.Equal(got, []uuid.UUID{recruiter.UserID}) {
		t.Fatalf("notified %v", got)
	}
}

// TestLinks_EventUpdatedRefreshesTitleSnapshot: the title snapshot follows
// the event; no line, no notice, and the start stays for schedule_changed.
func TestLinks_EventUpdatedRefreshesTitleSnapshot(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	v := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: &eventA})
	ev, _ := e.events.get(eventA)
	ev.Title, ev.StartsAt = "Kariyer Günü 2027", ev.StartsAt.Add(time.Hour)
	e.events.put(ev)
	e.deliver(t, domainevent.EventUpdated{EventID: eventA, OrgID: clubA, Fields: []string{"title", "starts_at"}})
	it, _ := e.record(t, companyA, &eventA, clubA)
	if *it.EventTitleSnapshot != "Kariyer Günü 2027" || it.EventStartsAtSnapshot.Equal(ev.StartsAt) {
		t.Fatalf("snapshot %q %v", *it.EventTitleSnapshot, it.EventStartsAtSnapshot)
	}
	if ks := systemKinds(e.timeline(t, owner, companyA, v.Item.ID)); len(ks) != 0 || len(e.sender.sent) != 0 {
		t.Fatalf("a title change wrote %v", ks)
	}
	e.deliver(t, domainevent.EventScheduleChanged{EventID: eventA, OrgID: clubA, Fields: []string{"starts_at"}})
	if ks := systemKinds(e.timeline(t, owner, companyA, v.Item.ID)); count(ks, "event_rescheduled") != 1 {
		t.Fatalf("timeline %v", ks)
	}
}

// TestLinks_SnapshotFollowsPublicEventsOnly (design §3.3): the title and the
// start of a record, its CSV row and the "new date" notice follow the event
// while it is public; an event limited to a university or to members keeps
// the ones it had, and a reopened one is caught up with by the edit that
// reopens it (event.updated naming visibility).
func TestLinks_SnapshotFollowsPublicEventsOnly(t *testing.T) {
	t.Parallel()
	const former, renamed = "Kariyer Günü", "Yeni ad"
	for _, vis := range []events.Visibility{events.VisibilityPublic, events.VisibilityUniversity, events.VisibilityMembers} {
		t.Run(string(vis), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			v := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: &eventA})
			ev, _ := e.events.get(eventA)
			oldStart := ev.StartsAt
			newStart := oldStart.Add(48 * time.Hour)
			check := func(when, title string, starts time.Time, live bool, lines int) {
				t.Helper()
				it, _ := e.record(t, companyA, &eventA, clubA)
				if *it.EventTitleSnapshot != title || !it.EventStartsAtSnapshot.Equal(starts) {
					t.Errorf("%s: snapshot %q %v, want %q %v", when, *it.EventTitleSnapshot, it.EventStartsAtSnapshot, title, starts)
				}
				got, err := e.svc.GetItem(t.Context(), recruiter, companyA, v.Item.ID)
				if err != nil {
					t.Fatal(err)
				}
				if c := got.Event; c.Live != live || c.Title != title || !c.StartsAt.Equal(starts) {
					t.Errorf("%s: card %+v, want %q %v live %v", when, c, title, starts, live)
				}
				f, err := e.svc.Export(t.Context(), recruiter, companyA, pipeline.ListQuery{})
				if err != nil {
					t.Fatal(err)
				}
				if row := readCSV(t, f)[1]; row[0] != title || row[1] != starts.In(clock.Istanbul()).Format("02.01.2006 15:04") {
					t.Errorf("%s: CSV row %q", when, row[:3])
				}
				if n := count(systemKinds(e.timeline(t, owner, companyA, v.Item.ID)), "event_rescheduled"); n != lines {
					t.Errorf("%s: %d event_rescheduled lines, want %d", when, n, lines)
				}
				if got := e.sender.to("pipeline.event_rescheduled"); len(got) != lines {
					t.Errorf("%s: notified %v, want %d notices", when, got, lines)
				}
			}

			ev.Visibility, ev.Title, ev.StartsAt, ev.EndsAt = vis, renamed, newStart, newStart.Add(2*time.Hour)
			e.events.put(ev)
			e.deliver(t, domainevent.EventScheduleChanged{EventID: eventA, OrgID: clubA, Fields: []string{"starts_at", "ends_at"}})
			e.deliver(t, domainevent.EventUpdated{EventID: eventA, OrgID: clubA, Fields: []string{"title", "starts_at", "ends_at"}})
			if vis == events.VisibilityPublic {
				check("public", renamed, newStart, true, 1)
				return
			}
			check("not public", former, oldStart, false, 0)

			ev.Visibility = events.VisibilityPublic
			e.events.put(ev)
			env := e.deliver(t, domainevent.EventUpdated{EventID: eventA, OrgID: clubA, Fields: []string{"visibility"}})
			if err := e.run(t, env); err != nil {
				t.Fatal(err)
			}
			check("public again", renamed, newStart, true, 1)

			// Moved and reopened in one edit: told once, by schedule_changed.
			ev.Visibility, ev.StartsAt = vis, newStart.Add(time.Hour)
			e.events.put(ev)
			e.deliver(t, domainevent.EventScheduleChanged{EventID: eventA, OrgID: clubA, Fields: []string{"starts_at"}})
			ev.Visibility, ev.StartsAt = events.VisibilityPublic, newStart.Add(2*time.Hour)
			e.events.put(ev)
			e.deliver(t, domainevent.EventUpdated{EventID: eventA, OrgID: clubA, Fields: []string{"starts_at", "visibility"}})
			it, _ := e.record(t, companyA, &eventA, clubA)
			if !it.EventStartsAtSnapshot.Equal(newStart) {
				t.Errorf("event.updated took the start of its own schedule_changed: %v", it.EventStartsAtSnapshot)
			}
			e.deliver(t, domainevent.EventScheduleChanged{EventID: eventA, OrgID: clubA, Fields: []string{"starts_at"}})
			check("moved and reopened", renamed, ev.StartsAt, true, 2)
		})
	}
}

// TestLinks_CancelledWhileNotPublicKeepsFormerTitle: a followed event that
// is cancelled after it stopped being public is still told to the company
// (its plan falls through), once, with the record's former title and start.
func TestLinks_CancelledWhileNotPublicKeepsFormerTitle(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	v := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: &eventA})
	ev, _ := e.events.get(eventA)
	oldStart := ev.StartsAt
	ev.Visibility, ev.Title, ev.StartsAt, ev.Status = events.VisibilityMembers, "Yeni ad", oldStart.Add(48*time.Hour), events.StatusCancelled
	e.events.put(ev)
	e.deliver(t, domainevent.EventScheduleChanged{EventID: eventA, OrgID: clubA, Fields: []string{"starts_at"}})
	e.deliver(t, domainevent.EventUpdated{EventID: eventA, OrgID: clubA, Fields: []string{"title", "starts_at", "visibility"}})
	env := e.deliver(t, domainevent.EventCancelled{EventID: eventA, OrgID: clubA})
	if err := e.run(t, env); err != nil {
		t.Fatal(err)
	}
	if got := e.sender.to("pipeline.event_cancelled"); !slices.Equal(got, []uuid.UUID{recruiter.UserID}) {
		t.Fatalf("notified %v, want the assignee once", got)
	}
	for _, m := range e.sender.sent {
		for k, val := range m.Data {
			if val == ev.Title {
				t.Fatalf("the notice carries the new title under %q", k)
			}
		}
	}
	if ks := systemKinds(e.timeline(t, owner, companyA, v.Item.ID)); !slices.Equal(ks, []string{"event_cancelled"}) {
		t.Fatalf("timeline %v", ks)
	}
	got, err := e.svc.GetItem(t.Context(), recruiter, companyA, v.Item.ID)
	if err != nil || got.Event.Live || got.Event.Title != "Kariyer Günü" || !got.Event.StartsAt.Equal(oldStart) {
		t.Fatalf("card %+v, %v", got.Event, err)
	}
}

// ---- membership.ended

// TestLinks_MembershipEndedReleasesAssignee: the records of a member who
// left the company's panel lose their assignee (assignee_left, the user as
// ref); a role dropped while another stays, another org's membership and
// another company's records change nothing.
func TestLinks_MembershipEndedReleasesAssignee(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: &eventA})
	b := e.follow(t, recruiter, companyA, pipeline.CreateInput{HostOrgID: &clubB})
	mine := e.follow(t, admin, companyA, pipeline.CreateInput{EventID: &eventB})

	e.deliver(t, domainevent.MembershipEnded{OrgID: companyA, OrgKind: "company", UserID: recruiter.UserID, Role: "recruiter"})
	if it, _ := e.record(t, companyA, &eventA, clubA); it.AssigneeUserID == nil {
		t.Fatal("a member who still sits on the panel was released")
	}
	e.orgs.leave(companyA, recruiter.UserID)
	e.deliver(t, domainevent.MembershipEnded{OrgID: clubA, OrgKind: "club", UserID: recruiter.UserID, Role: "member"})
	if it, _ := e.record(t, companyA, &eventA, clubA); it.AssigneeUserID == nil {
		t.Fatal("a club membership released a company's record")
	}
	env := e.deliver(t, domainevent.MembershipEnded{OrgID: companyA, OrgKind: "company", UserID: recruiter.UserID, Role: "recruiter"})
	if err := e.run(t, env); err != nil {
		t.Fatal(err)
	}
	for _, id := range []uuid.UUID{a.Item.ID, b.Item.ID} {
		tl := e.timeline(t, owner, companyA, id)
		if count(systemKinds(tl), "assignee_left") != 1 || tl[0].RefID == nil || *tl[0].RefID != recruiter.UserID {
			t.Fatalf("timeline %v", systemKinds(tl))
		}
	}
	if it, _ := e.record(t, companyA, &eventA, clubA); it.AssigneeUserID != nil {
		t.Fatal("assignee kept")
	}
	if it, _ := e.record(t, companyA, &eventB, clubB); it.AssigneeUserID == nil || *it.AssigneeUserID != admin.UserID ||
		it.ID != mine.Item.ID {
		t.Fatal("another member's record changed")
	}
	if n := len(e.audit.Of(authz.PipelineItemUpdate)); n != 2 {
		t.Fatalf("%d update audits, want 2", n)
	}
}

// ---- the morning reminder

// TestReminders_DueStepsMorningNotice (design §3.2-6): each member with open
// records assigned to them due today or before gets one notice a day; a
// future, closed or unassigned step, a suspended company and a member who
// left the panel get none.
func TestReminders_DueStepsMorningNotice(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	today := civil.Today(e.clk.Now())
	due := func(a authz.Actor, org uuid.UUID, in pipeline.CreateInput, on civil.Date) {
		in.NextStepOn = &on
		e.follow(t, a, org, in)
	}
	due(recruiter, companyA, pipeline.CreateInput{EventID: &eventA}, today)
	due(recruiter, companyA, pipeline.CreateInput{EventID: &eventB}, today.AddDays(-3))
	due(admin, companyA, pipeline.CreateInput{EventID: &eventUni}, today.AddDays(-1))
	due(owner, companyA, pipeline.CreateInput{EventID: &eventPast}, today.AddDays(1))                              // future
	due(owner, companyA, pipeline.CreateInput{HostOrgID: &clubA, Stage: pipeline.StageWon}, today)                 // closed
	due(owner, companyA, pipeline.CreateInput{HostOrgID: &clubB, AssigneeNone: true}, today)                       // nobody's
	due(otherCo, companyB, pipeline.CreateInput{EventID: &eventA}, today)                                          // suspended below
	due(otherCo, companyB, pipeline.CreateInput{HostOrgID: &uniA, AssigneeID: &otherCo.UserID}, today.AddDays(-9)) // suspended below
	e.orgs.set(companyB, orgs.KindCompany, orgs.StatusSuspended)

	jobs := e.mod.Jobs()
	if len(jobs) != 1 || jobs[0].Name != pipeline.DueStepRemindersJobName || jobs[0].Cron != "0 9 * * *" {
		t.Fatalf("jobs %+v", jobs)
	}
	for range 2 {
		if err := jobs[0].Handle(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	got := e.sender.to("pipeline.due_steps")
	slices.SortFunc(got, func(a, b uuid.UUID) int { return compareID(a, b) })
	want := []uuid.UUID{recruiter.UserID, admin.UserID}
	slices.SortFunc(want, func(a, b uuid.UUID) int { return compareID(a, b) })
	if !slices.Equal(got, want) {
		t.Fatalf("reminded %v, want %v", got, want)
	}
	for _, m := range e.sender.sent {
		if m.Data["org_id"] != companyA || *m.SourceOrgID != companyA {
			t.Fatalf("notice %+v", m)
		}
	}

	// The next morning, after the recruiter left the panel.
	e.orgs.leave(companyA, recruiter.UserID)
	e.clk.Advance(24 * time.Hour)
	if err := jobs[0].Handle(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The admin's step again, and the owner's that fell due today.
	got = e.sender.to("pipeline.due_steps")[2:]
	slices.SortFunc(got, func(a, b uuid.UUID) int { return compareID(a, b) })
	want = []uuid.UUID{admin.UserID, owner.UserID}
	slices.SortFunc(want, func(a, b uuid.UUID) int { return compareID(a, b) })
	if !slices.Equal(got, want) {
		t.Fatalf("second morning %v, want %v", got, want)
	}
}

func compareID(a, b uuid.UUID) int {
	switch as, bs := a.String(), b.String(); {
	case as < bs:
		return -1
	case as > bs:
		return 1
	}
	return 0
}

// ---- the record's orders

// TestGetItem_LinkedOrdersForAdminsOnly (design §5.1): the company's admins
// see the record's orders (an event's from listOrgOrders, a club-level
// record's from its order_placed lines); a recruiter does not get the
// field; the timeline names an order_placed line's order.
func TestGetItem_LinkedOrdersForAdminsOnly(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ev := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: &eventA})
	before := e.order(companyA, orgs.KindCompany, admin.UserID, eventLine(eventA, clubA)) // placed before BE-288 linked it
	club := e.order(companyA, orgs.KindCompany, admin.UserID, clubLine(clubB))
	e.deliver(t, domainevent.OrderPlaced{OrderID: club, OrgID: companyA})
	e.order(companyA, orgs.KindCompany, admin.UserID, clubLine(clubA)) // never linked

	v, err := e.svc.GetItem(t.Context(), admin, companyA, ev.Item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if v.Orders == nil || len(*v.Orders) != 1 || (*v.Orders)[0].ID != before {
		t.Fatalf("event record orders %+v", v.Orders)
	}
	rec, _ := e.record(t, companyA, nil, clubB)
	v, err = e.svc.GetItem(t.Context(), owner, companyA, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if v.Orders == nil || len(*v.Orders) != 1 || (*v.Orders)[0].ID != club {
		t.Fatalf("club-level record orders %+v", v.Orders)
	}
	if v, err = e.svc.GetItem(t.Context(), recruiter, companyA, rec.ID); err != nil || v.Orders != nil {
		t.Fatalf("recruiter: orders %+v err %v", v.Orders, err)
	}

	app := newHTTP(t, e)
	path := itemsPath(companyA) + "/" + rec.ID.String()
	for _, tc := range []struct {
		persona string
		orders  bool
	}{{"company_admin", true}, {"company_member", false}} {
		res, body := call(t, app, tc.persona, http.MethodGet, path, nil, nil)
		if res.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", tc.persona, res.Code, res.Body)
		}
		if _, has := body["orders"]; has != tc.orders {
			t.Fatalf("%s: orders present %v, want %v", tc.persona, has, tc.orders)
		}
	}
	res, body := call(t, app, "company_admin", http.MethodGet, path+"/timeline", nil, nil)
	if res.Code != http.StatusOK {
		t.Fatalf("timeline %d", res.Code)
	}
	items, _ := body["items"].([]any)
	found := false
	for _, x := range items {
		m, _ := x.(map[string]any)
		if m["kind"] == "order_placed" {
			ref, _ := m["ref"].(map[string]any)
			found = ref["kind"] == "order" && ref["id"] == club.String() && m["system"] == true
		}
	}
	if !found {
		t.Fatalf("timeline %v: no order_placed line naming the order", items)
	}
}
