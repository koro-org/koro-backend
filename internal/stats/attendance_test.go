package stats_test

import (
	"strconv"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz/authztest"
	"koro/internal/events"
	"koro/internal/stats"
)

// attendanceEvent is a held event of an attendance fixture: whether the
// door scans tickets, the places kept and the check-ins among them.
type attendanceEvent struct {
	checkin             bool
	registered, arrived int
}

// heldEvents fills the fake with what the events store itself reads for
// evs of the club (club_a), so that the panels and the store are tested as
// one definition.
func heldEvents(t *testing.T, f *fake, evs ...attendanceEvent) {
	t.Helper()
	ctx, at := t.Context(), now.Add(-48*time.Hour)
	s, club := events.NewMemStore(func() time.Time { return now }), authztest.ID("club_a")
	for i, ev := range evs {
		id := uuid.NewV7()
		e, ok, err := s.InsertEvent(ctx, events.Event{ID: id, OrgID: club, CreatedBy: uuid.NewV7(), Title: "Etkinlik", Slug: id.String(),
			Category: events.CategoryTalk, Format: events.FormatInPerson, StartsAt: at.Add(-time.Duration(i) * time.Hour), EndsAt: at.Add(time.Hour),
			Visibility: events.VisibilityPublic, Status: events.StatusPublished, PublishedAt: &at, RequiresRegistration: true,
			RegistrationMode: events.ModeAuto, CheckinEnabled: ev.checkin})
		if err != nil || !ok {
			t.Fatalf("InsertEvent: %v %v", ok, err)
		}
		for n := range ev.registered {
			r := events.Registration{ID: uuid.NewV7(), EventID: e.ID, OrgID: club, UserID: uuid.NewV7(), Status: events.RegConfirmed,
				Source: events.SourceWeb, ConfirmedAt: &at, AnswersPurgeAt: e.EndsAt.Add(24 * time.Hour)}
			if n < ev.arrived {
				r.Status, r.CheckedInAt = events.RegCheckedIn, &at
			}
			if _, err := s.InsertRegistration(ctx, r); err != nil {
				t.Fatalf("InsertRegistration: %v", err)
			}
		}
	}
	var err error
	if f.figures, err = s.OrgEventFigures(ctx, []uuid.UUID{club}, now.AddDate(0, 0, -30), now, true, 50); err != nil {
		t.Fatal(err)
	}
	if f.events, err = s.EventStats(ctx, []uuid.UUID{club}, now.AddDate(0, 0, -30), now, now); err != nil {
		t.Fatal(err)
	}
}

// TestAttendanceRate_OnlyEventsWithCheckIn (BE-291): the attendance rate of
// the club panel, the home page and the platform panel covers the events
// that use check-in, like event_attendance_rate of adminGetProductMetrics:
// nobody can be checked in at another event, so its registrations are not
// absences. Without such an event the rate is null, not 0; the counts of
// places kept stay those of every held event.
func TestAttendanceRate_OnlyEventsWithCheckIn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		evs        []attendanceEvent
		registered int
		want       *float64
	}{
		{"with and without check-in", []attendanceEvent{{true, 50, 40}, {false, 50, 0}}, 100, new(0.8)},
		{"check-in only", []attendanceEvent{{true, 10, 4}, {true, 10, 8}}, 20, new(0.6)},
		{"nobody came", []attendanceEvent{{true, 10, 0}, {false, 5, 0}}, 15, new(0.0)},
		{"no check-in at all", []attendanceEvent{{false, 50, 0}}, 50, nil},
		{"check-in without a registration", []attendanceEvent{{true, 0, 0}, {false, 5, 0}}, 5, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, svc := world(t)
			heldEvents(t, f, tc.evs...)
			club, admin := authztest.ID("club_a"), persona(t, "club_admin")
			check := func(panel string, registered int, got *float64) {
				t.Helper()
				if registered != tc.registered || (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
					t.Errorf("%s: registered = %d, rate = %s; want %d, %s", panel, registered, rateText(got), tc.registered, rateText(tc.want))
				}
			}
			c, err := svc.Club(t.Context(), admin, club, stats.RangeQuery{})
			if err != nil {
				t.Fatal(err)
			}
			check("getClubStats", c.Events.Registered, c.Events.AttendanceRate)
			h, err := svc.Home(t.Context(), admin, club)
			if err != nil {
				t.Fatal(err)
			}
			byKey := map[string]*float64{}
			for _, m := range h.Metrics {
				byKey[m.Key] = m.Value
			}
			check("getOrgHomeSummary", int(*byKey[stats.MetricRegistrations]), byKey[stats.MetricAttendanceRate])
			p, err := svc.Platform(t.Context(), persona(t, "platform_admin"), stats.RangeQuery{})
			if err != nil {
				t.Fatal(err)
			}
			check("getAdminStats", p.Events.Registered, p.Events.AttendanceRate)
		})
	}
}

// rateText prints a rate of a failure message.
func rateText(r *float64) string {
	if r == nil {
		return "null"
	}
	return strconv.FormatFloat(*r, 'f', -1, 64)
}
