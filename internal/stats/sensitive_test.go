package stats_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz/authztest"
	"koro/internal/events"
	"koro/internal/stats"
)

// panelEvent is an event of club_a in sensitiveWorld.
type panelEvent struct {
	title                      string
	start                      time.Duration // from now
	status                     events.Status
	sensitive                  bool
	arrived, absent, confirmed int // registrations by state
}

var panelEvents = []panelEvent{
	{title: "Hassas yakında", start: 24 * time.Hour, status: events.StatusPublished, sensitive: true, confirmed: 5},
	{title: "Yakında", start: 72 * time.Hour, status: events.StatusPublished, confirmed: 2},
	{title: "Hassas", start: -24 * time.Hour, status: events.StatusPublished, sensitive: true, arrived: 7, absent: 4},
	{title: "Hassas iptal", start: -25 * time.Hour, status: events.StatusCancelled, sensitive: true},
	{title: "Geçmiş", start: -26 * time.Hour, status: events.StatusCompleted, arrived: 12, absent: 3},
	{title: "Eski", start: -72 * time.Hour, status: events.StatusPublished, arrived: 1, absent: 1},
}

// sensitiveWorld is world with club_a's events in the events store itself:
// panelEvents, or without sensitive those that are not of a sensitive
// category. The event IDs are the titles', the same in both.
func sensitiveWorld(t *testing.T, sensitive bool) (*fake, stats.Service) {
	t.Helper()
	f, svc := world(t)
	ctx, club, at := t.Context(), authztest.ID("club_a"), now.Add(-240*time.Hour)
	f.evStore = events.NewMemStore(func() time.Time { return now })
	for _, ev := range panelEvents {
		if ev.sensitive && !sensitive {
			continue
		}
		id, start := authztest.ID(ev.title), now.Add(ev.start)
		e := events.Event{ID: id, OrgID: club, CreatedBy: uuid.NewV7(), Title: ev.title, Slug: id.String(),
			Category: events.CategoryTalk, Format: events.FormatInPerson, StartsAt: start, EndsAt: start.Add(time.Hour),
			Visibility: events.VisibilityPublic, Status: ev.status, PublishedAt: &at, RequiresRegistration: true,
			RegistrationMode: events.ModeAuto, CheckinEnabled: true, IsSensitiveCategory: ev.sensitive}
		if ev.status == events.StatusCancelled {
			e.CancelledAt = &at
		}
		if _, ok, err := f.evStore.InsertEvent(ctx, e); err != nil || !ok {
			t.Fatalf("InsertEvent: %v %v", ok, err)
		}
		f.summaries[id] = events.EventSummary{ID: id, OrgID: club, Title: ev.title, Status: ev.status, StartsAt: start,
			EndsAt: e.EndsAt, Visibility: e.Visibility, Sensitive: ev.sensitive}
		for st, n := range map[events.RegStatus]int{events.RegCheckedIn: ev.arrived, events.RegNoShow: ev.absent, events.RegConfirmed: ev.confirmed} {
			for range n {
				r := events.Registration{ID: uuid.NewV7(), EventID: id, OrgID: club, UserID: uuid.NewV7(), Status: st,
					Source: events.SourceWeb, ConfirmedAt: &at, AnswersPurgeAt: e.EndsAt.Add(24 * time.Hour)}
				if st == events.RegCheckedIn {
					r.CheckedInAt = &start
				}
				if _, err := f.evStore.InsertRegistration(ctx, r); err != nil {
					t.Fatalf("InsertRegistration: %v", err)
				}
			}
		}
	}
	return f, svc
}

// panelRanges are the default range, the day of the sensitive event alone,
// and periods that differ by that day.
var panelRanges = []stats.RangeQuery{{}, {From: "2026-10-30", To: "2026-10-30"}, {From: "2026-10-28", To: "2026-10-30"},
	{From: "2026-10-28", To: "2026-10-29"}, {From: "2026-10-30", To: "2026-11-30"}, {From: "2026-10-31", To: "2026-11-30"}}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestSensitiveCategory_PlatformStaffReadThePanelsWithoutIt (BE-295; KVKK
// md. 6, 03 Y2): platform_admin gets from getClubStats and
// getOrgHomeSummary, byte for byte and in every range, what the club would
// answer without its events of a sensitive category; so no total, list,
// next event, rate or difference between two of them speaks of one. The
// figures of getAdminStats are over the same events.
func TestSensitiveCategory_PlatformStaffReadThePanelsWithoutIt(t *testing.T) {
	t.Parallel()
	_, with := sensitiveWorld(t, true)
	_, without := sensitiveWorld(t, false)
	ctx, pad, club := t.Context(), persona(t, "platform_admin"), authztest.ID("club_a")
	for _, q := range panelRanges {
		got, err := with.Club(ctx, pad, club, q)
		if err != nil {
			t.Fatal(err)
		}
		want, err := without.Club(ctx, pad, club, q)
		if err != nil {
			t.Fatal(err)
		}
		if g, w := asJSON(t, got), asJSON(t, want); g != w {
			t.Errorf("getClubStats %+v = %s\nwant %s", q, g, w)
		}
		p, err := with.Platform(ctx, pad, q)
		if err != nil {
			t.Fatal(err)
		}
		pw, err := without.Platform(ctx, pad, q)
		if err != nil {
			t.Fatal(err)
		}
		if p.Events.Upcoming != 2 { // the event list's: every published event
			t.Errorf("upcoming = %d, want 2", p.Events.Upcoming)
		}
		if p.Events.Upcoming = pw.Events.Upcoming; asJSON(t, p) != asJSON(t, pw) {
			t.Errorf("getAdminStats %+v = %+v, want %+v", q, p.Events, pw.Events)
		}
		if p.Events.Registered != got.Events.Registered || p.Events.CheckedIn != got.Events.CheckedIn || p.Events.CancelledInRange != got.Events.Cancelled {
			t.Errorf("%+v: the platform's figures %+v are not its only club's %+v", q, p.Events, got.Events)
		}
	}
	got, err := with.Home(ctx, pad, club)
	if err != nil {
		t.Fatal(err)
	}
	want, err := without.Home(ctx, pad, club)
	if err != nil {
		t.Fatal(err)
	}
	if g, w := asJSON(t, got), asJSON(t, want); g != w {
		t.Errorf("getOrgHomeSummary = %s\nwant %s", g, w)
	}
	if got.NextEvent == nil || got.NextEvent.Title != "Yakında" {
		t.Errorf("next event = %+v, want the next one that is not of a sensitive category", got.NextEvent)
	}
	// The event filter does not take one either: the answer of an unknown event.
	for _, svc := range []stats.Service{with, without} {
		_, err := svc.Club(ctx, pad, club, stats.RangeQuery{EventID: authztest.ID("Hassas").String()})
		wantStatus(t, err, http.StatusUnprocessableEntity)
	}
}

// TestSensitiveCategory_ClubAdminReadsEveryEvent (BE-295): the club's own
// figures are over all of its events, those of a sensitive category
// included, in the panel, its event filter and the home page.
func TestSensitiveCategory_ClubAdminReadsEveryEvent(t *testing.T) {
	t.Parallel()
	_, svc := sensitiveWorld(t, true)
	ctx, admin, club := t.Context(), persona(t, "club_admin"), authztest.ID("club_a")
	st, err := svc.Club(ctx, admin, club, stats.RangeQuery{From: "2026-10-01", To: "2026-11-30"})
	if err != nil {
		t.Fatal(err)
	}
	e := st.Events
	if e.Count != 5 || e.Cancelled != 1 || e.Registered != 28 || e.CheckedIn != 20 || e.NoShow != 8 || e.AttendanceRegistered != 28 ||
		e.AttendanceCheckedIn != 20 || len(e.Items) != 6 || e.Items[2].Title != "Hassas" || e.Items[2].Registered != 11 {
		t.Errorf("events = %+v", e)
	}
	one, err := svc.Club(ctx, admin, club, stats.RangeQuery{EventID: authztest.ID("Hassas").String()})
	if err != nil {
		t.Fatal(err)
	}
	if e := one.Events; len(e.Items) != 1 || e.Registered != 11 || e.CheckedIn != 7 {
		t.Errorf("the event alone = %+v", e)
	}
	h, err := svc.Home(ctx, admin, club)
	if err != nil {
		t.Fatal(err)
	}
	if h.NextEvent == nil || h.NextEvent.Title != "Hassas yakında" || h.NextEvent.Registered != 5 {
		t.Errorf("next event = %+v", h.NextEvent)
	}
	if got, want := metrics(h), "members=0 registrations=28 attendance_rate=0.714 sponsorship_orders=0"; got != want {
		t.Errorf("metrics = %q, want %q", got, want)
	}
}
