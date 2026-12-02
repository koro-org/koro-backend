package ingest

import (
	"context"
	"log/slog"
	"time"
	"uuid"

	"koro/internal/platform/money"
)

// The usage ledger (BE-231; 000193): one ingest_usage row per call of a
// paid provider, its cost frozen at the price of the moment, so the
// admin's collection screens show the month's spend against the cap
// (Q-76) and the month's calls. A later price change never rewrites a past
// month. Amounts are micro-USD integers (1 USD = 1 000 000), never floats.

// UsagePurpose is ingest_usage.purpose: what the call was for.
type UsagePurpose string

// Usage purposes.
const (
	PurposeExtract     UsagePurpose = "extract"      // the pipeline's extraction of a fetched page
	PurposeQuickImport UsagePurpose = "quick_import" // a club's quick import (BE-211)
	PurposeSocial      UsagePurpose = "social"       // the social collection's runs (Apify; BE-221/222)
)

// Provider names of the ledger that are not an extractor's Name().
const (
	// ProviderApify is the social collection's scraper (BE-221/222 record
	// its runs with their cost; the field is ready, nothing writes it yet).
	ProviderApify = "apify"
)

// Usage is one ingest_usage row. InputTokens are the uncached input tokens;
// the prompt cache's reads and writes are counted apart (each has its own
// price).
type Usage struct {
	ID               uuid.UUID    `gorm:"type:uuid;column:id;primaryKey"`
	OccurredAt       time.Time    `gorm:"column:occurred_at"`
	Provider         string       `gorm:"column:provider"`
	Purpose          UsagePurpose `gorm:"column:purpose"`
	Model            *string      `gorm:"column:model"`
	SourceID         *uuid.UUID   `gorm:"type:uuid;column:source_id"`
	RunID            *uuid.UUID   `gorm:"type:uuid;column:run_id"`
	Calls            int          `gorm:"column:calls"`
	InputTokens      int          `gorm:"column:input_tokens"`
	OutputTokens     int          `gorm:"column:output_tokens"`
	CacheReadTokens  int          `gorm:"column:cache_read_tokens"`
	CacheWriteTokens int          `gorm:"column:cache_write_tokens"`
	CostUSDMicros    int64        `gorm:"column:cost_usd_micros"`
}

// TableName implements gorm's Tabler.
func (Usage) TableName() string { return "ingest_usage" }

// UsageTotals sums the ledger over a period.
type UsageTotals struct {
	CostUSDMicros int64
	Calls         int
}

// Price is what a million tokens of a model cost, in micro-USD per rate
// (INGEST_LLM_PRICES; the provider's published prices, read from the
// configuration, never written in the code).
type Price struct {
	Input      int64 // uncached input
	Output     int64
	CacheWrite int64 // a prompt cache write (5 minutes)
	CacheRead  int64 // a prompt cache read
}

// tokensPerPrice is the unit of a Price: a million tokens.
const tokensPerPrice = 1_000_000

// Cost is the price of one call's tokens in micro-USD, rounded half away
// from zero once (per call, platform/money); ok is false when the sum does
// not fit (it never does for a real call).
func (p Price) Cost(input, output, cacheRead, cacheWrite int) (int64, bool) {
	var sum int64
	for _, part := range [][2]int64{
		{int64(input), p.Input}, {int64(output), p.Output},
		{int64(cacheRead), p.CacheRead}, {int64(cacheWrite), p.CacheWrite},
	} {
		v, err := money.Mul(part[1], part[0])
		if err != nil {
			return 0, false
		}
		if sum, err = money.Add(sum, v); err != nil {
			return 0, false
		}
	}
	c, err := money.MulDiv(sum, 1, tokensPerPrice)
	return c, err == nil
}

// callUsage is one extractor call's counts as the service records them.
type callUsage struct {
	purpose  UsagePurpose
	model    string
	sourceID *uuid.UUID
	runID    *uuid.UUID
	// input counts every input token, the cached ones included (the
	// extractor's InputTokens); cacheRead and cacheWrite are part of it.
	input, output, cacheRead, cacheWrite int
}

// recordUsage writes one extractor call to the ledger: a call is counted
// whether it answered or failed (the provider may bill a failed answer's
// tokens). It is written at once, outside any run transaction, since the
// money is spent whatever happens to the run. A failed write is logged at
// error level and never fails the caller (the run or the quick import).
func (s *service) recordUsage(ctx context.Context, c callUsage) {
	provider := "unknown"
	if s.d.Extractor != nil {
		provider = s.d.Extractor.Name()
	}
	uncached := max(c.input-c.cacheRead-c.cacheWrite, 0)
	u := Usage{
		ID: uuid.NewV7(), OccurredAt: s.now(), Provider: provider, Purpose: c.purpose, SourceID: c.sourceID,
		RunID: c.runID, Calls: 1, InputTokens: uncached, OutputTokens: c.output, CacheReadTokens: c.cacheRead,
		CacheWriteTokens: c.cacheWrite,
	}
	if c.model != "" {
		u.Model = ptr(clip(c.model, 100))
		p, ok := s.d.Config.Prices[c.model]
		if !ok {
			// Configuration rejects a claude model without a price; an
			// adapter naming another model is a wiring bug: the call is
			// still counted, its cost is unknown (0) and said loudly.
			s.d.Log.LogAttrs(ctx, slog.LevelError, "ingest usage without a price", slog.Bool("alarm", true),
				slog.String("provider", provider), slog.String("model", c.model))
		} else if cost, ok := p.Cost(uncached, c.output, c.cacheRead, c.cacheWrite); ok {
			u.CostUSDMicros = cost
		}
	}
	if err := s.d.Store.InsertUsage(ctx, u); err != nil {
		s.d.Log.LogAttrs(ctx, slog.LevelError, "ingest usage not recorded", slog.Bool("alarm", true),
			slog.String("provider", provider), slog.String("purpose", string(c.purpose)),
			slog.Int64("cost_usd_micros", u.CostUSDMicros), slog.String("err", err.Error()))
	}
}

// monthStart is the first instant of now's calendar month in Europe/Istanbul
// (the month the spend cap counts), in UTC.
func (s *service) monthStart(now time.Time) time.Time {
	l := now.In(s.loc)
	return time.Date(l.Year(), l.Month(), 1, 0, 0, 0, 0, s.loc).UTC()
}
