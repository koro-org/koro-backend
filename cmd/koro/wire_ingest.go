package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"uuid"

	"github.com/danielgtaylor/huma/v2"

	"koro/internal/ingest"
	"koro/internal/platform/config"
	"koro/internal/platform/crypto/rewrap"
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
//	social     nil → INGEST_SOCIAL_PROVIDER=on builds each platform's chain from
//	           INGEST_SOCIAL_<PLATFORM>_CHAIN (socialFeeds; BE-221); tests preset fakes
//	socialEvs  nil → the INGEST_SOCIAL_FACEBOOK_EVENTS_PROVIDER adapter under the same
//	           switch (facebookEventFeeds; BE-224)
//	instagram  nil → the INGEST_INSTAGRAM_PROVIDER adapter (instagramLogins; BE-226); meta
//	           without its settings leaves it nil: no club can connect its account
//	sealer     nil → the shared envelope (c.keys): the connected accounts' tokens
//	indexer    nil → the blind index keys (sharedIndexer): the digests of the accounts withdrawn
//	videos     nil → the INGEST_YOUTUBE_PROVIDER adapter (videoFeeds; BE-262); data_api
//	           without a key leaves it nil: channels are feeds that robots.txt refuses
//
// Consumed: c.directory.svc (universities, clubs, the club import of
// directory.ClubImports, in ingest's transaction), c.orgs.svc (the club of
// a suggestion, the club names of the cards), c.events.svc (the draft of a
// promoted suggestion, in ingest's transaction), c.notify.svc (the new
// admin's notice), c.files.svc (the quick import's posters: event_cover
// uploads, BE-211; the copied posters of social posts: ingest_poster,
// PutFetched/Attach/Delete, BE-238), c.infra.limiter (the quick import's per-club limits and
// daily budget), c.audit.svc and hooks.retention (imported_event, read at
// run time through c.retention).
//
// Provided: nothing to other modules. Tasks: ingest.fetch_due, ingest.purge_expired,
// ingest.social_poll (BE-221), ingest.instagram_upkeep (BE-226) and the
// club_claim.decided subscription ingest.pause_claimed_sources. A column of
// crypto.rewrap: ingest_instagram_connections.access_token_enc.
type ingestWiring struct {
	store     ingest.Store
	newStore  func(c *container) ingest.Store // tests: the in-memory store over the container's clock
	tx        db.TxManager
	fetcher   ingest.Fetcher
	extractor ingest.Extractor
	social    map[ingest.Platform]ingest.SocialFeed
	socialEvs map[ingest.Platform]ingest.EventFeed
	videos    ingest.VideoFeed
	instagram ingest.InstagramLogin
	sealer    ingest.Sealer
	indexer   ingest.Indexer

	mod ingest.Module
	svc ingest.Service // set by build
}

// extractors is the INGEST_EXTRACTOR_PROVIDER selection map (BE-113).
// claude with a key is the language model; claude without a key is no
// extractor at all (nil: fail closed, BE-216 / saha testi B-03: the events
// pages are fetched, but only those that state their events field by field
// are read (BE-217), the other runs end extract_error/extractor_off and the
// quick import answers 503), never a silent fake. fake is the development extractor, whose findings
// the pipeline never publishes. Both cases are said at start.
func extractors(cfg config.Ingest, log *slog.Logger) adapters[ingest.Extractor] {
	return adapters[ingest.Extractor]{
		config.ExtractorFake: func() (ingest.Extractor, error) {
			log.Warn("INGEST_EXTRACTOR_PROVIDER=fake: the development extractor runs; nothing it finds is published")
			return ingest.FakeExtractor{}, nil
		},
		config.ExtractorClaude: func() (ingest.Extractor, error) {
			if cfg.AnthropicAPIKey.IsZero() {
				log.Warn("INGEST_EXTRACTOR_PROVIDER=claude without INGEST_ANTHROPIC_API_KEY: no language model " +
					"(events pages are fetched but only structured ones are read, the other runs end " +
					"extract_error/extractor_off, the quick import answers 503)")
				return nil, nil
			}
			return ingest.NewClaudeExtractor(ingest.ClaudeConfig{
				APIKey: cfg.AnthropicAPIKey.Reveal(), Model: cfg.ExtractorModel, MaxTokens: cfg.ExtractorMaxTokens,
				Timeout: cfg.ExtractorTimeout,
			})
		},
	}
}

// socialFeeds is the INGEST_SOCIAL_INSTAGRAM_CHAIN selection map (BE-221,
// BE-222; xFeeds and facebookFeeds are the other platforms'): each name builds
// one link of the platform's ingest.ChainFeed. A
// provider without its settings builds nil: it is left out of the chain
// (said at start), so the default chain graph_discovery,apify runs on
// Apify alone until Koro's Meta account is set. fake is the development
// provider (no account known: every account answers not_found).
func socialFeeds(cfg config.Ingest, log *slog.Logger) adapters[ingest.SocialFeed] {
	return adapters[ingest.SocialFeed]{
		config.SocialProviderFake: func() (ingest.SocialFeed, error) { return ingest.NewFakeFeed(config.SocialProviderFake), nil },
		config.SocialProviderGraphDiscovery: func() (ingest.SocialFeed, error) {
			if cfg.MetaIGUserID == "" || cfg.MetaAccessToken.IsZero() {
				log.Warn("INGEST_SOCIAL_INSTAGRAM_CHAIN names graph_discovery without INGEST_META_IG_USER_ID and " +
					"INGEST_META_ACCESS_TOKEN: left out of the chain")
				return nil, nil
			}
			return ingest.NewGraphDiscoveryFeed(ingest.GraphDiscoveryConfig{
				IGUserID: cfg.MetaIGUserID, Token: cfg.MetaAccessToken.Reveal(), Version: cfg.MetaGraphVersion,
			})
		},
		config.SocialProviderApify: func() (ingest.SocialFeed, error) {
			if cfg.ApifyToken.IsZero() {
				log.Warn("INGEST_SOCIAL_INSTAGRAM_CHAIN names apify without INGEST_APIFY_TOKEN: left out of the chain")
				return nil, nil
			}
			return ingest.NewApifyFeed(apifyConfig(cfg, cfg.ApifyActor, cfg.SocialPrices().ApifyInstagram))
		},
	}
}

// videoFeeds is the INGEST_YOUTUBE_PROVIDER selection map (BE-262, Q-112).
// data_api with a key reads the channels through the YouTube Data API v3;
// without one there is no feed (nil), said at start: a channel's source is
// fetched as before and pauses on robots.txt (youtube_api_off). fake is the
// development provider (no channel known: every channel is not found).
func videoFeeds(cfg config.Ingest, log *slog.Logger) adapters[ingest.VideoFeed] {
	return adapters[ingest.VideoFeed]{
		config.YouTubeProviderDataAPI: func() (ingest.VideoFeed, error) {
			if cfg.YouTubeAPIKey.IsZero() {
				log.Warn("INGEST_YOUTUBE_PROVIDER=data_api without INGEST_YOUTUBE_API_KEY: YouTube channels are not " +
					"read (their sources pause on robots.txt, run error youtube_api_off)")
				return nil, nil
			}
			return ingest.NewYouTubeDataFeed(ingest.YouTubeDataConfig{APIKey: cfg.YouTubeAPIKey.Reveal()})
		},
		config.YouTubeProviderFake: func() (ingest.VideoFeed, error) {
			log.Warn("INGEST_YOUTUBE_PROVIDER=fake: the development video feed knows no channel")
			return ingest.NewFakeVideoFeed(), nil
		},
	}
}

// instagramLogins is the INGEST_INSTAGRAM_PROVIDER selection map (BE-226). meta
// with the app's ID and secret and the web's two pages lets the clubs connect
// their own accounts; without one of them there is no adapter (nil), said at
// start: the operations answer 503. fake is the development provider: the
// consent page is skipped.
func instagramLogins(cfg config.Ingest, log *slog.Logger) adapters[ingest.InstagramLogin] {
	return adapters[ingest.InstagramLogin]{
		config.InstagramProviderMeta: func() (ingest.InstagramLogin, error) {
			if missing := cfg.InstagramMissing(); len(missing) > 0 {
				log.Info("INGEST_INSTAGRAM_PROVIDER=meta without all of its settings: clubs cannot connect their Instagram "+
					"accounts (ingest.instagram_off)", "missing", strings.Join(missing, ", "))
				return nil, nil
			}
			return ingest.NewMetaInstagramLogin(ingest.MetaInstagramConfig{AppID: cfg.InstagramAppID,
				AppSecret: cfg.InstagramAppSecret.Reveal(), RedirectURL: cfg.InstagramRedirectURL, Version: cfg.MetaGraphVersion})
		},
		config.InstagramProviderFake: func() (ingest.InstagramLogin, error) {
			if cfg.InstagramRedirectURL == "" {
				return nil, errors.New("INGEST_INSTAGRAM_PROVIDER=fake needs INGEST_INSTAGRAM_REDIRECT_URL")
			}
			log.Warn("INGEST_INSTAGRAM_PROVIDER=fake: the development provider connects an account that does not exist")
			return ingest.NewFakeInstagramLogin(cfg.InstagramRedirectURL), nil
		},
	}
}

// xFeeds is the INGEST_SOCIAL_X_CHAIN selection map (BE-224): xapi is the
// official API; twitterapiio, a third party's, needs its own switch besides its
// key and its place in the chain. One without its settings is left out (nil),
// said at start.
func xFeeds(cfg config.Ingest, log *slog.Logger) adapters[ingest.SocialFeed] {
	return adapters[ingest.SocialFeed]{
		config.SocialProviderFake: func() (ingest.SocialFeed, error) { return ingest.NewFakeFeed(config.SocialProviderFake), nil },
		config.SocialProviderXAPI: func() (ingest.SocialFeed, error) {
			if cfg.XBearerToken.IsZero() {
				log.Warn("INGEST_SOCIAL_X_CHAIN names xapi without INGEST_X_BEARER_TOKEN: left out of the chain")
				return nil, nil
			}
			p := cfg.SocialPrices()
			return ingest.NewXFeed(ingest.XConfig{
				BearerToken: cfg.XBearerToken.Reveal(), PostPricePer1000Micros: p.XPosts, UserPricePer1000Micros: p.XUsers,
			})
		},
		config.SocialProviderTwitterAPIIO: func() (ingest.SocialFeed, error) {
			switch {
			case !cfg.TwitterAPIIOEnabled:
				log.Warn("INGEST_SOCIAL_X_CHAIN names twitterapiio without INGEST_TWITTERAPIIO_ENABLED=true (not an " +
					"official API): left out of the chain")
				return nil, nil
			case cfg.TwitterAPIIOKey.IsZero():
				log.Warn("INGEST_SOCIAL_X_CHAIN names twitterapiio without INGEST_TWITTERAPIIO_API_KEY: left out of the chain")
				return nil, nil
			}
			p := cfg.SocialPrices()
			return ingest.NewTwitterAPIIOFeed(ingest.TwitterAPIIOConfig{APIKey: cfg.TwitterAPIIOKey.Reveal(),
				PostPricePer1000Micros: p.TwitterAPIIOPosts, UserPricePer1000Micros: p.TwitterAPIIOUsers})
		},
	}
}

// facebookFeeds is the INGEST_SOCIAL_FACEBOOK_CHAIN selection map (BE-224): a
// page's posts. graph_ppca holds the place of Meta's Page Public Content Access:
// no adapter until Meta approves Koro's app, left out of the chain.
func facebookFeeds(cfg config.Ingest, log *slog.Logger) adapters[ingest.SocialFeed] {
	return adapters[ingest.SocialFeed]{
		config.SocialProviderFake: func() (ingest.SocialFeed, error) { return ingest.NewFakeFeed(config.SocialProviderFake), nil },
		config.SocialProviderApify: func() (ingest.SocialFeed, error) {
			if cfg.ApifyToken.IsZero() {
				log.Warn("INGEST_SOCIAL_FACEBOOK_CHAIN names apify without INGEST_APIFY_TOKEN: left out of the chain")
				return nil, nil
			}
			return ingest.NewFacebookPostsFeed(apifyConfig(cfg, cfg.ApifyFacebookPostsActor, cfg.SocialPrices().ApifyFacebookPosts))
		},
		config.SocialProviderGraphPPCA: func() (ingest.SocialFeed, error) {
			log.Warn("INGEST_SOCIAL_FACEBOOK_CHAIN names graph_ppca, which waits for Meta's Page Public Content Access " +
				"approval: left out of the chain")
			return nil, nil
		},
	}
}

// facebookEventFeeds is the INGEST_SOCIAL_FACEBOOK_EVENTS_PROVIDER selection map
// (BE-224): the events a page hosts; nil: none is read.
func facebookEventFeeds(cfg config.Ingest, log *slog.Logger) adapters[ingest.EventFeed] {
	return adapters[ingest.EventFeed]{
		config.SocialProviderFake: func() (ingest.EventFeed, error) { return ingest.NewFakeEventFeed(), nil },
		config.SocialProviderApify: func() (ingest.EventFeed, error) {
			if cfg.ApifyToken.IsZero() {
				log.Warn("INGEST_SOCIAL_FACEBOOK_EVENTS_PROVIDER=apify without INGEST_APIFY_TOKEN: no page's events are read")
				return nil, nil
			}
			return ingest.NewFacebookEventsFeed(apifyConfig(cfg, cfg.ApifyFacebookEventsActor, cfg.SocialPrices().ApifyFacebookEvents))
		},
		config.SocialProviderOff: func() (ingest.EventFeed, error) { return nil, nil },
	}
}

// apifyConfig is one Apify actor's settings (the token and the timeout are
// every actor's).
func apifyConfig(cfg config.Ingest, actor string, price int64) ingest.ApifyConfig {
	return ingest.ApifyConfig{Token: cfg.ApifyToken.Reveal(), Actor: actor, PricePer1000Micros: price,
		Timeout: cfg.ApifyTimeout, Wait: time.Minute}
}

// socialRuns reports whether the social collection may run: it is on and the
// extractor publishes (the language model with its key; saha testi B-03).
// ingest checks it again at every poll.
func socialRuns(cfg config.Ingest, extractor ingest.Extractor) bool {
	return cfg.SocialEnabled() && extractor != nil && extractor.Publishable()
}

// socialChains builds the platforms' feeds when the social collection is
// on: a chain per configured platform (Instagram, X, Facebook's posts). It is
// forced off without a publishing extractor, said at start.
func socialChains(cfg config.Ingest, extractor ingest.Extractor, log *slog.Logger) (map[ingest.Platform]ingest.SocialFeed, error) {
	if !socialRuns(cfg, extractor) {
		if cfg.SocialEnabled() {
			log.Warn("INGEST_SOCIAL_PROVIDER=on without a publishing extractor (claude with INGEST_ANTHROPIC_API_KEY): " +
				"the social collection stays off")
		}
		return nil, nil
	}
	out := map[ingest.Platform]ingest.SocialFeed{}
	for _, p := range []struct {
		platform ingest.Platform
		key      string
		names    []string
		feeds    adapters[ingest.SocialFeed]
	}{
		{ingest.PlatformInstagram, "INGEST_SOCIAL_INSTAGRAM_CHAIN", cfg.SocialChain(), socialFeeds(cfg, log)},
		{ingest.PlatformX, "INGEST_SOCIAL_X_CHAIN", cfg.XChain(), xFeeds(cfg, log)},
		{ingest.PlatformFacebook, "INGEST_SOCIAL_FACEBOOK_CHAIN", cfg.FacebookChain(), facebookFeeds(cfg, log)},
	} {
		links := make([]ingest.SocialFeed, 0, len(p.names))
		for _, n := range p.names {
			f, err := p.feeds.pick(p.key, n)
			if err != nil {
				return nil, err
			}
			if f != nil {
				links = append(links, f)
			}
		}
		if len(links) == 0 {
			log.Warn("INGEST_SOCIAL_PROVIDER=on without a provider for a platform: its sources end unsupported/provider_off",
				"platform", string(p.platform), "key", p.key)
			continue
		}
		chain, err := ingest.NewChainFeed(links...)
		if err != nil {
			return nil, err
		}
		out[p.platform] = chain
	}
	return out, nil
}

// socialEvents builds the feeds of the pages that state their events (BE-224:
// Facebook's), under the same switch as socialChains.
func socialEvents(cfg config.Ingest, extractor ingest.Extractor, log *slog.Logger) (map[ingest.Platform]ingest.EventFeed, error) {
	if !socialRuns(cfg, extractor) {
		return nil, nil
	}
	f, err := facebookEventFeeds(cfg, log).pick("INGEST_SOCIAL_FACEBOOK_EVENTS_PROVIDER", cfg.SocialFacebookEvents)
	if err != nil || f == nil {
		return nil, err
	}
	return map[ingest.Platform]ingest.EventFeed{ingest.PlatformFacebook: f}, nil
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
	social := w.social
	if social == nil {
		var err error
		if social, err = socialChains(cfg, extractor, log); err != nil {
			return err
		}
	}
	events := w.socialEvs
	if events == nil {
		var err error
		if events, err = socialEvents(cfg, extractor, log); err != nil {
			return err
		}
	}
	videos := w.videos
	if videos == nil {
		name := cfg.YouTubeProvider
		if name == "" {
			name = config.YouTubeProviderDataAPI // zero configuration (wiring tests): no key, no feed
		}
		var err error
		if videos, err = videoFeeds(cfg, log).pick("INGEST_YOUTUBE_PROVIDER", name); err != nil {
			return err
		}
	}
	instagram := w.instagram
	if instagram == nil {
		name := cfg.InstagramProvider
		if name == "" {
			name = config.InstagramProviderMeta // zero configuration (wiring tests): no settings, no connection
		}
		var err error
		if instagram, err = instagramLogins(cfg, log).pick("INGEST_INSTAGRAM_PROVIDER", name); err != nil {
			return err
		}
	}
	d := ingest.Deps{
		Store: store, Tx: tx, Directory: c.directory.svc, Orgs: c.orgs.svc, Fetcher: fetcher, Extractor: extractor,
		Audit: c.audit.svc, Clock: c.infra.clock, Log: log, Idempotency: c.infra.idempotency,
		Config: ingest.Config{
			FetchEnabled: cfg.FetchEnabled, SourceDefaultEnabled: cfg.SourceDefaultEnabled(),
			LinktreeEnabled: cfg.LinktreeEnabled,
			ListInterval:    cfg.ListInterval, EventsInterval: cfg.EventsInterval, HostGap: cfg.HostGap,
			FailLimit: cfg.FailLimit, ZeroYieldAlarm: cfg.ZeroYieldAlarm, MaxTextChars: cfg.MaxTextChars,
			MinConfidence: cfg.MinConfidence, PublishConfidence: cfg.PublishConfidence, EventRetention: cfg.EventRetention,
			QuickImportImages: cfg.QuickImportImagesEnabled(), QuickImportOrgHourly: cfg.QuickImportOrgHourly,
			QuickImportOrgDaily: cfg.QuickImportOrgDaily, QuickImportDailyBudget: cfg.QuickImportDailyBudget,
			Prices: ingestPrices(cfg), MonthlySpendCap: cfg.MonthlySpendCapMicros(),
			SocialEnabled: cfg.SocialEnabled() || w.social != nil || w.socialEvs != nil, SocialImages: cfg.SocialImagesEnabled(),
			SocialPoll: cfg.SocialPoll, YouTubeDailyQuota: cfg.YouTubeDailyQuota,
			InstagramDeletionURL: cfg.InstagramDeletionURL,
		},
		Social:         social,
		SocialEvents:   events,
		Videos:         videos,
		Instagram:      instagram,
		Sealer:         w.sealer,
		Indexer:        w.indexer,
		EventRetention: c.retention("imported_event", cfg.EventRetention, 7*24*time.Hour),
		// BE-226: the ended connections; the default is the policy's seed (000219).
		ConnectionRetention: c.retention("instagram_connection", 0, 200*24*time.Hour),
	}
	if c.events.svc != nil {
		d.Drafts = c.events.svc
	}
	if c.notify.svc != nil {
		d.Sender = c.notify.svc
	}
	if c.files.svc != nil {
		d.Files, d.Media, d.Posters = c.files.svc, c.files.svc, c.files.svc
	}
	if c.infra.limiter != nil {
		d.Limiter = c.infra.limiter
	}
	if d.Sealer == nil {
		// No key: no token is stored, nothing can be connected (the billing rule).
		if env, err := c.keys.envelope(); err == nil {
			d.Sealer = env
		}
	}
	if d.Indexer == nil {
		x, err := sharedIndexer(c.infra.platform.Crypto)
		if err != nil {
			return fmt.Errorf("ingest: %w", err)
		}
		if x != nil {
			d.Indexer = x
		}
	}
	if err := c.keys.addRewrap(rewrap.Column{Name: "ingest.instagram_connections.access_token_enc",
		Table: "ingest_instagram_connections", Key: "source_id", Column: "access_token_enc",
		PurposePrefix: ingest.InstagramPurposePrefix, PurposeColumn: "account_id"}); err != nil {
		return fmt.Errorf("ingest: %w", err)
	}
	mod, err := ingest.New(d)
	if err != nil {
		return err
	}
	w.store, w.mod, w.svc = store, mod, mod.Service
	return nil
}

// tasks: ingest.fetch_due (every minute, low), ingest.purge_expired (03:40,
// low; the imported_event retention, operational), ingest.social_poll
// (INGEST_SOCIAL_POLL, low; BE-221), ingest.instagram_upkeep (hourly, low;
// BE-226) and ingest.pause_claimed_sources (club_claim.decided).
func (w *ingestWiring) tasks(c *container) {
	w.mod.Subscribe(c.infra.subs)
	for _, j := range w.mod.Jobs() {
		c.infra.jobs.Schedule(j)
	}
}

// routes: the ingest operations (04 §2.25 doc patch); w.svc is nil under
// `koro openapi`, which Register tolerates.
func (w *ingestWiring) routes(c *container, api huma.API) { ingest.Register(api, w.svc) }

// metrics registers the ingest counters on a process's registry: the
// worker's (the runs happen there; BE-210) and the API's (the quick imports
// happen there; BE-211). Each process counts its own:
// koro_ingest_runs_total{outcome}, koro_ingest_tokens_total{kind},
// koro_ingest_items_total{kind}, koro_ingest_alarms_total{reason} and
// koro_ingest_quick_imports_total{outcome}, koro_ingest_youtube_calls_total{outcome}
// and koro_ingest_youtube_units_total{kind} (BE-262),
// koro_ingest_instagram_connections_total{event} (BE-226). nil m → metrics off.
func (w *ingestWiring) metrics(m *obs.Metrics) error {
	for _, metric := range []struct{ name, label, help string }{
		{"runs", "outcome", "Ingest source runs by outcome."},
		{"tokens", "kind", "Extractor tokens by kind (input, output; quick_import_input, quick_import_output; social_input, social_output): the language model's cost."},
		{"items", "kind", "Ingest items by kind (event_created, event_rejected, event_queued: created pending review, " +
			"event_withheld: found by an extractor that never publishes, club_created, club_matched, club_rejected, " +
			"club_field_dropped, removal_request, event_changed: its source moved it or lists it again, event_held: changed in doubt, " +
			"event_withdrawn: cancelled by its source)."},
		{"alarms", "reason", "Ingest alarms by reason (zero_yield: a source that yielded comes back empty; paused_failures; rejected_entries: more than a tenth of a list refused; spend_cap: the month's spend cap stopped the collection; social_off: a social poll without a publishing extractor)."},
		{"quick_imports", "outcome", "Quick imports by outcome (ok, empty, unreadable, failed, rate_limited)."},
		{"youtube_calls", "outcome", "YouTube Data API reads by outcome (ok, not_found, quota: the day's quota spent, rate_limited, auth: the key refused, failed, budget: not called, INGEST_YOUTUBE_DAILY_QUOTA reached)."},
		{"youtube_units", "kind", "YouTube Data API quota units spent (spent)."},
		{"instagram_connections", "event", "The clubs' Instagram connections by event (connected, ended, broke: ended without the club's doing, renewed, renew_failed)."},
		{"social_posts", "outcome", "Social posts by outcome (unchanged, filtered: no event signal, no_event, imported, queued: pending review, merged: a known event, rejected, failed: the extractor did not answer)."},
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

// filesPublicGate adapts ingest (L13, built after files) to
// files.PublicGate (BE-239): an imported poster gets a public copy only
// while its event is public. Without ingest no gated file is published.
type filesPublicGate struct{ c *container }

func (g filesPublicGate) MayPublish(ctx context.Context, module string, entityID uuid.UUID) (bool, error) {
	if g.c.ingest.svc == nil {
		return false, nil
	}
	return g.c.ingest.mod.MayPublish(ctx, module, entityID)
}
