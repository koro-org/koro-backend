package main

import (
	"errors"
	"log/slog"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"koro/internal/ingest"
	"koro/internal/platform/config"
	"koro/internal/platform/db"
	"koro/internal/platform/obs"
)

// ingestWiring wires the ingest module (L13, next to stats and recommend:
// it reads directory and orgs, opens clubs through directory and drafts
// through events, and nothing imports it; BE-210). Only tickets of the
// ingest module edit this file (BE-001 R4).
//
// Seams (nil in production):
//
//	store      nil → ingest.NewGormStore over the app_rw pool (newStore: tests' in-memory
//	           store); build keeps the store it used (the matrix fixtures seed it)
//	tx         nil → the app_rw pool's TxManager; tests preset db.NopTx
//	fetcher    nil → ingest.NewHTTPFetcher (the SSRF guard, robots.txt, the
//	           KoroBot User-Agent); tests preset an in-memory fetcher (no network)
//	extractor  nil → the INGEST_EXTRACTOR_PROVIDER adapter (extractors); claude
//	           without a key leaves it nil: no language model, fail closed (BE-216)
//
// Consumed: c.directory.svc (universities, clubs, the club import of
// directory.ClubImports, in ingest's transaction), c.orgs.svc (the club of
// a suggestion, the club names of the cards), c.events.svc (the draft of a
// promoted suggestion, in ingest's transaction), c.notify.svc (the new
// admin's notice), c.files.svc (the quick import's posters: event_cover
// uploads, BE-211), c.infra.limiter (the quick import's per-club limits and
// daily budget), c.audit.svc and hooks.retention (imported_event, read at
// run time through c.retention).
//
// Provided: nothing to other modules. Tasks: ingest.fetch_due, ingest.purge_expired
// and the club_claim.decided subscription ingest.pause_claimed_sources.
type ingestWiring struct {
	store     ingest.Store
	newStore  func(c *container) ingest.Store // tests: the in-memory store over the container's clock
	tx        db.TxManager
	fetcher   ingest.Fetcher
	extractor ingest.Extractor

	mod ingest.Module
	svc ingest.Service // set by build
}

// extractors is the INGEST_EXTRACTOR_PROVIDER selection map (BE-113).
// claude with a key is the language model; claude without a key is no
// extractor at all (nil: fail closed, BE-216 / saha testi B-03: the events
// pages are not read, nothing is published, the quick import answers 503),
// never a silent fake. fake is the development extractor, whose findings
// the pipeline never publishes. Both cases are said at start.
func extractors(cfg config.Ingest, log *slog.Logger) adapters[ingest.Extractor] {
	return adapters[ingest.Extractor]{
		config.ExtractorFake: func() (ingest.Extractor, error) {
			log.Warn("INGEST_EXTRACTOR_PROVIDER=fake: the development extractor runs; nothing it finds is published")
			return ingest.FakeExtractor{}, nil
		},
		config.ExtractorClaude: func() (ingest.Extractor, error) {
			if cfg.AnthropicAPIKey.IsZero() {
				log.Warn("INGEST_EXTRACTOR_PROVIDER=claude without INGEST_ANTHROPIC_API_KEY: no events are extracted " +
					"(events pages are not fetched, the quick import answers 503)")
				return nil, nil
			}
			return ingest.NewClaudeExtractor(ingest.ClaudeConfig{
				APIKey: cfg.AnthropicAPIKey.Reveal(), Model: cfg.ExtractorModel, MaxTokens: cfg.ExtractorMaxTokens,
				Timeout: cfg.ExtractorTimeout,
			})
		},
	}
}

// ingestPrices is INGEST_LLM_PRICES as ingest's price table (BE-231).
func ingestPrices(cfg config.Ingest) map[string]ingest.Price {
	out := map[string]ingest.Price{}
	for model, p := range cfg.LLMPriceTable() {
		out[model] = ingest.Price{Input: p.Input, Output: p.Output, CacheWrite: p.CacheWrite, CacheRead: p.CacheRead}
	}
	return out
}

func (w *ingestWiring) build(c *container) error {
	store, tx := w.store, w.tx
	if store == nil && w.newStore != nil {
		store = w.newStore(c)
	}
	if c.infra.db != nil {
		if store == nil {
			store = ingest.NewGormStore(c.infra.db.ORM)
		}
		if tx == nil {
			tx = c.infra.db.Tx
		}
	}
	if store == nil || tx == nil {
		return errors.New("ingest: no store (database not opened)")
	}
	if c.directory.svc == nil || c.orgs.svc == nil || c.audit.svc == nil {
		return errors.New("ingest: directory, orgs and audit must be built first")
	}
	cfg := c.infra.cfg.Ingest
	log := c.infra.log.With("module", "ingest")
	fetcher := w.fetcher
	if fetcher == nil {
		fetcher = ingest.NewHTTPFetcher(ingest.FetcherConfig{
			UserAgent: cfg.UserAgent(), Timeout: cfg.FetchTimeout, MaxBytes: cfg.MaxBytes, RobotsTTL: 24 * time.Hour,
			Clock: c.infra.clock,
		})
	}
	extractor := w.extractor
	if extractor == nil {
		name := cfg.ExtractorProvider
		if name == "" {
			name = config.ExtractorFake // zero configuration (wiring tests)
		}
		var err error
		if extractor, err = extractors(cfg, log).pick("INGEST_EXTRACTOR_PROVIDER", name); err != nil {
			return err
		}
	}
	d := ingest.Deps{
		Store: store, Tx: tx, Directory: c.directory.svc, Orgs: c.orgs.svc, Fetcher: fetcher, Extractor: extractor,
		Audit: c.audit.svc, Clock: c.infra.clock, Log: log, Idempotency: c.infra.idempotency,
		Config: ingest.Config{
			FetchEnabled: cfg.FetchEnabled, SourceDefaultEnabled: cfg.SourceDefaultEnabled(),
			ListInterval: cfg.ListInterval, EventsInterval: cfg.EventsInterval, HostGap: cfg.HostGap,
			FailLimit: cfg.FailLimit, ZeroYieldAlarm: cfg.ZeroYieldAlarm, MaxTextChars: cfg.MaxTextChars,
			MinConfidence: cfg.MinConfidence, PublishConfidence: cfg.PublishConfidence, EventRetention: cfg.EventRetention,
			QuickImportImages: cfg.QuickImportImagesEnabled(), QuickImportOrgHourly: cfg.QuickImportOrgHourly,
			QuickImportOrgDaily: cfg.QuickImportOrgDaily, QuickImportDailyBudget: cfg.QuickImportDailyBudget,
			Prices: ingestPrices(cfg), MonthlySpendCap: cfg.MonthlySpendCapMicros(),
		},
		EventRetention: c.retention("imported_event", cfg.EventRetention, 7*24*time.Hour),
	}
	if c.events.svc != nil {
		d.Drafts = c.events.svc
	}
	if c.notify.svc != nil {
		d.Sender = c.notify.svc
	}
	if c.files.svc != nil {
		d.Files, d.Media = c.files.svc, c.files.svc
	}
	if c.infra.limiter != nil {
		d.Limiter = c.infra.limiter
	}
	mod, err := ingest.New(d)
	if err != nil {
		return err
	}
	w.store, w.mod, w.svc = store, mod, mod.Service
	return nil
}

// tasks: ingest.fetch_due (every minute, low), ingest.purge_expired (03:40,
// low; the imported_event retention, operational) and
// ingest.pause_claimed_sources (club_claim.decided).
func (w *ingestWiring) tasks(c *container) {
	w.mod.Subscribe(c.infra.subs)
	for _, j := range w.mod.Jobs() {
		c.infra.jobs.Schedule(j)
	}
}

// routes: the 18 ingest operations (04 §2.25 doc patch); w.svc is nil under
// `koro openapi`, which Register tolerates.
func (w *ingestWiring) routes(c *container, api huma.API) { ingest.Register(api, w.svc) }

// metrics registers the ingest counters on a process's registry: the
// worker's (the runs happen there; BE-210) and the API's (the quick imports
// happen there; BE-211). Each process counts its own:
// koro_ingest_runs_total{outcome}, koro_ingest_tokens_total{kind},
// koro_ingest_items_total{kind}, koro_ingest_alarms_total{reason} and
// koro_ingest_quick_imports_total{outcome}. nil m → metrics off.
func (w *ingestWiring) metrics(m *obs.Metrics) error {
	for _, metric := range []struct{ name, label, help string }{
		{"runs", "outcome", "Ingest source runs by outcome."},
		{"tokens", "kind", "Extractor tokens by kind (input, output; quick_import_input, quick_import_output): the language model's cost."},
		{"items", "kind", "Ingest items by kind (event_created, event_rejected, event_queued: created pending review, " +
			"event_withheld: found by an extractor that never publishes, club_created, club_matched, club_rejected, " +
			"club_field_dropped, removal_request)."},
		{"alarms", "reason", "Ingest alarms by reason (zero_yield: a source that yielded comes back empty; paused_failures; rejected_entries: more than a tenth of a list refused)."},
		{"quick_imports", "outcome", "Quick imports by outcome (ok, empty, unreadable, failed, rate_limited)."},
	} {
		name := metric.name
		if err := m.CounterFunc("koro_ingest_"+name+"_total", metric.help, []string{metric.label}, func() []obs.Sample {
			var out []obs.Sample
			for _, c := range w.mod.Counters() {
				if c.Name == name {
					out = append(out, obs.Sample{Labels: []string{c.Label}, Value: float64(c.Value)})
				}
			}
			return out
		}); err != nil {
			return err
		}
	}
	return nil
}
