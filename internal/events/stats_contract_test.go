package events_test

import (
	"slices"
	"testing"
	"time"
	"uuid"

	"koro/internal/events"
)

func TestStatsStore_Contract_Mem(t *testing.T) {
	t.Parallel()
	statsContract(t, func(*testing.T) (events.Store, world) {
		return events.NewMemStore(func() time.Time { return t0 }), memWorld()
	})
}

// statsContract is the event counts of the panels (BE-163): upcoming,
// held and cancelled events with the places kept and the check-ins of the
// held ones, and those of the held events that use check-in (BE-291; deltas: a fresh database may hold seed rows); one org's
// events of a range with their figures, drafts and other orgs left out,
// latest first and bounded.
func statsContract(t *testing.T, newStore func(t *testing.T) (events.Store, world)) {
	t.Helper()
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	from, to := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	setup := func(t *testing.T, s events.Store, w world, org uuid.UUID) (held events.Event) {
		t.Helper()
		ctx := t.Context()
		insert := func(e events.Event) events.Event {
			t.Helper()
			got, ok, err := s.InsertEvent(ctx, e)
			if err != nil || !ok {
				t.Fatalf("InsertEvent: %v %v", ok, err)
			}
			return got
		}
		by := w.user(t)
		past := row(org, by, "Geçmiş", time.Date(2026, 10, 5, 15, 0, 0, 0, time.UTC))
		past.CheckinEnabled = true
		held = insert(past)
		// Held without check-in: its place counts, but not in the attendance.
		if _, err := s.InsertRegistration(ctx, newReg(insert(row(org, by, "Okutmasız", time.Date(2026, 10, 4, 15, 0, 0, 0, time.UTC))),
			w.user(t), events.RegConfirmed)); err != nil {
			t.Fatal(err)
		}
		insert(row(org, by, "Gelecek", time.Date(2026, 10, 25, 15, 0, 0, 0, time.UTC)))
		cancelled := row(org, by, "İptal", time.Date(2026, 10, 7, 15, 0, 0, 0, time.UTC))
		cancelled.Status, cancelled.CancelledAt = events.StatusCancelled, &t0
		insert(cancelled)
		draft := row(org, by, "Taslak", time.Date(2026, 10, 8, 15, 0, 0, 0, time.UTC))
		draft.Status, draft.PublishedAt = events.StatusDraft, nil
		insert(draft)
		insert(row(org, by, "Eski", time.Date(2026, 8, 1, 15, 0, 0, 0, time.UTC)))
		// Four places kept (one stays confirmed, two check in through a ticket
		// as the door does, one is a no-show) and one waitlisted registration.
		at, staff := t0, w.user(t)
		for i, st := range []events.RegStatus{events.RegConfirmed, events.RegCheckedIn, events.RegCheckedIn, events.RegNoShow,
			events.RegWaitlisted} {
			in := st
			if st == events.RegCheckedIn {
				in = events.RegConfirmed
			}
			r := newReg(held, w.user(t), in)
			if st == events.RegNoShow {
				r.ConfirmedAt = &at
			}
			r, err := s.InsertRegistration(ctx, r)
			if err != nil {
				t.Fatalf("InsertRegistration %s: %v", st, err)
			}
			if st != events.RegCheckedIn {
				continue
			}
			if ok, err := s.ClaimSeat(ctx, org, held.ID); err != nil || !ok {
				t.Fatalf("ClaimSeat: %v %v", ok, err)
			}
			tk, ok, err := s.InsertTicket(ctx, org, newTicket(r, 1, "STAT000"+string(rune('0'+i))))
			if err != nil || !ok {
				t.Fatalf("InsertTicket: %v %v", ok, err)
			}
			if _, ok, err := s.CheckIn(ctx, org, events.Checkin{ID: uuid.NewV7(), EventID: held.ID, OrgID: org, RegistrationID: r.ID,
				TicketID: tk.ID, StaffUserID: staff, Method: events.MethodQR, ClientScanID: uuid.NewV7(), ScannedAt: at,
				ReceivedAt: at}); err != nil || !ok {
				t.Fatalf("CheckIn: %v %v", ok, err)
			}
		}
		return held
	}

	t.Run("event stats", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		org, other := w.org(t), w.org(t)
		orgs := []uuid.UUID{org}
		before, err := s.EventStats(ctx, orgs, from, to, now)
		if err != nil {
			t.Fatal(err)
		}
		setup(t, s, w, org)
		after, err := s.EventStats(ctx, orgs, from, to, now)
		if err != nil {
			t.Fatal(err)
		}
		d := events.EventStats{Upcoming: after.Upcoming - before.Upcoming, Held: after.Held - before.Held,
			Cancelled: after.Cancelled - before.Cancelled, Registered: after.Registered - before.Registered,
			CheckedIn: after.CheckedIn - before.CheckedIn,
			Attendance: events.Attendance{Registered: after.Attendance.Registered - before.Attendance.Registered,
				CheckedIn: after.Attendance.CheckedIn - before.Attendance.CheckedIn}}
		if want := (events.EventStats{Upcoming: 1, Held: 2, Cancelled: 1, Registered: 5, CheckedIn: 2,
			Attendance: events.Attendance{Registered: 4, CheckedIn: 2}}); d != want {
			t.Fatalf("event stats delta = %+v, want %+v", d, want)
		}
		// BE-296: the events of an org that is not asked for (the service
		// leaves the sensitive clubs out) count in upcoming only; without
		// any org the range has no figure.
		setup(t, s, w, other)
		withOther, err := s.EventStats(ctx, orgs, from, to, now)
		if err != nil {
			t.Fatal(err)
		}
		if withOther.Upcoming != after.Upcoming+1 {
			t.Fatalf("upcoming = %d, want %d", withOther.Upcoming, after.Upcoming+1)
		}
		withOther.Upcoming = after.Upcoming
		if withOther != after {
			t.Fatalf("event stats with another org's events = %+v, want %+v", withOther, after)
		}
		none, err := s.EventStats(ctx, nil, from, to, now)
		if want := (events.EventStats{Upcoming: after.Upcoming + 1}); err != nil || none != want {
			t.Fatalf("event stats of no org = %+v, %v; want %+v", none, err, want)
		}
	})

	t.Run("organisers", func(t *testing.T) {
		// BE-296: every org with an event of the range that left the draft
		// state, once, by ID: a cancelled event alone counts, a draft or an
		// event outside the range does not.
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		by, in := w.user(t), time.Date(2026, 10, 7, 15, 0, 0, 0, time.UTC)
		busy, cancelled, drafts, late := w.org(t), w.org(t), w.org(t), w.org(t)
		for _, e := range []struct {
			org uuid.UUID
			st  events.Status
			at  time.Time
		}{{busy, events.StatusPublished, from}, {busy, events.StatusCompleted, in}, {cancelled, events.StatusCancelled, in},
			{drafts, events.StatusDraft, in}, {late, events.StatusPublished, to}} {
			ev := row(e.org, by, "Etkinlik", e.at)
			ev.Status = e.st
			switch e.st {
			case events.StatusCancelled:
				ev.CancelledAt = &t0
			case events.StatusDraft:
				ev.PublishedAt = nil
			}
			if _, ok, err := s.InsertEvent(ctx, ev); err != nil || !ok {
				t.Fatalf("InsertEvent: %v %v", ok, err)
			}
		}
		got, err := s.Organisers(ctx, from, to)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.IsSortedFunc(got, uuid.UUID.Compare) {
			t.Errorf("organisers are not by ID: %v", got)
		}
		n := map[uuid.UUID]int{}
		for _, id := range got {
			n[id]++
		}
		if n[busy] != 1 || n[cancelled] != 1 || n[drafts] != 0 || n[late] != 0 {
			t.Fatalf("organisers = %v (busy %d, cancelled %d, drafts %d, late %d)", got, n[busy], n[cancelled], n[drafts], n[late])
		}
	})

	t.Run("org event figures", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		org, other := w.org(t), w.org(t)
		held := setup(t, s, w, org)
		setup(t, s, w, other)
		got, err := s.OrgEventFigures(ctx, []uuid.UUID{org}, from, to, true, 10)
		if err != nil {
			t.Fatal(err)
		}
		titles := make([]string, len(got))
		for i, f := range got {
			titles[i] = f.Title
			if f.OrgID != org {
				t.Fatalf("figures of another org: %+v", f)
			}
		}
		if want := []string{"Gelecek", "İptal", "Geçmiş", "Okutmasız"}; !slices.Equal(titles, want) {
			t.Fatalf("titles = %v, want %v", titles, want)
		}
		h := got[2]
		if h.EventID != held.ID || h.Registered != 4 || h.CheckedIn != 2 || h.NoShow != 1 || h.Status != events.StatusPublished {
			t.Fatalf("held figures = %+v", h)
		}
		for i, want := range []events.Attendance{{}, {}, {Registered: 4, CheckedIn: 2}, {}} {
			if a := got[i].Attendance(now); a != want || got[i].CheckinEnabled != (i == 2) {
				t.Fatalf("attendance of %s = %+v, want %+v (%+v)", got[i].Title, a, want, got[i])
			}
		}
		if two, err := s.OrgEventFigures(ctx, []uuid.UUID{org, other}, from, to, true, 4); err != nil || len(two) != 4 {
			t.Fatalf("bounded = %d, %v", len(two), err)
		}
		if none, err := s.OrgEventFigures(ctx, []uuid.UUID{uuid.NewV7()}, from, to, true, 10); err != nil || len(none) != 0 {
			t.Fatalf("unknown org = %v, %v", none, err)
		}
	})

	t.Run("events of a sensitive category", func(t *testing.T) {
		// BE-295: they are in an org's figures only when asked for, never
		// take a place of the bound otherwise, and count in no figure of the
		// platform's range (upcoming is the event list's).
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		org, by := w.org(t), w.user(t)
		setup(t, s, w, org)
		before, err := s.EventStats(ctx, []uuid.UUID{org}, from, to, now)
		if err != nil {
			t.Fatal(err)
		}
		insert := func(title string, st events.Status, start time.Time) events.Event {
			t.Helper()
			e := row(org, by, title, start)
			e.IsSensitiveCategory, e.CheckinEnabled, e.Status = true, true, st
			if st == events.StatusCancelled {
				e.CancelledAt = &t0
			}
			got, ok, err := s.InsertEvent(ctx, e)
			if err != nil || !ok {
				t.Fatalf("InsertEvent: %v %v", ok, err)
			}
			return got
		}
		past := insert("Hassas", events.StatusPublished, time.Date(2026, 10, 6, 15, 0, 0, 0, time.UTC))
		insert("Hassas iptal", events.StatusCancelled, time.Date(2026, 10, 3, 15, 0, 0, 0, time.UTC))
		insert("Hassas gelecek", events.StatusPublished, time.Date(2026, 10, 26, 15, 0, 0, 0, time.UTC))
		if _, err := s.InsertRegistration(ctx, newReg(past, w.user(t), events.RegConfirmed)); err != nil {
			t.Fatal(err)
		}
		after, err := s.EventStats(ctx, []uuid.UUID{org}, from, to, now)
		if err != nil {
			t.Fatal(err)
		}
		before.Upcoming++
		if after != before {
			t.Errorf("event stats = %+v, want %+v", after, before)
		}
		for _, tc := range []struct {
			sensitive bool
			limit     int
			want      []string
		}{
			{true, 10, []string{"Hassas gelecek", "Gelecek", "İptal", "Hassas", "Geçmiş", "Okutmasız", "Hassas iptal"}},
			{false, 10, []string{"Gelecek", "İptal", "Geçmiş", "Okutmasız"}},
			{false, 3, []string{"Gelecek", "İptal", "Geçmiş"}},
		} {
			figs, err := s.OrgEventFigures(ctx, []uuid.UUID{org}, from, to, tc.sensitive, tc.limit)
			if err != nil {
				t.Fatal(err)
			}
			titles := make([]string, len(figs))
			for i, f := range figs {
				titles[i] = f.Title
				if f.Sensitive && f.EventID == past.ID && f.Registered != 1 {
					t.Errorf("figures = %+v", f)
				}
			}
			if !slices.Equal(titles, tc.want) {
				t.Errorf("sensitive %v, limit %d: titles = %v, want %v", tc.sensitive, tc.limit, titles, tc.want)
			}
		}
	})

	t.Run("org event totals", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		org, other, quiet := w.org(t), w.org(t), w.org(t)
		setup(t, s, w, org)
		setup(t, s, w, other)
		// A sensitive-category event of org counts nowhere.
		sens := row(org, w.user(t), "Hassas", time.Date(2026, 10, 6, 15, 0, 0, 0, time.UTC))
		sens.IsSensitiveCategory = true
		got, ok, err := s.InsertEvent(ctx, sens)
		if err != nil || !ok {
			t.Fatalf("InsertEvent: %v %v", ok, err)
		}
		if _, err := s.InsertRegistration(ctx, newReg(got, w.user(t), events.RegConfirmed)); err != nil {
			t.Fatal(err)
		}
		totals, err := s.OrgEventTotals(ctx, []uuid.UUID{org, quiet}, from, to, now)
		if err != nil {
			t.Fatal(err)
		}
		// Past and upcoming count as events; the cancelled, the draft, the old and the sensitive do not;
		// the places are the past events', check-in or not (the upcoming one has none).
		if len(totals) != 1 || totals[org] != (events.EventTotals{Events: 3, Registered: 5}) {
			t.Fatalf("totals = %+v", totals)
		}
		// Everything before a day (BE-326): no lower bound but the zero time.
		totals, err = s.OrgEventTotals(ctx, []uuid.UUID{org}, time.Time{}, time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC), now)
		if err != nil || len(totals) != 1 || totals[org] != (events.EventTotals{Events: 2, Registered: 1}) {
			t.Fatalf("totals before a day = %+v, %v", totals, err)
		}
	})

	t.Run("count events", func(t *testing.T) {
		// BE-232: CountEvents counts what ListEvents lists for the same
		// filter over every page: the viewer's visibility, the organisers,
		// the end bound; an empty, non-nil OrgIDs counts nothing.
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		org, other, by := w.org(t), w.org(t), w.user(t)
		insert := func(e events.Event) {
			t.Helper()
			if _, ok, err := s.InsertEvent(ctx, e); err != nil || !ok {
				t.Fatalf("InsertEvent: %v %v", ok, err)
			}
		}
		soon := time.Date(2026, 10, 25, 15, 0, 0, 0, time.UTC)
		insert(row(org, by, "Yakında", soon))
		insert(row(org, by, "Yakında 2", soon.Add(24*time.Hour)))
		insert(row(org, by, "Geçti", time.Date(2026, 10, 5, 15, 0, 0, 0, time.UTC)))
		members := row(org, by, "Üyelere", soon)
		members.Visibility = events.VisibilityMembers
		insert(members)
		draft := row(org, by, "Taslak", soon)
		draft.Status, draft.PublishedAt = events.StatusDraft, nil
		insert(draft)
		insert(row(other, by, "Öteki", soon))

		for _, tc := range []struct {
			name string
			f    events.ListFilter
			want int
		}{
			{"anonymous upcoming", events.ListFilter{OrgIDs: []uuid.UUID{org}, EndsAfter: &now}, 2},
			{"anonymous any time", events.ListFilter{OrgIDs: []uuid.UUID{org}}, 3},
			{"member", events.ListFilter{Viewer: events.Viewer{MemberOrgs: []uuid.UUID{org}}, OrgIDs: []uuid.UUID{org}, EndsAfter: &now}, 3},
			{"two orgs", events.ListFilter{OrgIDs: []uuid.UUID{org, other}, EndsAfter: &now}, 3},
			{"no org", events.ListFilter{OrgIDs: []uuid.UUID{}}, 0},
		} {
			n, err := s.CountEvents(ctx, tc.f)
			rows, lerr := s.ListEvents(ctx, tc.f, nil, 100)
			if err != nil || lerr != nil || n != tc.want || len(rows) != n {
				t.Fatalf("%s: CountEvents = %d, %v; ListEvents = %d, %v; want %d", tc.name, n, err, len(rows), lerr, tc.want)
			}
		}
	})
}
