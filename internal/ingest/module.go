// Package ingest collects the clubs and events of the universities' and
// the clubs' own public pages (BE-210; user decision 2026-11-11, koro-docs#11;
// docs/research/kulup-etkinlik-toplama-2026-11-11.md, Aşama 1): first each
// pilot university's official club list (unclaimed club profiles), then
// each club's own sources one by one (its site, its events page) and the
// universities' event pages. It sits in L13 (01 §5.1): it reads directory
// and makes events drafts; nothing imports it.
//
// The pipeline (pipeline.go), per due source: robots.txt (a refusal stops
// and pauses the source), a conditional GET through the SSRF-guarded
// fetcher (fetch.go), the adapter of the source's type (adapter.go), and
//
//   - for a club list: each entry matched or opened as an unclaimed club
//     (directory.ClubImports, the special categories never automatic), its
//     imported_clubs row, its own site as a new events source; profile links
//     to Instagram, X, LinkedIn … are kept as links and never fetched;
//   - for an events source: the page text masked (mask.go: e-mail, phone,
//     the person-name heuristic), sent to the Extractor (Claude, structured
//     output, no tool; or the fake), every candidate validated in code
//     (extract.go: a verbatim evidence quote, a date in [yesterday, +180
//     days], the year rule), normalised and deduplicated by fingerprint
//     (club or university + day + title) into imported_events: public when
//     nothing holds it back, else pending_review with its reasons until a
//     platform admin approves or rejects it (Q-82, review.go: under
//     INGEST_PUBLISH_CONFIDENCE, an incomplete evidence, a sensitive or
//     unreviewed club, an unverified club match, a suspect page). A
//     club's own site is first checked to still read as the club's
//     (health.go; a hijacked domain pauses the source, B-07).
//
// Fail closed (BE-216, saha testi B-03): only a Publishable extractor (the
// language model) stores events; the development extractor's findings are
// counted and dropped, and without a language model (claude without a key:
// Deps.Extractor nil) the events pages are still fetched, but only one that
// states its events field by field (BE-217) is read; another page's run
// ends extract_error with the error code extractor_off.
//
// An unchanged body (same SHA-256) is never sent to the extractor.
//
// Rules the package enforces:
//
//   - Only facts (title, time, place text, category, source link) and the
//     evidence quote are kept; no person, no contact, no image, no page
//     text (only its hash). An imported event is shown as "Otomatik
//     toplandı · kaynak" with its source_url, takes no registration, earns
//     no talent point and is no recommendation or audience signal: it lives
//     in its own table and its own operations. It is deleted at expires_at
//     (its end + the imported_event retention) by ingest.purge_expired.
//   - Anyone may ask, without an account, that an imported event be
//     removed: it is hidden at once and waits in the admins' list.
//   - When a club's claim is approved, its sources stop (paused_reason
//     claimed), and its admin is told that its imported events wait as
//     suggestions: promoting one makes an ordinary draft event with the
//     ordinary authorisation (events.event.create), rejecting one hides it.
//   - Sources start disabled unless the environment's default enables
//     them (INGEST_SOURCE_DEFAULT: dev/staging on, prod off until the
//     lawyer's review); a source pauses itself after INGEST_FAIL_LIMIT
//     failures in a row (alarm log), and a source that used to yield and
//     yields nothing INGEST_ZERO_YIELD_ALARM runs in a row raises an alarm
//     ("getiri sıfırlandı": the site changed).
//   - Politeness: robots.txt (of every redirect target too), one fetch per host per tick, at least
//     INGEST_HOST_GAP (and the host's Crawl-delay) between two fetches of a
//     host, the KoroBot/1.0 User-Agent with the bot page URL.
//   - Quick import (BE-211, quickimport.go; research Aşama 2): a club's
//     admin pastes the club's own post text and/or gives its poster (an
//     event_cover upload); the extractor reads draft event fields with a
//     confidence per field; nothing is stored (a preview for createEvent).
//     The text is masked first; posters are read only where
//     INGEST_QUICK_IMPORT_IMAGES allows it. Per-club limits and a
//     platform-wide daily budget bound the model's cost.
//   - Instagram connection (BE-226, instagram.go; Aşama 3): a club's admin
//     connects the club's own account with the owner's consent; its posts are
//     read through Meta's API instead of its public page, under the same rules.
//     The token is sealed, renewed hourly ahead of its expiry, and deleted when
//     the connection ends; Meta's signed callbacks end it too.
//   - Authorisation (03 §5.25 doc patch): the public reads and the removal
//     request are P; the suggestions, the quick import and the Instagram
//     connection are the club_admin's (org surface); everything else is the platform admin's
//     (admin surface).
package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/events"
	"koro/internal/platform/clock"
	"koro/internal/platform/db"
	"koro/internal/platform/idempotency"
)

// Service is the ingest service: the HTTP use cases (every one calls
// authz.Can first, 05 §5.3) and the worker's runs.
type Service interface {
	// ListImportedEvents is listImportedEvents (ingest.imported_event.list, P).
	ListImportedEvents(ctx context.Context, a authz.Actor, q EventQuery) (EventPage, error)
	// GetImportedEvent is getImportedEvent (ingest.imported_event.read, P).
	GetImportedEvent(ctx context.Context, a authz.Actor, id uuid.UUID) (EventView, error)
	// RequestRemoval is requestImportedEventRemoval
	// (ingest.imported_event.request_removal, P): the event is hidden.
	RequestRemoval(ctx context.Context, a authz.Actor, id uuid.UUID, reason RemovalReason) error

	// ListSuggestions is listClubImportedEvents (ingest.suggestion.list).
	ListSuggestions(ctx context.Context, a authz.Actor, orgID uuid.UUID, q EventQuery) (EventPage, error)
	// PromoteSuggestion is promoteImportedEvent (ingest.suggestion.promote):
	// an ordinary draft event of the club.
	PromoteSuggestion(ctx context.Context, a authz.Actor, orgID, id uuid.UUID) (events.EventView, error)
	// RejectSuggestion is rejectImportedEvent (ingest.suggestion.reject).
	RejectSuggestion(ctx context.Context, a authz.Actor, orgID, id uuid.UUID) error
	// QuickImport is quickImportClubEvent (ingest.quick_import.run, BE-211):
	// the club's post text and/or poster read into draft event fields; a
	// preview, nothing is stored.
	QuickImport(ctx context.Context, a authz.Actor, orgID uuid.UUID, in QuickImportInput) (QuickImportResult, error)

	// AdminListSources is adminListIngestSources (ingest.source.list).
	AdminListSources(ctx context.Context, a authz.Actor, q SourceQuery) (SourcePage, error)
	// AdminGetSource is adminGetIngestSource (ingest.source.read): the source
	// with its latest runs.
	AdminGetSource(ctx context.Context, a authz.Actor, id uuid.UUID) (SourceView, error)
	// AdminCreateSource is adminCreateIngestSource (ingest.source.create).
	AdminCreateSource(ctx context.Context, a authz.Actor, in SourceInput) (SourceView, error)
	// AdminBulkAddSocialSources is adminBulkAddSocialSources
	// (ingest.source.create; BE-222): many clubs' social accounts at once,
	// each row's club by ID or by name within its university; a row that
	// cannot be resolved is skipped and reported.
	AdminBulkAddSocialSources(ctx context.Context, a authz.Actor, items []BulkSocialItem) (BulkSocialResult, error)
	// AdminImportSocialSources is adminImportSocialSources
	// (ingest.source.create; BE-223): the research's club CSV of one
	// university, each platform cell a row of AdminBulkAddSocialSources.
	AdminImportSocialSources(ctx context.Context, a authz.Actor, in SocialImportInput) (BulkSocialResult, error)
	// AdminAddPilotSources is adminAddPilotIngestSources (ingest.source.create):
	// the built-in sources of a pilot university.
	AdminAddPilotSources(ctx context.Context, a authz.Actor, in PilotInput) (PilotResult, error)
	// AdminUpdateSource is adminUpdateIngestSource (ingest.source.update).
	AdminUpdateSource(ctx context.Context, a authz.Actor, id uuid.UUID, p SourcePatch) (SourceView, error)
	// AdminRunSource is adminRunIngestSource (ingest.source.run): due now.
	AdminRunSource(ctx context.Context, a authz.Actor, id uuid.UUID) (SourceView, error)
	// AdminListImportedEvents is adminListImportedEvents
	// (ingest.imported_event.list_admin).
	AdminListImportedEvents(ctx context.Context, a authz.Actor, q AdminEventQuery) (EventPage, error)
	// AdminSetEventStatus is adminSetImportedEventStatus
	// (ingest.imported_event.moderate): hidden or imported.
	AdminSetEventStatus(ctx context.Context, a authz.Actor, id uuid.UUID, st Status) (EventView, error)
	// AdminApproveImportedEvent is adminApproveImportedEvent
	// (ingest.imported_event.moderate, BE-233): an event of the review
	// queue (or one rejected from it) becomes public.
	AdminApproveImportedEvent(ctx context.Context, a authz.Actor, id uuid.UUID) (EventView, error)
	// AdminRejectImportedEvent is adminRejectImportedEvent
	// (ingest.imported_event.moderate, BE-233): an event of the review
	// queue is rejected with a ready-made reason.
	AdminRejectImportedEvent(ctx context.Context, a authz.Actor, id uuid.UUID, reason RejectReason) (EventView, error)
	// AdminDeleteImportedEvent is adminDeleteImportedEvent
	// (ingest.imported_event.delete).
	AdminDeleteImportedEvent(ctx context.Context, a authz.Actor, id uuid.UUID) error
	// AdminListImportedClubs is adminListImportedClubs (ingest.imported_club.list).
	AdminListImportedClubs(ctx context.Context, a authz.Actor, q ClubQuery) (ClubPage, error)
	// AdminMarkClubReviewed is adminMarkImportedClubReviewed
	// (ingest.imported_club.review): the category was checked.
	AdminMarkClubReviewed(ctx context.Context, a authz.Actor, clubOrgID uuid.UUID) error
	// AdminListRuns is adminListIngestRuns (ingest.source.read; BE-231): the
	// runs of every source, newest first.
	AdminListRuns(ctx context.Context, a authz.Actor, q RunQuery) (RunPage, error)
	// AdminSummary is adminGetIngestSummary (ingest.source.list; BE-231):
	// the sources by health, the review count, the last run, the month's
	// spend against the cap and the month's calls.
	AdminSummary(ctx context.Context, a authz.Actor) (Summary, error)

	// RunDue runs the due sources within the tick budget (ingest.fetch_due).
	RunDue(ctx context.Context) (TickResult, error)
	// RunSocialPoll reads the due social sources (ingest.social_poll;
	// BE-221): off without a feed or a publishing extractor, stopped at the
	// month's spend cap.
	RunSocialPoll(ctx context.Context) (SocialResult, error)
	// AdminOptOutSocialAccount is adminOptOutSocialAccount
	// (ingest.source.update; BE-221): an account's owner asked that it not
	// be read.
	AdminOptOutSocialAccount(ctx context.Context, a authz.Actor, in OptOutInput) (OptOutResult, error)
	// AdminListOptOuts is adminListSocialOptOuts (ingest.source.list; BE-253):
	// the accounts that opted out, newest first.
	AdminListOptOuts(ctx context.Context, a authz.Actor, q OptOutQuery) (OptOutPage, error)
	// AdminWithdrawOptOut is adminWithdrawSocialOptOut (ingest.source.update;
	// BE-253): a mistyped opt-out, or one whose owner returned, is taken back;
	// nothing becomes public and no source starts by itself.
	AdminWithdrawOptOut(ctx context.Context, a authz.Actor, in WithdrawInput) (WithdrawResult, error)

	// GetInstagram is getClubInstagramConnection (ingest.instagram.read; BE-226):
	// how the club's Instagram connection stands.
	GetInstagram(ctx context.Context, a authz.Actor, orgID uuid.UUID) (InstagramView, error)
	// StartInstagram is startClubInstagramConnection (ingest.instagram.connect):
	// the page where the account's owner consents.
	StartInstagram(ctx context.Context, a authz.Actor, orgID uuid.UUID) (InstagramStart, error)
	// ConnectInstagram is completeClubInstagramConnection
	// (ingest.instagram.connect): the code and the state Instagram sent the owner
	// back with, by the session that started.
	ConnectInstagram(ctx context.Context, a authz.Actor, orgID uuid.UUID, code, state string) (InstagramView, error)
	// DisconnectInstagram is disconnectClubInstagram (ingest.instagram.disconnect):
	// nothing is read any more and the token is deleted. revoked: Meta took it back.
	DisconnectInstagram(ctx context.Context, a authz.Actor, orgID uuid.UUID) (revoked bool, err error)
	// InstagramDeauthorized is receiveInstagramDeauthorization
	// (ingest.instagram_webhook.receive): Meta says that an account's owner
	// removed Koro. The signature is the identity.
	InstagramDeauthorized(ctx context.Context, signed string) error
	// InstagramDataDeletion is receiveInstagramDataDeletion
	// (ingest.instagram_webhook.receive): what was read through an account's
	// connection is deleted.
	InstagramDataDeletion(ctx context.Context, signed string) (InstagramDeletion, error)
}

// Config is the module's settings (config.Ingest, read by cmd/koro).
type Config struct {
	// FetchEnabled is the global switch of the fetch job (INGEST_FETCH_ENABLED).
	FetchEnabled bool
	// SourceDefaultEnabled: a new source starts enabled (dev/staging) or
	// disabled (prod until the lawyer's review).
	SourceDefaultEnabled bool
	// LinktreeEnabled: a club's Linktree page is read, once, although its
	// robots.txt refuses every robot (INGEST_LINKTREE_ENABLED; K-8). Off (the
	// default; BE-273, Q-122) nothing is requested of Linktree.
	LinktreeEnabled   bool
	ListInterval      time.Duration // club lists (default 24h)
	EventsInterval    time.Duration // events sources (default 6h)
	HostGap           time.Duration // ≥ 10s between two fetches of a host
	TickBudget        time.Duration // time one fetch_due run may spend
	TickBatch         int           // due sources read per tick
	FailLimit         int           // failures in a row that pause a source
	ZeroYieldAlarm    int           // empty runs in a row that raise the alarm
	MaxTextChars      int           // masked text sent per extraction
	MinConfidence     float64       // candidates below are dropped
	PublishConfidence float64       // at least this sure: public at once; below: pending_review (Q-82)
	EventRetention    time.Duration // default of the imported_event policy
	RunRetention      time.Duration // ingest_runs kept (operational)
	ChildRetention    time.Duration // one-off sitemap pages kept after their fetch

	// QuickImportImages: the quick import may send posters to the
	// extractor (INGEST_QUICK_IMPORT_IMAGES: dev/staging on, prod off until
	// the lawyer's review; the text, masked, is always read).
	QuickImportImages bool
	// QuickImportOrgHourly and QuickImportOrgDaily bound the quick imports
	// of one club; QuickImportDailyBudget those of the whole platform (the
	// language model's cost).
	QuickImportOrgHourly   int
	QuickImportOrgDaily    int
	QuickImportDailyBudget int

	// Prices is the language model price table by model (INGEST_LLM_PRICES;
	// BE-231): the usage ledger freezes each call's cost with it.
	Prices map[string]Price
	// MonthlySpendCap is the month's spend cap in micro-USD
	// (INGEST_MONTHLY_SPEND_CAP_USD, Q-76: $50), shown with the month's
	// spend on the admin's summary.
	MonthlySpendCap int64
	// UsageRetention is how long the usage ledger is kept (400 days).
	UsageRetention time.Duration

	// SocialEnabled: ingest.social_poll reads the social sources
	// (INGEST_SOCIAL_PROVIDER=on; BE-221). It still runs only with a
	// platform's feed (Deps.Social) and a publishing extractor (the
	// language model), and never over MonthlySpendCap (fail closed: no
	// cap, no poll).
	SocialEnabled bool
	// SocialImages: a social post's images may go to the extractor when
	// its caption gives no date (INGEST_SOCIAL_IMAGES: dev/staging on, prod
	// off until the lawyer's review; R-006 K-5).
	SocialImages bool
	// SocialPoll is the cron of ingest.social_poll (Europe/Istanbul;
	// default "0 8,17 * * *", K-10).
	SocialPoll string
	// SocialInterval is a social source's period (default 6h: due at each
	// poll); an account quiet for quietAfter waits quietFactor times longer
	// (R-006 §4.6).
	SocialInterval time.Duration
	// SocialPostRetention is how long the processed posts are kept (30
	// days; R-006 §4.5).
	SocialPostRetention time.Duration

	// YouTubeDailyQuota is the units of the YouTube Data API the channel
	// reads may spend a day (INGEST_YOUTUBE_DAILY_QUOTA; BE-262; default
	// 10,000, the API's free daily quota).
	YouTubeDailyQuota int

	// InstagramDeletionURL is the web page that explains a data deletion request
	// to the account's owner (INGEST_INSTAGRAM_DELETION_URL; BE-226); the
	// confirmation code is added to it.
	InstagramDeletionURL string
}

func (c Config) withDefaults() Config {
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&c.ListInterval, 24*time.Hour)
	def(&c.EventsInterval, 6*time.Hour)
	def(&c.HostGap, 10*time.Second)
	def(&c.TickBudget, 45*time.Second)
	def(&c.EventRetention, 7*24*time.Hour)
	def(&c.RunRetention, 90*24*time.Hour)
	def(&c.ChildRetention, 30*24*time.Hour)
	def(&c.UsageRetention, 400*24*time.Hour)
	def(&c.SocialInterval, 6*time.Hour)
	if c.MonthlySpendCap <= 0 {
		c.MonthlySpendCap = defaultSpendCap // Q-76; configuration always sets one
	}
	def(&c.SocialPostRetention, 30*24*time.Hour)
	if c.SocialPoll == "" {
		c.SocialPoll = "0 8,17 * * *"
	}
	if c.HostGap < 10*time.Second {
		c.HostGap = 10 * time.Second
	}
	if c.TickBatch <= 0 {
		c.TickBatch = 50
	}
	if c.FailLimit <= 0 {
		c.FailLimit = 5
	}
	if c.ZeroYieldAlarm <= 0 {
		c.ZeroYieldAlarm = 3
	}
	if c.MaxTextChars <= 0 {
		c.MaxTextChars = 30000
	}
	if c.MinConfidence <= 0 {
		c.MinConfidence = 0.6
	}
	if c.PublishConfidence <= 0 {
		c.PublishConfidence = 0.75
	}
	c.PublishConfidence = max(c.PublishConfidence, c.MinConfidence)
	defInt := func(n *int, v int) {
		if *n <= 0 {
			*n = v
		}
	}
	defInt(&c.QuickImportOrgHourly, 20)
	defInt(&c.QuickImportOrgDaily, 60)
	defInt(&c.QuickImportDailyBudget, 1000)
	defInt(&c.YouTubeDailyQuota, 10000)
	return c
}

// Deps are the dependencies of the ingest module. Store, Tx, Directory,
// Orgs, Fetcher, Audit, Clock and Log are required.
type Deps struct {
	Store     Store
	Tx        db.TxManager
	Directory Directory
	Orgs      Orgs
	Fetcher   Fetcher
	// Extractor is the language model (or the development extractor).
	// nil → no language model is configured (claude without a key): fail
	// closed (BE-216): a fetched page that states no event field by field
	// (BE-217) is not read (run extract_error, error code extractor_off, no
	// failure counted) and the quick import answers 503.
	Extractor Extractor
	Audit     AuditLogger
	Clock     clock.Clock
	Log       *slog.Logger
	Config    Config
	// Idempotency stores the optional Idempotency-Key of the POST
	// operations (06 H-5). nil → the key is ignored.
	Idempotency *idempotency.Keeper
	// Drafts makes promoted suggestions draft events (events). nil →
	// promoteImportedEvent answers 503.
	Drafts Drafts
	// Sender tells a club's new admin that suggestions wait. nil → the
	// notice task retries.
	Sender Sender
	// EventRetention reads the imported_event policy at run time
	// (hooks.retention); nil → Config.EventRetention.
	EventRetention func(ctx context.Context) (time.Duration, error)
	// Adapters replaces the built-in adapters (tests). nil → defaultAdapters.
	Adapters map[AdapterName]SourceAdapter
	// Files reads the quick import's posters (files' event_cover uploads).
	// nil → a quick import with posters answers 503.
	Files Files
	// Limiter counts the quick import's limits and daily budget. nil → the
	// quick import answers 503 (the budget fails closed).
	Limiter Limiter
	// Media gives the public URL of the copied posters (BE-230). nil → no
	// image_url (the cards show the fallback cover).
	Media Media
	// Posters stores the copied posters of social posts (BE-238, Q-84).
	// nil → no poster is copied (image_url stays absent); a poster already
	// referenced is still unlinked when its event goes.
	Posters Posters
	// Social are the feeds of the social sources by platform (BE-221;
	// INGEST_SOCIAL_<PLATFORM>_CHAIN). A platform without one is not read.
	Social map[Platform]SocialFeed
	// SocialEvents are the feeds of the platforms that state a page's events
	// field by field (BE-224; INGEST_SOCIAL_FACEBOOK_EVENTS_PROVIDER).
	SocialEvents map[Platform]EventFeed
	// Videos reads the YouTube channels' uploads (BE-262;
	// INGEST_YOUTUBE_PROVIDER). nil → no API key: a channel's source is
	// fetched as a feed and pauses on robots.txt (youtube_api_off).
	Videos VideoFeed
	// Instagram is the consent by which the clubs connect their own accounts
	// (BE-226; INGEST_INSTAGRAM_PROVIDER), Sealer the envelope their tokens are
	// kept in, Indexer the digest of the accounts withdrawn. One of them nil →
	// nothing can be connected (503 ingest.instagram_off) and no connected account
	// is read.
	Instagram InstagramLogin
	Sealer    Sealer
	Indexer   Indexer
	// ConnectionRetention reads the instagram_connection policy at run time
	// (hooks.retention); nil → 200 days.
	ConnectionRetention func(ctx context.Context) (time.Duration, error)
}

func (d Deps) validate() error {
	var errs []error
	for _, c := range []struct {
		name string
		ok   bool
	}{
		{"Store", d.Store != nil}, {"Tx", d.Tx != nil}, {"Directory", d.Directory != nil}, {"Orgs", d.Orgs != nil},
		{"Fetcher", d.Fetcher != nil},
		{"Audit", d.Audit != nil}, {"Clock", d.Clock != nil}, {"Log", d.Log != nil},
	} {
		if !c.ok {
			errs = append(errs, fmt.Errorf("ingest.Deps.%s is missing", c.name))
		}
	}
	return errors.Join(errs...)
}

// Module is what ingest hands to the composition root.
type Module struct {
	Service Service
	svc     *service
}

// New builds the ingest module; a missing dependency is a wiring bug that
// stops the process at start.
func New(d Deps) (Module, error) {
	if err := d.validate(); err != nil {
		return Module{}, err
	}
	d.Config = d.Config.withDefaults()
	if d.Adapters == nil {
		d.Adapters = defaultAdapters()
	}
	loc, err := time.LoadLocation("Europe/Istanbul")
	if err != nil {
		return Module{}, fmt.Errorf("ingest: Europe/Istanbul: %w", err)
	}
	s := &service{d: d, loc: loc}
	return Module{Service: s, svc: s}, nil
}

type service struct {
	d      Deps
	loc    *time.Location
	m      counters
	videos videoQuota // the day's units of the VideoFeed (BE-262)
	// channelsResumed: the channels paused for want of a VideoFeed were
	// started again in this process (resumeChannels, BE-270).
	channelsResumed atomic.Bool
}

var _ Service = (*service)(nil)

// now is the service clock in the database's precision (microseconds).
func (s *service) now() time.Time { return s.d.Clock.Now().UTC().Truncate(time.Microsecond) }

// counters are the module's metrics (monotonic, read by cmd/koro).
type counters struct {
	runs                                   [len(allOutcomes)]atomic.Int64
	inputTokens, outputTokens              atomic.Int64
	created, rejected                      atomic.Int64
	queued, withheld                       atomic.Int64
	zeroYieldAlarms, pausedByFailures      atomic.Int64
	clubsCreated, clubsMatched, removalReq atomic.Int64
	clubsRejected, clubFieldsDropped       atomic.Int64
	rejectedEntryAlarms                    atomic.Int64
	structured                             atomic.Int64 // events read from fields (no extractor)
	posters                                atomic.Int64 // posters copied and linked (BE-238)
	changed, held, withdrawn               atomic.Int64 // events their source changed (BE-250)
	quickImports                           [len(allQuickOutcomes)]atomic.Int64
	quickInputTokens, quickOutputTokens    atomic.Int64
	socialPosts                            [len(allPostCounts)]atomic.Int64
	socialInputTokens, socialOutputTokens  atomic.Int64
	socialSpendCap, socialOff              atomic.Int64
	videoCalls                             [len(allVideoOutcomes)]atomic.Int64 // BE-262
	videoUnits                             atomic.Int64
	instagram                              [len(instagramEvents)]atomic.Int64 // BE-226
}

// quickOutcome is the outcome of a quick import (koro_ingest_quick_imports_total).
type quickOutcome string

// Quick import outcomes.
const (
	quickOK          quickOutcome = "ok"           // at least one draft
	quickEmpty       quickOutcome = "empty"        // an answer without a valid draft
	quickUnreadable  quickOutcome = "unreadable"   // the model declined or gave no usable answer
	quickFailed      quickOutcome = "failed"       // the extractor did not answer (503)
	quickRateLimited quickOutcome = "rate_limited" // a club limit or the daily budget (429), or the limiter is down
)

// allQuickOutcomes fixes the metric label order.
var allQuickOutcomes = [...]quickOutcome{quickOK, quickEmpty, quickUnreadable, quickFailed, quickRateLimited}

func (c *counters) quick(o quickOutcome) {
	for i, x := range allQuickOutcomes {
		if x == o {
			c.quickImports[i].Add(1)
		}
	}
}

// allOutcomes fixes the metric label order.
var allOutcomes = [...]Outcome{OutcomeOK, OutcomeUnchanged, OutcomeNotModified, OutcomeRobotsDenied, OutcomeBlocked,
	OutcomeHTTPError, OutcomeFetchError, OutcomeParseError, OutcomeExtractError, OutcomeUnsupported}

// Counter is one metric sample of Module.Counters.
type Counter struct {
	Name  string // koro_ingest_<name>_total
	Label string // outcome / kind label ("" none)
	Value int64
}

// Counters returns the module's counters (monotonic) for
// koro_ingest_runs_total{outcome}, koro_ingest_tokens_total{kind} (the
// pipeline's input/output, the quick import's quick_import_input/output),
// koro_ingest_items_total{kind}, koro_ingest_alarms_total{reason} and
// koro_ingest_quick_imports_total{outcome}, koro_ingest_youtube_calls_total{outcome}
// and koro_ingest_youtube_units_total{kind} (BE-262),
// koro_ingest_instagram_connections_total{event} (BE-226).
func (m Module) Counters() []Counter {
	if m.svc == nil {
		return nil
	}
	c := &m.svc.m
	var out []Counter
	for i, o := range allOutcomes {
		out = append(out, Counter{"runs", string(o), c.runs[i].Load()})
	}
	for i, o := range allQuickOutcomes {
		out = append(out, Counter{"quick_imports", string(o), c.quickImports[i].Load()})
	}
	for i, o := range allPostCounts {
		out = append(out, Counter{"social_posts", o, c.socialPosts[i].Load()})
	}
	for i, o := range allVideoOutcomes {
		out = append(out, Counter{"youtube_calls", string(o), c.videoCalls[i].Load()})
	}
	for i, e := range instagramEvents {
		out = append(out, Counter{"instagram_connections", e, c.instagram[i].Load()})
	}
	return append(out,
		Counter{"tokens", "input", c.inputTokens.Load()}, Counter{"tokens", "output", c.outputTokens.Load()},
		Counter{"tokens", "quick_import_input", c.quickInputTokens.Load()},
		Counter{"tokens", "quick_import_output", c.quickOutputTokens.Load()},
		Counter{"tokens", "social_input", c.socialInputTokens.Load()},
		Counter{"tokens", "social_output", c.socialOutputTokens.Load()},
		Counter{"items", "event_created", c.created.Load()}, Counter{"items", "event_rejected", c.rejected.Load()},
		Counter{"items", "event_queued", c.queued.Load()}, Counter{"items", "event_withheld", c.withheld.Load()},
		Counter{"items", "club_created", c.clubsCreated.Load()}, Counter{"items", "club_matched", c.clubsMatched.Load()},
		Counter{"items", "removal_request", c.removalReq.Load()},
		Counter{"items", "club_rejected", c.clubsRejected.Load()},
		Counter{"items", "club_field_dropped", c.clubFieldsDropped.Load()},
		Counter{"items", "event_structured", c.structured.Load()},
		Counter{"items", "poster_copied", c.posters.Load()},
		Counter{"items", "event_changed", c.changed.Load()}, Counter{"items", "event_held", c.held.Load()},
		Counter{"items", "event_withdrawn", c.withdrawn.Load()},
		Counter{"alarms", "zero_yield", c.zeroYieldAlarms.Load()}, Counter{"alarms", "paused_failures", c.pausedByFailures.Load()},
		Counter{"alarms", "rejected_entries", c.rejectedEntryAlarms.Load()},
		Counter{"alarms", "spend_cap", c.socialSpendCap.Load()},
		Counter{"alarms", "social_off", c.socialOff.Load()},
		Counter{"youtube_units", "spent", c.videoUnits.Load()},
	)
}

func (c *counters) run(o Outcome) {
	for i, x := range allOutcomes {
		if x == o {
			c.runs[i].Add(1)
		}
	}
}
