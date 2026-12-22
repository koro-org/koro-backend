package ingest

import (
	"net/url"
	"slices"
	"strings"
	"time"
	"uuid"

	"koro/internal/platform/civil"
	"koro/internal/platform/db"
)

// Kind is ingest_sources.kind: what a source yields.
type Kind string

// Source kinds.
const (
	KindClubList Kind = "club_list" // a university's official club list
	KindEvents   Kind = "events"    // an events page, feed, sitemap or JSON
	// KindSocial is a club's public social account (BE-221, R-006 §4.4):
	// read through a SocialFeed provider by ingest.social_poll, never
	// fetched by ingest.fetch_due; its handle is the account.
	KindSocial Kind = "social"
)

// Valid reports whether k is a known kind.
func (k Kind) Valid() bool { return k == KindClubList || k == KindEvents || k == KindSocial }

// AdapterName is ingest_sources.adapter: the SourceAdapter that reads the
// fetched body (adapters.go).
type AdapterName string

// Adapter names (ingest_sources_adapter_chk).
const (
	AdapterHTMLPage AdapterName = "htmlpage"
	AdapterJSONAPI  AdapterName = "jsonapi"
	AdapterRSS      AdapterName = "rss"
	AdapterSitemap  AdapterName = "sitemap"
	// AdapterInstagramGraph is the Instagram account a club connected (BE-226):
	// a social source read with the club's consent (InstagramConnection),
	// opened by that alone, never by an admin or the discovery.
	AdapterInstagramGraph AdapterName = "instagram_graph"
	AdapterManualPaste    AdapterName = "manual_paste" // Aşama 2: "hızlı içe aktar", never fetched here
	AdapterClubListYTU    AdapterName = "clublist_ytu"
	AdapterClubListBOUN   AdapterName = "clublist_boun"
	AdapterClubListSU     AdapterName = "clublist_sabanci"
	AdapterClubListMETU   AdapterName = "clublist_metu"
	AdapterClubListITU    AdapterName = "clublist_itu"
	// The social accounts (KindSocial; BE-221): the platform's public
	// account read by the platform's SocialFeed (social_source.go).
	AdapterInstagramPublic AdapterName = "instagram_public"
	AdapterXPublic         AdapterName = "x_public"
	AdapterFacebookPublic  AdapterName = "facebook_public"
	// AdapterFacebookEvents reads the events a Facebook page hosts, stated
	// field by field (BE-224): the page's other source, beside its posts'.
	AdapterFacebookEvents AdapterName = "facebook_events"
	AdapterTikTokPublic   AdapterName = "tiktok_public"
	AdapterLinkedInPublic AdapterName = "linkedin_public"
	// AdapterLinktree reads a club's Linktree page once for the social
	// accounts it links (BE-223, R-006 §4.4 discovery path 3; K-8): a
	// one-off events source of a club that yields no event. Paused unless
	// Config.LinktreeEnabled.
	AdapterLinktree AdapterName = "linktree"
)

// AdapterNames lists every adapter name of the CHECK constraint.
func AdapterNames() []AdapterName {
	return []AdapterName{AdapterHTMLPage, AdapterJSONAPI, AdapterRSS, AdapterSitemap, AdapterInstagramGraph,
		AdapterManualPaste, AdapterClubListYTU, AdapterClubListBOUN, AdapterClubListSU, AdapterClubListMETU,
		AdapterClubListITU, AdapterInstagramPublic, AdapterXPublic, AdapterFacebookPublic,
		AdapterFacebookEvents, AdapterTikTokPublic, AdapterLinkedInPublic, AdapterLinktree}
}

// Valid reports whether a is a known adapter name.
func (a AdapterName) Valid() bool { return slices.Contains(AdapterNames(), a) }

// PausedReason is ingest_sources.paused_reason: why a source is disabled.
type PausedReason string

// Paused reasons.
const (
	PausedAdmin    PausedReason = "admin"    // a platform admin turned it off
	PausedFailures PausedReason = "failures" // fail_count reached the limit
	PausedClaimed  PausedReason = "claimed"  // the club claimed its profile
	PausedRobots   PausedReason = "robots"   // robots.txt refuses the URL or a redirect's target (a Linktree page: Config.LinktreeEnabled)
	// PausedContentMismatch: a club's own site no longer reads as the
	// club's (its name missing, another script, another domain; BE-216,
	// saha testi B-07): a platform admin checks it before it runs again.
	PausedContentMismatch PausedReason = "content_mismatch"
	// PausedOptOut: the account's owner asked that it not be read
	// (ingest_social_optouts, R-006 §4.8); not enabled while that holds.
	PausedOptOut PausedReason = "optout"
	// PausedMatchReview: discovery found the account on a page (the club's
	// site, its Linktree; BE-223) and its match to the club waits for a
	// platform admin (adminUpdateIngestSource club_verified): not read, and
	// not paid for, before.
	PausedMatchReview PausedReason = "match_review"
	// PausedConnected: the club connected this account (BE-226): its posts are
	// read through the connection (the instagram_graph source), not from its
	// public page.
	PausedConnected PausedReason = "connected"
	// PausedDisconnected: the connection ended (the club, the account's owner
	// in Instagram's settings, Meta, its expiry). The connected source needs a
	// new consent; the account's public source does not start by itself either
	// (R-006 §4.9): the owner withdrew from being read. An admin may start it.
	PausedDisconnected PausedReason = "disconnected"
)

// FoundVia is ingest_sources.found_via: how discovery found a club's
// social account or Linktree page (BE-223, R-006 §4.4); nil: a platform
// admin added it one by one, or it predates BE-223.
type FoundVia string

// Discovery paths.
const (
	FoundOfficialList FoundVia = "official_list" // the university's official club list (verified)
	FoundClubSite     FoundVia = "club_site"     // a link or <link rel=me> on the club's own site
	FoundLinktree     FoundVia = "linktree"      // a link on the club's Linktree page
	FoundImport       FoundVia = "import"        // adminBulkAddSocialSources, adminImportSocialSources
)

// FoundVias lists the discovery paths (ingest_sources_found_via_chk).
func FoundVias() []FoundVia {
	return []FoundVia{FoundOfficialList, FoundClubSite, FoundLinktree, FoundImport}
}

// Outcome is ingest_runs.outcome.
type Outcome string

// Run outcomes.
const (
	OutcomeOK           Outcome = "ok"            // fetched, parsed, items written
	OutcomeUnchanged    Outcome = "unchanged"     // same body hash: nothing parsed or extracted
	OutcomeNotModified  Outcome = "not_modified"  // 304 to the conditional GET
	OutcomeRobotsDenied Outcome = "robots_denied" // robots.txt refuses the URL or a redirect's target: not fetched
	OutcomeBlocked      Outcome = "blocked"       // SSRF guard: the address is not public
	OutcomeHTTPError    Outcome = "http_error"    // non-2xx answer
	OutcomeFetchError   Outcome = "fetch_error"   // network, size, time or content type
	OutcomeParseError   Outcome = "parse_error"   // the adapter could not read the body
	OutcomeExtractError Outcome = "extract_error" // the extractor failed
	OutcomeUnsupported  Outcome = "unsupported"   // an adapter that never fetches (manual_paste), or no provider reads it
)

// Failed reports whether the outcome counts towards fail_count.
func (o Outcome) Failed() bool {
	switch o {
	case OutcomeOK, OutcomeUnchanged, OutcomeNotModified:
		return false
	}
	return true
}

// Status is imported_events.status.
type Status string

// Imported event statuses.
const (
	StatusImported Status = "imported" // shown on the public surfaces
	StatusHidden   Status = "hidden"   // hidden by a platform admin or a removal request
	StatusPromoted Status = "promoted" // the club's admin made it a draft event
	StatusRejected Status = "rejected" // the club's admin declined it
	// StatusPendingReview: the event waits in the review queue for one or
	// more ReviewReasons (Q-82, BE-233): not public until a platform admin
	// approves it (imported), rejects it or hides it.
	StatusPendingReview Status = "pending_review"
)

// Valid reports whether s is a known status.
func (s Status) Valid() bool {
	return s == StatusImported || s == StatusHidden || s == StatusPromoted || s == StatusRejected ||
		s == StatusPendingReview
}

// ReviewReason is one entry of imported_events.review_reasons: why an
// event went to the review queue instead of the public lists (Q-82,
// DOC-004 Ç-2, BE-233; review.go). Accuracy first: an event is public at
// once only when none applies.
type ReviewReason string

// Review reasons, in the order an event lists them.
const (
	// ReviewLowConfidence: the extractor was less sure than
	// INGEST_PUBLISH_CONFIDENCE.
	ReviewLowConfidence ReviewReason = "low_confidence"
	// ReviewEvidenceIncomplete: the evidence check failed: the quote does
	// not show the title or the date, or the time, the end or the place is
	// nowhere on the page.
	ReviewEvidenceIncomplete ReviewReason = "evidence_incomplete"
	// ReviewSensitiveClub: the club is of a special category.
	ReviewSensitiveClub ReviewReason = "sensitive_club"
	// ReviewClubUnreviewed: the club's category (maybe a special one, never
	// set automatically) waits for a platform admin.
	ReviewClubUnreviewed ReviewReason = "club_unreviewed"
	// ReviewUnverifiedClub: the match to the club is not verified: the
	// source's (Source.ClubVerified, R-006 §4.7), the organizer's (its name is
	// not on the page) or a shared post's (it belongs to an account that is no
	// source, or whose source is off; BE-261, shared_club.go).
	ReviewUnverifiedClub ReviewReason = "unverified_club"
	// ReviewSiteSuspect: the page reads like spam or like a site that
	// changed hands (gambling words, another script; BE-216 B-07).
	ReviewSiteSuspect ReviewReason = "site_suspect"
	// ReviewPersonInTitle: the title may name a person (BE-219,
	// titleNamesPerson; broader than the mask).
	ReviewPersonInTitle ReviewReason = "person_in_title"
	// ReviewPossibleDuplicate: a social post's event is near a known event
	// of its club (same day, start within 90 minutes, a title trigram
	// similarity between dupMaybe and dupMerge; BE-221 tekilleştirme v2,
	// 000196).
	ReviewPossibleDuplicate ReviewReason = "possible_duplicate"
	// ReviewSourceChanged: the source changed or cancelled an event in a way
	// that cannot be read for sure, or its text speaks of a cancellation or a
	// change (BE-250, changes.go): the event was public, or another date of
	// it is.
	ReviewSourceChanged ReviewReason = "source_changed"
)

// ReviewReasons lists the review reasons (imported_events_review_reasons_chk).
func ReviewReasons() []ReviewReason {
	return []ReviewReason{ReviewLowConfidence, ReviewEvidenceIncomplete, ReviewSensitiveClub, ReviewClubUnreviewed,
		ReviewUnverifiedClub, ReviewSiteSuspect, ReviewPersonInTitle, ReviewPossibleDuplicate, ReviewSourceChanged}
}

// RejectReason is imported_events.reject_reason: the platform admin's
// ready-made reason for rejecting an event of the review queue.
type RejectReason string

// Reject reasons.
const (
	RejectNotAnEvent   RejectReason = "not_an_event"  // news, a deadline, an announcement
	RejectIncorrect    RejectReason = "incorrect"     // a wrong date, time or place
	RejectDuplicate    RejectReason = "duplicate"     // listed already
	RejectWrongClub    RejectReason = "wrong_club"    // not this club's event
	RejectSpam         RejectReason = "spam"          // spam or a site that changed hands
	RejectPersonalData RejectReason = "personal_data" // it names a person
	RejectOther        RejectReason = "other"
)

// RejectReasons lists the reject reasons (imported_events_reject_reason_chk).
func RejectReasons() []RejectReason {
	return []RejectReason{RejectNotAnEvent, RejectIncorrect, RejectDuplicate, RejectWrongClub, RejectSpam,
		RejectPersonalData, RejectOther}
}

// Valid reports whether r is a known reject reason.
func (r RejectReason) Valid() bool { return slices.Contains(RejectReasons(), r) }

// HiddenReason is imported_events.hidden_reason.
type HiddenReason string

// Hidden reasons.
const (
	HiddenByAdmin   HiddenReason = "admin"
	HiddenByRequest HiddenReason = "removal_request"
	// HiddenBySource: the source cancelled the event, or no longer lists it as
	// it was (BE-250). The source may bring it back; an admin's or a
	// requester's hide it never undoes.
	HiddenBySource HiddenReason = "source_withdrawn"
	// HiddenBySourceCancellation: an explicit cancellation of an event
	// that was public. A withdrawal of a queued event never carries it.
	HiddenBySourceCancellation HiddenReason = "source_cancelled"
)

// Category is imported_events.category: the events.category values (an
// imported event never carries a sensitive flag; "other" when unknown).
type Category string

// Categories lists the accepted categories (imported_events_category_chk).
func Categories() []Category {
	return []Category{"workshop", "talk", "competition", "career", "social", "trip", "sports", "culture",
		"volunteering", "other"}
}

// Valid reports whether c is a known category.
func (c Category) Valid() bool { return slices.Contains(Categories(), c) }

// CategoryOther is the default category.
const CategoryOther Category = "other"

// SourceKind is imported_events.source_kind (BE-230): where an event was
// read.
type SourceKind string

// Source kinds.
const (
	// SourceKindWeb: a university's or a club's own page (the default).
	SourceKindWeb SourceKind = "web"
	// SourceKindInstagram: a club's post; source_handle names the account.
	SourceKindInstagram SourceKind = "instagram"
)

// maxURLLen bounds the URLs an imported event keeps (source_url,
// registration_url).
const maxURLLen = 2048

// publicHTTPURL reports whether s is a link the public surfaces may show
// (imported_events_registration_url_chk): http or https, a host, no
// credentials, no white space, at most 2048 bytes. A javascript:, data: or
// relative link never reaches a page.
func publicHTTPURL(s string) bool {
	if len(s) > maxURLLen || strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil &&
		(strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://"))
}

// registrationLink reports whether s may be shown as an event's sign-up
// form: a public http(s) link (publicHTTPURL) that is not a social or
// messaging profile (socialHosts): wa.me/<number>, t.me/<user> or a
// person's account names a person, never a form.
func registrationLink(s string) bool {
	if !publicHTTPURL(s) {
		return false
	}
	u, _ := url.Parse(s)
	return socialHost(u) == ""
}

// Source is one ingest_sources row.
type Source struct {
	ID              uuid.UUID     `gorm:"type:uuid;column:id;primaryKey"`
	Kind            Kind          `gorm:"column:kind"`
	Adapter         AdapterName   `gorm:"column:adapter"`
	URL             string        `gorm:"column:url"`
	Host            string        `gorm:"column:host"`
	Label           string        `gorm:"column:label"`
	UniversityID    uuid.UUID     `gorm:"type:uuid;column:university_id"`
	ClubOrgID       *uuid.UUID    `gorm:"type:uuid;column:club_org_id"`
	ParentID        *uuid.UUID    `gorm:"type:uuid;column:parent_id"`
	IntervalSeconds int           `gorm:"column:interval_seconds"`
	Enabled         bool          `gorm:"column:enabled"`
	PausedReason    *PausedReason `gorm:"column:paused_reason"`
	NextRunAt       *time.Time    `gorm:"column:next_run_at"`
	ETag            *string       `gorm:"column:etag"`
	LastModified    *string       `gorm:"column:last_modified"`
	ContentHash     []byte        `gorm:"column:content_hash"`
	FailCount       int           `gorm:"column:fail_count"`
	ZeroYieldRuns   int           `gorm:"column:zero_yield_runs"`
	LastError       *string       `gorm:"column:last_error"`
	LastStatus      *int          `gorm:"column:last_status"`
	LastYield       *int          `gorm:"column:last_yield"`
	LastFetchedAt   *time.Time    `gorm:"column:last_fetched_at"`
	LastOKAt        *time.Time    `gorm:"column:last_ok_at"`
	// ClubVerified: the source's match to ClubOrgID is verified (a platform
	// admin added it for the club, or the official list named the site;
	// BE-233, R-006 §4.7). false (the zero value) sends every event of a
	// club source to the review queue: a new way of finding sources is
	// unverified until it says otherwise.
	ClubVerified bool `gorm:"column:club_verified"`
	// ClubMatchRefused: a platform admin withdrew the match (club_verified
	// false by hand; BE-270): the official list does not verify it again.
	ClubMatchRefused bool `gorm:"column:club_match_refused"`
	// ClubMatchDecided: a platform admin decided on this source's match
	// itself (club_verified by hand; BE-273): the decision on the source that
	// named it (ParentID), which the match otherwise goes by, leaves it alone.
	ClubMatchDecided bool `gorm:"column:club_match_decided"`
	// FoundVia is how discovery found the source (BE-223; nil: an admin
	// added it, or before BE-223).
	FoundVia *FoundVia `gorm:"column:found_via"`
	// ClubMatchScore is how much the account's name says it is the club's
	// (0–100, clubMatchScore; BE-223): set by discovery for a club source.
	ClubMatchScore *int `gorm:"column:club_match_score"`
	// Handle is a social source's account (lower case; KindSocial only).
	Handle *string `gorm:"column:handle"`
	// ProviderHint is the chain link that reads the account because an
	// earlier one cannot (Business Discovery's not_professional; BE-222):
	// a chain starts there next time. KindSocial only.
	ProviderHint *string `gorm:"column:provider_hint"`
	// PlatformAccountID is the account's numeric ID on its platform (BE-224;
	// X reads by it): looked up once, so that it is paid for once and the
	// account stays the same one should its name change hands. KindSocial only.
	PlatformAccountID *string `gorm:"column:platform_account_id"`
	// CursorAt is the time of the newest post of the account processed so
	// far: the next poll asks only for later ones (KindSocial only).
	CursorAt  *time.Time `gorm:"column:cursor_at"`
	CreatedAt time.Time  `gorm:"column:created_at;->"`
	UpdatedAt time.Time  `gorm:"column:updated_at;->"`
}

// TableName implements gorm's Tabler.
func (Source) TableName() string { return "ingest_sources" }

// Interval returns the fetch period (0: fetched once).
func (s Source) Interval() time.Duration { return time.Duration(s.IntervalSeconds) * time.Second }

// oneOff reports whether s is a page a list or a sitemap named: an event's
// own page.
func (s Source) oneOff() bool { return s.ParentID != nil && s.IntervalSeconds == 0 }

// Run is one ingest_runs row.
type Run struct {
	ID           uuid.UUID `gorm:"type:uuid;column:id;primaryKey"`
	SourceID     uuid.UUID `gorm:"type:uuid;column:source_id"`
	StartedAt    time.Time `gorm:"column:started_at"`
	FinishedAt   time.Time `gorm:"column:finished_at"`
	Outcome      Outcome   `gorm:"column:outcome"`
	HTTPStatus   *int      `gorm:"column:http_status"`
	Bytes        int       `gorm:"column:bytes"`
	Found        int       `gorm:"column:found"`
	Created      int       `gorm:"column:created"`
	Updated      int       `gorm:"column:updated"`
	Rejected     int       `gorm:"column:rejected"`
	InputTokens  int       `gorm:"column:input_tokens"`
	OutputTokens int       `gorm:"column:output_tokens"`
	ErrorCode    *string   `gorm:"column:error_code"`
}

// TableName implements gorm's Tabler.
func (Run) TableName() string { return "ingest_runs" }

// ImportedClub is one imported_clubs row: a club seen on an official list.
type ImportedClub struct {
	ClubOrgID      uuid.UUID  `gorm:"type:uuid;column:club_org_id;primaryKey"`
	UniversityID   uuid.UUID  `gorm:"type:uuid;column:university_id"`
	SourceID       *uuid.UUID `gorm:"type:uuid;column:source_id"`
	NameKey        string     `gorm:"column:name_key"`
	SourceCategory *string    `gorm:"column:source_category"`
	NeedsReview    bool       `gorm:"column:needs_review"`
	ContactEmail   *string    `gorm:"column:contact_email"`
	FirstSeenAt    time.Time  `gorm:"column:first_seen_at"`
	LastSeenAt     time.Time  `gorm:"column:last_seen_at"`
	MissingSince   *time.Time `gorm:"column:missing_since"`
	CreatedAt      time.Time  `gorm:"column:created_at;->"`
	UpdatedAt      time.Time  `gorm:"column:updated_at;->"`
}

// TableName implements gorm's Tabler.
func (ImportedClub) TableName() string { return "imported_clubs" }

// ImportedEvent is one imported_events row.
type ImportedEvent struct {
	ID              uuid.UUID     `gorm:"type:uuid;column:id;primaryKey"`
	SourceID        *uuid.UUID    `gorm:"type:uuid;column:source_id"`
	UniversityID    uuid.UUID     `gorm:"type:uuid;column:university_id"`
	ClubOrgID       *uuid.UUID    `gorm:"type:uuid;column:club_org_id"`
	Status          Status        `gorm:"column:status"`
	HiddenReason    *HiddenReason `gorm:"column:hidden_reason"`
	Title           string        `gorm:"column:title"`
	StartsAt        time.Time     `gorm:"column:starts_at"`
	EndsAt          *time.Time    `gorm:"column:ends_at"`
	AllDay          bool          `gorm:"column:all_day"`
	LocationText    *string       `gorm:"column:location_text"`
	Category        Category      `gorm:"column:category"`
	SourceURL       string        `gorm:"column:source_url"`
	Evidence        string        `gorm:"column:evidence"`
	Confidence      float64       `gorm:"column:confidence"`
	Fingerprint     []byte        `gorm:"column:fingerprint"`
	PromotedEventID *uuid.UUID    `gorm:"type:uuid;column:promoted_event_id"`
	ExpiresAt       time.Time     `gorm:"column:expires_at"`
	LastSeenAt      time.Time     `gorm:"column:last_seen_at"`
	// ReviewReasons are the ReviewReason values that sent the event to the
	// review queue (set when it was first stored, kept after the decision);
	// empty for an event that was public at once.
	ReviewReasons db.TextArray `gorm:"column:review_reasons;type:text[]"`
	// RejectReason is the platform admin's reason when it rejected the
	// event from the queue (nil: a club's own rejection, or not rejected).
	RejectReason *RejectReason `gorm:"column:reject_reason"`
	CreatedAt    time.Time     `gorm:"column:created_at;->"`
	UpdatedAt    time.Time     `gorm:"column:updated_at;->"`
	// BE-230 (000195): the source's facts, the sign-up form and the poster.
	// SourceKind "" is stored as web (InsertEvent). SourceHandle is the
	// Instagram account without "@" (nil for web). RegistrationURL is http
	// or https. ImageFileID is the copied poster (files' public media) and
	// ImageSourceID the source it was copied from, which need not be SourceID
	// (BE-257, 000207; nil with a poster: not known, the poster is not kept).
	SourceKind        SourceKind `gorm:"column:source_kind"`
	SourceHandle      *string    `gorm:"column:source_handle"`
	SourcePublishedAt *time.Time `gorm:"column:source_published_at"`
	RegistrationURL   *string    `gorm:"column:registration_url"`
	ImageFileID       *uuid.UUID `gorm:"type:uuid;column:image_file_id"`
	ImageSourceID     *uuid.UUID `gorm:"type:uuid;column:image_source_id"`
	// BE-260 (000208): the account the post behind the event belongs to, and
	// the one the poster was copied from, when it is not the source's own
	// (accountKey, shared_posts.go). Never shown.
	OwnerKey      []byte `gorm:"column:owner_key"`
	ImageOwnerKey []byte `gorm:"column:image_owner_key"`
}

// TableName implements gorm's Tabler.
func (ImportedEvent) TableName() string { return "imported_events" }

// End returns the event's end, its start when it has none.
func (e ImportedEvent) End() time.Time {
	if e.EndsAt != nil {
		return *e.EndsAt
	}
	return e.StartsAt
}

// Ended reports whether e is over at now, as the public page says it
// (BE-242): once its end has passed; without an end, once the day it
// starts on is over (Europe/Istanbul) — the source did not say how long it
// lasts, so a 18:00 event is not "ended" at 18:01, nor an all-day one at
// midnight. The public list keeps its own rule (End).
func (e ImportedEvent) Ended(now time.Time) bool {
	if e.EndsAt != nil {
		return !e.EndsAt.After(now)
	}
	return civil.Today(e.StartsAt).Before(civil.Today(now))
}

// PostOutcome is ingest_social_posts.outcome: what became of a post.
type PostOutcome string

// Post outcomes.
const (
	PostFiltered PostOutcome = "filtered" // no event signal (or too old): the extractor never saw it
	PostNoEvent  PostOutcome = "no_event" // the extractor found no event in it
	PostImported PostOutcome = "imported" // an event of it is public
	PostQueued   PostOutcome = "queued"   // its events wait for review (pending_review)
	PostMerged   PostOutcome = "merged"   // its event was already known (another source or post)
	PostRejected PostOutcome = "rejected" // the extractor's answer failed validation
)

// PostOutcomes lists the outcomes (ingest_social_posts_outcome_chk).
func PostOutcomes() []PostOutcome {
	return []PostOutcome{PostFiltered, PostNoEvent, PostImported, PostQueued, PostMerged, PostRejected}
}

// SocialPostRow is one ingest_social_posts row: a processed post, without
// its text or images (R-006 §4.5; deleted SocialPostRetention after).
type SocialPostRow struct {
	Platform      Platform    `gorm:"column:platform;primaryKey"`
	ExternalID    string      `gorm:"column:external_id;primaryKey"`
	SourceID      uuid.UUID   `gorm:"type:uuid;column:source_id"`
	PostedAt      time.Time   `gorm:"column:posted_at"`
	CaptionSHA256 []byte      `gorm:"column:caption_sha256"`
	ProcessedAt   time.Time   `gorm:"column:processed_at"`
	Outcome       PostOutcome `gorm:"column:outcome"`
}

// TableName implements gorm's Tabler.
func (SocialPostRow) TableName() string { return "ingest_social_posts" }

// ImportedEventSource is one imported_event_sources row: another source
// that saw an event (tekilleştirme v2, R-006 §4.6); the first is
// imported_events.source_id.
type ImportedEventSource struct {
	ImportedEventID uuid.UUID `gorm:"type:uuid;column:imported_event_id;primaryKey"`
	SourceID        uuid.UUID `gorm:"type:uuid;column:source_id;primaryKey"`
	URL             string    `gorm:"column:url"`
	SeenAt          time.Time `gorm:"column:seen_at"`
}

// TableName implements gorm's Tabler.
func (ImportedEventSource) TableName() string { return "imported_event_sources" }

// RecordKind is imported_event_records.kind.
type RecordKind string

// Record kinds.
const (
	// RecordCurrent: what a source last said of an event.
	RecordCurrent RecordKind = "record"
	// RecordFormer: the fingerprint an event had before its source moved it.
	RecordFormer RecordKind = "former"
)

// EventRecord is one imported_event_records row (BE-250): the last statement
// of a source about an event, found again by the source's own identity of it.
type EventRecord struct {
	Key             []byte     `gorm:"column:record_key;primaryKey"`
	Kind            RecordKind `gorm:"column:kind;primaryKey"`
	SourceID        uuid.UUID  `gorm:"type:uuid;column:source_id"`
	ImportedEventID uuid.UUID  `gorm:"type:uuid;column:imported_event_id"`
	GroupKey        []byte     `gorm:"column:group_key"` // the series it belongs to; nil for none
	Title           string     `gorm:"column:title"`
	StartsAt        time.Time  `gorm:"column:starts_at"`
	EndsAt          *time.Time `gorm:"column:ends_at"`
	AllDay          bool       `gorm:"column:all_day"`
	LocationText    *string    `gorm:"column:location_text"`
	Withdrawn       bool       `gorm:"column:withdrawn"`
	SeenAt          time.Time  `gorm:"column:seen_at"`
}

// TableName implements gorm's Tabler.
func (EventRecord) TableName() string { return "imported_event_records" }

// SocialOptOut is one ingest_social_optouts row: an account whose owner
// asked that it not be read (R-006 §4.8). While the row is there no source of it
// runs and none is added; it goes only when an admin takes the request back
// (Q-97; optouts.go).
type SocialOptOut struct {
	Platform  Platform  `gorm:"column:platform;primaryKey"`
	Handle    string    `gorm:"column:handle;primaryKey"`
	CreatedAt time.Time `gorm:"column:created_at"`
}

// TableName implements gorm's Tabler.
func (SocialOptOut) TableName() string { return "ingest_social_optouts" }

// ConnectionStatus is ingest_instagram_connections.status.
type ConnectionStatus string

// Connection statuses.
const (
	ConnectionActive ConnectionStatus = "active" // the token is there
	ConnectionEnded  ConnectionStatus = "ended"  // it is deleted; a new consent starts anew
)

// EndedReason is ingest_instagram_connections.ended_reason: who or what ended a
// connection.
type EndedReason string

// Ended reasons.
const (
	EndedByClub       EndedReason = "disconnected" // a club_admin disconnected it
	EndedOptOut       EndedReason = "optout"       // the account's owner asked that it not be read
	EndedOrgClosed    EndedReason = "org_closed"   // the club was closed
	EndedDeauthorized EndedReason = "deauthorized" // Meta said that the owner removed Koro
	EndedRefused      EndedReason = "refused"      // Meta refused the token
	EndedExpired      EndedReason = "expired"      // the token was not renewed in time
	EndedClaimed      EndedReason = "claimed"      // the club's profile went to a new admin
	EndedIdle         EndedReason = "idle"         // it was not read for idleConnection
	EndedMoved        EndedReason = "moved"        // the account's owner connected it to another club
)

// EndedReasons lists the ended reasons
// (ingest_instagram_connections_ended_reason_chk).
func EndedReasons() []EndedReason {
	return []EndedReason{EndedByClub, EndedOptOut, EndedOrgClosed, EndedDeauthorized, EndedRefused, EndedExpired,
		EndedClaimed, EndedIdle, EndedMoved}
}

// brokenReasons are the ends the club did not choose: its admins are told.
var brokenReasons = []EndedReason{EndedDeauthorized, EndedRefused, EndedExpired, EndedClaimed, EndedIdle, EndedMoved}

// Broken reports whether the connection ended without the club's doing.
func (r EndedReason) Broken() bool { return slices.Contains(brokenReasons, r) }

// InstagramConnection is one ingest_instagram_connections row (BE-226): a
// club's consent to read its Instagram account, beside the source it opened.
type InstagramConnection struct {
	SourceID  uuid.UUID `gorm:"type:uuid;column:source_id;primaryKey"`
	ClubOrgID uuid.UUID `gorm:"type:uuid;column:club_org_id"`
	// AccountID and ScopedID are the account's two IDs (InstagramAccount);
	// Username its name when last read, the source's handle.
	AccountID string           `gorm:"column:account_id"`
	ScopedID  *string          `gorm:"column:scoped_id"`
	Username  string           `gorm:"column:username"`
	Status    ConnectionStatus `gorm:"column:status"`
	// IdleSince: the source is not read since then (an admin stopped it, the
	// club is suspended): its token is not renewed, and it ends after
	// idleConnection. EndedReason, EndedAt: an ended connection's. ToldAt: its
	// club's admins were told (Broken).
	IdleSince   *time.Time   `gorm:"column:idle_since"`
	EndedReason *EndedReason `gorm:"column:ended_reason"`
	// AccessTokenEnc is the sealed token (Sealer, InstagramPurposePrefix +
	// AccountID); nil once ended. TokenRenewedAt is when this token was given: a
	// run that met a dead token ends the connection only if it is still that one.
	AccessTokenEnc []byte     `gorm:"column:access_token_enc"`
	TokenExpiresAt *time.Time `gorm:"column:token_expires_at"`
	TokenRenewedAt *time.Time `gorm:"column:token_renewed_at"`
	ConnectedAt    time.Time  `gorm:"column:connected_at"`
	EndedAt        *time.Time `gorm:"column:ended_at"`
	ToldAt         *time.Time `gorm:"column:told_at"`
	CreatedAt      time.Time  `gorm:"column:created_at;->"`
	UpdatedAt      time.Time  `gorm:"column:updated_at;->"`
}

// TableName implements gorm's Tabler.
func (InstagramConnection) TableName() string { return "ingest_instagram_connections" }

// Active reports whether the connection reads its account.
func (c InstagramConnection) Active() bool { return c.Status == ConnectionActive }

// end returns c ended for why at now: without its token.
func (c InstagramConnection) end(why EndedReason, now time.Time) InstagramConnection {
	c.Status, c.EndedReason, c.EndedAt, c.ToldAt = ConnectionEnded, &why, &now, nil
	c.AccessTokenEnc, c.TokenExpiresAt, c.TokenRenewedAt, c.IdleSince = nil, nil, nil, nil
	return c
}

// InstagramWithdrawal is one ingest_instagram_withdrawals row: an account whose
// connection ended is not read from its public page by itself either, whenever
// that page becomes a source. Its name is kept as a keyed digest only
// (withdrawalKey).
type InstagramWithdrawal struct {
	AccountKey []byte `gorm:"column:account_key;primaryKey"`
	// KeyID is the key of AccountKey (crypto.Index.KeyID).
	KeyID *string `gorm:"column:account_key_id"`
	// Final: the account's owner had its data deleted: only a new consent lifts
	// it. Else a platform admin who enables the page does too.
	Final     bool      `gorm:"column:final"`
	CreatedAt time.Time `gorm:"column:created_at"`
}

// TableName implements gorm's Tabler.
func (InstagramWithdrawal) TableName() string { return "ingest_instagram_withdrawals" }

// InstagramDeletionRequest is one ingest_instagram_deletions row: a data
// deletion request of Meta, stored before anything is deleted, so that one that
// fails is tried again (ingest.instagram_upkeep).
type InstagramDeletionRequest struct {
	Code string `gorm:"column:code;primaryKey"` // the confirmation code
	// AccountID is one of the account's two IDs; nil once it is done.
	AccountID  *string    `gorm:"column:account_id"`
	SignedAt   time.Time  `gorm:"column:signed_at"`
	ReceivedAt time.Time  `gorm:"column:received_at"`
	DoneAt     *time.Time `gorm:"column:done_at"`
}

// TableName implements gorm's Tabler.
func (InstagramDeletionRequest) TableName() string { return "ingest_instagram_deletions" }
