package ingest_test

import (
	"testing"
	"time"
	"uuid"

	"koro/internal/ingest"
)

// statsContract is the store contract of the admin's numbers and of the
// usage ledger (BE-231): both stores count the same.
func statsContract(t *testing.T, mk func(t *testing.T) (ingest.Store, world)) {
	t.Run("health and runs", func(t *testing.T) {
		t.Parallel()
		st, w := mk(t)
		ctx := t.Context()
		uniA, uniB := w.uni(t), w.uni(t)
		now := t0.Truncate(time.Microsecond)
		mkSrc := func(uni uuid.UUID, enabled bool, fails, empty int) ingest.Source {
			s := src(uni, ingest.KindEvents, ingest.AdapterHTMLPage)
			if _, _, err := st.InsertSource(ctx, s); err != nil {
				t.Fatal(err)
			}
			s.Enabled, s.FailCount, s.ZeroYieldRuns = enabled, fails, empty
			if !enabled {
				reason := ingest.PausedAdmin
				s.PausedReason = &reason
			}
			if err := st.UpdateSource(ctx, s); err != nil {
				t.Fatal(err)
			}
			return s
		}
		healthy := mkSrc(uniA, true, 0, 2)
		silent := mkSrc(uniA, true, 0, 3)
		failing := mkSrc(uniB, true, 2, 5)
		paused := mkSrc(uniB, false, 1, 0)
		for _, tc := range []struct {
			s    ingest.Source
			want ingest.SourceHealth
		}{{healthy, ingest.HealthHealthy}, {silent, ingest.HealthSilent}, {failing, ingest.HealthFailing}, {paused, ingest.HealthPaused}} {
			if got := tc.s.Health(3); got != tc.want {
				t.Errorf("Health of %s = %s, want %s", tc.s.Label, got, tc.want)
			}
			l, err := st.ListSources(ctx, ingest.SourceFilter{Health: tc.want, SilentAfter: 3}, nil, 10)
			if err != nil || len(l) != 1 || l[0].ID != tc.s.ID {
				t.Errorf("ListSources(%s) = %d rows %v", tc.want, len(l), err)
			}
		}
		if c, err := st.CountSourcesByHealth(ctx, 3); err != nil || c != (ingest.HealthCounts{Healthy: 1, Silent: 1, Failing: 1, Paused: 1}) {
			t.Fatalf("health counts = %+v %v", c, err)
		}
		if c, err := st.CountSourcesByHealth(ctx, 2); err != nil || c != (ingest.HealthCounts{Silent: 2, Failing: 1, Paused: 1}) {
			t.Fatalf("health counts (2) = %+v %v", c, err)
		}
		if got, err := st.SourcesByID(ctx, []uuid.UUID{healthy.ID, failing.ID, uuid.NewV7()}); err != nil || len(got) != 2 ||
			got[failing.ID].Host != failing.Host {
			t.Fatalf("sources by id = %+v %v", got, err)
		}

		if last, err := st.LastRunAt(ctx); err != nil || last != nil {
			t.Fatalf("last run of none = %v %v", last, err)
		}
		run := func(s ingest.Source, at time.Time, o ingest.Outcome) ingest.Run {
			r := ingest.Run{ID: uuid.NewV7(), SourceID: s.ID, StartedAt: at, FinishedAt: at.Add(time.Second), Outcome: o}
			if err := st.InsertRun(ctx, r); err != nil {
				t.Fatal(err)
			}
			return r
		}
		r1 := run(healthy, now.Add(-3*time.Hour), ingest.OutcomeOK)
		r2 := run(failing, now.Add(-2*time.Hour), ingest.OutcomeHTTPError)
		r3 := run(healthy, now.Add(-time.Hour), ingest.OutcomeUnchanged)
		r4 := run(failing, now.Add(-time.Hour), ingest.OutcomeFetchError) // same start as r3: id breaks the tie
		if last, err := st.LastRunAt(ctx); err != nil || last == nil || !last.Equal(now.Add(-time.Hour)) {
			t.Fatalf("last run = %v %v", last, err)
		}
		starts, err := st.LastRunStarts(ctx, []uuid.UUID{healthy.ID, silent.ID})
		if err != nil || len(starts) != 1 || !starts[healthy.ID].Equal(r3.StartedAt) {
			t.Fatalf("last run starts = %+v %v", starts, err)
		}
		ids := func(rs []ingest.Run) []uuid.UUID {
			out := make([]uuid.UUID, len(rs))
			for i, r := range rs {
				out[i] = r.ID
			}
			return out
		}
		same := func(a, b []uuid.UUID) bool {
			if len(a) != len(b) {
				return false
			}
			for i := range a {
				if a[i] != b[i] {
					return false
				}
			}
			return true
		}
		newest := []uuid.UUID{r4.ID, r3.ID, r2.ID, r1.ID}
		all, err := st.ListAllRuns(ctx, ingest.RunFilter{}, nil, 10)
		if err != nil || !same(ids(all), newest) {
			t.Fatalf("all runs = %v %v, want %v", ids(all), err, newest)
		}
		page1, err := st.ListAllRuns(ctx, ingest.RunFilter{}, nil, 2)
		if err != nil || !same(ids(page1), newest[:2]) {
			t.Fatalf("page 1 = %v %v", ids(page1), err)
		}
		page2, err := st.ListAllRuns(ctx, ingest.RunFilter{}, &ingest.RunAfter{StartedAt: page1[1].StartedAt, ID: page1[1].ID}, 2)
		if err != nil || !same(ids(page2), newest[2:]) {
			t.Fatalf("page 2 = %v %v", ids(page2), err)
		}
		from, to := now.Add(-2*time.Hour), now.Add(-time.Hour)
		for name, tc := range map[string]struct {
			f    ingest.RunFilter
			want []uuid.UUID
		}{
			"failed":     {ingest.RunFilter{Outcomes: []ingest.Outcome{ingest.OutcomeHTTPError, ingest.OutcomeFetchError}}, []uuid.UUID{r4.ID, r2.ID}},
			"a source":   {ingest.RunFilter{SourceID: &healthy.ID}, []uuid.UUID{r3.ID, r1.ID}},
			"university": {ingest.RunFilter{UniversityID: &uniB}, []uuid.UUID{r4.ID, r2.ID}},
			"window":     {ingest.RunFilter{From: &from, To: &to}, []uuid.UUID{r2.ID}},
		} {
			got, err := st.ListAllRuns(ctx, tc.f, nil, 10)
			if err != nil || !same(ids(got), tc.want) {
				t.Errorf("%s: runs = %v %v, want %v", name, ids(got), err, tc.want)
			}
		}
	})

	t.Run("review count", func(t *testing.T) {
		t.Parallel()
		st, w := mk(t)
		ctx := t.Context()
		uni := w.uni(t)
		mkEvent := func(conf float64, status ingest.Status, start time.Time) {
			e := importedEvent(uni, nil, start)
			e.Confidence, e.Status = conf, status
			if status == ingest.StatusHidden {
				reason := ingest.HiddenByAdmin
				e.HiddenReason = &reason
			}
			if err := st.InsertEvent(ctx, e); err != nil {
				t.Fatal(err)
			}
		}
		mkEvent(0.7, ingest.StatusImported, t0.Add(24*time.Hour))
		mkEvent(0.74, ingest.StatusImported, t0.Add(48*time.Hour))
		mkEvent(0.75, ingest.StatusImported, t0.Add(24*time.Hour)) // at the threshold: public
		mkEvent(0.6, ingest.StatusHidden, t0.Add(24*time.Hour))
		mkEvent(0.6, ingest.StatusImported, t0.Add(-48*time.Hour)) // over
		below, now := 0.75, t0
		n, err := st.CountEvents(ctx, ingest.EventFilter{Statuses: []ingest.Status{ingest.StatusImported}, EndsAfter: &now,
			ConfidenceBelow: &below})
		if err != nil || n != 2 {
			t.Fatalf("review count = %d %v", n, err)
		}
		if n, err := st.CountEvents(ctx, ingest.EventFilter{}); err != nil || n != 5 {
			t.Fatalf("every event = %d %v", n, err)
		}
		l, err := st.ListEvents(ctx, ingest.EventFilter{ConfidenceBelow: &below}, nil, 10)
		if err != nil || len(l) != 4 {
			t.Fatalf("events below = %d %v", len(l), err)
		}
	})

	t.Run("usage ledger", func(t *testing.T) {
		t.Parallel()
		st, w := mk(t)
		ctx := t.Context()
		uni := w.uni(t)
		a, b := src(uni, ingest.KindEvents, ingest.AdapterHTMLPage), src(uni, ingest.KindEvents, ingest.AdapterRSS)
		for _, s := range []ingest.Source{a, b} {
			if _, _, err := st.InsertSource(ctx, s); err != nil {
				t.Fatal(err)
			}
		}
		model := "claude-haiku-5-5"
		month := t0.Add(-10 * 24 * time.Hour).Truncate(time.Microsecond)
		use := func(at time.Time, source *uuid.UUID, purpose ingest.UsagePurpose, calls int, cost int64) {
			u := ingest.Usage{ID: uuid.NewV7(), OccurredAt: at, Provider: "claude", Purpose: purpose, Model: &model,
				SourceID: source, Calls: calls, InputTokens: 100, OutputTokens: 10, CacheReadTokens: 5, CacheWriteTokens: 1,
				CostUSDMicros: cost}
			if err := st.InsertUsage(ctx, u); err != nil {
				t.Fatal(err)
			}
		}
		use(month.Add(-time.Second), &a.ID, ingest.PurposeExtract, 1, 1_000_000) // last month
		use(month, &a.ID, ingest.PurposeExtract, 1, 1445)
		use(month.Add(time.Hour), &a.ID, ingest.PurposeExtract, 1, 2000)
		use(month.Add(time.Hour), &b.ID, ingest.PurposeExtract, 2, 10)
		use(month.Add(2*time.Hour), nil, ingest.PurposeQuickImport, 1, 300)
		use(month.Add(3*time.Hour), nil, ingest.PurposeSocial, 3, 0)
		if tot, err := st.UsageSince(ctx, month); err != nil || tot != (ingest.UsageTotals{CostUSDMicros: 3755, Calls: 8}) {
			t.Fatalf("month = %+v %v", tot, err)
		}
		if tot, err := st.UsageSince(ctx, t0); err != nil || tot != (ingest.UsageTotals{}) {
			t.Fatalf("nothing since = %+v %v", tot, err)
		}
		calls, err := st.SourceCallsSince(ctx, []uuid.UUID{a.ID, b.ID, uuid.NewV7()}, month)
		if err != nil || len(calls) != 2 || calls[a.ID] != 2 || calls[b.ID] != 2 {
			t.Fatalf("source calls = %+v %v", calls, err)
		}
		bad := ingest.Usage{ID: uuid.NewV7(), OccurredAt: month, Provider: "claude", Purpose: "chat", Calls: 1}
		wantStatus(t, st.InsertUsage(ctx, bad), 422)
		bad.Purpose, bad.Calls = ingest.PurposeExtract, 0
		wantStatus(t, st.InsertUsage(ctx, bad), 422)
		bad.Calls, bad.CostUSDMicros = 1, -1
		wantStatus(t, st.InsertUsage(ctx, bad), 422)
		if n, err := st.DeleteUsageBefore(ctx, month, 10); err != nil || n != 1 {
			t.Fatalf("deleted = %d %v", n, err)
		}
		if tot, err := st.UsageSince(ctx, time.Time{}); err != nil || tot.Calls != 8 {
			t.Fatalf("after the purge = %+v %v", tot, err)
		}
	})
}
