//go:build integration

package kvkk_test

import (
	"testing"
	"time"

	"koro/internal/kvkk"
	"koro/internal/platform/civil"
	"koro/internal/platform/testutil"
)

// TestGormMetrics_MatchesCatalogue (BE-164): the SQL functions of 000172
// return exactly the metrics of kvkk.PeriodMetrics / CurrentMetrics, in
// order and with their units, and a snapshot writes one row per stock
// metric (a rerun of the day overwrites).
func TestGormMetrics_MatchesCatalogue(t *testing.T) {
	t.Parallel()
	d := testutil.NewDB(t)
	s := kvkk.NewGormMetrics(d.ORM)
	now := time.Now().UTC()
	check := func(name string, got []kvkk.Metric, err error, want []kvkk.MetricDef) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(got) != len(want) {
			t.Fatalf("%s: %d metrics, want %d", name, len(got), len(want))
		}
		for i, m := range got {
			if m.Code != want[i].Code || m.Unit != want[i].Unit || m.Suppressed {
				t.Errorf("%s[%d] = %+v, want %+v (empty world: nothing suppressed)", name, i, m, want[i])
			}
		}
	}
	got, err := s.Period(t.Context(), now.AddDate(0, 0, -30), now)
	check("Period", got, err, kvkk.PeriodMetrics)
	got, err = s.Current(t.Context(), now)
	check("Current", got, err, kvkk.CurrentMetrics)
	for range 2 {
		n, err := s.Snapshot(t.Context(), civil.Today(now), now)
		if err != nil || n != len(kvkk.CurrentMetrics) {
			t.Fatalf("Snapshot = %d, %v", n, err)
		}
	}
	// BE-293: the history reads the stored days of one metric, its bounds included.
	today, future := civil.Today(now), civil.Today(now).AddDays(1)
	if _, err := d.Pool.Exec(t.Context(), `INSERT INTO product_metrics_daily (day, metric, unit, numerator, denominator, value, suppressed, taken_at)
		VALUES ($1::date - 7, 'verified_active_students', 'count', NULL, 40, NULL, true, now()),
		       ($1::date - 6, 'verified_active_students', 'count', 12, 40, 12, false, now()),
		       ($1::date - 6, 'verified_clubs', 'count', 3, 4, 3, false, now())`, today.String()); err != nil {
		t.Fatal(err)
	}
	days, err := s.Daily(t.Context(), kvkk.MetricVerifiedActiveStudents, today.AddDays(-7), future)
	if err != nil || len(days) != 3 || days[0].Day != today.AddDays(-7) || !days[0].Suppressed || days[0].Numerator != nil ||
		days[1].Numerator == nil || *days[1].Numerator != 12 || days[1].Suppressed || days[2].Day != today || *days[2].Numerator != 0 {
		t.Fatalf("Daily = %+v, %v", days, err)
	}
	if days, err = s.Daily(t.Context(), kvkk.MetricVerifiedActiveStudents, today.AddDays(-6), today.AddDays(-1)); err != nil || len(days) != 1 {
		t.Fatalf("Daily of a shorter range = %+v, %v", days, err)
	}
	var rows int
	if err := d.Pool.QueryRow(t.Context(), `SELECT count(*) FROM product_metrics_daily WHERE day = $1::date`, today.String()).Scan(&rows); err != nil || rows != len(kvkk.CurrentMetrics) {
		t.Fatalf("product_metrics_daily rows = %d (%v)", rows, err)
	}
}
