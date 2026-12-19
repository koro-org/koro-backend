package config_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"koro/internal/platform/config"
)

type ingestOnly struct {
	config.Common
	Ingest config.Ingest
}

func ingestEnv(kv ...string) map[string]string {
	env := map[string]string{"APP_ENV": "dev"}
	for i := 0; i+1 < len(kv); i += 2 {
		env[kv[i]] = kv[i+1]
	}
	return env
}

// TestIngest_DefaultsSourceDefaultAndValidation (BE-210): the claude
// extractor (BE-216: no silent fake; without a key it is off), the haiku
// model and the 0.75 publication threshold (Q-82) by default, never below
// the floor; new sources start enabled in dev and
// staging, disabled in prod (auto) unless set; the bot page is https; the
// bounds of the periods and limits hold; the key is a secret.
func TestIngest_DefaultsSourceDefaultAndValidation(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load[ingestOnly](ingestEnv())
	if err != nil {
		t.Fatal(err)
	}
	g := cfg.Ingest
	if g.ExtractorProvider != config.ExtractorClaude || g.ExtractorModel != "claude-haiku-5-5" || !g.FetchEnabled ||
		g.MinConfidence != 0.6 || g.PublishConfidence != 0.75 ||
		g.ListInterval != 24*time.Hour || g.EventsInterval != 6*time.Hour || g.HostGap != 10*time.Second ||
		g.LinktreeEnabled || // BE-273: no request to Linktree unless it is turned on (Q-122)
		g.EventRetention != 7*24*time.Hour || !g.SourceDefaultEnabled() || g.UserAgent() != "KoroBot/1.0" {
		t.Fatalf("ingest defaults = %+v", g)
	}
	for env, want := range map[string]bool{"dev": true, "staging": true, "prod": false} {
		c, err := config.Load[ingestOnly](ingestEnv("APP_ENV", env, "LOG_FORMAT", "json"))
		if err != nil {
			t.Fatal(err)
		}
		if c.Ingest.SourceDefaultEnabled() != want {
			t.Errorf("%s: auto source default = %v, want %v", env, c.Ingest.SourceDefaultEnabled(), want)
		}
	}
	if c, err := config.Load[ingestOnly](ingestEnv("APP_ENV", "prod", "INGEST_SOURCE_DEFAULT", "enabled")); err != nil ||
		!c.Ingest.SourceDefaultEnabled() {
		t.Fatalf("prod enabled = %v %v", c.Ingest.SourceDefaultEnabled(), err)
	}
	c, err := config.Load[ingestOnly](ingestEnv("INGEST_EXTRACTOR_PROVIDER", " Claude ", "INGEST_ANTHROPIC_API_KEY", "test-key-not-a-real-one",
		"INGEST_BOT_INFO_URL", "https://koro.example.org/bot"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Ingest.ExtractorProvider != config.ExtractorClaude || c.Ingest.AnthropicAPIKey.Reveal() != "test-key-not-a-real-one" ||
		strings.Contains(c.Ingest.AnthropicAPIKey.String(), "test-key") || c.Ingest.UserAgent() != "KoroBot/1.0 (+https://koro.example.org/bot)" {
		t.Fatalf("claude config = %+v", c.Ingest)
	}
	for _, tc := range []struct{ name, key, value, want string }{
		{"unknown extractor", "INGEST_EXTRACTOR_PROVIDER", "gpt", "INGEST_EXTRACTOR_PROVIDER"},
		{"unknown source default", "INGEST_SOURCE_DEFAULT", "sometimes", "INGEST_SOURCE_DEFAULT"},
		{"http bot page", "INGEST_BOT_INFO_URL", "http://koro.example.org/bot", "INGEST_BOT_INFO_URL"},
		{"a five-second host gap", "INGEST_HOST_GAP", "5s", "INGEST_HOST_GAP"},
		{"a ten-minute list interval", "INGEST_LIST_INTERVAL", "10m", "INGEST_LIST_INTERVAL"},
		{"a 100 MB body", "INGEST_MAX_BYTES", "104857600", "INGEST_MAX_BYTES"},
		{"a confidence over 1", "INGEST_MIN_CONFIDENCE", "1.5", "INGEST_MIN_CONFIDENCE"},
		{"a publication threshold under the floor", "INGEST_PUBLISH_CONFIDENCE", "0.5", "INGEST_PUBLISH_CONFIDENCE"},
		{"a publication threshold over 1", "INGEST_PUBLISH_CONFIDENCE", "1.2", "INGEST_PUBLISH_CONFIDENCE"},
		{"an empty model", "INGEST_EXTRACTOR_MODEL", " ", "INGEST_EXTRACTOR_MODEL"},
	} {
		_, err := config.Load[ingestOnly](ingestEnv(tc.key, tc.value))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to name %s", tc.name, err, tc.want)
		}
	}
}

// TestIngest_QuickImportImagesAndLimits (BE-211): posters are read in dev
// and staging, not in prod (auto) unless set; the per-club limits and the
// daily budget have defaults and bounds (a daily limit below the hourly one
// is refused).
func TestIngest_QuickImportImagesAndLimits(t *testing.T) {
	t.Parallel()
	for env, want := range map[string]bool{"dev": true, "staging": true, "prod": false} {
		c, err := config.Load[ingestOnly](ingestEnv("APP_ENV", env, "LOG_FORMAT", "json"))
		if err != nil {
			t.Fatal(err)
		}
		g := c.Ingest
		if g.QuickImportImagesEnabled() != want || g.QuickImportOrgHourly != 20 || g.QuickImportOrgDaily != 60 ||
			g.QuickImportDailyBudget != 1000 {
			t.Errorf("%s: images %v (want %v), limits %d/%d/%d", env, g.QuickImportImagesEnabled(), want,
				g.QuickImportOrgHourly, g.QuickImportOrgDaily, g.QuickImportDailyBudget)
		}
	}
	if c, err := config.Load[ingestOnly](ingestEnv("APP_ENV", "prod", "LOG_FORMAT", "json",
		"INGEST_QUICK_IMPORT_IMAGES", " Enabled ")); err != nil || !c.Ingest.QuickImportImagesEnabled() {
		t.Fatalf("prod enabled = %v %v", c.Ingest.QuickImportImagesEnabled(), err)
	}
	if c, err := config.Load[ingestOnly](ingestEnv("INGEST_QUICK_IMPORT_IMAGES", "disabled")); err != nil ||
		c.Ingest.QuickImportImagesEnabled() {
		t.Fatalf("dev disabled = %v %v", c.Ingest.QuickImportImagesEnabled(), err)
	}
	for _, tc := range []struct{ name, key, value, want string }{
		{"unknown images switch", "INGEST_QUICK_IMPORT_IMAGES", "yes", "INGEST_QUICK_IMPORT_IMAGES"},
		{"no hourly quick import", "INGEST_QUICK_IMPORT_ORG_HOURLY", "0", "INGEST_QUICK_IMPORT_ORG_HOURLY"},
		{"daily below hourly", "INGEST_QUICK_IMPORT_ORG_DAILY", "10", "INGEST_QUICK_IMPORT_ORG_DAILY"},
		{"no daily budget", "INGEST_QUICK_IMPORT_DAILY_BUDGET", "0", "INGEST_QUICK_IMPORT_DAILY_BUDGET"},
	} {
		_, err := config.Load[ingestOnly](ingestEnv(tc.key, tc.value))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to name %s", tc.name, err, tc.want)
		}
	}
}

// TestIngest_LLMPricesAndSpendCap (BE-231): the usage ledger's price table
// (USD per million tokens, up to six decimals, parsed to micro-USD without
// a float) holds the default model's price; the claude extractor's model
// must have a row; the monthly cap is $50 by default (Q-76) and above 0.
func TestIngest_LLMPricesAndSpendCap(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load[ingestOnly](ingestEnv())
	if err != nil {
		t.Fatal(err)
	}
	g := cfg.Ingest
	if p := g.LLMPriceTable()["claude-haiku-5-5"]; p != (config.LLMPrice{Input: 100_000, Output: 500_000, CacheWrite: 125_000,
		CacheRead: 10_000}) || g.MonthlySpendCapMicros() != 50_000_000 {
		t.Fatalf("defaults = %+v cap %d", g.LLMPriceTable(), g.MonthlySpendCapMicros())
	}
	// claude (the default) without a key calls nothing: its model needs no
	// price yet (BE-216).
	c, err := config.Load[ingestOnly](ingestEnv("INGEST_LLM_PRICES", " m-1=1.000001/2/0/0.5 , m-2=0/0/0/0", "INGEST_MONTHLY_SPEND_CAP_USD", "12.40"))
	if err != nil {
		t.Fatal(err)
	}
	if p := c.Ingest.LLMPriceTable(); len(p) != 2 || p["m-1"] != (config.LLMPrice{Input: 1_000_001, Output: 2_000_000, CacheRead: 500_000}) ||
		c.Ingest.MonthlySpendCapMicros() != 12_400_000 {
		t.Fatalf("parsed = %+v cap %d", p, c.Ingest.MonthlySpendCapMicros())
	}
	for _, tc := range []struct {
		name string
		kv   []string
		want string
	}{
		{"three rates", []string{"INGEST_LLM_PRICES", "m=1/2/3"}, "INGEST_LLM_PRICES"},
		{"a negative rate", []string{"INGEST_LLM_PRICES", "m=-1/2/3/4"}, "INGEST_LLM_PRICES"},
		{"seven decimals", []string{"INGEST_LLM_PRICES", "m=0.0000001/2/3/4"}, "INGEST_LLM_PRICES"},
		{"a model twice", []string{"INGEST_LLM_PRICES", "m=1/1/1/1,m=2/2/2/2"}, "INGEST_LLM_PRICES"},
		{"claude without its price", []string{"INGEST_EXTRACTOR_PROVIDER", "claude", "INGEST_EXTRACTOR_MODEL", "claude-unpriced",
			"INGEST_ANTHROPIC_API_KEY", "test-key-not-a-real-one"}, "INGEST_EXTRACTOR_MODEL"},
		{"a zero cap", []string{"INGEST_MONTHLY_SPEND_CAP_USD", "0"}, "INGEST_MONTHLY_SPEND_CAP_USD"},
		{"a comma cap", []string{"INGEST_MONTHLY_SPEND_CAP_USD", "12,40"}, "INGEST_MONTHLY_SPEND_CAP_USD"},
	} {
		_, err := config.Load[ingestOnly](ingestEnv(tc.kv...))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to name %s", tc.name, err, tc.want)
		}
	}
}

// TestIngest_SocialSwitchChainAndPoll (BE-221): the social collection is
// off by default, its chain graph_discovery,apify (BE-222), the poll runs at 08:00 and 17:00, posters of
// posts are read in dev and staging only (auto); the chain names known
// providers once each, never the fake one in a prod-like environment; the
// poll cron fires at one minute of the hour.
func TestIngest_SocialSwitchChainAndPoll(t *testing.T) {
	t.Parallel()
	c, err := config.Load[ingestOnly](ingestEnv())
	if err != nil {
		t.Fatal(err)
	}
	if g := c.Ingest; g.SocialEnabled() || strings.Join(g.SocialChain(), ",") != "graph_discovery,apify" ||
		g.SocialPoll != "0 8,17 * * *" || !g.SocialImagesEnabled() {
		t.Fatalf("social defaults = %+v", g)
	}
	c, err = config.Load[ingestOnly](ingestEnv("INGEST_SOCIAL_PROVIDER", " ON ", "INGEST_SOCIAL_INSTAGRAM_CHAIN", " fake ,",
		"INGEST_SOCIAL_POLL", "30 9 * * *"))
	if err != nil {
		t.Fatal(err)
	}
	if g := c.Ingest; !g.SocialEnabled() || strings.Join(g.SocialChain(), ",") != "fake" || g.SocialPoll != "30 9 * * *" {
		t.Fatalf("social on = %+v %v", g, g.SocialChain())
	}
	for env, want := range map[string]bool{"dev": true, "staging": true, "prod": false} {
		c, err := config.Load[ingestOnly](ingestEnv("APP_ENV", env, "LOG_FORMAT", "json"))
		if err != nil {
			t.Fatal(err)
		}
		if c.Ingest.SocialImagesEnabled() != want {
			t.Errorf("%s: social images = %v, want %v", env, c.Ingest.SocialImagesEnabled(), want)
		}
	}
	for _, tc := range []struct {
		name string
		kv   []string
		want string
	}{
		{"unknown switch", []string{"INGEST_SOCIAL_PROVIDER", "yes"}, "INGEST_SOCIAL_PROVIDER"},
		{"unknown provider", []string{"INGEST_SOCIAL_INSTAGRAM_CHAIN", "fake,scraper"}, "INGEST_SOCIAL_INSTAGRAM_CHAIN"},
		{"a provider twice", []string{"INGEST_SOCIAL_INSTAGRAM_CHAIN", "fake,fake"}, "twice"},
		{"fake in staging", []string{"APP_ENV", "staging", "LOG_FORMAT", "json", "INGEST_SOCIAL_INSTAGRAM_CHAIN", "fake"},
			"development provider"},
		{"unknown images switch", []string{"INGEST_SOCIAL_IMAGES", "sometimes"}, "INGEST_SOCIAL_IMAGES"},
		{"every minute", []string{"INGEST_SOCIAL_POLL", "* 8 * * *"}, "INGEST_SOCIAL_POLL"},
		{"every ten minutes", []string{"INGEST_SOCIAL_POLL", "*/10 * * * *"}, "INGEST_SOCIAL_POLL"},
		{"not a cron", []string{"INGEST_SOCIAL_POLL", "twice a day"}, "INGEST_SOCIAL_POLL"},
	} {
		_, err := config.Load[ingestOnly](ingestEnv(tc.kv...))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to name %s", tc.name, err, tc.want)
		}
	}
}

// TestIngest_SocialChainOff (BE-275): off alone empties a platform's chain
// and leaves the others; an empty setting is the default, not off; off beside
// a provider is an error that names the key.
func TestIngest_SocialChainOff(t *testing.T) {
	t.Parallel()
	for _, p := range []struct {
		key, def string
		chain    func(config.Ingest) []string
	}{
		{"INGEST_SOCIAL_INSTAGRAM_CHAIN", "graph_discovery,apify", config.Ingest.SocialChain},
		{"INGEST_SOCIAL_X_CHAIN", "xapi", config.Ingest.XChain},
		{"INGEST_SOCIAL_FACEBOOK_CHAIN", "apify", config.Ingest.FacebookChain},
	} {
		for v, want := range map[string]string{"off": "", " OFF ": "", "": p.def} {
			c, err := config.Load[ingestOnly](ingestEnv(p.key, v))
			if err != nil {
				t.Fatalf("%s=%q: %v", p.key, v, err)
			}
			if got := strings.Join(p.chain(c.Ingest), ","); got != want {
				t.Errorf("%s=%q: chain %q, want %q", p.key, v, got, want)
			}
			if all := len(c.Ingest.SocialChain()) + len(c.Ingest.XChain()) + len(c.Ingest.FacebookChain()); want == "" &&
				all != 4-len(strings.Split(p.def, ",")) {
				t.Errorf("%s=%q changed another platform's chain", p.key, v)
			}
		}
		for _, v := range []string{"off," + p.def, p.def + ",off"} {
			if _, err := config.Load[ingestOnly](ingestEnv(p.key, v)); err == nil || !strings.Contains(err.Error(), p.key+": off") {
				t.Errorf("%s=%q: err = %v, want it to refuse off in a chain", p.key, v, err)
			}
		}
	}
}

// TestIngest_SocialProviderSettings (BE-222): Apify's actor, price per
// 1,000 results and run timeout have defaults (the published Free plan
// price, the post scraper, 5m); the price is parsed without a float; the
// tokens are secrets; Business Discovery's account and Graph version are
// checked; a bad value names its key.
func TestIngest_SocialProviderSettings(t *testing.T) {
	t.Parallel()
	c, err := config.Load[ingestOnly](ingestEnv())
	if err != nil {
		t.Fatal(err)
	}
	g := c.Ingest
	if g.ApifyActor != "apify~instagram-post-scraper" || g.SocialPrices().ApifyInstagram != 2_700_000 ||
		g.ApifyTimeout != 5*time.Minute || !g.ApifyToken.IsZero() || g.MetaIGUserID != "" || g.MetaGraphVersion != "v24.0" {
		t.Fatalf("defaults = %+v", g)
	}
	c, err = config.Load[ingestOnly](ingestEnv("INGEST_APIFY_TOKEN", "test-token-not-a-real-one",
		"INGEST_APIFY_USD_PER_1000_POSTS", "2.30", "INGEST_APIFY_ACTOR", "apify/instagram-post-scraper",
		"INGEST_META_IG_USER_ID", "17841400000000000", "INGEST_META_ACCESS_TOKEN", "test-meta-token"))
	if err != nil {
		t.Fatal(err)
	}
	if g := c.Ingest; g.SocialPrices().ApifyInstagram != 2_300_000 || g.ApifyToken.Reveal() != "test-token-not-a-real-one" ||
		strings.Contains(fmt.Sprintf("%v", g), "test-token-not-a-real-one") || g.MetaIGUserID != "17841400000000000" {
		t.Fatalf("set = %+v", g)
	}
	for _, tc := range []struct {
		name string
		kv   []string
		want string
	}{
		{"no price", []string{"INGEST_APIFY_USD_PER_1000_POSTS", "0"}, "INGEST_APIFY_USD_PER_1000_POSTS"},
		{"a comma price", []string{"INGEST_APIFY_USD_PER_1000_POSTS", "2,70"}, "INGEST_APIFY_USD_PER_1000_POSTS"},
		{"a bad actor", []string{"INGEST_APIFY_ACTOR", "instagram scraper"}, "INGEST_APIFY_ACTOR"},
		{"a short timeout", []string{"INGEST_APIFY_TIMEOUT", "10s"}, "INGEST_APIFY_TIMEOUT"},
		{"a long timeout", []string{"INGEST_APIFY_TIMEOUT", "1h"}, "INGEST_APIFY_TIMEOUT"},
		{"a named user", []string{"INGEST_META_IG_USER_ID", "ornek_kulup"}, "INGEST_META_IG_USER_ID"},
		{"a bad version", []string{"INGEST_META_GRAPH_VERSION", "latest"}, "INGEST_META_GRAPH_VERSION"},
		{"an unknown provider", []string{"INGEST_SOCIAL_INSTAGRAM_CHAIN", "graph_discovery,scraper"}, "INGEST_SOCIAL_INSTAGRAM_CHAIN"},
		{"an unknown video provider", []string{"INGEST_YOUTUBE_PROVIDER", "rss"}, "INGEST_YOUTUBE_PROVIDER"},
		{"no quota", []string{"INGEST_YOUTUBE_DAILY_QUOTA", "0"}, "INGEST_YOUTUBE_DAILY_QUOTA"},
	} {
		_, err := config.Load[ingestOnly](ingestEnv(tc.kv...))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to name %s", tc.name, err, tc.want)
		}
	}
}

// TestIngest_XAndFacebookSettings (BE-224): X is read through the official API
// alone by default, twitterapi.io is off whatever the chain says until its own
// switch, Facebook's posts and events through Apify; the tokens are secrets; the
// prices are the published ones, without a float; a platform's chain takes its
// own providers only and a bad value names its key.
func TestIngest_XAndFacebookSettings(t *testing.T) {
	t.Parallel()
	c, err := config.Load[ingestOnly](ingestEnv())
	if err != nil {
		t.Fatal(err)
	}
	g := c.Ingest
	if strings.Join(g.XChain(), ",") != "xapi" || strings.Join(g.FacebookChain(), ",") != "apify" ||
		g.SocialFacebookEvents != "apify" || g.TwitterAPIIOEnabled || !g.XBearerToken.IsZero() || !g.TwitterAPIIOKey.IsZero() {
		t.Fatalf("defaults = %+v", g)
	}
	if want := (config.SocialPrices{ApifyInstagram: 2_700_000, ApifyFacebookPosts: 7_000_000, ApifyFacebookEvents: 13_000_000,
		XPosts: 5_000_000, XUsers: 10_000_000, TwitterAPIIOPosts: 150_000, TwitterAPIIOUsers: 180_000}); g.SocialPrices() != want {
		t.Fatalf("prices = %+v, want %+v", g.SocialPrices(), want)
	}
	c, err = config.Load[ingestOnly](ingestEnv("INGEST_SOCIAL_X_CHAIN", "xapi, twitterapiio", "INGEST_X_BEARER_TOKEN",
		"test-token-not-a-real-one", "INGEST_SOCIAL_FACEBOOK_CHAIN", "graph_ppca,apify", "INGEST_SOCIAL_FACEBOOK_EVENTS_PROVIDER", "off"))
	if err != nil {
		t.Fatal(err)
	}
	if g := c.Ingest; strings.Join(g.XChain(), ",") != "xapi,twitterapiio" || strings.Join(g.FacebookChain(), ",") != "graph_ppca,apify" ||
		g.SocialFacebookEvents != "off" || strings.Contains(fmt.Sprintf("%v", g), "test-token-not-a-real-one") {
		t.Fatalf("set = %+v", g)
	}
	for _, tc := range [][]string{
		{"INGEST_SOCIAL_X_CHAIN", "apify"}, {"INGEST_SOCIAL_FACEBOOK_CHAIN", "xapi"},
		{"INGEST_SOCIAL_INSTAGRAM_CHAIN", "xapi"}, {"INGEST_SOCIAL_FACEBOOK_EVENTS_PROVIDER", "graph_ppca"},
		{"INGEST_SOCIAL_FACEBOOK_EVENTS_PROVIDER", "fake", "APP_ENV", "staging", "LOG_FORMAT", "json"},
		{"INGEST_SOCIAL_X_CHAIN", "fake", "APP_ENV", "staging", "LOG_FORMAT", "json"},
		{"INGEST_X_USD_PER_1000_POSTS", "0"}, {"INGEST_X_USD_PER_1000_USERS", "on"},
		{"INGEST_TWITTERAPIIO_USD_PER_1000_POSTS", "0.15$"}, {"INGEST_APIFY_FACEBOOK_EVENTS_USD_PER_1000", "-1"},
		{"INGEST_APIFY_FACEBOOK_POSTS_ACTOR", "facebook posts"},
	} {
		if _, err := config.Load[ingestOnly](ingestEnv(tc...)); err == nil || !strings.Contains(err.Error(), tc[0]) {
			t.Errorf("%v: err = %v, want it to name the key", tc, err)
		}
	}
}

// TestIngest_YouTubeSettings (BE-262): the Data API is the default provider,
// without a key and with the free daily quota; the key is a secret; fake is
// refused in a prod-like environment.
func TestIngest_YouTubeSettings(t *testing.T) {
	t.Parallel()
	c, err := config.Load[ingestOnly](ingestEnv())
	if err != nil {
		t.Fatal(err)
	}
	if g := c.Ingest; g.YouTubeProvider != config.YouTubeProviderDataAPI || !g.YouTubeAPIKey.IsZero() ||
		g.YouTubeDailyQuota != 10000 {
		t.Fatalf("defaults = %+v", g)
	}
	c, err = config.Load[ingestOnly](ingestEnv("INGEST_YOUTUBE_PROVIDER", " Data_API ", "INGEST_YOUTUBE_API_KEY",
		"test-video-key", "INGEST_YOUTUBE_DAILY_QUOTA", "9000"))
	if err != nil {
		t.Fatal(err)
	}
	if g := c.Ingest; g.YouTubeProvider != "data_api" || g.YouTubeAPIKey.Reveal() != "test-video-key" ||
		g.YouTubeDailyQuota != 9000 || strings.Contains(fmt.Sprintf("%v", g), "test-video-key") {
		t.Fatalf("set = %+v", g)
	}
	_, err = config.Load[ingestOnly](ingestEnv("APP_ENV", "staging", "LOG_FORMAT", "json", "INGEST_YOUTUBE_PROVIDER", "fake"))
	if err == nil || !strings.Contains(err.Error(), "INGEST_YOUTUBE_PROVIDER") {
		t.Fatalf("fake in staging: %v", err)
	}
}

// TestIngest_InstagramConnectionSettings (BE-226): the clubs' Instagram
// connection is off until the app's ID and secret and the web's two pages are
// set, and says which are missing; the secret does not print; the page the
// account's owner comes back to is one absolute address, https where it counts,
// without a query, a wildcard or credentials; fake is refused in a prod-like
// environment.
func TestIngest_InstagramConnectionSettings(t *testing.T) {
	t.Parallel()
	c, err := config.Load[ingestOnly](ingestEnv())
	if err != nil {
		t.Fatal(err)
	}
	if g := c.Ingest; g.InstagramProvider != config.InstagramProviderMeta || len(g.InstagramMissing()) != 4 {
		t.Fatalf("defaults: provider %q, missing %v", g.InstagramProvider, g.InstagramMissing())
	}
	set := []string{"INGEST_INSTAGRAM_APP_ID", " 990000000000001 ", "INGEST_INSTAGRAM_APP_SECRET", "test-app-key",
		"INGEST_INSTAGRAM_REDIRECT_URL", "https://koro.example/kulup/instagram", "INGEST_INSTAGRAM_DELETION_URL",
		"https://koro.example/instagram-veri-silme"}
	staging := append([]string{"APP_ENV", "staging", "LOG_FORMAT", "json"}, set...)
	c, err = config.Load[ingestOnly](ingestEnv(staging...))
	if err != nil {
		t.Fatal(err)
	}
	if g := c.Ingest; len(g.InstagramMissing()) != 0 || g.InstagramAppID != "990000000000001" ||
		g.InstagramAppSecret.Reveal() != "test-app-key" || strings.Contains(fmt.Sprintf("%v", g), "test-app-key") {
		t.Fatalf("set = %+v", g)
	}
	const back = "INGEST_INSTAGRAM_REDIRECT_URL"
	for _, tc := range [][]string{
		{"INGEST_INSTAGRAM_PROVIDER", "graph"}, {"INGEST_INSTAGRAM_PROVIDER", "fake"}, {"INGEST_INSTAGRAM_APP_ID", "koro"},
		{back, "http://koro.example/kulup"}, {back, "/kulup"}, {back, "https://koro.example/x?next=//evil.example"},
		{back, "https://koro.example/x#y"}, {back, "https://a:b@koro.example/x"}, {back, "https://*.koro.example/x"},
		{back, "javascript:alert(1)"}, {"INGEST_INSTAGRAM_DELETION_URL", "https://koro.example/x?code=1"},
	} {
		if _, err := config.Load[ingestOnly](ingestEnv(append(staging[:len(staging):len(staging)], tc...)...)); err == nil ||
			!strings.Contains(err.Error(), tc[0]) {
			t.Errorf("%v: err = %v, want it to name the key", tc, err)
		}
	}
}
