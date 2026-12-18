package events_test

import (
	"context"
	"errors"
	"testing"
	"uuid"

	"koro/internal/authz"
	"koro/internal/events"
	"koro/internal/orgs"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/problem"
)

// organiserReads are the organiser's reads of the people of an event: the
// registrations, one registration, an export file and the staff.
func (e *env) organiserReads(ctx context.Context, a authz.Actor, event, reg, export uuid.UUID) map[string]error {
	_, list := e.svc.ListEventRegistrations(ctx, a, event, events.EventRegistrationQuery{}, events.Access{})
	_, one := e.svc.GetEventRegistration(ctx, a, event, reg, events.Access{})
	_, file := e.svc.DownloadExport(ctx, a, event, export)
	_, staff := e.svc.ListStaff(ctx, a, event)
	return map[string]error{"registrations": list, "registration": one, "export file": file, "staff": staff}
}

// TestSuspendedOrganiser_SeesNoParticipant (BE-251, Q-110): while the
// platform has suspended a club its admin reads nobody of its events: the
// registrations, a registration, an export file made before the suspension
// and the staff are 403 orgs.org_suspended, the same answer for a row that
// does not exist; nothing is audited as read. The path still decides first
// (another club 404 or 403, as before), the break-glass review of the staff
// works, the club's own records and the counters stay readable. The
// reactivation alone opens everything again.
func TestSuspendedOrganiser_SeesNoParticipant(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	ev := e.exportEvent(t, "student")
	admin, club := persona(t, "club_admin"), orgID("club_a")
	x := e.export(t, ev.Event.ID, events.ExportInput{Reason: exportWhy, Fields: []string{"first_name"}})
	e.build(t)
	open := func(step string) uuid.UUID {
		t.Helper()
		p, err := e.svc.ListEventRegistrations(ctx, admin, ev.Event.ID, events.EventRegistrationQuery{}, events.Access{})
		if err != nil || len(p.Items) != 1 || p.Items[0].User.FirstName != "Ayla" {
			t.Fatalf("%s: registrations = %+v, %v", step, p.Items, err)
		}
		reg := p.Items[0].Registration.ID
		for what, err := range e.organiserReads(ctx, admin, ev.Event.ID, reg, x.ID) {
			if err != nil {
				t.Errorf("%s: %s %v, want it open", step, what, err)
			}
		}
		return reg
	}
	reg := open("active")
	reads := func() int {
		return len(e.audit.Of(authz.EventsRegistrationList)) + len(e.audit.Of(authz.EventsRegistrationRead)) +
			len(e.audit.Of(authz.EventsExportDownload))
	}
	audited := reads()

	e.orgs.setStatus(club, orgs.StatusSuspended)
	for name, ids := range map[string][2]uuid.UUID{"known": {reg, x.ID}, "unknown": {uuid.NewV7(), uuid.NewV7()}} {
		for what, err := range e.organiserReads(ctx, admin, ev.Event.ID, ids[0], ids[1]) {
			if !errors.Is(err, orgs.ErrOrgSuspended) {
				t.Errorf("%s rows: %s %v, want 403 orgs.org_suspended", name, what, err)
			}
		}
	}
	if n := reads(); n != audited {
		t.Errorf("%d audit records of refused reads", n-audited)
	}
	for what, err := range e.organiserReads(ctx, persona(t, "other_club_admin"), ev.Event.ID, reg, x.ID) {
		if !errors.Is(err, authz.ErrForbidden) {
			t.Errorf("another club's admin: %s %v, want 403 forbidden", what, err)
		}
	}
	why := events.Access{Reason: "Destek talebi 4711 inceleniyor"}
	for _, who := range []string{"support", "platform_admin"} {
		p, err := e.svc.ListEventRegistrations(ctx, persona(t, who), ev.Event.ID, events.EventRegistrationQuery{}, why)
		v, rerr := e.svc.GetEventRegistration(ctx, persona(t, who), ev.Event.ID, reg, why)
		if err != nil || rerr != nil || len(p.Items) != 1 || v.User == nil || v.User.FirstName != "Ayla" {
			t.Errorf("%s by break-glass = %+v, %v; %+v, %v", who, p.Items, err, v.User, rerr)
		}
	}
	// The club's own records and numbers: its events, its exports' records,
	// the counters of the door.
	if p, err := e.svc.ListOrgEvents(ctx, admin, club, events.OrgListQuery{}); err != nil || len(p.Items) != 1 {
		t.Errorf("own events = %+v, %v", p.Items, err)
	}
	if p, err := e.svc.ListExports(ctx, admin, ev.Event.ID, 0, nil); err != nil || len(p.Items) != 1 {
		t.Errorf("own exports = %+v, %v", p.Items, err)
	}
	if n, err := e.svc.GetCheckinStats(ctx, admin, ev.Event.ID); err != nil || n.Confirmed != 1 {
		t.Errorf("counters = %+v, %v", n, err)
	}
	// The registrant's own side does not change.
	if v := e.reg(t, adultStudent(t), reg); v.Registration.Status != events.RegConfirmed {
		t.Errorf("my registration = %+v", v.Registration)
	}
	if _, err := e.svc.GetMyTicket(ctx, adultStudent(t), reg); err != nil {
		t.Errorf("my ticket: %v", err)
	}

	e.orgs.setStatus(club, orgs.StatusActive)
	open("reactivated")
}

// TestSuspendedOrganiser_DoorStaysOpenWithoutNames (BE-251): an event that
// was published before the suspension still takes its attendees in: the
// scan is recorded and answered with its result, but with no name of the
// attendee or of who scanned first, also when an answer given before the
// suspension is replayed. The last scans show their times only. Everything
// else of the door stays a write of the suspended club (403).
func TestSuspendedOrganiser_DoorStaysOpenWithoutNames(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ev := e.doorEvent(t)
	early, earlyTicket := e.ticketOf(t, adultStudent(t), ev.Event.ID)
	late := persona(t, "club_member")
	lateReg, lateTicket := e.ticketOf(t, late, ev.Event.ID)
	e.clk.Set(doorStart)
	scanner, club := persona(t, "event_staff"), orgID("club_a")
	keyed := idempotency.WithKey(t.Context(), idempotency.Key{Scope: scanner.UserID.String() + ":POST /events/{event_id}/check-ins",
		Value: "kapi-1", Status: 200})
	in := qrInput(earlyTicket.Payload, uuid.NewV7(), e.clk.Now())
	first, err := e.svc.CreateCheckin(keyed, scanner, ev.Event.ID, in)
	if err != nil || first.Result != events.ResultOK || first.Attendee == "" {
		t.Fatalf("scan before the suspension = %+v, %v", first, err)
	}

	e.orgs.setStatus(club, orgs.StatusSuspended)
	nameless := func(what string, got events.CheckinResult, err error, want events.CheckinResultKind) {
		t.Helper()
		if err != nil || got.Result != want || got.Attendee != "" || got.Previous != nil && got.Previous.StaffDisplay != "" {
			t.Errorf("%s = %+v (previous %+v), %v; want %s without a name", what, got, got.Previous, err, want)
		}
	}
	got, err := e.svc.CreateCheckin(t.Context(), scanner, ev.Event.ID, qrInput(lateTicket.Payload, uuid.NewV7(), e.clk.Now()))
	nameless("a ticket", got, err, events.ResultOK)
	if v := e.reg(t, late, lateReg.Registration.ID); v.Registration.Status != events.RegCheckedIn {
		t.Errorf("registration after the scan = %s, want checked_in", v.Registration.Status)
	}
	got, err = e.svc.CreateCheckin(t.Context(), scanner, ev.Event.ID, qrInput(earlyTicket.Payload, uuid.NewV7(), e.clk.Now()))
	nameless("a ticket scanned before", got, err, events.ResultAlreadyCheckedIn)
	if got.Previous == nil || !got.Previous.CheckedInAt.Equal(*first.CheckedInAt) {
		t.Errorf("previous = %+v, want the first scan's time", got.Previous)
	}
	got, err = e.svc.CreateCheckin(keyed, scanner, ev.Event.ID, in)
	nameless("the replayed answer", got, err, events.ResultOK)
	got, err = e.svc.CreateCheckin(t.Context(), scanner, ev.Event.ID, in)
	nameless("the client's retry", got, err, events.ResultOK)

	list := func(a authz.Actor) []events.CheckinView {
		t.Helper()
		p, err := e.svc.ListCheckins(t.Context(), a, ev.Event.ID, 0, nil)
		if err != nil || len(p.Items) != 2 {
			t.Fatalf("last scans = %+v, %v", p.Items, err)
		}
		return p.Items
	}
	for _, c := range list(persona(t, "club_admin")) {
		if c.Attendee != "" || c.Checkin.ScannedAt.IsZero() {
			t.Errorf("a last scan of a suspended club = %+v", c)
		}
	}
	if n, err := e.svc.GetCheckinStats(t.Context(), scanner, ev.Event.ID); err != nil || n.CheckedIn != 2 {
		t.Errorf("counters = %+v, %v", n, err)
	}
	if p, err := e.svc.ListMyStaffEvents(t.Context(), scanner, events.MyEventsQuery{}); err != nil || len(p.Items) != 1 {
		t.Errorf("the scanner's door list = %+v, %v", p.Items, err)
	}
	_, err = e.svc.VoidCheckin(t.Context(), persona(t, "event_manager_a"), ev.Event.ID, *first.CheckinID, "Yanlış okutma")
	if !errors.Is(err, orgs.ErrOrgSuspended) {
		t.Errorf("void = %v, want 403 orgs.org_suspended", err)
	}
	_, err = e.svc.CancelEventRegistration(t.Context(), persona(t, "club_admin"), ev.Event.ID, early.Registration.ID, "Yer yok")
	if !errors.Is(err, orgs.ErrOrgSuspended) {
		t.Errorf("cancel = %v, want 403 orgs.org_suspended", err)
	}

	e.orgs.setStatus(club, orgs.StatusActive)
	for _, c := range list(scanner) {
		if c.Attendee == "" {
			t.Errorf("a last scan after the reactivation has no name: %+v", c)
		}
	}
	if got, err := e.svc.CreateCheckin(keyed, scanner, ev.Event.ID, in); err != nil || got.Attendee != first.Attendee {
		t.Errorf("replay after the reactivation = %+v, %v", got, err)
	}
	// A closed organiser takes no scan (409), as before.
	e.orgs.setStatus(club, orgs.StatusClosed)
	_, err = e.svc.CreateCheckin(t.Context(), scanner, ev.Event.ID, qrInput(lateTicket.Payload, uuid.NewV7(), e.clk.Now()))
	if !errors.Is(err, orgs.ErrInvalidState) {
		t.Errorf("a closed club's door = %v, want 409", err)
	}
}

// TestSuspendedOrganiser_ReplayedWriteShowsNobody (BE-251): the answer of a
// write names a person, and its replay is read again: replaying a decision,
// a cancellation or a staff entry made before the suspension is refused as
// the write itself would be.
func TestSuspendedOrganiser_ReplayedWriteShowsNobody(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	admin, club := persona(t, "club_admin"), orgID("club_a")
	manual := e.regEvent(t, func(in *events.EventInput) { in.RegistrationMode = events.ModeManual }, motivationField)
	pending := e.mustRegister(t, adultStudent(t), manual.Event.ID, motivation)
	other := e.mustRegister(t, newStudent(), manual.Event.ID, motivation)
	key := func(v string) context.Context {
		return idempotency.WithKey(t.Context(), idempotency.Key{Scope: admin.UserID.String() + ":" + v, Value: v, Status: 200})
	}
	writes := map[string]func() error{
		"decision": func() error {
			_, err := e.svc.DecideRegistration(key("karar"), admin, manual.Event.ID, pending.Registration.ID,
				events.Decision{Status: events.RegConfirmed})
			return err
		},
		"cancellation": func() error {
			_, err := e.svc.CancelEventRegistration(key("iptal"), admin, manual.Event.ID, other.Registration.ID, "Mükerrer başvuru")
			return err
		},
		"staff": func() error {
			_, err := e.svc.AddStaff(key("gorevli"), admin, manual.Event.ID, "event_staff@example.test", events.StaffScanner)
			return err
		},
	}
	for _, step := range []struct {
		status orgs.Status
		want   error
	}{{orgs.StatusActive, nil}, {orgs.StatusActive, nil}, {orgs.StatusSuspended, orgs.ErrOrgSuspended}, {orgs.StatusActive, nil}} {
		e.orgs.setStatus(club, step.status)
		for what, do := range writes {
			if err := do(); !errors.Is(err, step.want) {
				t.Errorf("%s, %s: %v, want %v", step.status, what, err, step.want)
			}
		}
	}
}

// TestSuspendedOrganiser_LiveBoardCountsWithoutNames (BE-251): a board
// opened before the suspension stays open and goes on counting, but a check-in
// made meanwhile carries no attendee; a board opened meanwhile is the same.
func TestSuspendedOrganiser_LiveBoardCountsWithoutNames(t *testing.T) {
	t.Parallel()
	l := newLiveEnv(t)
	ev := l.doorEvent(t)
	_, one := l.ticketOf(t, adultStudent(t), ev.Event.ID)
	_, two := l.ticketOf(t, persona(t, "club_member"), ev.Event.ID)
	l.clk.Set(doorStart)
	staff := persona(t, "event_staff")
	before := l.mustDialLive(t, "event_staff", ev.Event.ID)
	if m := readMsg(t, before); m["type"] != "snapshot" {
		t.Fatalf("snapshot = %v", m)
	}
	l.scan(t, staff, ev.Event.ID, one.Payload)
	if m := readMsg(t, before); m["type"] != "checkin" || m["attendee_display"] != "Ayla Y." {
		t.Fatalf("check-in before the suspension = %v", m)
	}
	readMsg(t, before) // its counters

	l.orgs.setStatus(orgID("club_a"), orgs.StatusSuspended)
	during := l.mustDialLive(t, "club_admin", ev.Event.ID)
	if m := readMsg(t, during); m["type"] != "snapshot" || m["checked_in"] != 1.0 {
		t.Fatalf("snapshot of a suspended club = %v", m)
	}
	l.scan(t, staff, ev.Event.ID, two.Payload)
	for who, c := range map[string]func() map[string]any{
		"opened before": func() map[string]any { return readMsg(t, before) },
		"opened during": func() map[string]any { return readMsg(t, during) },
	} {
		m := c()
		if _, named := m["attendee_display"]; m["type"] != "checkin" || named {
			t.Errorf("board %s: check-in = %v, want it without a name", who, m)
		}
		if m := c(); m["type"] != "stats" || m["checked_in"] != 2.0 {
			t.Errorf("board %s: counters = %v", who, m)
		}
	}
}

// TestSuspendedOrganiser_University (BE-251): the rule is the organiser's,
// whatever its kind.
func TestSuspendedOrganiser_University(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	rep, uni := persona(t, "university_rep"), orgID("uni_a")
	in := input("Kariyer Günü")
	ev, err := e.svc.CreateEvent(t.Context(), rep, uni, in)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range []orgs.Status{orgs.StatusActive, orgs.StatusSuspended, orgs.StatusActive} {
		e.orgs.setStatus(uni, st)
		var want error
		if st == orgs.StatusSuspended {
			want = orgs.ErrOrgSuspended
		}
		if _, err := e.svc.ListEventRegistrations(t.Context(), rep, ev.Event.ID, events.EventRegistrationQuery{}, events.Access{}); !errors.Is(err, want) {
			t.Errorf("%s university: %v, want %v", st, err, want)
		}
	}
	if _, err := e.svc.GetEventRegistration(t.Context(), rep, ev.Event.ID, uuid.NewV7(), events.Access{}); !errors.Is(err, problem.ErrNotFound) {
		t.Errorf("an unknown registration = %v, want 404", err)
	}
}
