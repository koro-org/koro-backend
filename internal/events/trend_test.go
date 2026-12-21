package events_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/events"
	"koro/internal/platform/civil"
)

func TestTrendStore_Contract_Mem(t *testing.T) {
	t.Parallel()
	trendContract(t, func(*testing.T) (events.Store, world) {
		return events.NewMemStore(func() time.Time { return t0 }), memWorld()
	})
}

// trendNow is 2026-10-15 15:00 in Istanbul.
var trendNow = time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)

// addEvent stores e.
func addEvent(t *testing.T, s events.Store, e events.Event) events.Event {
	t.Helper()
	got, ok, err := s.InsertEvent(t.Context(), e)
	if err != nil || !ok {
		t.Fatalf("InsertEvent %s: %v %v", e.Title, ok, err)
	}
	return got
}

// addPlace stores a registration confirmed at from and, unless until is
// zero, cancelled at until.
func addPlace(t *testing.T, s events.Store, e events.Event, user uuid.UUID, from, until time.Time) {
	t.Helper()
	r := newReg(e, user, events.RegConfirmed)
	r.ConfirmedAt = &from
	r, err := s.InsertRegistration(t.Context(), r)
	if err != nil {
		t.Fatalf("InsertRegistration: %v", err)
	}
	if until.IsZero() {
		return
	}
	by := events.ByUser
	r.Status, r.CancelledAt, r.CancelledByKind = events.RegCancelled, &until, &by
	if _, err := s.UpdateRegistration(t.Context(), r); err != nil {
		t.Fatalf("UpdateRegistration: %v", err)
	}
}

// trendContract is the event choice and the daily changes of the
// registration trend (BE-293).
func trendContract(t *testing.T, newStore func(t *testing.T) (events.Store, world)) {
	t.Helper()

	t.Run("events", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		org, other, by := w.org(t), w.org(t), w.user(t)
		users := []uuid.UUID{w.user(t), w.user(t)}
		day := 24 * time.Hour
		add := func(o uuid.UUID, title string, at time.Time, places int, change func(*events.Event)) events.Event {
			t.Helper()
			e := row(o, by, title, at)
			if change != nil {
				change(&e)
			}
			e = addEvent(t, s, e)
			for _, u := range users[:places] {
				addPlace(t, s, e, u, t0, time.Time{})
			}
			return e
		}
		draft := func(e *events.Event) { e.Status, e.PublishedAt = events.StatusDraft, nil }
		cancelled := func(e *events.Event) { e.Status, e.CancelledAt = events.StatusCancelled, &t0 }
		open := func(e *events.Event) { e.RequiresRegistration = false }
		sensitive := func(e *events.Event) { e.IsSensitiveCategory = true }
		completed := func(e *events.Event) { e.Status = events.StatusCompleted }

		add(org, "Taslak Yakın", trendNow.Add(1*day), 0, draft)
		add(org, "İptal Yakın", trendNow.Add(2*day), 2, cancelled)
		add(org, "Kayıtsız Yakın", trendNow.Add(3*day), 0, open)
		sensNext := add(org, "Hassas Yakın", trendNow.Add(4*day), 0, sensitive)
		next := add(org, "Sıradaki", trendNow.Add(5*day), 0, nil)
		add(org, "Sonraki", trendNow.Add(6*day), 0, nil)
		add(other, "Başka Kulüp Yakın", trendNow.Add(time.Hour), 0, nil)

		add(org, "Süren", trendNow.Add(-30*time.Minute), 2, nil) // ends in 30 minutes
		add(org, "İptal Geçmiş", trendNow.Add(-1*day), 2, cancelled)
		add(org, "Taslak Geçmiş", trendNow.Add(-2*day), 0, draft)
		add(org, "Kayıtsız Geçmiş", trendNow.Add(-3*day), 0, open)
		add(org, "Az Kayıtlı", trendNow.Add(-4*day), 1, nil)
		sensPrev := add(org, "Hassas Geçmiş", trendNow.Add(-5*day), 2, sensitive)
		prev := add(org, "Önceki", trendNow.Add(-6*day), 2, completed)
		add(org, "Daha Önceki", trendNow.Add(-7*day), 2, nil)
		add(other, "Başka Kulüp Geçmiş", trendNow.Add(-2*time.Hour), 2, nil)

		ahead := events.TrendFilter{From: trendNow, To: trendNow.Add(30 * day)}
		back := events.TrendFilter{From: trendNow.Add(-30 * day), To: trendNow}
		withSensitive := func(f events.TrendFilter) events.TrendFilter { f.Sensitive = true; return f }
		for name, tc := range map[string]struct {
			last bool
			org  uuid.UUID
			f    events.TrendFilter
			want uuid.UUID
		}{
			"next":                   {org: org, f: ahead, want: next.ID},
			"next, sensitive too":    {org: org, f: withSensitive(ahead), want: sensNext.ID},
			"next, out of the range": {org: org, f: events.TrendFilter{From: trendNow, To: next.StartsAt}},
			"next of nobody":         {org: uuid.NewV7(), f: ahead},
			"last":                   {last: true, org: org, f: back, want: prev.ID},
			"last, sensitive too":    {last: true, org: org, f: withSensitive(back), want: sensPrev.ID},
			"last, out of the range": {last: true, org: org, f: events.TrendFilter{From: trendNow.Add(-5 * day), To: trendNow}},
		} {
			var e events.TrendEvent
			var ok bool
			var err error
			if tc.last {
				e, ok, err = s.LastTrendEvent(ctx, tc.org, tc.f, trendNow, 2)
			} else {
				e, ok, err = s.NextTrendEvent(ctx, tc.org, tc.f)
			}
			if err != nil || ok != (tc.want != uuid.Nil()) || e.EventID != tc.want {
				t.Errorf("%s = %+v %v %v, want %v", name, e, ok, err, tc.want)
			}
		}
		if e, _, _ := s.NextTrendEvent(ctx, org, ahead); e.Title != "Sıradaki" || !e.StartsAt.Equal(next.StartsAt) {
			t.Errorf("next event = %+v", e)
		}
	})

	t.Run("changes", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		org, by := w.org(t), w.user(t)
		e := addEvent(t, s, row(org, by, "Günler", trendNow.Add(72*time.Hour)))
		noise := addEvent(t, s, row(org, by, "Gürültü", trendNow.Add(96*time.Hour)))
		late := time.Date(2026, 10, 9, 21, 30, 0, 0, time.UTC) // the 10th, 00:30 in Istanbul
		noon := time.Date(2026, 10, 9, 9, 0, 0, 0, time.UTC)   // the 9th
		addPlace(t, s, e, w.user(t), noon, time.Time{})
		addPlace(t, s, e, w.user(t), late, time.Time{})
		addPlace(t, s, e, w.user(t), noon, late)                                                         // cancelled the day after
		addPlace(t, s, e, w.user(t), noon, trendNow.Add(time.Minute))                                    // cancelled after the read
		addPlace(t, s, e, w.user(t), trendNow, time.Time{})                                              // at the instant of the read
		addPlace(t, s, e, w.user(t), trendNow.Add(time.Minute), time.Time{})                             // after it
		addPlace(t, s, noise, w.user(t), noon, time.Time{})                                              // another event
		if _, err := s.InsertRegistration(ctx, newReg(e, w.user(t), events.RegWaitlisted)); err != nil { // holds no place
			t.Fatal(err)
		}
		got, err := s.RegistrationChanges(ctx, org, e.ID, trendNow)
		if err != nil {
			t.Fatal(err)
		}
		want := []events.DayChange{{Day: civil.Date{Year: 2026, Month: 10, Day: 9}, Change: 3},
			{Day: civil.Date{Year: 2026, Month: 10, Day: 10}, Change: 0}, {Day: civil.Date{Year: 2026, Month: 10, Day: 15}, Change: 1}}
		if !slices.Equal(got, want) {
			t.Fatalf("changes = %+v, want %+v", got, want)
		}
		if none, err := s.RegistrationChanges(ctx, w.org(t), e.ID, trendNow); err != nil || len(none) != 0 {
			t.Fatalf("under another org = %+v, %v", none, err)
		}
	})

	t.Run("active orgs", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		by := w.user(t)
		from, to := trendNow.Add(-72*time.Hour), trendNow.Add(72*time.Hour)
		in, sens, upcoming, old, cancelled := w.org(t), w.org(t), w.org(t), w.org(t), w.org(t)
		addEvent(t, s, row(in, by, "Yapıldı", from))
		done := row(in, by, "Yapıldı 2", trendNow)
		done.Status = events.StatusCompleted
		addEvent(t, s, done)
		se := row(sens, by, "Hassas", trendNow.Add(-time.Hour))
		se.IsSensitiveCategory = true
		addEvent(t, s, se)
		addEvent(t, s, row(upcoming, by, "Gelecek", trendNow.Add(time.Hour)))
		addEvent(t, s, row(old, by, "Eski", from.Add(-time.Second)))
		c := row(cancelled, by, "İptal", trendNow.Add(-time.Hour))
		c.Status, c.CancelledAt = events.StatusCancelled, &t0
		addEvent(t, s, c)
		got, err := s.ActiveOrgs(t.Context(), from, to, trendNow)
		if err != nil {
			t.Fatal(err)
		}
		for name, tc := range map[string]struct {
			org  uuid.UUID
			want int
		}{"held": {in, 1}, "sensitive category": {sens, 0}, "upcoming": {upcoming, 0}, "before the range": {old, 0},
			"cancelled": {cancelled, 0}} {
			n := 0
			for _, id := range got {
				if id == tc.org {
					n++
				}
			}
			if n != tc.want {
				t.Errorf("%s: listed %d times, want %d", name, n, tc.want)
			}
		}
	})
}

// series reads the points as "days_left:registered".
func series(tr *events.EventTrend) string {
	if tr == nil {
		return "none"
	}
	var out []string
	for _, p := range tr.Points {
		out = append(out, fmt.Sprintf("%d:%d", p.DaysLeft, p.Registered))
	}
	return strings.Join(out, " ")
}

// TestRegistrationTrend_DayByDay (BE-293): the next event's places at the
// end of every Istanbul day up to now, days without a change included, and
// the previous event's up to its start; without a next event nothing is
// compared.
func TestRegistrationTrend_DayByDay(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, now := t.Context(), e.clk.Now()
	st := e.svc.(events.Statistics)
	org, by := uuid.NewV7(), uuid.NewV7()
	day := 24 * time.Hour

	held := addEvent(t, e.mem, row(org, by, "Önceki", now.Add(-10*day)))
	for i := range events.TrendMinRegistered {
		addPlace(t, e.mem, held, uuid.NewV7(), held.StartsAt.Add(-time.Duration(3-i/5)*day), time.Time{}) // five 3 days before, five 2 days before
	}
	addPlace(t, e.mem, held, uuid.NewV7(), held.StartsAt.Add(-3*day), held.StartsAt.Add(-day)) // gave the place up
	addPlace(t, e.mem, held, uuid.NewV7(), held.StartsAt.Add(time.Minute), time.Time{})        // at the door: after the start

	got, err := st.RegistrationTrend(ctx, org, false)
	if err != nil || got.Next != nil || got.Previous != nil {
		t.Fatalf("without a next event = %+v, %v", got, err)
	}

	next := addEvent(t, e.mem, row(org, by, "Sıradaki", now.Add(5*day)))
	if got, err = st.RegistrationTrend(ctx, org, false); err != nil {
		t.Fatal(err)
	}
	if got.Next == nil || got.Next.EventID != next.ID || series(got.Next) != "5:0" {
		t.Fatalf("next without a registration = %s", series(got.Next))
	}
	if got.Previous == nil || got.Previous.EventID != held.ID || series(got.Previous) != "3:6 2:11 1:10 0:10" {
		t.Fatalf("previous = %s", series(got.Previous))
	}

	addPlace(t, e.mem, next, uuid.NewV7(), now.Add(-3*day), time.Time{})
	addPlace(t, e.mem, next, uuid.NewV7(), now, time.Time{})
	if got, err = st.RegistrationTrend(ctx, org, false); err != nil || series(got.Next) != "8:1 7:1 6:1 5:2" {
		t.Fatalf("next = %s, %v", series(got.Next), err)
	}
	if last := got.Next.Points[3]; last.Day != civil.Today(now) {
		t.Fatalf("the last point is %v, want today", last.Day)
	}
}

// TestRegistrationTrend_Bounds (BE-293): an event that starts more than
// TrendMaxDays ahead is not next; a trend goes back TrendMaxDays days and its
// first point holds the earlier registrations; one place fewer than
// TrendMinRegistered, or a start more than a year ago, is no comparison.
func TestRegistrationTrend_Bounds(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, now := t.Context(), e.clk.Now()
	st := e.svc.(events.Statistics)
	org, by := uuid.NewV7(), uuid.NewV7()
	day := 24 * time.Hour

	addEvent(t, e.mem, row(org, by, "Çok Uzak", now.Add((events.TrendMaxDays+1)*day)))
	if got, err := st.RegistrationTrend(ctx, org, true); err != nil || got.Next != nil {
		t.Fatalf("next = %+v, %v", got.Next, err)
	}
	next := addEvent(t, e.mem, row(org, by, "Yakın", now.Add(2*day)))
	addPlace(t, e.mem, next, uuid.NewV7(), now.Add(-500*day), time.Time{})

	few := addEvent(t, e.mem, row(org, by, "Dokuz Kayıt", now.Add(-day)))
	old := addEvent(t, e.mem, row(org, by, "Geçen Yıldan Eski", now.AddDate(-1, 0, 0).Add(-time.Minute)))
	for i := range events.TrendMinRegistered {
		addPlace(t, e.mem, old, uuid.NewV7(), old.StartsAt.Add(-day), time.Time{})
		if i > 0 {
			addPlace(t, e.mem, few, uuid.NewV7(), few.StartsAt.Add(-day), time.Time{})
		}
	}
	got, err := st.RegistrationTrend(ctx, org, true)
	if err != nil || got.Previous != nil {
		t.Fatalf("previous = %s, %v", series(got.Previous), err)
	}
	p := got.Next.Points
	if len(p) != events.TrendMaxDays-1 || p[0].DaysLeft != events.TrendMaxDays || p[0].Registered != 1 || p[len(p)-1].DaysLeft != 2 {
		t.Fatalf("%d points from %+v to %+v", len(p), p[0], p[len(p)-1])
	}
}
