//go:build integration

package events_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"koro/internal/directory"
	"koro/internal/events"
	"koro/internal/platform/db"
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

// pgSensitiveClubs is fakeCatalog with the sensitive clubs of the database.
type pgSensitiveClubs struct {
	fakeCatalog
	d *db.DB
}

func (c *pgSensitiveClubs) SensitiveOrgIDs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	found, err := directory.NewGormStore(c.d.ORM).SensitiveAmong(ctx, ids)
	out := map[uuid.UUID]bool{}
	for _, id := range found {
		out[id] = true
	}
	return out, err
}

// TestStats_AttendanceIsTheProductMetric (BE-291): over the same rows the
// Attendance of the panels and event_attendance_rate, which the SQL function
// koro_metrics_period defines for adminGetProductMetrics, are the same two
// figures: neither counts the event without check-in nor the cancelled one,
// nor (BE-296) the event of a sensitive category or of a sensitive club. The
// panels' side is the service's over a directory that reads the clubs table.
func TestStats_AttendanceIsTheProductMetric(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	var clubs pgSensitiveClubs
	env := newPGEnv(t, func(deps *events.Deps) { deps.Catalog = &clubs })
	d, s, w, org := env.d, env.store, env.w, env.org
	clubs.d = d
	by, university, sensitiveClub := w.user(t), w.university(t), w.org(t)
	for _, c := range []struct {
		org       uuid.UUID
		sensitive bool
	}{{org, false}, {sensitiveClub, true}} {
		category, reason := "technology", (*string)(nil)
		if c.sensitive {
			category, reason = "religious", new("religion")
		}
		if _, err := d.Pool.Exec(ctx, `INSERT INTO clubs (org_id, university_id, category, is_sensitive, sensitive_reason, sensitivity_set_at)
			VALUES ($1, $2, $3, $4, $5, CASE WHEN $4 THEN now() END)`, c.org, university, category, c.sensitive, reason); err != nil {
			t.Fatal(err)
		}
	}
	from, to := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	env.clk.Set(to)
	event := func(org uuid.UUID, title string, checkin, sensitive bool, st events.Status) events.Event {
		t.Helper()
		e := row(org, by, title, from.AddDate(0, 0, 5))
		e.CheckinEnabled, e.IsSensitiveCategory, e.Status = checkin, sensitive, st
		if st == events.StatusCancelled {
			e.CancelledAt = &t0
		}
		got, ok, err := s.InsertEvent(ctx, e)
		if err != nil || !ok {
			t.Fatalf("InsertEvent: %v %v", ok, err)
		}
		return got
	}
	scanned := []events.Event{event(org, "Okutmalı", true, false, events.StatusPublished),
		event(org, "Hassas kategori", true, true, events.StatusPublished),
		event(sensitiveClub, "Hassas kulüp", true, false, events.StatusPublished)}
	others := []events.Event{event(org, "Okutmasız", false, false, events.StatusPublished),
		event(org, "İptal", true, false, events.StatusCancelled)}
	// 12 places, 10 of them checked in: both figures reach the metric's threshold of 10.
	for i := range 12 {
		u, status, checkedIn := w.user(t), events.RegNoShow, (*time.Time)(nil)
		if i < 10 {
			status, checkedIn = events.RegCheckedIn, &t0
		}
		for _, e := range scanned {
			if _, err := d.Pool.Exec(ctx, `INSERT INTO event_registrations (event_id, org_id, user_id, status, source, confirmed_at,
				checked_in_at, answers_purge_at) VALUES ($1, $2, $3, $4, 'web', $5, $6, now() + interval '90 days')`,
				e.ID, e.OrgID, u, string(status), t0, checkedIn); err != nil {
				t.Fatal(err)
			}
		}
		for _, e := range others {
			if _, err := s.InsertRegistration(ctx, newReg(e, u, events.RegConfirmed)); err != nil {
				t.Fatal(err)
			}
		}
	}
	st, err := env.svc.(events.Statistics).EventStats(ctx, from, to)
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
