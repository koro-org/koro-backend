package ingest_test

import (
	"testing"
	"time"

	"koro/internal/authz"
	"koro/internal/ingest"
)

// haiku is the tests' price of claude-haiku-5-5 in micro-USD per million
// tokens ($0.10 in, $0.50 out, $0.125 cache write, $0.01 cache read).
var haiku = ingest.Price{Input: 100_000, Output: 500_000, CacheWrite: 125_000, CacheRead: 10_000}

// TestUsage_PriceCostRoundsOncePerCall (BE-231): the cost of a call is
// tokens × the price of each rate, summed, then rounded half away from
// zero to a micro-USD once; no float.
func TestUsage_PriceCostRoundsOncePerCall(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                              string
		input, output, cacheRead, cacheWr int
		want                              int64
	}{
		{"nothing", 0, 0, 0, 0, 0},
		{"half a micro-dollar rounds up", 5, 0, 0, 0, 1},
		{"0.4 rounds down", 4, 0, 0, 0, 0},
		{"every rate", 9000, 800, 2000, 1000, 1445},              // 900 + 400 + 20 + 125
		{"a million output tokens", 0, 1_000_000, 0, 0, 500_000}, // $0.50
	} {
		got, ok := haiku.Cost(tc.input, tc.output, tc.cacheRead, tc.cacheWr)
		if !ok || got != tc.want {
			t.Errorf("%s: cost = %d %v, want %d", tc.name, got, ok, tc.want)
		}
	}
	if _, ok := (ingest.Price{Input: 1 << 62}).Cost(1<<20, 0, 0, 0); ok {
		t.Error("an overflowing cost was accepted")
	}
}

// TestAdminStats_LedgerSummarySourcesAndRuns (BE-231): an extraction is
// written to the usage ledger with its cost frozen at the configured price
// (the cache's tokens at their own rates); the summary counts the sources
// by health, the upcoming events waiting for review (pending_review: the
// candidate is under INGEST_PUBLISH_CONFIDENCE, BE-216), the
// last run, the month's spend against the cap and the month's calls; the
// month is Europe/Istanbul's and a new month starts at zero; the source
// list carries each source's health, last run and month's calls and
// filters by health; the run list is newest first with its source,
// filters and pages; a model without a price is still a call (cost 0); a
// platform role other than platform_admin is refused.
func TestAdminStats_LedgerSummarySourcesAndRuns(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{Prices: map[string]ingest.Price{"claude-haiku-5-5": haiku}, MonthlySpendCap: 50_000_000})
	ctx := t.Context()
	pad := admin(t)
	uni := e.university(t, "ODTU", "Orta Doğu Teknik Üniversitesi", "metu.example.org")
	other := e.university(t, "PRG", "Örnek Üniversitesi", "prg.example.org")
	model := "claude-haiku-5-5"
	e.ext.script = func(ingest.ExtractRequest) (ingest.Extraction, error) {
		return ingest.Extraction{Model: model, InputTokens: 12000, CacheReadTokens: 2000, CacheWriteTokens: 1000,
			OutputTokens: 800, Candidates: []ingest.Candidate{
				{Doc: 0, Title: "Film Gösterimi", StartDate: "2026-11-11", StartTime: "18:00", EndTime: "21:30", YearStated: true,
					Location: "Fizik U-2", Category: "culture", Evidence: `11 KASIM 2026 18:00-21:30 / ETKİNLİK: "FİLM GÖSTERİMİ"`,
					Confidence: 0.7},
			}}, nil
	}
	ok := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage, URL: metuEvents, UniversityID: uni.ID})
	e.fixture(t, metuEvents, "metu_announce.html", "text/html")
	failing := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage,
		URL: "https://f.example.org/etkinlik", UniversityID: other.ID})
	off := false
	paused := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage,
		URL: "https://p.example.org/etkinlik", UniversityID: uni.ID, Enabled: &off})
	e.run(t)

	s, err := e.svc.AdminSummary(ctx, pad)
	if err != nil {
		t.Fatal(err)
	}
	monthStart := time.Date(2026, 10, 31, 21, 0, 0, 0, time.UTC) // 1 Nov 00:00 Europe/Istanbul
	if s.Sources != (ingest.HealthCounts{Healthy: 1, Failing: 1, Paused: 1}) || s.Sources.Total() != 3 ||
		s.PendingReview != 1 || s.LastRunAt == nil || !s.MonthStart.Equal(monthStart) ||
		s.MonthSpend != 1445 || s.MonthCalls != 1 || s.MonthlyCap != 50_000_000 {
		t.Fatalf("summary = %+v", s)
	}

	// The source list: stats per source, filtered by health.
	l, err := e.svc.AdminListSources(ctx, pad, ingest.SourceQuery{})
	if err != nil || len(l.Items) != 3 {
		t.Fatalf("sources = %+v %v", l, err)
	}
	if st := l.Stats[ok.ID]; st.Health != ingest.HealthHealthy || st.MonthCalls != 1 || st.LastRunAt == nil {
		t.Fatalf("ok source stats = %+v", st)
	}
	if st := l.Stats[failing.ID]; st.Health != ingest.HealthFailing || st.MonthCalls != 0 || st.LastRunAt == nil {
		t.Fatalf("failing source stats = %+v", st)
	}
	if st := l.Stats[paused.ID]; st.Health != ingest.HealthPaused || st.LastRunAt != nil {
		t.Fatalf("paused source stats = %+v", st)
	}
	f, err := e.svc.AdminListSources(ctx, pad, ingest.SourceQuery{Filter: ingest.SourceFilter{Health: ingest.HealthFailing}})
	if err != nil || len(f.Items) != 1 || f.Items[0].ID != failing.ID {
		t.Fatalf("failing sources = %+v %v", f.Items, err)
	}
	_, err = e.svc.AdminListSources(ctx, pad, ingest.SourceQuery{Filter: ingest.SourceFilter{Health: "broken"}})
	wantStatus(t, err, 422)
	v, err := e.svc.AdminGetSource(ctx, pad, ok.ID)
	if err != nil || v.Stats.MonthCalls != 1 || v.Stats.Health != ingest.HealthHealthy {
		t.Fatalf("source view stats = %+v %v", v.Stats, err)
	}

	// The run list: every source, newest first, with filters and pages.
	all, err := e.svc.AdminListRuns(ctx, pad, ingest.RunQuery{})
	if err != nil || len(all.Items) != 2 || all.Next != nil {
		t.Fatalf("runs = %+v %v", all, err)
	}
	if all.Items[0].Run.StartedAt.Before(all.Items[1].Run.StartedAt) || all.Items[0].Source.Label == "" ||
		all.Items[0].Source.Host == "" {
		t.Fatalf("run order/source = %+v", all.Items)
	}
	first, err := e.svc.AdminListRuns(ctx, pad, ingest.RunQuery{Limit: 1})
	if err != nil || len(first.Items) != 1 || first.Next == nil {
		t.Fatalf("first page = %+v %v", first, err)
	}
	second, err := e.svc.AdminListRuns(ctx, pad, ingest.RunQuery{Limit: 1, After: first.Next})
	if err != nil || len(second.Items) != 1 || second.Items[0].Run.ID == first.Items[0].Run.ID || second.Next != nil {
		t.Fatalf("second page = %+v %v", second, err)
	}
	byOutcome, err := e.svc.AdminListRuns(ctx, pad, ingest.RunQuery{Filter: ingest.RunFilter{
		Outcomes: []ingest.Outcome{ingest.OutcomeHTTPError, ingest.OutcomeFetchError}}})
	if err != nil || len(byOutcome.Items) != 1 || byOutcome.Items[0].Source.ID != failing.ID {
		t.Fatalf("failed runs = %+v %v", byOutcome, err)
	}
	byUni, err := e.svc.AdminListRuns(ctx, pad, ingest.RunQuery{Filter: ingest.RunFilter{UniversityID: &uni.ID}})
	if err != nil || len(byUni.Items) != 1 || byUni.Items[0].Source.ID != ok.ID {
		t.Fatalf("runs of the university = %+v %v", byUni, err)
	}
	later := t0.Add(time.Hour)
	if r, err := e.svc.AdminListRuns(ctx, pad, ingest.RunQuery{Filter: ingest.RunFilter{From: &later}}); err != nil ||
		len(r.Items) != 0 {
		t.Fatalf("runs from later = %+v %v", r, err)
	}
	_, err = e.svc.AdminListRuns(ctx, pad, ingest.RunQuery{Filter: ingest.RunFilter{Outcomes: []ingest.Outcome{"exploded"}}})
	wantStatus(t, err, 422)
	_, err = e.svc.AdminListRuns(ctx, pad, ingest.RunQuery{Filter: ingest.RunFilter{From: &later, To: &t0}})
	wantStatus(t, err, 422)

	// A new month starts at zero; a model without a price is a call of
	// unknown (0) cost.
	e.clk.Advance(21 * 24 * time.Hour) // 2 Dec
	model = "claude-unpriced"
	e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterJSONAPI, URL: plainList, UniversityID: uni.ID})
	e.fetch.Set(plainList, ingest.Page{ContentType: "application/json", Body: []byte(plainListBody)})
	e.run(t)
	s, err = e.svc.AdminSummary(ctx, pad)
	if err != nil || s.MonthSpend != 0 || s.MonthCalls != 1 ||
		!s.MonthStart.Equal(time.Date(2026, 11, 30, 21, 0, 0, 0, time.UTC)) || s.PendingReview != 0 {
		t.Fatalf("December summary = %+v %v", s, err)
	}

	// Platform admin only.
	for _, a := range []authz.Actor{member(ok.UniversityID), authz.Anonymous()} {
		if _, err := e.svc.AdminSummary(ctx, a); err == nil {
			t.Fatalf("summary for %+v: no error", a)
		}
		if _, err := e.svc.AdminListRuns(ctx, a, ingest.RunQuery{}); err == nil {
			t.Fatalf("runs for %+v: no error", a)
		}
	}
}
