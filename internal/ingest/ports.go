package ingest

import (
	"context"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/events"
	"koro/internal/files"
	"koro/internal/notify"
	"koro/internal/orgs"
	"koro/internal/platform/crypto"
	"koro/internal/platform/ratelimit"
)

// The ports of ingest (05 §1.3: consumer side, narrow). External systems
// (the web, the language model) are a port with adapters chosen by
// configuration (INGEST_EXTRACTOR_PROVIDER); the modules below ingest are
// their services, passed by cmd/koro/wire_ingest.go.

// Fetcher reads the web for the pipeline: robots.txt first, then the page
// with a conditional GET (fetch.go: HTTPFetcher, the SSRF guard, the size
// and time limits, the User-Agent). Tests use an in-memory fetcher.
type Fetcher interface {
	// Robots tells whether the User-Agent may fetch rawURL and the
	// host's Crawl-delay (0 when none); a missing robots.txt allows all.
	Robots(ctx context.Context, rawURL string) (RobotsVerdict, error)
	// Fetch reads req.URL, which the caller asked Robots for. A redirect
	// target is asked by Fetch itself before it is requested:
	// ErrRobotsDenied, ErrRobotsUnreachable (BE-249). A 304 answer is
	// NotModified; a non-2xx status is a Page with that Status and no body.
	Fetch(ctx context.Context, req FetchRequest) (Page, error)
}

// RobotsVerdict is the robots.txt answer for one URL.
type RobotsVerdict struct {
	Allowed    bool
	CrawlDelay time.Duration
	// Unreachable: robots.txt answered 5xx or not at all; the URL is not
	// fetched this time (RFC 9309 §2.3.1.4) but nothing is decided.
	Unreachable bool
}

// FetchRequest is one conditional GET.
type FetchRequest struct {
	URL          string
	ETag         string
	LastModified string
	// Accept lists the content types the adapter reads (media types
	// without parameters); another answer is ErrContentType.
	Accept []string
	// ProviderMedia: the URL is an image address a provider's API answered
	// with (BE-249). No robots.txt is asked while the request stays on the
	// platforms' CDNs (cdnImage): the API handed the address out, nothing
	// is crawled there. A redirect that leaves them is a web page like any
	// other and is asked.
	ProviderMedia bool
}

// Page is the answer of a fetch (untrusted data: never an instruction).
type Page struct {
	URL          string // the final URL after redirects
	Status       int
	NotModified  bool
	ContentType  string // media type, lower case, no parameters
	Body         []byte
	ETag         string
	LastModified string
	// At is the time of the fetch, set by the pipeline for the adapters that
	// read by the calendar (a recurring event's next occurrences); zero: not
	// known.
	At time.Time
}

// Extractor is the language model (extract.go, extract_draft.go: the
// requests and the validation; extractor_fake.go, extractor_claude.go).
// Its input is untrusted data: an adapter never follows an instruction
// found in it and has no tool. One port with both use cases, so one
// INGEST_EXTRACTOR_PROVIDER selection serves the pipeline and the quick
// import alike. No language model configured (claude without a key) is no
// Extractor at all (Deps.Extractor nil): nothing is extracted (BE-216).
type Extractor interface {
	// Extract turns the masked text of pages into event candidates (the
	// pipeline, BE-210).
	Extract(ctx context.Context, req ExtractRequest) (Extraction, error)
	// Draft reads a club's own post (its masked text and/or its poster
	// images) into draft event fields with a confidence per field (the
	// quick import, BE-211). An adapter that cannot read images says so
	// (DraftExtraction.ImagesRead false).
	Draft(ctx context.Context, req DraftRequest) (DraftExtraction, error)
	// Name is the adapter name (metrics, run logs).
	Name() string
	// Publishable reports whether the events it finds may be stored for
	// the public surfaces (the language model: true). The development
	// extractor's pattern matching turns real pages into garbage (saha
	// testi B-03), so it says false and the pipeline stores nothing it
	// finds (BE-216): an adapter proves it may publish, never the reverse.
	Publishable() bool
}

// Files is what the quick import needs of files (L2; 01 §4.2): the
// metadata of a club's poster upload and, after the checks, its bytes. The
// uploads are files' ordinary event_cover uploads (createUpload +
// completeUpload + the scan), so a poster the club then uses as its event's
// cover is the same file, and one it never uses goes with files'
// orphan cleanup: ingest keeps no image.
type Files interface {
	Get(ctx context.Context, fileID uuid.UUID) (files.FileMeta, error)
	Read(ctx context.Context, fileID uuid.UUID, maxBytes int64) ([]byte, files.FileMeta, error)
}

// Media is files' public media (L2; 01 §4.2, BE-120): the permanent URL of
// an imported event's copied poster (BE-230, Q-84). "" while there is no
// public copy yet (or public media is off); an error for a file that may
// not be shown (unscanned, rejected, another purpose, gone). ingest shows
// it on the records it shows (01 §4.2: the owning module decides).
//
// PresignGet is the admin's read of a poster without a public copy (an
// event waiting for review, hidden or rejected; BE-239): a short-lived
// signed URL, never shown on a public record.
type Media interface {
	PublicURL(ctx context.Context, fileID uuid.UUID) (string, error)
	PresignGet(ctx context.Context, fileID uuid.UUID, ttl time.Duration) (files.Download, error)
}

// Posters is files' poster store (L2; 01 §4.2; BE-238, Q-84): the copy of
// a social post's image an imported event shows. PutFetched stores the
// fetched bytes as untrusted content (quarantine, scan, rewritten as a JPEG
// of at most 1080 pixels without metadata, then public media), Attach binds
// it to its event and Delete removes it with its reference.
type Posters interface {
	// PutFetched stores a fetched poster (outside a transaction: object
	// storage I/O).
	PutFetched(ctx context.Context, a authz.Actor, in files.FetchedFile) (uuid.UUID, error)
	// Attach binds the poster to its imported event in the transaction that
	// sets image_file_id.
	//
	// sync-write: files.Files.Attach
	Attach(ctx context.Context, a authz.Actor, fileID uuid.UUID, owner files.Owner) error
	// Delete removes a poster in the transaction that clears its reference
	// or deletes its event (end of retention, admin delete, removal request,
	// opt-out), so the poster never outlives its reference nor the
	// reference its poster (01 §6.3, BE-238; the objects go after the
	// commit).
	//
	// sync-write: files.Files.Delete
	Delete(ctx context.Context, a authz.Actor, fileID uuid.UUID) error
	// Unpublish removes the poster's public copy when its event leaves
	// the public list (hidden, rejected, promoted; BE-239), in that
	// transaction; the file stays for the admin and for a restore.
	//
	// sync-write: files.Files.Unpublish
	Unpublish(ctx context.Context, a authz.Actor, fileID uuid.UUID) error
	// Publish makes the copy again once the event is public (after the
	// commit; files.publish_public retries a failure).
	Publish(ctx context.Context, fileID uuid.UUID) error
}

// Limiter is the platform's rate limiter (Redis in production): the quick
// import's per-club limits and its platform-wide daily budget (the
// language model's cost).
type Limiter interface {
	Allow(ctx context.Context, rule ratelimit.Rule, key string) (ratelimit.Result, error)
}

// Directory is what ingest needs of directory (L6): the university of a
// source, the facts of a club, the university of a club's e-mail domain
// and the import of the clubs of an official list.
type Directory interface {
	GetUniversity(ctx context.Context, id uuid.UUID) (directory.University, error)
	GetClub(ctx context.Context, orgID uuid.UUID) (directory.Club, error)
	UniversityByEmailDomain(ctx context.Context, domain string) (uuid.UUID, bool, error)
	// UniversityOrgs is the university's own org and its clubs' orgs (the
	// bulk social sources match a club by name among them; BE-222).
	UniversityOrgs(ctx context.Context, universityID uuid.UUID) ([]uuid.UUID, error)
	// ImportClub returns the club of a list entry, opening an unclaimed one
	// when the university has none of that name, in the caller's
	// transaction (ingest writes its imported_clubs row in the same one).
	//
	// sync-write: directory.ClubImports.ImportClub
	ImportClub(ctx context.Context, in directory.ImportedClub) (uuid.UUID, bool, error)
}

// Drafts makes an imported event an ordinary draft event of its club
// (events, L8) when the club's admin promotes it: events authorises the
// actor itself (events.event.create) and the draft is created in the
// promotion's transaction, so an imported event is never promoted without
// its draft nor a draft left behind by a failed promotion.
type Drafts interface {
	// sync-write: events.Service.CreateEvent
	CreateEvent(ctx context.Context, a authz.Actor, orgID uuid.UUID, in events.EventInput) (events.EventView, error)
}

// Sender is notify's Sender (L3): the in-app notice to a club's new admin
// that suggestions wait (club_claim.decided, approved).
type Sender interface {
	Send(ctx context.Context, m notify.Message) (uuid.UUID, error)
}

// AuditLogger is audit.Logger (every admin write, same transaction).
type AuditLogger interface {
	// sync-write: audit.Logger.Log
	Log(ctx context.Context, e audit.Event) error
}

// Orgs is orgs' org directory (L5; 01 §4.7 OrgDirectory): the club of a
// suggestion (authorisation: kind and status), the club names of the
// event cards, the slug of the new admin's notice and the admins to tell that
// their club's Instagram connection broke (BE-226).
type Orgs interface {
	Get(ctx context.Context, orgID uuid.UUID) (orgs.OrgSummary, error)
	GetMany(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]orgs.OrgSummary, error)
	ActiveRoleHolders(ctx context.Context, orgIDs []uuid.UUID, role authz.MemberRole) (map[uuid.UUID][]uuid.UUID, error)
}

// SocialFeed reads the recent posts of public social accounts (BE-221,
// R-006 §4.2): a provider call, not a page fetch, so a social source never
// goes through Fetcher or robots.txt. Adapters (social_*.go): fake (tests,
// development), and BE-222's graph_discovery (Meta Business Discovery,
// free, professional accounts only) and apify (the scraper, paid, the
// rest); BE-224's xapi (the official X API), twitterapiio (its third-party
// backup, off by default) and Apify's Facebook post scraper; ChainFeed tries
// a platform's in order; connectedFeed (instagram_feed.go) reads the accounts
// the clubs connected, over InstagramLogin. Its answer is untrusted data:
// the service keeps only the posts of the accounts it asked for, with a
// valid key, link and time (cleanPosts). Adding a provider is one adapter
// file, its name in the platform's list in config (SocialProviders,
// XProviders, FacebookProviders), one line in the wiring's
// adapters[ingest.SocialFeed] map and the contract suite
// (socialfeed_contract_test.go).
type SocialFeed interface {
	// Name is the provider's name (ingest_sources.provider_hint, the usage
	// ledger's provider): lower case letters, digits and '_'.
	Name() string
	// Recent returns the posts of req.Accounts published after each
	// account's Since, and how each account answered. Every account asked
	// for has an entry in FeedResult.Accounts. A call that fails as a
	// whole (the provider is down) is an error; FeedResult.Usage still
	// says what it cost (the provider may bill a failed run).
	Recent(ctx context.Context, req FeedRequest) (FeedResult, error)
}

// EventFeed reads the events a platform states field by field on public pages
// (BE-224, R-006 §2.3: the ones a Facebook page hosts): a provider call like
// SocialFeed's, whose answer needs no language model (social_events.go).
// Adapters: FacebookEventsFeed (Apify's event scraper, paid per event) and
// FakeEventFeed (tests, development); INGEST_SOCIAL_FACEBOOK_EVENTS_PROVIDER
// selects one. Its answer is untrusted data: the service keeps only the events
// of the pages it asked for, with a public address and a start.
type EventFeed interface {
	// Name is the provider's name (the usage ledger's provider).
	Name() string
	// Upcoming returns the events the pages of req list, and how each account
	// answered: every one asked for has an entry in EventsResult.Accounts. A
	// call that fails as a whole is an error; EventsResult.Usage still says
	// what it cost.
	Upcoming(ctx context.Context, req EventsRequest) (EventsResult, error)
}

// VideoFeed reads a YouTube channel's recent public uploads through the
// platform's official API (BE-262, Q-112): YouTube's robots.txt refuses its
// channel feeds to every robot, its Data API is the way it permits. A
// provider call, not a page fetch: robots.txt is not asked, a channel that
// opted out is never asked for (claim). Adapters (videos_*.go): data_api
// (YouTube Data API v3 with Koro's API key and its daily quota of units)
// and fake (tests, development); INGEST_YOUTUBE_PROVIDER selects one. No
// key is no VideoFeed (Deps.Videos nil): a channel's source is a feed again
// and pauses on robots, as before. Its answer is untrusted data: the
// adapter keeps only the channel's own public videos within the bounds,
// videoEvents reads them like the feed's entries. Adding a provider is one
// adapter file, its name in config.YouTubeProviders, one line in the
// wiring's adapters[ingest.VideoFeed] map and the contract suite
// (videofeed_contract_test.go).
type VideoFeed interface {
	// Name is the provider's name (metrics, logs): lower case letters,
	// digits and '_'.
	Name() string
	// Uploads returns the channel's title and its latest public videos,
	// newest first, at most req.Max. ChannelUploads.Units is what the call
	// cost of the daily quota, also when it fails. Errors: ErrChannelNotFound,
	// ErrVideoQuota, ErrVideoRateLimited, ErrVideoAuth; another error is a
	// failure of the provider (network, 5xx, an answer it cannot read).
	Uploads(ctx context.Context, req UploadsRequest) (ChannelUploads, error)
	// ChannelByHandle returns the channel a handle names (@name, as in
	// youtube.com/@name; BE-270): a channel's page only names its handle, the
	// source is its feed by ID. ChannelHandle.Units is what the call cost,
	// also when it fails. Errors: ErrChannelNotFound (no channel has it, or
	// it is no handle), ErrVideoQuota, ErrVideoRateLimited, ErrVideoAuth;
	// another error is a failure of the provider.
	ChannelByHandle(ctx context.Context, handle string) (ChannelHandle, error)
}

// InstagramLogin is the consent by which a club connects its own Instagram
// account, and what the account's token then allows (BE-226, R-006 §4.9):
// its name and its own posts, nothing else. Adapters: MetaInstagramLogin
// (Instagram API with Instagram Login) and FakeInstagramLogin (tests,
// development); INGEST_INSTAGRAM_PROVIDER selects one. Without the app's
// settings there is none (Deps.Instagram nil): nothing can be connected
// (ingest.instagram_off) and a connected source is not read. Its answers are
// untrusted data, checked as every feed's (connectedFeed, cleanPosts). Both
// adapters pass one contract suite (instagramlogin_contract_test.go).
//
// Errors a caller tells apart: errInstagramCode, errInstagramScope (Exchange);
// errInstagramRefused (the token is dead); errInstagramRate. No error carries a
// token, a code or an account.
type InstagramLogin interface {
	// AuthorizeURL is the page where the account's owner consents; the owner
	// comes back to the one configured web page with a code and state.
	AuthorizeURL(state string) string
	// Exchange turns the code of a consent into the account and its long-lived
	// token. A code works once.
	Exchange(ctx context.Context, code string) (InstagramGrant, error)
	// Renew returns a token that lives longer (Meta: another 60 days).
	Renew(ctx context.Context, a InstagramAccess) (InstagramAccess, error)
	// Account returns the account of a token, under its name now.
	Account(ctx context.Context, a InstagramAccess) (InstagramAccount, error)
	// Media returns the posts on the account's page published after since,
	// newest first, at most limit; Owner is "" for a post of its own.
	Media(ctx context.Context, a InstagramAccess, accountID string, since time.Time, limit int) ([]SocialPost, error)
	// Withdraw asks the provider to take the token back; an error means that only
	// the account's owner can, in Instagram's settings.
	Withdraw(ctx context.Context, a InstagramAccess) error
	// Signed verifies a request the provider signed about an account; anything
	// else is errInstagramSignature.
	Signed(raw string) (InstagramSigned, error)
}

// Indexer is platform/crypto's Indexer (02 §0.4): the keyed digest by which an
// account that was withdrawn is remembered without its name (BE-226;
// withdrawalKey). nil → nothing can be connected.
type Indexer interface {
	BlindIndex(purpose string, v []byte) crypto.Index
}

// Sealer is platform/crypto's Envelope (02 §0.4): the tokens of the connected
// accounts are stored sealed, under a purpose that names the account
// (InstagramPurposePrefix). nil → nothing can be connected.
type Sealer interface {
	Seal(ctx context.Context, purpose string, plaintext []byte) ([]byte, error)
	Open(ctx context.Context, purpose string, sealed []byte) ([]byte, error)
}
