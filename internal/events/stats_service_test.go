package events_test

import (
	"testing"
	"time"

	"koro/internal/authz/authztest"
	"koro/internal/events"
)

// TestEventStats_SensitiveClubsLeftOut (BE-296; KVKK md. 6, 03 Y2): the
// platform's figures of a range hold no event of a sensitive club, as they
// hold none of a sensitive category (BE-295): held, cancelled, places kept,
// check-ins and attendance are what they were without it, in the range and
// on its day alone. Upcoming is the event list's.
func TestEventStats_SensitiveClubsLeftOut(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, st := t.Context(), e.svc.(events.Statistics)
	add := func(org, title string, at time.Time, status events.Status, regs ...events.RegStatus) {
		t.Helper()
		ev := row(authztest.ID(org), persona(t, "club_admin").UserID, title, at)
		ev.CheckinEnabled, ev.Status = true, status
		if status == events.StatusCancelled {
			ev.CancelledAt = &t0
		}
		ev, ok, err := e.mem.InsertEvent(ctx, ev)
		if err != nil || !ok {
			t.Fatalf("InsertEvent: %v %v", ok, err)
		}
		for _, s := range regs {
			r := newReg(ev, newStudent().UserID, s)
			r.ConfirmedAt = &t0
			if s == events.RegCheckedIn {
				r.CheckedInAt = &t0
			}
			if _, err := e.mem.InsertRegistration(ctx, r); err != nil {
				t.Fatalf("InsertRegistration: %v", err)
			}
		}
	}
	day := func(n int) time.Time { return t0.AddDate(0, 0, n) }
	add("club_a", "Açık", day(-5), events.StatusPublished, events.RegCheckedIn, events.RegNoShow)
	add("uni_a", "Üniversite", day(-3), events.StatusCompleted, events.RegCheckedIn)
	add("club_a", "İptal", day(-2), events.StatusCancelled)
	add("club_a", "Yakında", day(2), events.StatusPublished, events.RegConfirmed)
	ranges := [][2]time.Time{{day(-7), day(7)}, {day(-4), day(-3)}, {day(-7), day(-4)}, {day(-7), day(-3)}, {day(-2), day(-1)}}
	read := func() []events.EventStats {
		t.Helper()
		out := make([]events.EventStats, len(ranges))
		for i, r := range ranges {
			var err error
			if out[i], err = st.EventStats(ctx, r[0], r[1]); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	want := read()
	if w := (events.EventStats{Upcoming: 1, Held: 2, Cancelled: 1, Registered: 3, CheckedIn: 2,
		Attendance: events.Attendance{Registered: 3, CheckedIn: 2}}); want[0] != w {
		t.Fatalf("the open events = %+v, want %+v", want[0], w)
	}

	add("club_sensitive", "Hassas kulüp", day(-4), events.StatusPublished, events.RegCheckedIn, events.RegCheckedIn, events.RegNoShow)
	add("club_sensitive", "Hassas kulüp iptal", day(-2), events.StatusCancelled)
	add("club_sensitive", "Hassas kulüp yakında", day(3), events.StatusPublished, events.RegConfirmed)
	for i, got := range read() {
		w := want[i]
		w.Upcoming++
		if got != w {
			t.Errorf("%v: event stats = %+v, want %+v", ranges[i], got, w)
		}
	}
}
