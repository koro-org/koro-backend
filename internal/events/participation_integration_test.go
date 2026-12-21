//go:build integration

package events_test

import (
	"testing"
	"time"

	"koro/internal/events"
	"koro/internal/platform/testutil"
)

func TestStore_ParticipationContract_Gorm(t *testing.T) {
	t.Parallel()
	participationContract(t, func(t *testing.T) (events.Store, world) {
		d := testutil.NewDB(t)
		return events.NewGormStore(d.ORM), pgWorld(d)
	})
}

func TestStatsStore_Contract_Gorm(t *testing.T) {
	t.Parallel()
	statsContract(t, func(t *testing.T) (events.Store, world) {
		d := testutil.NewDB(t)
		return events.NewGormStore(d.ORM), pgWorld(d)
	})
}

// TestStats_AttendanceIsTheProductMetric (BE-291): over the same rows the
// Attendance of the panels and event_attendance_rate, which the SQL function
// koro_metrics_period defines for adminGetProductMetrics, are the same two
// figures: neither counts the event without check-in nor the cancelled one.
func TestStats_AttendanceIsTheProductMetric(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testutil.NewDB(t)
	s, w := events.NewGormStore(d.ORM), pgWorld(d)
	org, by := w.org(t), w.user(t)
	from, to := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	event := func(title string, checkin bool, st events.Status) events.Event {
		t.Helper()
		e := row(org, by, title, from.AddDate(0, 0, 5))
		e.CheckinEnabled, e.Status = checkin, st
		if st == events.StatusCancelled {
			e.CancelledAt = &t0
		}
		got, ok, err := s.InsertEvent(ctx, e)
		if err != nil || !ok {
			t.Fatalf("InsertEvent: %v %v", ok, err)
		}
		return got
	}
	scanned := event("Okutmalı", true, events.StatusPublished)
	others := []events.Event{event("Okutmasız", false, events.StatusPublished), event("İptal", true, events.StatusCancelled)}
	// 12 places, 10 of them checked in: both figures reach the metric's threshold of 10.
	for i := range 12 {
		u, status, checkedIn := w.user(t), events.RegNoShow, (*time.Time)(nil)
		if i < 10 {
			status, checkedIn = events.RegCheckedIn, &t0
		}
		if _, err := d.Pool.Exec(ctx, `INSERT INTO event_registrations (event_id, org_id, user_id, status, source, confirmed_at,
			checked_in_at, answers_purge_at) VALUES ($1, $2, $3, $4, 'web', $5, $6, now() + interval '90 days')`,
			scanned.ID, org, u, string(status), t0, checkedIn); err != nil {
			t.Fatal(err)
		}
		for _, e := range others {
			if _, err := s.InsertRegistration(ctx, newReg(e, u, events.RegConfirmed)); err != nil {
				t.Fatal(err)
			}
		}
	}
	st, err := s.EventStats(ctx, from, to, to)
	if err != nil {
		t.Fatal(err)
	}
	var metric events.Attendance
	if err := d.Pool.QueryRow(ctx, `SELECT numerator, denominator FROM public.koro_metrics_period($1, $2)
		WHERE metric = 'event_attendance_rate'`, from, to).Scan(&metric.CheckedIn, &metric.Registered); err != nil {
		t.Fatal(err)
	}
	if want := (events.Attendance{Registered: 12, CheckedIn: 10}); st.Attendance != want || metric != want {
		t.Fatalf("attendance: panels %+v, product metric %+v; want %+v", st.Attendance, metric, want)
	}
}
