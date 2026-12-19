package config

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Ingest configures the ingest module (internal/ingest; BE-210): the
// collection of clubs and events from official pages. Only tickets of the
// ingest module edit this file and the "# --- ingest ---" block of
// .env.example (BE-001 R7).
type Ingest struct {
	// ExtractorProvider selects the ingest.Extractor adapter
	// (INGEST_EXTRACTOR_PROVIDER, BE-113): "claude" (Claude Messages API
	// with structured output; the default) or "fake" (date patterns, no
	// model; development: what it finds is never published). claude
	// without INGEST_ANTHROPIC_API_KEY is no extractor at all (BE-216, fail
	// closed; logged at start): the club lists and the events pages are
	// still fetched, but only a page that states its events field by field
	// (iCalendar, JSON-LD, a known list or detail page; BE-217) yields any;
	// another page's run ends extract_error/extractor_off and the quick
	// import answers 503. There is no fallback to fake.
	ExtractorProvider string `env:"INGEST_EXTRACTOR_PROVIDER" envDefault:"claude"`
	// AnthropicAPIKey is the API key of the claude extractor (a Docker
	// secret: INGEST_ANTHROPIC_API_KEY_FILE).
	AnthropicAPIKey Secret `env:"INGEST_ANTHROPIC_API_KEY"`
	// ExtractorModel is the model of the claude extractor.
	ExtractorModel string `env:"INGEST_EXTRACTOR_MODEL" envDefault:"claude-haiku-5-5"`
	// ExtractorMaxTokens bounds one answer.
	ExtractorMaxTokens int `env:"INGEST_EXTRACTOR_MAX_TOKENS" envDefault:"8000"`
	// ExtractorTimeout bounds one extraction call.
	ExtractorTimeout time.Duration `env:"INGEST_EXTRACTOR_TIMEOUT" envDefault:"90s"`

	// FetchEnabled is the global switch of ingest.fetch_due (off: nothing
	// is fetched, the sources keep their state).
	FetchEnabled bool `env:"INGEST_FETCH_ENABLED" envDefault:"true"`
	// LinktreeEnabled lets the discovery read a club's Linktree page once for
	// the accounts it links (INGEST_LINKTREE_ENABLED; BE-223, R-006 K-8). Off by
	// default (BE-273, Q-122): Linktree's robots.txt refuses every robot and
	// KoroBot's public page says that it obeys robots.txt. Off, a Linktree page
	// is kept as a paused source (robots) and nothing is requested of it.
	LinktreeEnabled bool `env:"INGEST_LINKTREE_ENABLED" envDefault:"false"`
	// SourceDefault is the state of a new source: "auto" (enabled in dev
	// and staging, disabled in prod until the lawyer's review), "enabled"
	// or "disabled".
	SourceDefault string `env:"INGEST_SOURCE_DEFAULT" envDefault:"auto"`
	// BotInfoURL is the page that explains the crawler (and how to opt
	// out), named in the User-Agent "KoroBot/1.0 (+<url>)". https only.
	BotInfoURL string `env:"INGEST_BOT_INFO_URL"`
	// ListInterval and EventsInterval are the default periods of a new
	// club list and events source (1h–720h).
	ListInterval   time.Duration `env:"INGEST_LIST_INTERVAL" envDefault:"24h"`
	EventsInterval time.Duration `env:"INGEST_EVENTS_INTERVAL" envDefault:"6h"`
	// HostGap is the least time between two fetches of a host (≥ 10s; the
	// host's Crawl-delay wins when longer).
	HostGap time.Duration `env:"INGEST_HOST_GAP" envDefault:"10s"`
	// FetchTimeout bounds one fetch; MaxBytes one body.
	FetchTimeout time.Duration `env:"INGEST_FETCH_TIMEOUT" envDefault:"20s"`
	MaxBytes     int64         `env:"INGEST_MAX_BYTES" envDefault:"2097152"`
	// FailLimit failures in a row pause a source (paused_reason failures).
	FailLimit int `env:"INGEST_FAIL_LIMIT" envDefault:"5"`
	// ZeroYieldAlarm empty successful runs in a row raise the alarm.
	ZeroYieldAlarm int `env:"INGEST_ZERO_YIELD_ALARM" envDefault:"3"`
	// MaxTextChars bounds the masked text sent per extraction.
	MaxTextChars int `env:"INGEST_MAX_TEXT_CHARS" envDefault:"30000"`
	// MinConfidence drops the candidates the extractor is less sure of.
	MinConfidence float64 `env:"INGEST_MIN_CONFIDENCE" envDefault:"0.6"`
	// PublishConfidence: a valid candidate at least this sure is public at
	// once; one between MinConfidence and it waits for a platform admin
	// (pending_review). Q-82, R-006 K-6: high confidence goes straight out.
	PublishConfidence float64 `env:"INGEST_PUBLISH_CONFIDENCE" envDefault:"0.75"`
	// EventRetention is the default of the imported_event policy (the
	// policy row wins, hooks.retention).
	EventRetention time.Duration `env:"INGEST_EVENT_RETENTION" envDefault:"168h"`

	// QuickImportImages decides whether the quick import (BE-211) sends a
	// club's posters to the extractor: "auto" (dev and staging on, prod off
	// until the lawyer's review: a poster cannot be masked, so its faces
	// and names would leave the country), "enabled" or "disabled". The
	// post text is always read, masked.
	QuickImportImages string `env:"INGEST_QUICK_IMPORT_IMAGES" envDefault:"auto"`
	// QuickImportOrgHourly and QuickImportOrgDaily bound one club's quick
	// imports; QuickImportDailyBudget the whole platform's (the language
	// model's cost; each call is one unit).
	QuickImportOrgHourly   int `env:"INGEST_QUICK_IMPORT_ORG_HOURLY" envDefault:"20"`
	QuickImportOrgDaily    int `env:"INGEST_QUICK_IMPORT_ORG_DAILY" envDefault:"60"`
	QuickImportDailyBudget int `env:"INGEST_QUICK_IMPORT_DAILY_BUDGET" envDefault:"1000"`

	// LLMPrices is the language model price table of the usage ledger
	// (INGEST_LLM_PRICES; BE-231): comma separated
	// "<model>=<input>/<output>/<cache write>/<cache read>" in USD per
	// million tokens (the provider's published prices; up to six decimals).
	// The claude extractor's model must have a row once a key is set
	// (without one nothing is called, BE-216). The defaults are the
	// Claude API prices of 2026-12 (Haiku 5.5 up to a 100K-token prompt;
	// the extractor's prompts stay far below: INGEST_MAX_TEXT_CHARS).
	LLMPrices string `env:"INGEST_LLM_PRICES" envDefault:"claude-haiku-5-5=0.10/0.50/0.125/0.01,claude-sonnet-5-5=2/10/2.50/0.10,claude-opus-5-5=4/20/5/0.20"`
	// MonthlySpendCapUSD is the month's spend cap of the collection in USD
	// (INGEST_MONTHLY_SPEND_CAP_USD, Q-76: 50), shown against the month's
	// spend on the admin's summary.
	MonthlySpendCapUSD string `env:"INGEST_MONTHLY_SPEND_CAP_USD" envDefault:"50"`

	// SocialProvider is the switch of the social collection
	// (INGEST_SOCIAL_PROVIDER; BE-221, R-006 §4.3): "off" (the default) or
	// "on". On, ingest.social_poll reads the clubs' social accounts through
	// each platform's chain, and only with a publishing extractor: with the
	// fake one or none (claude without a key) it is forced off (said at
	// start; saha testi B-03). INGEST_MONTHLY_SPEND_CAP_USD stops it, and
	// the pipeline's extraction, when the month's spend reaches it.
	SocialProvider string `env:"INGEST_SOCIAL_PROVIDER" envDefault:"off"`
	// SocialInstagramChain lists the providers tried in order for an
	// Instagram account (INGEST_SOCIAL_INSTAGRAM_CHAIN, comma separated;
	// SocialProviders). "off" alone: Instagram is not read; empty is the
	// default, not off (every chain; BE-275). The default is Business
	// Discovery first (free, professional accounts only), Apify for the
	// rest (BE-222); a provider without its settings is left out of the
	// chain at start (said in the log). fake is a development provider
	// (never in staging or prod).
	SocialInstagramChain string `env:"INGEST_SOCIAL_INSTAGRAM_CHAIN" envDefault:"graph_discovery,apify"`
	// SocialXChain lists the providers tried in order for an X account
	// (INGEST_SOCIAL_X_CHAIN; XProviders; BE-224): xapi, the official API
	// (pay per use), the default; twitterapiio, its third-party backup, also
	// needs TwitterAPIIOEnabled. "off" alone: X is not read.
	SocialXChain string `env:"INGEST_SOCIAL_X_CHAIN" envDefault:"xapi"`
	// SocialFacebookChain lists the providers tried in order for a Facebook
	// page's posts (INGEST_SOCIAL_FACEBOOK_CHAIN; FacebookProviders; BE-224):
	// apify, the default. graph_ppca (Meta's Page Public Content Access) is a
	// name without an adapter until Meta approves Koro's app: left out of the
	// chain (said at start). "off" alone: the posts are not read.
	SocialFacebookChain string `env:"INGEST_SOCIAL_FACEBOOK_CHAIN" envDefault:"apify"`
	// SocialFacebookEvents selects what reads the events a Facebook page hosts
	// (INGEST_SOCIAL_FACEBOOK_EVENTS_PROVIDER; FacebookEventProviders;
	// BE-224): apify (the default), off, or fake (development). Only sources of
	// adapter facebook_events are read by it.
	SocialFacebookEvents string `env:"INGEST_SOCIAL_FACEBOOK_EVENTS_PROVIDER" envDefault:"apify"`
	// SocialPoll is the cron of ingest.social_poll (Europe/Istanbul; R-006
	// K-10: twice a day). Its runs must be at least an hour apart.
	SocialPoll string `env:"INGEST_SOCIAL_POLL" envDefault:"0 8,17 * * *"`
	// SocialImages decides whether a social post's images go to the
	// extractor when its caption gives no date (INGEST_SOCIAL_IMAGES; R-006
	// K-5, the quick import's rule Q-70): "auto" (dev and staging on, prod
	// off until the lawyer's review), "enabled" or "disabled".
	SocialImages string `env:"INGEST_SOCIAL_IMAGES" envDefault:"auto"`

	// ApifyToken is the Apify API token of the apify provider (BE-222; a
	// Docker secret: INGEST_APIFY_TOKEN_FILE). Empty: apify is left out of
	// the chain.
	ApifyToken Secret `env:"INGEST_APIFY_TOKEN"`
	// ApifyActor is the scraper run for Instagram accounts
	// (INGEST_APIFY_ACTOR): "<owner>~<name>" (or "<owner>/<name>") or an
	// actor ID. Its input is {username, resultsLimit, onlyPostsNewerThan}.
	ApifyActor string `env:"INGEST_APIFY_ACTOR" envDefault:"apify~instagram-post-scraper"`
	// ApifyUSDPer1000Posts is what 1,000 results of the actor cost
	// (INGEST_APIFY_USD_PER_1000_POSTS; the plan's published price: Free
	// $2.70, Starter $2.30 in 2026-11): every result of a run is written
	// to the usage ledger at this price.
	ApifyUSDPer1000Posts string `env:"INGEST_APIFY_USD_PER_1000_POSTS" envDefault:"2.70"`
	// ApifyTimeout bounds one run, start to dataset; a run past it is
	// aborted (INGEST_APIFY_TIMEOUT, 1m–40m: ingest.social_poll has 45m).
	ApifyTimeout time.Duration `env:"INGEST_APIFY_TIMEOUT" envDefault:"5m"`
	// The Facebook scrapers, run with the same token and timeout (BE-224):
	// their actors and what 1,000 results cost (the Free plan's published
	// prices in 2026-12: posts $5 and $2 more for the date filter, which is
	// always used; events $13).
	ApifyFacebookPostsActor  string `env:"INGEST_APIFY_FACEBOOK_POSTS_ACTOR" envDefault:"apify~facebook-posts-scraper"`
	ApifyFacebookPostsUSD    string `env:"INGEST_APIFY_FACEBOOK_POSTS_USD_PER_1000" envDefault:"7"`
	ApifyFacebookEventsActor string `env:"INGEST_APIFY_FACEBOOK_EVENTS_ACTOR" envDefault:"apify~facebook-events-scraper"`
	ApifyFacebookEventsUSD   string `env:"INGEST_APIFY_FACEBOOK_EVENTS_USD_PER_1000" envDefault:"13"`

	// XBearerToken is the app-only token of Koro's X developer app (BE-224; a
	// Docker secret: INGEST_X_BEARER_TOKEN_FILE). Empty: xapi is left out of
	// the chain.
	XBearerToken Secret `env:"INGEST_X_BEARER_TOKEN"`
	// XUSDPer1000Posts and XUSDPer1000Users are the API's published prices per
	// 1,000 posts and users read ($5 and $10 in 2026-12): every one it answers
	// with is written to the usage ledger at them.
	XUSDPer1000Posts string `env:"INGEST_X_USD_PER_1000_POSTS" envDefault:"5"`
	XUSDPer1000Users string `env:"INGEST_X_USD_PER_1000_USERS" envDefault:"10"`
	// TwitterAPIIOEnabled allows the twitterapiio provider
	// (INGEST_TWITTERAPIIO_ENABLED; BE-224): not an official API, against X's
	// terms, so naming it in INGEST_SOCIAL_X_CHAIN is not enough. Off (the
	// default), it is left out of the chain, key or not.
	TwitterAPIIOEnabled bool `env:"INGEST_TWITTERAPIIO_ENABLED" envDefault:"false"`
	// TwitterAPIIOKey is its API key (INGEST_TWITTERAPIIO_API_KEY_FILE); the
	// prices are the published ones ($0.15 and $0.18 in 2026-12).
	TwitterAPIIOKey             Secret `env:"INGEST_TWITTERAPIIO_API_KEY"`
	TwitterAPIIOUSDPer1000Posts string `env:"INGEST_TWITTERAPIIO_USD_PER_1000_POSTS" envDefault:"0.15"`
	TwitterAPIIOUSDPer1000Users string `env:"INGEST_TWITTERAPIIO_USD_PER_1000_USERS" envDefault:"0.18"`

	// MetaIGUserID is Koro's own Instagram professional account that asks
	// Business Discovery (INGEST_META_IG_USER_ID); MetaAccessToken its
	// user token (INGEST_META_ACCESS_TOKEN_FILE). Either empty:
	// graph_discovery is left out of the chain.
	MetaIGUserID    string `env:"INGEST_META_IG_USER_ID"`
	MetaAccessToken Secret `env:"INGEST_META_ACCESS_TOKEN"`
	// MetaGraphVersion is the Graph API version (INGEST_META_GRAPH_VERSION).
	MetaGraphVersion string `env:"INGEST_META_GRAPH_VERSION" envDefault:"v24.0"`

	// YouTubeProvider selects the ingest.VideoFeed that reads the YouTube
	// channels (INGEST_YOUTUBE_PROVIDER; BE-262, Q-112): "data_api" (the
	// YouTube Data API v3; the default) or "fake" (development; never in
	// staging or prod). data_api without INGEST_YOUTUBE_API_KEY is no feed
	// at all (said at start): a channel's source is fetched as a feed and
	// pauses on robots.txt (run error youtube_api_off), as before.
	YouTubeProvider string `env:"INGEST_YOUTUBE_PROVIDER" envDefault:"data_api"`
	// YouTubeAPIKey is the Data API key of a Google Cloud project (a Docker
	// secret: INGEST_YOUTUBE_API_KEY_FILE).
	YouTubeAPIKey Secret `env:"INGEST_YOUTUBE_API_KEY"`
	// YouTubeDailyQuota is the units the channel reads may spend a day
	// (INGEST_YOUTUBE_DAILY_QUOTA, 1–1,000,000; the API's free quota is
	// 10,000 a day, reset at midnight Pacific time). A read costs at most 2.
	YouTubeDailyQuota int `env:"INGEST_YOUTUBE_DAILY_QUOTA" envDefault:"10000"`

	// InstagramProvider selects the ingest.InstagramLogin by which the clubs
	// connect their own Instagram accounts (INGEST_INSTAGRAM_PROVIDER; BE-226,
	// Q-72): "meta" (Instagram API with Instagram Login; the default) or "fake"
	// (development: no Meta app, the consent page is skipped; never in staging
	// or prod). meta without all of the settings below connects nothing (said at
	// start; the operations answer 503 ingest.instagram_off).
	InstagramProvider string `env:"INGEST_INSTAGRAM_PROVIDER" envDefault:"meta"`
	// InstagramAppID and InstagramAppSecret are the Instagram app ID and secret
	// of the app's "API setup with Instagram login" (the secret a Docker secret:
	// INGEST_INSTAGRAM_APP_SECRET_FILE). An app of its own: closing it must not
	// close Business Discovery's (R-006 R-2).
	InstagramAppID     string `env:"INGEST_INSTAGRAM_APP_ID"`
	InstagramAppSecret Secret `env:"INGEST_INSTAGRAM_APP_SECRET"`
	// InstagramRedirectURL is the one page of the web the account's owner comes
	// back to (INGEST_INSTAGRAM_REDIRECT_URL; https in staging and prod, no
	// query). The same address must stand in Meta's App Dashboard; no request can
	// change it.
	InstagramRedirectURL string `env:"INGEST_INSTAGRAM_REDIRECT_URL"`
	// InstagramDeletionURL is the web page that explains a data deletion request
	// (INGEST_INSTAGRAM_DELETION_URL); Meta shows it to the account's owner with a
	// confirmation code.
	InstagramDeletionURL string `env:"INGEST_INSTAGRAM_DELETION_URL"`

	// socialChain, xChain and facebookChain are SocialInstagramChain,
	// SocialXChain and SocialFacebookChain parsed; socialImagesOn SocialImages
	// resolved for APP_ENV.
	socialChain, xChain, facebookChain []string
	socialImagesOn                     bool

	// prices is LLMPrices parsed by validate; capMicros MonthlySpendCapUSD;
	// social the social providers' prices per 1,000 results (a pointer: the
	// configuration's walk visits the fields that are structs).
	prices    map[string]LLMPrice
	capMicros int64
	social    *SocialPrices

	// defaultOn is SourceDefault resolved for APP_ENV by validate.
	defaultOn bool
	// imagesOn is QuickImportImages resolved for APP_ENV by validate.
	imagesOn bool
}

// Extractor names (INGEST_EXTRACTOR_PROVIDER).
const (
	ExtractorFake   = "fake"
	ExtractorClaude = "claude"
)

// ExtractorProviders lists the accepted INGEST_EXTRACTOR_PROVIDER values;
// cmd/koro has one constructor per name (wire_ingest.go).
func ExtractorProviders() []string { return []string{ExtractorFake, ExtractorClaude} }

// SocialPrices are the social providers' prices per 1,000 results in
// micro-USD.
type SocialPrices struct {
	ApifyInstagram, ApifyFacebookPosts, ApifyFacebookEvents int64
	XPosts, XUsers                                          int64
	TwitterAPIIOPosts, TwitterAPIIOUsers                    int64
}

// SocialPrices returns the prices validate parsed. The zero value (no
// configuration) has none: no paid provider is built.
func (g Ingest) SocialPrices() SocialPrices {
	if g.social == nil {
		return SocialPrices{}
	}
	return *g.social
}

// Social provider names (INGEST_SOCIAL_<PLATFORM>_CHAIN; BE-221, BE-222,
// BE-224).
const (
	SocialProviderFake           = "fake"
	SocialProviderGraphDiscovery = "graph_discovery"
	SocialProviderApify          = "apify"
	SocialProviderXAPI           = "xapi"
	SocialProviderTwitterAPIIO   = "twitterapiio"
	SocialProviderGraphPPCA      = "graph_ppca"
	// SocialProviderOff turns a platform off: alone in a chain (BE-275), or
	// in INGEST_SOCIAL_FACEBOOK_EVENTS_PROVIDER. It has no constructor.
	SocialProviderOff = "off"
)

// SocialProviders lists the accepted names of INGEST_SOCIAL_INSTAGRAM_CHAIN;
// cmd/koro has one constructor per name (wire_ingest.go socialFeeds).
func SocialProviders() []string {
	return []string{SocialProviderFake, SocialProviderGraphDiscovery, SocialProviderApify}
}

// XProviders lists the accepted names of INGEST_SOCIAL_X_CHAIN (xFeeds).
func XProviders() []string {
	return []string{SocialProviderFake, SocialProviderXAPI, SocialProviderTwitterAPIIO}
}

// FacebookProviders lists the accepted names of INGEST_SOCIAL_FACEBOOK_CHAIN
// (facebookFeeds).
func FacebookProviders() []string {
	return []string{SocialProviderFake, SocialProviderApify, SocialProviderGraphPPCA}
}

// FacebookEventProviders lists the accepted values of
// INGEST_SOCIAL_FACEBOOK_EVENTS_PROVIDER (facebookEventFeeds).
func FacebookEventProviders() []string {
	return []string{SocialProviderFake, SocialProviderApify, SocialProviderOff}
}

// YouTube provider names (INGEST_YOUTUBE_PROVIDER; BE-262).
const (
	YouTubeProviderDataAPI = "data_api"
	YouTubeProviderFake    = "fake"
)

// YouTubeProviders lists the accepted INGEST_YOUTUBE_PROVIDER values;
// cmd/koro has one constructor per name (wire_ingest.go videoFeeds).
func YouTubeProviders() []string { return []string{YouTubeProviderDataAPI, YouTubeProviderFake} }

// Instagram connection provider names (INGEST_INSTAGRAM_PROVIDER; BE-226).
const (
	InstagramProviderMeta = "meta"
	InstagramProviderFake = "fake"
)

// InstagramProviders lists the accepted INGEST_INSTAGRAM_PROVIDER values;
// cmd/koro has one constructor per name (wire_ingest.go instagramLogins).
func InstagramProviders() []string { return []string{InstagramProviderMeta, InstagramProviderFake} }

// InstagramMissing lists the settings of the provider meta that are not set
// (none: accounts can be connected).
func (g Ingest) InstagramMissing() []string {
	var out []string
	for _, s := range []struct {
		key   string
		unset bool
	}{
		{"INGEST_INSTAGRAM_APP_ID", g.InstagramAppID == ""}, {"INGEST_INSTAGRAM_APP_SECRET", g.InstagramAppSecret.IsZero()},
		{"INGEST_INSTAGRAM_REDIRECT_URL", g.InstagramRedirectURL == ""},
		{"INGEST_INSTAGRAM_DELETION_URL", g.InstagramDeletionURL == ""},
	} {
		if s.unset {
			out = append(out, s.key)
		}
	}
	return out
}

// metaIGUserIDRe is an Instagram user id (and an app's); graphVersionRe a
// Graph API version.
var (
	metaIGUserIDRe = regexp.MustCompile(`^[0-9]{5,32}$`)
	graphVersionRe = regexp.MustCompile(`^v[0-9]{1,3}\.[0-9]{1,2}$`)
	apifyActorRe   = regexp.MustCompile(`^[A-Za-z0-9]{17}$|^[a-z0-9._-]{1,64}[~/][a-z0-9._-]{1,64}$`)
)

// SocialEnabled is INGEST_SOCIAL_PROVIDER=on.
func (g Ingest) SocialEnabled() bool { return g.SocialProvider == "on" }

// SocialChain is INGEST_SOCIAL_INSTAGRAM_CHAIN parsed (a copy; none: off).
func (g Ingest) SocialChain() []string { return append([]string(nil), g.socialChain...) }

// XChain is INGEST_SOCIAL_X_CHAIN parsed (a copy; none: off).
func (g Ingest) XChain() []string { return append([]string(nil), g.xChain...) }

// FacebookChain is INGEST_SOCIAL_FACEBOOK_CHAIN parsed (a copy; none: off).
func (g Ingest) FacebookChain() []string { return append([]string(nil), g.facebookChain...) }

// SocialImagesEnabled is INGEST_SOCIAL_IMAGES resolved for APP_ENV. The
// zero value (no configuration) is false.
func (g Ingest) SocialImagesEnabled() bool { return g.socialImagesOn }

// parseSocialChain reads a comma separated chain: names of known, each once,
// none of development in a prod-like environment; or off alone, no provider.
// An empty setting never gets here: it is the default (envDefault).
func parseSocialChain(c Common, key, s string, known []string) ([]string, error) {
	if strings.EqualFold(strings.TrimSpace(s), SocialProviderOff) {
		return nil, nil
	}
	var out []string
	for _, n := range strings.Split(s, ",") {
		n = strings.ToLower(strings.TrimSpace(n))
		switch {
		case n == "":
			continue
		case n == SocialProviderOff:
			return nil, fmt.Errorf("%s: off stands alone, not in a chain", key)
		case !slices.Contains(known, n):
			return nil, fmt.Errorf("%s: %q is not %s (or off alone)", key, n, orList(known))
		case slices.Contains(out, n):
			return nil, fmt.Errorf("%s: %s twice", key, n)
		case n == SocialProviderFake && c.ProdLike():
			return nil, fmt.Errorf("%s=%s is a development provider, which is not allowed in %s", key, n, c.Env)
		}
		out = append(out, n)
	}
	return out, nil
}

// SourceDefaultEnabled is INGEST_SOURCE_DEFAULT resolved for APP_ENV: a
// new source starts enabled (auto: dev and staging) or disabled (auto: prod,
// until the lawyer's review). The zero value (no configuration) is false.
func (g Ingest) SourceDefaultEnabled() bool { return g.defaultOn }

// QuickImportImagesEnabled is INGEST_QUICK_IMPORT_IMAGES resolved for
// APP_ENV: the quick import reads posters (auto: dev and staging) or only
// the post text (auto: prod, until the lawyer's review). The zero value
// (no configuration) is false.
func (g Ingest) QuickImportImagesEnabled() bool { return g.imagesOn }

// LLMPrice is a model's prices in micro-USD per million tokens.
type LLMPrice struct {
	Input, Output, CacheWrite, CacheRead int64
}

// LLMPriceTable is INGEST_LLM_PRICES parsed by model (a copy). The zero
// value (no configuration) is empty.
func (g Ingest) LLMPriceTable() map[string]LLMPrice {
	out := make(map[string]LLMPrice, len(g.prices))
	for k, v := range g.prices {
		out[k] = v
	}
	return out
}

// MonthlySpendCapMicros is INGEST_MONTHLY_SPEND_CAP_USD in micro-USD.
func (g Ingest) MonthlySpendCapMicros() int64 { return g.capMicros }

// usdMicros parses a non-negative USD amount with up to six decimals
// ("50", "0.125") into micro-USD, without a float.
func usdMicros(s string) (int64, error) {
	s = strings.TrimSpace(s)
	whole, frac, dot := strings.Cut(s, ".")
	if whole == "" || len(whole) > 9 || !digits(whole) || dot && (frac == "" || len(frac) > 6 || !digits(frac)) {
		return 0, fmt.Errorf("%q is not a USD amount (digits, up to six decimals)", s)
	}
	frac += strings.Repeat("0", 6-len(frac))
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return 0, err
	}
	f, err := strconv.ParseInt(frac, 10, 64)
	if err != nil {
		return 0, err
	}
	return w*1_000_000 + f, nil
}

func digits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// parseLLMPrices parses INGEST_LLM_PRICES.
func parseLLMPrices(s string) (map[string]LLMPrice, error) {
	out := map[string]LLMPrice{}
	for _, entry := range strings.Split(s, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		model, rates, ok := strings.Cut(entry, "=")
		model = strings.TrimSpace(model)
		parts := strings.Split(rates, "/")
		if !ok || model == "" || len(parts) != 4 {
			return nil, fmt.Errorf("%q is not <model>=<input>/<output>/<cache write>/<cache read>", entry)
		}
		var v [4]int64
		for i, p := range parts {
			n, err := usdMicros(p)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", model, err)
			}
			v[i] = n
		}
		if _, dup := out[model]; dup {
			return nil, fmt.Errorf("%s twice", model)
		}
		out[model] = LLMPrice{Input: v[0], Output: v[1], CacheWrite: v[2], CacheRead: v[3]}
	}
	return out, nil
}

// UserAgent is the crawler's User-Agent.
func (g Ingest) UserAgent() string {
	if g.BotInfoURL == "" {
		return "KoroBot/1.0"
	}
	return "KoroBot/1.0 (+" + g.BotInfoURL + ")"
}

func (g *Ingest) validate(c Common) error {
	var errs []error
	if err := checkProvider(c, "INGEST_EXTRACTOR_PROVIDER", &g.ExtractorProvider, ExtractorProviders()); err != nil {
		errs = append(errs, err)
	}
	var err error
	if g.defaultOn, err = autoSwitch(c, "INGEST_SOURCE_DEFAULT", &g.SourceDefault); err != nil {
		errs = append(errs, err)
	}
	if g.imagesOn, err = autoSwitch(c, "INGEST_QUICK_IMPORT_IMAGES", &g.QuickImportImages); err != nil {
		errs = append(errs, err)
	}
	if g.socialImagesOn, err = autoSwitch(c, "INGEST_SOCIAL_IMAGES", &g.SocialImages); err != nil {
		errs = append(errs, err)
	}
	if g.SocialProvider = strings.ToLower(strings.TrimSpace(g.SocialProvider)); g.SocialProvider != "on" &&
		g.SocialProvider != "off" {
		errs = append(errs, fmt.Errorf("INGEST_SOCIAL_PROVIDER must be on or off (got %q)", g.SocialProvider))
	}
	for _, chain := range []struct {
		key, v string
		known  []string
		out    *[]string
	}{
		{"INGEST_SOCIAL_INSTAGRAM_CHAIN", g.SocialInstagramChain, SocialProviders(), &g.socialChain},
		{"INGEST_SOCIAL_X_CHAIN", g.SocialXChain, XProviders(), &g.xChain},
		{"INGEST_SOCIAL_FACEBOOK_CHAIN", g.SocialFacebookChain, FacebookProviders(), &g.facebookChain},
	} {
		if *chain.out, err = parseSocialChain(c, chain.key, chain.v, chain.known); err != nil {
			errs = append(errs, err)
		}
	}
	if f := strings.Fields(g.SocialPoll); len(f) != 5 || f[0] == "*" || strings.Contains(f[0], "/") ||
		strings.Contains(f[0], ",") || strings.Contains(f[0], "-") {
		// One minute of the hour: the poll's Unique (50 min) must stay
		// shorter than its period (queue).
		errs = append(errs, errors.New("INGEST_SOCIAL_POLL must be a five-field cron with one minute (e.g. \"0 8,17 * * *\")"))
	}
	if g.BotInfoURL != "" {
		if u, err := url.Parse(g.BotInfoURL); err != nil || u.Scheme != "https" || u.Host == "" ||
			strings.ContainsAny(g.BotInfoURL, " ()") {
			errs = append(errs, errors.New("INGEST_BOT_INFO_URL must be an https:// URL"))
		}
	}
	if strings.TrimSpace(g.ExtractorModel) == "" {
		errs = append(errs, errors.New("INGEST_EXTRACTOR_MODEL is required"))
	}
	for _, d := range []struct {
		key      string
		v        time.Duration
		min, max time.Duration
	}{
		{"INGEST_LIST_INTERVAL", g.ListInterval, time.Hour, 720 * time.Hour},
		{"INGEST_EVENTS_INTERVAL", g.EventsInterval, time.Hour, 720 * time.Hour},
		{"INGEST_HOST_GAP", g.HostGap, 10 * time.Second, time.Hour},
		{"INGEST_FETCH_TIMEOUT", g.FetchTimeout, time.Second, 2 * time.Minute},
		{"INGEST_EXTRACTOR_TIMEOUT", g.ExtractorTimeout, 5 * time.Second, 10 * time.Minute},
		{"INGEST_EVENT_RETENTION", g.EventRetention, time.Hour, 90 * 24 * time.Hour},
	} {
		if d.v < d.min || d.v > d.max {
			errs = append(errs, fmt.Errorf("%s must be between %s and %s", d.key, d.min, d.max))
		}
	}
	switch {
	case g.MaxBytes < 64<<10 || g.MaxBytes > 20<<20:
		errs = append(errs, errors.New("INGEST_MAX_BYTES must be between 64 KiB and 20 MiB"))
	case g.FailLimit < 1 || g.FailLimit > 100:
		errs = append(errs, errors.New("INGEST_FAIL_LIMIT must be between 1 and 100"))
	case g.ZeroYieldAlarm < 1 || g.ZeroYieldAlarm > 100:
		errs = append(errs, errors.New("INGEST_ZERO_YIELD_ALARM must be between 1 and 100"))
	case g.MaxTextChars < 1000 || g.MaxTextChars > 400000:
		errs = append(errs, errors.New("INGEST_MAX_TEXT_CHARS must be between 1000 and 400000"))
	case g.MinConfidence < 0 || g.MinConfidence > 1:
		errs = append(errs, errors.New("INGEST_MIN_CONFIDENCE must be between 0 and 1"))
	case g.PublishConfidence < g.MinConfidence || g.PublishConfidence > 1:
		errs = append(errs, errors.New("INGEST_PUBLISH_CONFIDENCE must be between INGEST_MIN_CONFIDENCE and 1"))
	case g.ExtractorMaxTokens < 256 || g.ExtractorMaxTokens > 64000:
		errs = append(errs, errors.New("INGEST_EXTRACTOR_MAX_TOKENS must be between 256 and 64000"))
	case g.QuickImportOrgHourly < 1 || g.QuickImportOrgHourly > 1000:
		errs = append(errs, errors.New("INGEST_QUICK_IMPORT_ORG_HOURLY must be between 1 and 1000"))
	case g.QuickImportOrgDaily < g.QuickImportOrgHourly || g.QuickImportOrgDaily > 10000:
		errs = append(errs, errors.New("INGEST_QUICK_IMPORT_ORG_DAILY must be between INGEST_QUICK_IMPORT_ORG_HOURLY and 10000"))
	case g.QuickImportDailyBudget < 1 || g.QuickImportDailyBudget > 1000000:
		errs = append(errs, errors.New("INGEST_QUICK_IMPORT_DAILY_BUDGET must be between 1 and 1000000"))
	}
	if g.prices, err = parseLLMPrices(g.LLMPrices); err != nil {
		errs = append(errs, fmt.Errorf("INGEST_LLM_PRICES: %w", err))
	} else if _, ok := g.prices[strings.TrimSpace(g.ExtractorModel)]; !ok && g.ExtractorProvider == ExtractorClaude &&
		!g.AnthropicAPIKey.IsZero() {
		// The usage ledger must price every call of the language model
		// (claude without a key calls nothing: BE-216, fail closed).
		errs = append(errs, fmt.Errorf("INGEST_LLM_PRICES has no price for INGEST_EXTRACTOR_MODEL %q", g.ExtractorModel))
	}
	if g.capMicros, err = usdMicros(g.MonthlySpendCapUSD); err != nil || g.capMicros == 0 {
		errs = append(errs, errors.New("INGEST_MONTHLY_SPEND_CAP_USD must be a USD amount above 0"))
	}
	errs = append(errs, g.validateProviders(c)...)
	return errors.Join(errs...)
}

// validateProviders checks the social providers' settings (BE-222, BE-224) and the
// YouTube channel reads' (BE-262).
func (g *Ingest) validateProviders(c Common) []error {
	var errs []error
	var err error
	// The usage ledger and the spend cap need a price for every call.
	g.social = &SocialPrices{}
	for _, p := range []struct {
		key, v string
		out    *int64
	}{
		{"INGEST_APIFY_USD_PER_1000_POSTS", g.ApifyUSDPer1000Posts, &g.social.ApifyInstagram},
		{"INGEST_APIFY_FACEBOOK_POSTS_USD_PER_1000", g.ApifyFacebookPostsUSD, &g.social.ApifyFacebookPosts},
		{"INGEST_APIFY_FACEBOOK_EVENTS_USD_PER_1000", g.ApifyFacebookEventsUSD, &g.social.ApifyFacebookEvents},
		{"INGEST_X_USD_PER_1000_POSTS", g.XUSDPer1000Posts, &g.social.XPosts},
		{"INGEST_X_USD_PER_1000_USERS", g.XUSDPer1000Users, &g.social.XUsers},
		{"INGEST_TWITTERAPIIO_USD_PER_1000_POSTS", g.TwitterAPIIOUSDPer1000Posts, &g.social.TwitterAPIIOPosts},
		{"INGEST_TWITTERAPIIO_USD_PER_1000_USERS", g.TwitterAPIIOUSDPer1000Users, &g.social.TwitterAPIIOUsers},
	} {
		if *p.out, err = usdMicros(p.v); err != nil || *p.out == 0 {
			errs = append(errs, fmt.Errorf("%s must be a USD amount above 0", p.key))
		}
	}
	for _, a := range []struct {
		key string
		v   *string
	}{
		{"INGEST_APIFY_ACTOR", &g.ApifyActor}, {"INGEST_APIFY_FACEBOOK_POSTS_ACTOR", &g.ApifyFacebookPostsActor},
		{"INGEST_APIFY_FACEBOOK_EVENTS_ACTOR", &g.ApifyFacebookEventsActor},
	} {
		if *a.v = strings.TrimSpace(*a.v); !apifyActorRe.MatchString(*a.v) {
			errs = append(errs, fmt.Errorf("%s must be <owner>~<name> or an actor ID", a.key))
		}
	}
	const eventsKey = "INGEST_SOCIAL_FACEBOOK_EVENTS_PROVIDER"
	if err := checkProvider(c, eventsKey, &g.SocialFacebookEvents, FacebookEventProviders()); err != nil {
		errs = append(errs, err)
	} else if g.SocialFacebookEvents == SocialProviderFake && c.ProdLike() {
		errs = append(errs, fmt.Errorf("%s=fake is a development provider, which is not allowed in %s", eventsKey, c.Env))
	}
	if g.ApifyTimeout < time.Minute || g.ApifyTimeout > 40*time.Minute {
		errs = append(errs, errors.New("INGEST_APIFY_TIMEOUT must be between 1m and 40m"))
	}
	if g.MetaIGUserID = strings.TrimSpace(g.MetaIGUserID); g.MetaIGUserID != "" && !metaIGUserIDRe.MatchString(g.MetaIGUserID) {
		errs = append(errs, errors.New("INGEST_META_IG_USER_ID must be the numeric Instagram user id"))
	}
	if g.MetaGraphVersion = strings.TrimSpace(g.MetaGraphVersion); !graphVersionRe.MatchString(g.MetaGraphVersion) {
		errs = append(errs, errors.New("INGEST_META_GRAPH_VERSION must look like v24.0"))
	}
	return append(append(errs, g.validateYouTube(c)...), g.validateInstagram(c)...)
}

// validateInstagram checks the clubs' Instagram connection settings (BE-226). A
// setting that is there must be right; one that is missing turns it off.
func (g *Ingest) validateInstagram(c Common) []error {
	var errs []error
	if err := checkProvider(c, "INGEST_INSTAGRAM_PROVIDER", &g.InstagramProvider, InstagramProviders()); err != nil {
		errs = append(errs, err)
	} else if g.InstagramProvider == InstagramProviderFake && c.ProdLike() {
		errs = append(errs, fmt.Errorf("INGEST_INSTAGRAM_PROVIDER=fake is a development provider, which is not allowed in %s", c.Env))
	}
	if g.InstagramAppID = strings.TrimSpace(g.InstagramAppID); g.InstagramAppID != "" && !metaIGUserIDRe.MatchString(g.InstagramAppID) {
		errs = append(errs, errors.New("INGEST_INSTAGRAM_APP_ID must be the numeric Instagram app ID"))
	}
	for _, page := range []struct {
		key string
		v   *string
	}{{"INGEST_INSTAGRAM_REDIRECT_URL", &g.InstagramRedirectURL}, {"INGEST_INSTAGRAM_DELETION_URL", &g.InstagramDeletionURL}} {
		if *page.v = strings.TrimSpace(*page.v); *page.v == "" {
			continue
		}
		if err := checkOrigin(*page.v, c.ProdLike(), true); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", page.key, err))
		} else if u, err := url.Parse(*page.v); err != nil || u.User != nil || strings.ContainsAny(*page.v, "?#*") {
			errs = append(errs, fmt.Errorf("%s must be one page: no credentials, query, fragment or wildcard", page.key))
		}
	}
	return errs
}

// validateYouTube checks the YouTube channel reads' settings (BE-262).
func (g *Ingest) validateYouTube(c Common) []error {
	var errs []error
	if err := checkProvider(c, "INGEST_YOUTUBE_PROVIDER", &g.YouTubeProvider, YouTubeProviders()); err != nil {
		errs = append(errs, err)
	} else if g.YouTubeProvider == YouTubeProviderFake && c.ProdLike() {
		errs = append(errs, fmt.Errorf("INGEST_YOUTUBE_PROVIDER=fake is a development provider, which is not allowed in %s", c.Env))
	}
	if g.YouTubeDailyQuota < 1 || g.YouTubeDailyQuota > 1_000_000 {
		errs = append(errs, errors.New("INGEST_YOUTUBE_DAILY_QUOTA must be between 1 and 1000000"))
	}
	return errs
}

// autoSwitch resolves an auto|enabled|disabled setting for APP_ENV (auto:
// on in dev and staging, off in prod, until the lawyer's review), lower
// casing *v.
func autoSwitch(c Common, key string, v *string) (bool, error) {
	*v = strings.ToLower(strings.TrimSpace(*v))
	switch *v {
	case "enabled":
		return true, nil
	case "disabled":
		return false, nil
	case "auto":
		return c.Env != EnvProd, nil
	}
	return false, fmt.Errorf("%s must be auto, enabled or disabled (got %q)", key, *v)
}
