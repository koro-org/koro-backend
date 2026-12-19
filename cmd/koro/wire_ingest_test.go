package main

import (
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/ingest"
	"koro/internal/platform/config"
	"koro/internal/platform/crypto"
	"koro/internal/platform/db"
	"koro/internal/platform/obs"
	"koro/internal/platform/ratelimit"
)

// useMemStore installs the in-memory ingest store, a fetcher without
// network and the fake extractor (05 §13.2). Only tickets of the ingest
// module edit this file (BE-001 R4).
func (w *ingestWiring) useMemStore() {
	w.tx = db.NopTx{}
	w.fetcher = ingest.NewMemFetcher()
	w.extractor = ingest.FakeExtractor{}
	w.instagram = ingest.NewFakeInstagramLogin("https://koro.example.org/instagram-baglantisi") // BE-226
	w.sealer, w.indexer = testEnvelope(), testIndexer()
	w.store = nil
	w.newStore = func(c *container) ingest.Store { return ingest.NewMemStore(c.infra.clock.Now) }
}

// TestWire_IngestBuildsJobsAndSubscription (BE-210): ingest builds over the
// in-memory stores, schedules ingest.fetch_due (every minute) and
// ingest.purge_expired (daily), subscribes club_claim.decided and wires
// events' drafts and notify's notices.
func TestWire_IngestBuildsJobsAndSubscription(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	if c.ingest.svc == nil {
		t.Fatal("ingest did not set its service")
	}
	var jobs []string
	for _, j := range c.infra.jobs.Jobs() {
		if strings.HasPrefix(j.Name, "ingest.") {
			jobs = append(jobs, j.Name+" "+j.Cron+" "+j.Queue)
		}
	}
	slices.Sort(jobs)
	want := []string{"ingest.fetch_due @every 1m low", "ingest.instagram_upkeep 25 * * * * low",
		"ingest.purge_expired 40 3 * * * low", "ingest.social_poll 0 8,17 * * * low"}
	if !slices.Equal(jobs, want) {
		t.Fatalf("jobs = %v, want %v", jobs, want)
	}
	found := false
	for _, s := range c.infra.subs.All() {
		if s.Name == ingest.PauseClaimedTaskName {
			found = true
		}
	}
	if !found {
		t.Fatalf("no %s subscription", ingest.PauseClaimedTaskName)
	}
	if err := c.ingest.metrics(obs.NewMetrics()); err != nil {
		t.Fatalf("metrics: %v", err)
	}
}

// TestWire_IngestExtractorSelectedByConfig: each INGEST_EXTRACTOR_PROVIDER
// name has one constructor; claude without a key is no extractor at all
// (BE-216: fail closed, never the fake one); claude with a key is the
// Claude adapter, which may publish (no call is made); the fake one never
// publishes.
func TestWire_IngestExtractorSelectedByConfig(t *testing.T) {
	t.Parallel()
	log := obs.Discard()
	if got, want := extractors(config.Ingest{}, log).names(), slices.Sorted(slices.Values(config.ExtractorProviders())); !slices.Equal(got, want) {
		t.Fatalf("wired extractors %v, configuration accepts %v", got, want)
	}
	x, err := extractors(config.Ingest{}, log).pick("INGEST_EXTRACTOR_PROVIDER", config.ExtractorClaude)
	if err != nil || x != nil {
		t.Fatalf("claude without a key = %T %v, want no extractor (fail closed)", x, err)
	}
	x, err = extractors(config.Ingest{AnthropicAPIKey: config.NewSecret("test-key-not-a-real-one"),
		ExtractorModel: "claude-haiku-5-5"}, log).pick("INGEST_EXTRACTOR_PROVIDER", config.ExtractorClaude)
	if c, ok := x.(*ingest.ClaudeExtractor); err != nil || !ok || !c.Publishable() {
		t.Fatalf("claude with a key = %T %v", x, err)
	}
	x, err = extractors(config.Ingest{}, log).pick("INGEST_EXTRACTOR_PROVIDER", config.ExtractorFake)
	if f, ok := x.(ingest.FakeExtractor); err != nil || !ok || f.Publishable() {
		t.Fatalf("fake = %T %v, want the fake extractor, never publishing", x, err)
	}
	if _, err := extractors(config.Ingest{}, log).pick("INGEST_EXTRACTOR_PROVIDER", "gpt"); err == nil {
		t.Fatal("an unknown extractor was accepted")
	}
}

// publishingExtractor stands for the language model in the wiring tests:
// the fake extractor's patterns, but it may publish.
type publishingExtractor struct{ ingest.FakeExtractor }

func (publishingExtractor) Publishable() bool { return true }

// TestWire_IngestSocialChainsByConfig (BE-221): the social collection is
// off unless INGEST_SOCIAL_PROVIDER=on; on, it stays off without a
// publishing extractor (the fake one or none: saha testi B-03); with one it
// builds Instagram's chain from INGEST_SOCIAL_INSTAGRAM_CHAIN, whose every
// name has one constructor.
func TestWire_IngestSocialChainsByConfig(t *testing.T) {
	t.Parallel()
	log := obs.Discard()
	if got, want := socialFeeds(config.Ingest{}, log).names(), slices.Sorted(slices.Values(config.SocialProviders())); !slices.Equal(got, want) {
		t.Fatalf("wired social providers %v, configuration accepts %v", got, want)
	}
	load := func(kv ...string) config.Ingest {
		t.Helper()
		env := map[string]string{"APP_ENV": "dev"}
		for i := 0; i+1 < len(kv); i += 2 {
			env[kv[i]] = kv[i+1]
		}
		cfg, err := config.Load[struct {
			config.Common
			Ingest config.Ingest
		}](env)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Ingest
	}
	off := load()
	on := load("INGEST_SOCIAL_PROVIDER", "on", "INGEST_SOCIAL_INSTAGRAM_CHAIN", "fake")
	for _, tc := range []struct {
		name string
		cfg  config.Ingest
		x    ingest.Extractor
		want bool
	}{
		{"off", off, publishingExtractor{}, false},
		{"on with the fake extractor", on, ingest.FakeExtractor{}, false},
		{"on without an extractor", on, nil, false},
		{"on with the language model", on, publishingExtractor{}, true},
	} {
		feeds, err := socialChains(tc.cfg, tc.x, log)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		chain, ok := feeds[ingest.PlatformInstagram].(*ingest.ChainFeed)
		if ok != tc.want || (ok && chain.Name() != config.SocialProviderFake) {
			t.Errorf("%s: instagram feed = %T, want a chain: %v", tc.name, feeds[ingest.PlatformInstagram], tc.want)
		}
	}
}

// TestWire_IngestSocialProvidersLeftOutWithoutSettings (BE-222): the
// default chain is graph_discovery,apify; a provider without its settings
// (Koro's Meta account and token; the Apify token) is left out of the
// chain, so Apify alone reads until Meta is set, and nothing is read
// without either.
func TestWire_IngestSocialProvidersLeftOutWithoutSettings(t *testing.T) {
	t.Parallel()
	log := obs.Discard()
	load := func(kv ...string) config.Ingest {
		t.Helper()
		env := map[string]string{"APP_ENV": "dev", "INGEST_SOCIAL_PROVIDER": "on"}
		for i := 0; i+1 < len(kv); i += 2 {
			env[kv[i]] = kv[i+1]
		}
		cfg, err := config.Load[struct {
			config.Common
			Ingest config.Ingest
		}](env)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Ingest
	}
	for _, tc := range []struct {
		name string
		cfg  config.Ingest
		want string // the chain's name, "" none
	}{
		{"no settings", load(), ""},
		{"apify only", load("INGEST_APIFY_TOKEN", "test-token-not-a-real-one"), "apify"},
		{"both", load("INGEST_APIFY_TOKEN", "test-token-not-a-real-one", "INGEST_META_IG_USER_ID", "17841400000000000",
			"INGEST_META_ACCESS_TOKEN", "test-meta-token"), "graph_discovery_apify"},
		{"meta only", load("INGEST_META_IG_USER_ID", "17841400000000000", "INGEST_META_ACCESS_TOKEN", "test-meta-token"),
			"graph_discovery"},
	} {
		feeds, err := socialChains(tc.cfg, publishingExtractor{}, log)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		got := ""
		if f := feeds[ingest.PlatformInstagram]; f != nil {
			got = f.Name()
		}
		if got != tc.want {
			t.Errorf("%s: instagram chain = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestWire_IngestXAndFacebookProviders (BE-224): without keys no platform has a
// feed; xapi with its token reads X; twitterapiio needs its own switch besides
// its key and its place in the chain; the Apify token alone reads Facebook's
// posts and events; graph_ppca waits for Meta and is left out; off turns the
// events, or a platform's chain, off (BE-275); nothing is built without the language model.
func TestWire_IngestXAndFacebookProviders(t *testing.T) {
	t.Parallel()
	const key = "test-token-not-a-real-one"
	both := []string{"INGEST_SOCIAL_X_CHAIN", "xapi,twitterapiio", "INGEST_TWITTERAPIIO_API_KEY", key}
	for _, tc := range []struct {
		name            string
		kv              []string
		x, posts, event string // the feeds' names, "" none
	}{
		{"no keys", nil, "", "", ""},
		{"x", []string{"INGEST_X_BEARER_TOKEN", key}, "xapi", "", ""},
		{"twitterapiio not switched on", both, "", "", ""},
		{"twitterapiio", append([]string{"INGEST_TWITTERAPIIO_ENABLED", "true", "INGEST_X_BEARER_TOKEN", key}, both...),
			"xapi_twitterapiio", "", ""},
		{"apify", []string{"INGEST_APIFY_TOKEN", key}, "", "apify", "apify"},
		{"events off", []string{"INGEST_APIFY_TOKEN", key, "INGEST_SOCIAL_FACEBOOK_EVENTS_PROVIDER", "off"}, "", "apify", ""},
		{"chains off", []string{"INGEST_APIFY_TOKEN", key, "INGEST_X_BEARER_TOKEN", key, "INGEST_SOCIAL_X_CHAIN", "off",
			"INGEST_SOCIAL_FACEBOOK_CHAIN", "off"}, "", "", "apify"},
		{"ppca alone", []string{"INGEST_APIFY_TOKEN", key, "INGEST_SOCIAL_FACEBOOK_CHAIN", "graph_ppca"}, "", "", "apify"},
	} {
		env := map[string]string{"APP_ENV": "dev", "INGEST_SOCIAL_PROVIDER": "on"}
		for i := 0; i+1 < len(tc.kv); i += 2 {
			env[tc.kv[i]] = tc.kv[i+1]
		}
		cfg, err := config.Load[struct {
			config.Common
			Ingest config.Ingest
		}](env)
		if err != nil {
			t.Fatal(err)
		}
		feeds, err := socialChains(cfg.Ingest, publishingExtractor{}, obs.Discard())
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		events, err := socialEvents(cfg.Ingest, publishingExtractor{}, obs.Discard())
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var x, posts, event string
		if f := feeds[ingest.PlatformX]; f != nil {
			x = f.Name()
		}
		if f := feeds[ingest.PlatformFacebook]; f != nil {
			posts = f.Name()
		}
		if f := events[ingest.PlatformFacebook]; f != nil {
			event = f.Name()
		}
		if x != tc.x || posts != tc.posts || event != tc.event {
			t.Errorf("%s: x %q, posts %q, events %q", tc.name, x, posts, event)
		}
		if f, err := socialEvents(cfg.Ingest, nil, obs.Discard()); err != nil || f != nil {
			t.Errorf("%s: events without a language model = %v %v", tc.name, f, err)
		}
	}
}

// TestWire_IngestPromotesThroughEvents (BE-210): over the real wiring a club
// of an official list (directory.ClubImports) gets its imported event as a
// suggestion, and its club_admin's promotion creates an ordinary events
// draft (events.event.create with the admin's own actor) in the same
// transaction that marks the imported event promoted.
func TestWire_IngestPromotesThroughEvents(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if _, err := c.directory.svc.ImportReference(ctx, directory.ReferenceData{Universities: []directory.RefUniversity{
		{YokCode: "ING-W", Name: "Ingest Wiring Üniversitesi", City: "Ankara", Type: directory.UniversityState}}}); err != nil {
		t.Fatal(err)
	}
	unis, err := c.directory.svc.ListUniversities(ctx, authz.Anonymous(), directory.UniversityQuery{Q: "Ingest Wiring"})
	if err != nil || len(unis.Items) != 1 {
		t.Fatalf("university = %+v %v", unis, err)
	}
	uni := unis.Items[0].ID
	club, created, err := c.directory.svc.ImportClub(ctx, directory.ImportedClub{UniversityID: uni, Name: "Kodlama Kulübü",
		Category: directory.CategoryTechnology, Job: "ingest.fetch_due"})
	if err != nil || !created {
		t.Fatalf("ImportClub = %v %v", created, err)
	}
	start := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	ev := ingest.ImportedEvent{ID: uuid.NewV7(), UniversityID: uni, ClubOrgID: &club, Status: ingest.StatusImported,
		Title: "Kodlama Atölyesi", StartsAt: start, Category: "workshop", SourceURL: "https://kodlama.example.org/",
		Evidence: "Kodlama Atölyesi 1 Aralık", Confidence: 0.9, Fingerprint: make([]byte, 32), ExpiresAt: start.Add(8 * 24 * time.Hour),
		LastSeenAt: start}
	if err := c.ingest.store.InsertEvent(ctx, ev); err != nil {
		t.Fatal(err)
	}
	admin := authz.Actor{Kind: authz.KindUser, UserID: uuid.NewV7(), SessionID: uuid.NewV7(), StudentStatus: authz.StudentVerified,
		Memberships: []authz.Membership{{OrgID: club, OrgKind: authz.OrgClub, Role: authz.MemberClubAdmin}}}
	v, err := c.ingest.svc.PromoteSuggestion(ctx, admin, club, ev.ID)
	if err != nil {
		t.Fatalf("PromoteSuggestion: %v", err)
	}
	if v.Event.OrgID != club || v.Event.Title != "Kodlama Atölyesi" || v.Event.Status != "draft" {
		t.Fatalf("draft = %+v", v.Event)
	}
	got, err := c.ingest.store.GetEvent(ctx, ev.ID)
	if err != nil || got.Status != ingest.StatusPromoted || got.PromotedEventID == nil || *got.PromotedEventID != v.Event.ID {
		t.Fatalf("imported event = %+v %v", got, err)
	}
}

// TestWire_IngestQuickImportUsesTheSharedLimiter (BE-211): over the real
// wiring a club's club_admin reads a pasted post into a draft (the fake
// extractor of the zero configuration), counted against the club's limits
// and the platform's daily budget in the container's limiter (Redis in
// production); nothing is stored as an imported event.
func TestWire_IngestQuickImportUsesTheSharedLimiter(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if _, err := c.directory.svc.ImportReference(ctx, directory.ReferenceData{Universities: []directory.RefUniversity{
		{YokCode: "ING-Q", Name: "Hızlı İçe Aktar Üniversitesi", City: "İzmir", Type: directory.UniversityState}}}); err != nil {
		t.Fatal(err)
	}
	unis, err := c.directory.svc.ListUniversities(ctx, authz.Anonymous(), directory.UniversityQuery{Q: "Hızlı İçe Aktar"})
	if err != nil || len(unis.Items) != 1 {
		t.Fatalf("university = %+v %v", unis, err)
	}
	club, _, err := c.directory.svc.ImportClub(ctx, directory.ImportedClub{UniversityID: unis.Items[0].ID, Name: "Girişim Kulübü",
		Category: directory.CategoryTechnology, Job: "test"})
	if err != nil {
		t.Fatal(err)
	}
	admin := authz.Actor{Kind: authz.KindUser, UserID: uuid.NewV7(), SessionID: uuid.NewV7(), StudentStatus: authz.StudentVerified,
		Memberships: []authz.Membership{{OrgID: club, OrgKind: authz.OrgClub, Role: authz.MemberClubAdmin}}}
	r, err := c.ingest.svc.QuickImport(ctx, admin, club, ingest.QuickImportInput{Text: "Girişimcilik Zirvesi\n5 Aralık 2026 10:00"})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Drafts) != 1 || r.Drafts[0].Title != "Girişimcilik Zirvesi" || r.Drafts[0].StartsAt == nil {
		t.Fatalf("quick import = %+v", r)
	}
	mem, ok := c.infra.limiter.(*ratelimit.Mem)
	if !ok {
		t.Fatalf("limiter = %T", c.infra.limiter)
	}
	calls := strings.Join(mem.Calls(), " ")
	for _, want := range []string{"ingest_quick_import_org_hour|org:" + club.String(), "ingest_quick_import_org_day|org:" + club.String(),
		"ingest_quick_import_day|platform"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("limiter calls %q lack %q", calls, want)
		}
	}
	page, err := c.ingest.svc.ListSuggestions(ctx, admin, club, ingest.EventQuery{})
	if err != nil || len(page.Items) != 0 {
		t.Fatalf("suggestions after a quick import = %+v %v", page, err)
	}
}

// TestWire_IngestVideoFeedSelectedByConfig (BE-262): INGEST_YOUTUBE_PROVIDER
// picks the VideoFeed; data_api without a key is none (the channels stay
// paused on robots.txt), with one the Data API adapter; fake the
// development feed.
func TestWire_IngestVideoFeedSelectedByConfig(t *testing.T) {
	t.Parallel()
	log := obs.Discard()
	for _, tc := range []struct {
		name string
		cfg  config.Ingest
		pick string
		want string // the feed's name, "" none
	}{
		{"no key", config.Ingest{}, config.YouTubeProviderDataAPI, ""},
		{"a key", config.Ingest{YouTubeAPIKey: config.NewSecret("test-video-key")}, config.YouTubeProviderDataAPI,
			ingest.YouTubeDataProvider},
		{"fake", config.Ingest{}, config.YouTubeProviderFake, ingest.FakeVideoProvider},
	} {
		f, err := videoFeeds(tc.cfg, log).pick("INGEST_YOUTUBE_PROVIDER", tc.pick)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		got := ""
		if f != nil {
			got = f.Name()
		}
		if got != tc.want {
			t.Errorf("%s: feed = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// testIndexer is a blind index under a test key (BE-226: the withdrawn accounts).
func testIndexer() *crypto.Indexer {
	x, err := crypto.NewIndexer([]byte("koro-wiring-test-blind-index-key"))
	if err != nil {
		panic(err)
	}
	return x
}
