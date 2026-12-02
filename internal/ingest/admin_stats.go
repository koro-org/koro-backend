package ingest

import (
	"context"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/platform/page"
	"koro/internal/platform/problem"
)

// The admin's collection numbers (BE-231; 07 §8.2, WEB-101's strip): every
// run of every source (adminListIngestRuns), the summary of the collection
// (adminGetIngestSummary: the sources by health, the events waiting for a
// review, the last run, the month's spend against the cap and the month's
// calls) and each source's health, last run and month's calls on the
// source list. Platform admin only (the existing ingest.source.list and
// ingest.source.read actions: reading the sources' state and runs).

// SourceHealth is a source's state in four words (07 §0 Ç-10; research
// tasarim-admin-panel §5.2): one chip on the source list.
type SourceHealth string

// Source healths.
const (
	HealthHealthy SourceHealth = "healthy" // enabled, its last run did not fail, it yields
	HealthSilent  SourceHealth = "silent"  // enabled, no failure, but SilentAfter empty runs in a row
	HealthFailing SourceHealth = "failing" // enabled, its last run(s) failed (fail_count > 0)
	HealthPaused  SourceHealth = "paused"  // disabled (admin, failures, robots, claimed…)
)

// Valid reports whether h is a known health.
func (h SourceHealth) Valid() bool {
	return h == HealthHealthy || h == HealthSilent || h == HealthFailing || h == HealthPaused
}

// Health is the source's health; silentAfter is the empty successful runs
// in a row from which it is silent (INGEST_ZERO_YIELD_ALARM). A source never
// run yet is healthy (nothing failed). The GORM store's healthSQL says the
// same in SQL (the store contract test pins both).
func (s Source) Health(silentAfter int) SourceHealth {
	switch {
	case !s.Enabled:
		return HealthPaused
	case s.FailCount > 0:
		return HealthFailing
	case s.ZeroYieldRuns >= silentAfter:
		return HealthSilent
	}
	return HealthHealthy
}

// HealthCounts are the sources by health.
type HealthCounts struct {
	Healthy, Silent, Failing, Paused int
}

// Total is every source.
func (c HealthCounts) Total() int { return c.Healthy + c.Silent + c.Failing + c.Paused }

// validOutcome reports whether o is a run outcome (ingest_runs_outcome_chk).
func validOutcome(o Outcome) bool {
	for _, x := range allOutcomes {
		if x == o {
			return true
		}
	}
	return false
}

// SourceStats is what the source list shows of a source besides its row.
type SourceStats struct {
	Health     SourceHealth
	LastRunAt  *time.Time // the latest run's start (runs are kept 90 days)
	MonthCalls int        // the paid provider calls of the month (the usage ledger)
}

// reviewConfidence is the confidence under which a collected event waits
// for a platform admin (Q-82: 0.75). Until the pending_review status exists
// (BE-216/BE-233) the summary counts the public, upcoming events below it:
// those the queue will hold.
const reviewConfidence = 0.75

// sourceStats returns the stats of srcs (one query per kind, not per
// source).
func (s *service) sourceStats(ctx context.Context, srcs []Source) (map[uuid.UUID]SourceStats, error) {
	out := make(map[uuid.UUID]SourceStats, len(srcs))
	if len(srcs) == 0 {
		return out, nil
	}
	ids := make([]uuid.UUID, len(srcs))
	for i, src := range srcs {
		ids[i] = src.ID
	}
	last, err := s.d.Store.LastRunStarts(ctx, ids)
	if err != nil {
		return nil, err
	}
	calls, err := s.d.Store.SourceCallsSince(ctx, ids, s.monthStart(s.now()))
	if err != nil {
		return nil, err
	}
	for _, src := range srcs {
		st := SourceStats{Health: src.Health(s.d.Config.ZeroYieldAlarm), MonthCalls: calls[src.ID]}
		if t, ok := last[src.ID]; ok {
			st.LastRunAt = &t
		}
		out[src.ID] = st
	}
	return out, nil
}

// RunQuery narrows adminListIngestRuns.
type RunQuery struct {
	Filter RunFilter
	Limit  int
	After  *RunAfter
}

// RunItem is a run with its source (name, host, university).
type RunItem struct {
	Run    Run
	Source Source
}

// RunPage is a page of runs, newest first.
type RunPage struct {
	Items []RunItem
	Next  *RunAfter
}

// AdminListRuns implements Service: the runs of every source, newest
// first, with the source's label and host.
func (s *service) AdminListRuns(ctx context.Context, a authz.Actor, q RunQuery) (RunPage, error) {
	if err := authz.Can(ctx, a, authz.IngestSourceRead, adminSurface); err != nil {
		return RunPage{}, err
	}
	for _, o := range q.Filter.Outcomes {
		if !validOutcome(o) {
			return RunPage{}, problem.Field("query.outcome", "unknown outcome")
		}
	}
	if q.Filter.From != nil && q.Filter.To != nil && !q.Filter.From.Before(*q.Filter.To) {
		return RunPage{}, problem.Field("query.to", "must be after from")
	}
	limit := page.ClampLimit(q.Limit)
	rows, err := s.d.Store.ListAllRuns(ctx, q.Filter, q.After, limit+1)
	if err != nil {
		return RunPage{}, err
	}
	rows, more := page.Cut(rows, limit)
	ids := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.SourceID)
	}
	srcs, err := s.d.Store.SourcesByID(ctx, ids)
	if err != nil {
		return RunPage{}, err
	}
	out := RunPage{Items: make([]RunItem, 0, len(rows))}
	for _, r := range rows {
		src, ok := srcs[r.SourceID]
		if !ok {
			continue // deleted since (its runs go with it: ON DELETE CASCADE)
		}
		out.Items = append(out.Items, RunItem{Run: r, Source: src})
	}
	if more {
		last := rows[len(rows)-1]
		out.Next = &RunAfter{StartedAt: last.StartedAt, ID: last.ID}
	}
	return out, nil
}

// Summary is the collection at a glance (adminGetIngestSummary).
type Summary struct {
	Sources HealthCounts
	// PendingReview counts the collected events waiting for a platform
	// admin (reviewConfidence until BE-233's pending_review status).
	PendingReview int
	// LastRunAt is the start of the latest run of any source.
	LastRunAt *time.Time
	// MonthStart is the first instant of the month counted (Europe/Istanbul).
	MonthStart time.Time
	// MonthSpend and MonthlyCap are micro-USD; MonthCalls the paid provider
	// calls (the usage ledger: the language model and Apify).
	MonthSpend int64
	MonthlyCap int64
	MonthCalls int
}

// AdminSummary implements Service.
func (s *service) AdminSummary(ctx context.Context, a authz.Actor) (Summary, error) {
	if err := authz.Can(ctx, a, authz.IngestSourceList, adminSurface); err != nil {
		return Summary{}, err
	}
	now := s.now()
	out := Summary{MonthStart: s.monthStart(now), MonthlyCap: s.d.Config.MonthlySpendCap}
	var err error
	if out.Sources, err = s.d.Store.CountSourcesByHealth(ctx, s.d.Config.ZeroYieldAlarm); err != nil {
		return Summary{}, err
	}
	below := reviewConfidence
	if out.PendingReview, err = s.d.Store.CountEvents(ctx, EventFilter{
		Statuses: []Status{StatusImported}, EndsAfter: &now, ConfidenceBelow: &below,
	}); err != nil {
		return Summary{}, err
	}
	if out.LastRunAt, err = s.d.Store.LastRunAt(ctx); err != nil {
		return Summary{}, err
	}
	u, err := s.d.Store.UsageSince(ctx, out.MonthStart)
	if err != nil {
		return Summary{}, err
	}
	out.MonthSpend, out.MonthCalls = u.CostUSDMicros, u.Calls
	return out, nil
}
