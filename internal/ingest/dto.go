package ingest

import (
	"cmp"
	"time"
	"uuid"

	"koro/internal/events"
)

// The JSON shapes of the ingest operations (04 §2.25 doc patch).

// SourceLabel is the label every imported event carries on the screens
// ("Otomatik toplandı · <source_host>").
const SourceLabel = "Otomatik toplandı"

// ImportedEventClubDTO names the club of an imported event.
type ImportedEventClubDTO struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
	Slug string    `json:"slug"`
}

// ImportedEventDTO is an imported event on the public surfaces: a card
// with its source, never a Koro registration or a person. Its sign-up
// form (registration_url) and its poster (image_url, the public media
// copy) are the source's own (BE-230).
type ImportedEventDTO struct {
	ID           uuid.UUID             `json:"id"`
	Kind         string                `json:"kind" enum:"imported" doc:"Always imported: not a Koro event (no registration, no talent, no recommendation)"`
	Label        string                `json:"label" doc:"Otomatik toplandı: show it with source_host and link source_url"`
	Title        string                `json:"title"`
	StartsAt     time.Time             `json:"starts_at"`
	EndsAt       *time.Time            `json:"ends_at,omitempty"`
	AllDay       bool                  `json:"all_day" doc:"The source gives a date without a time"`
	Ended        bool                  `json:"ended" doc:"The event is over: its end has passed or, when the source gives none, the day it starts on is over (Europe/Istanbul). getImportedEvent still answers with it (show \"Sona erdi\", no registration button) until the event is deleted 7 days after its end by default, then 404; the public list never holds one (BE-242)"`
	LocationText string                `json:"location_text,omitempty" doc:"The place as the source writes it"`
	Category     string                `json:"category" enum:"workshop,talk,competition,career,social,trip,sports,culture,volunteering,other"`
	SourceURL    string                `json:"source_url"`
	SourceHost   string                `json:"source_host"`
	UniversityID uuid.UUID             `json:"university_id"`
	Club         *ImportedEventClubDTO `json:"club,omitempty"`
	// BE-230 (07 §6.2): the source line, the "new" strip, the sign-up
	// button and the poster.
	FirstSeenAt       time.Time  `json:"first_seen_at" doc:"When Koro first found it (the \"3 sa önce eklendi\" line and the newest strip)"`
	SourceKind        string     `json:"source_kind" enum:"web,instagram" doc:"web: a university's or a club's own page; instagram: a club's post (no Instagram icon, no embed)"`
	SourceHandle      string     `json:"source_handle" doc:"instagram: the account without @ (show @<handle>); web: source_host"`
	SourcePublishedAt *time.Time `json:"source_published_at,omitempty" doc:"When the source published it (the post's time); absent when unknown (most web pages)"`
	RegistrationURL   string     `json:"registration_url,omitempty" format:"uri" doc:"The event's own sign-up form when the source names one (http or https only, never a social or messaging profile): the primary button opens it in a new tab; absent: link source_url"`
	ImageURL          string     `json:"image_url,omitempty" format:"uri" doc:"The copied poster on the public media origin (never the source's CDN); absent: show the fallback cover. On the admin surface an event that is not public (pending_review, hidden, rejected, promoted) gets a signed URL valid for 5 minutes instead (read the list again for a fresh one): a poster is public only while its event is (BE-239)"`
}

// ImportedEventSuggestionDTO is an imported event as its club's admin sees it: with the
// quote the extractor cited.
type ImportedEventSuggestionDTO struct {
	ImportedEventDTO
	Evidence string `json:"evidence" doc:"The quote of the source page the event was read from"`
}

// AdminImportedEventDTO is an imported event on the admin surface.
type AdminImportedEventDTO struct {
	ImportedEventDTO
	Status       string `json:"status" enum:"imported,hidden,promoted,rejected,pending_review"`
	HiddenReason string `json:"hidden_reason,omitempty" enum:"admin,removal_request,source_withdrawn" doc:"source_withdrawn: the source cancelled the event, or no longer lists it as it was; it comes back when the source lists it again (BE-250)"`
	Evidence     string `json:"evidence" doc:"The quote of the source the event was read from"`
	// EvidenceMissing, ReviewReasons and RejectReason: the review queue
	// (Q-82, BE-233).
	EvidenceMissing []string   `json:"evidence_missing" enum:"title,starts_at,ends_at,location_text" doc:"The fields the evidence quote does not show: check them at the source (source_url)"`
	ReviewReasons   []string   `json:"review_reasons" enum:"low_confidence,evidence_incomplete,sensitive_club,club_unreviewed,unverified_club,site_suspect,person_in_title,possible_duplicate,source_changed" doc:"Why the event went to the review queue (kept after the decision; empty: public at once): low_confidence — under the publication threshold (0.75 by default); evidence_incomplete — the quote does not show the title or the date, or a field is nowhere on the page; sensitive_club — the club is of a special category; club_unreviewed — the club's category waits for a review (adminListImportedClubs); unverified_club — the source's or the organizer's match to the club is not verified; site_suspect — the page reads like spam or like a site that changed hands; person_in_title — the title may name a person; possible_duplicate — a social post's event is near a known event of its club; source_changed — the source changed or cancelled an event in a way that cannot be read for sure, or its text speaks of a change (check it at source_url)"`
	RejectReason    string     `json:"reject_reason,omitempty" enum:"not_an_event,incorrect,duplicate,wrong_club,spam,personal_data,other" doc:"A platform admin rejected it from the review queue (adminRejectImportedEvent)"`
	Confidence      float64    `json:"confidence"`
	SourceID        *uuid.UUID `json:"source_id,omitempty"`
	PromotedEventID *uuid.UUID `json:"promoted_event_id,omitempty"`
	ExpiresAt       time.Time  `json:"expires_at"`
	LastSeenAt      time.Time  `json:"last_seen_at"`
	CreatedAt       time.Time  `json:"created_at"`
}

// ImportedEventList is a page of public imported events.
type ImportedEventList struct {
	Items      []ImportedEventDTO `json:"items"`
	NextCursor string             `json:"next_cursor,omitempty"`
}

// ImportedEventSuggestionList is a page of a club's suggestions.
type ImportedEventSuggestionList struct {
	Items      []ImportedEventSuggestionDTO `json:"items"`
	NextCursor string                       `json:"next_cursor,omitempty"`
}

// AdminImportedEventList is a page of the admin's list.
type AdminImportedEventList struct {
	Items      []AdminImportedEventDTO `json:"items"`
	NextCursor string                  `json:"next_cursor,omitempty"`
}

// ImportedEventPromotedDTO is the answer of promoteImportedEvent.
type ImportedEventPromotedDTO struct {
	ImportedEventID uuid.UUID `json:"imported_event_id"`
	EventID         uuid.UUID `json:"event_id" doc:"The new draft event (getEvent, updateEvent, publishEvent)"`
}

// IngestRunDTO is one fetch of a source.
type IngestRunDTO struct {
	ID           uuid.UUID `json:"id"`
	StartedAt    time.Time `json:"started_at"`
	FinishedAt   time.Time `json:"finished_at"`
	Outcome      string    `json:"outcome" enum:"ok,unchanged,not_modified,robots_denied,blocked,http_error,fetch_error,parse_error,extract_error,unsupported"`
	HTTPStatus   *int      `json:"http_status,omitempty"`
	Bytes        int       `json:"bytes"`
	Found        int       `json:"found"`
	Created      int       `json:"created"`
	Updated      int       `json:"updated"`
	Rejected     int       `json:"rejected"`
	InputTokens  int       `json:"input_tokens"`
	OutputTokens int       `json:"output_tokens"`
	ErrorCode    string    `json:"error_code,omitempty"`
}

// IngestSourceDTO is a source on the admin surface (no body, no hash).
type IngestSourceDTO struct {
	ID            uuid.UUID  `json:"id"`
	Kind          string     `json:"kind" enum:"club_list,events,social"`
	Adapter       string     `json:"adapter"`
	Handle        string     `json:"handle,omitempty" doc:"A social source's account (kind social)"`
	URL           string     `json:"url"`
	Host          string     `json:"host"`
	Label         string     `json:"label"`
	UniversityID  uuid.UUID  `json:"university_id"`
	ClubID        *uuid.UUID `json:"club_id,omitempty"`
	ClubName      string     `json:"club_name,omitempty" doc:"The name of the club club_id"`
	ParentID      *uuid.UUID `json:"parent_id,omitempty" doc:"The source that named this one: a sitemap its page (fetched once), a club's page its calendar. Its club match goes by the parent's until a platform admin decides on it itself"`
	IntervalHours int        `json:"interval_hours" doc:"0: fetched once"`
	Enabled       bool       `json:"enabled"`
	PausedReason  string     `json:"paused_reason,omitempty" enum:"admin,failures,claimed,robots,content_mismatch,optout,match_review,connected,disconnected" doc:"connected: the club connected this Instagram account, which is read through the connection (adapter instagram_graph) instead of its public page; it cannot be enabled meanwhile (409 ingest.account_connected). disconnected: that connection ended; the connected source starts again only when the club connects it (409 ingest.instagram_not_connected), the public one when an admin enables it (not after its owner's data deletion request: 409 ingest.account_withdrawn). A public source added later for such an account starts paused the same way. robots: robots.txt refuses the page, or it is a Linktree page while reading them is off (INGEST_LINKTREE_ENABLED: no request is made). match_review: discovery found the account on the club's site or Linktree; it is not read until a platform admin confirms the match (club_verified)"`
	// BE-223: the club match and how discovery found the source.
	ClubVerified bool `json:"club_verified" doc:"A club source: its match to the club is verified (an admin added it, the official list names it, or an admin confirmed it). false: what it finds waits for review (unverified_club)"`
	// BE-273: absent unless a platform admin said so.
	ClubMatchRefused bool       `json:"club_match_refused,omitempty" doc:"true: a platform admin withdrew the match (club_verified=false by hand, here or on the source that named this one): the official list does not verify it again, only an admin does. Absent: false"`
	FoundVia         string     `json:"found_via,omitempty" enum:"official_list,club_site,linktree,import" doc:"How discovery found the source; absent: a platform admin added it"`
	ClubMatchScore   *int       `json:"club_match_score,omitempty" minimum:"0" maximum:"100" doc:"How much the account's name says it is the club's (its name 50, abbreviation 30, university 20, a club word 10); set by discovery"`
	NextRunAt        *time.Time `json:"next_run_at,omitempty"`
	FailCount        int        `json:"fail_count"`
	ZeroYieldRuns    int        `json:"zero_yield_runs" doc:"Successful runs in a row that found nothing"`
	LastError        string     `json:"last_error,omitempty"`
	LastStatus       *int       `json:"last_status,omitempty"`
	LastYield        *int       `json:"last_yield,omitempty"`
	LastFetchedAt    *time.Time `json:"last_fetched_at,omitempty"`
	LastOKAt         *time.Time `json:"last_ok_at,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
	// BE-231: the chip, the last run and the month's paid calls.
	Health     string     `json:"health" enum:"healthy,silent,failing,paused" doc:"healthy: enabled, no failure, yields; silent: enabled, no failure, but empty runs in a row (INGEST_ZERO_YIELD_ALARM); failing: its last run failed; paused: disabled"`
	LastRunAt  *time.Time `json:"last_run_at,omitempty" doc:"The start of its latest run (runs are kept 90 days)"`
	MonthCalls int        `json:"month_calls" doc:"Its paid provider calls this month (Europe/Istanbul)"`
}

// IngestSourceDetailDTO is a source with its latest runs (newest first).
type IngestSourceDetailDTO struct {
	IngestSourceDTO
	Runs []IngestRunDTO `json:"runs"`
}

// IngestSourceList is a page of sources.
type IngestSourceList struct {
	Items      []IngestSourceDTO `json:"items"`
	NextCursor string            `json:"next_cursor,omitempty"`
}

// IngestPilotResultDTO is the answer of adminAddPilotIngestSources.
type IngestPilotResultDTO struct {
	Created  int               `json:"created"`
	Existing int               `json:"existing"`
	Sources  []IngestSourceDTO `json:"sources"`
}

// ImportedClubDTO is a club seen on an official list.
type ImportedClubDTO struct {
	ClubID         uuid.UUID  `json:"club_id"`
	Name           string     `json:"name"`
	Slug           string     `json:"slug"`
	UniversityID   uuid.UUID  `json:"university_id"`
	SourceID       *uuid.UUID `json:"source_id,omitempty"`
	SourceCategory string     `json:"source_category,omitempty" doc:"The university's own category label"`
	NeedsReview    bool       `json:"needs_review" doc:"Started as other: a special category or an unknown label (adminSetClubSensitivity, updateClub)"`
	ContactEmail   string     `json:"contact_email,omitempty" doc:"The club's group address on the university's domain"`
	FirstSeenAt    time.Time  `json:"first_seen_at"`
	LastSeenAt     time.Time  `json:"last_seen_at"`
	MissingSince   *time.Time `json:"missing_since,omitempty" doc:"The list stopped naming the club"`
}

// ImportedClubList is a page of imported clubs.
type ImportedClubList struct {
	Items      []ImportedClubDTO `json:"items"`
	NextCursor string            `json:"next_cursor,omitempty"`
}

func toEventDTO(v EventView) ImportedEventDTO {
	e := v.Event
	d := ImportedEventDTO{
		ID: e.ID, Kind: "imported", Label: SourceLabel, Title: e.Title, StartsAt: e.StartsAt, EndsAt: e.EndsAt,
		AllDay: e.AllDay, Ended: v.Ended, LocationText: deref(e.LocationText), Category: string(e.Category), SourceURL: e.SourceURL,
		SourceHost: v.SourceHost, UniversityID: e.UniversityID, FirstSeenAt: e.CreatedAt,
		SourceKind: string(cmp.Or(e.SourceKind, SourceKindWeb)), SourceHandle: cmp.Or(deref(e.SourceHandle), v.SourceHost),
		SourcePublishedAt: e.SourcePublishedAt, ImageURL: v.ImageURL,
	}
	if e.RegistrationURL != nil && registrationLink(*e.RegistrationURL) {
		d.RegistrationURL = *e.RegistrationURL
	}
	if v.Club != nil {
		d.Club = &ImportedEventClubDTO{ID: v.Club.ID, Name: v.Club.Name, Slug: v.Club.Slug}
	}
	return d
}

func toSuggestionDTO(v EventView) ImportedEventSuggestionDTO {
	return ImportedEventSuggestionDTO{ImportedEventDTO: toEventDTO(v), Evidence: v.Event.Evidence}
}

func toAdminEventDTO(v EventView) AdminImportedEventDTO {
	e := v.Event
	d := AdminImportedEventDTO{
		ImportedEventDTO: toEventDTO(v), Status: string(e.Status), Evidence: e.Evidence, Confidence: e.Confidence,
		SourceID: e.SourceID, PromotedEventID: e.PromotedEventID, ExpiresAt: e.ExpiresAt, LastSeenAt: e.LastSeenAt,
		CreatedAt: e.CreatedAt, EvidenceMissing: v.EvidenceGaps, ReviewReasons: append([]string{}, e.ReviewReasons...),
	}
	if d.EvidenceMissing == nil {
		d.EvidenceMissing = []string{}
	}
	if e.HiddenReason != nil {
		d.HiddenReason = string(*e.HiddenReason)
		if withdrawn(e) {
			// Both source reasons have the same moderation and restoration rules.
			d.HiddenReason = string(HiddenBySource)
		}
	}
	if e.RejectReason != nil {
		d.RejectReason = string(*e.RejectReason)
	}
	return d
}

// toSourceDTO: clubName is the name of the source's club ("" for none).
func toSourceDTO(s Source, clubName string) IngestSourceDTO {
	d := IngestSourceDTO{
		ID: s.ID, Kind: string(s.Kind), Adapter: string(s.Adapter), URL: s.URL, Host: s.Host, Label: s.Label,
		UniversityID: s.UniversityID, ClubID: s.ClubOrgID, ParentID: s.ParentID, IntervalHours: s.IntervalSeconds / 3600,
		Enabled: s.Enabled, NextRunAt: s.NextRunAt, FailCount: s.FailCount, ZeroYieldRuns: s.ZeroYieldRuns,
		LastError: deref(s.LastError), LastStatus: s.LastStatus, LastYield: s.LastYield, LastFetchedAt: s.LastFetchedAt,
		LastOKAt: s.LastOKAt, CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt, Handle: deref(s.Handle),
	}
	if s.PausedReason != nil {
		d.PausedReason = string(*s.PausedReason)
	}
	if s.FoundVia != nil {
		d.FoundVia = string(*s.FoundVia)
	}
	d.ClubVerified, d.ClubMatchScore = s.ClubOrgID != nil && s.ClubVerified, s.ClubMatchScore
	d.ClubName, d.ClubMatchRefused = clubName, s.ClubMatchRefused
	return d
}

func toRunDTO(r Run) IngestRunDTO {
	return IngestRunDTO{
		ID: r.ID, StartedAt: r.StartedAt, FinishedAt: r.FinishedAt, Outcome: string(r.Outcome), HTTPStatus: r.HTTPStatus,
		Bytes: r.Bytes, Found: r.Found, Created: r.Created, Updated: r.Updated, Rejected: r.Rejected,
		InputTokens: r.InputTokens, OutputTokens: r.OutputTokens, ErrorCode: deref(r.ErrorCode),
	}
}

func toSourceDetail(v SourceView) IngestSourceDetailDTO {
	d := IngestSourceDetailDTO{IngestSourceDTO: withStats(toSourceDTO(v.Source, v.ClubName), v.Stats), Runs: make([]IngestRunDTO, len(v.Runs))}
	for i, r := range v.Runs {
		d.Runs[i] = toRunDTO(r)
	}
	return d
}

func toClubDTO(c ClubItem) ImportedClubDTO {
	return ImportedClubDTO{
		ClubID: c.Club.ClubOrgID, Name: c.Name, Slug: c.Slug, UniversityID: c.Club.UniversityID, SourceID: c.Club.SourceID,
		SourceCategory: deref(c.Club.SourceCategory), NeedsReview: c.Club.NeedsReview,
		ContactEmail: deref(c.Club.ContactEmail), FirstSeenAt: c.Club.FirstSeenAt, LastSeenAt: c.Club.LastSeenAt,
		MissingSince: c.Club.MissingSince,
	}
}

// QuickImportConfidenceDTO is the extractor's confidence (0–1) per field of
// a quick import draft; 0 for a field it left empty.
type QuickImportConfidenceDTO struct {
	Title    float64 `json:"title"`
	StartsAt float64 `json:"starts_at"`
	EndsAt   float64 `json:"ends_at"`
	Location float64 `json:"location"`
	Summary  float64 `json:"summary"`
	Category float64 `json:"category"`
}

// QuickImportDraftDTO is one draft of a quick import: the fields of
// createEvent the post gives (title, starts_at, ends_at, format,
// location_name, summary, category), each with a confidence. Not saved.
type QuickImportDraftDTO struct {
	Title        string                   `json:"title" doc:"At most 160 characters; never a person's name"`
	StartsAt     *time.Time               `json:"starts_at,omitempty" doc:"Europe/Istanbul; omitted when the post gives no usable date"`
	EndsAt       *time.Time               `json:"ends_at,omitempty"`
	AllDay       bool                     `json:"all_day" doc:"The post gives a date without a time: starts_at is the start of that day"`
	Format       string                   `json:"format" enum:"in_person,online"`
	LocationName string                   `json:"location_name,omitempty" doc:"The place as the post writes it (at most 200 characters)"`
	Summary      string                   `json:"summary,omitempty" doc:"One or two sentences (at most 300 characters); people only by role"`
	Category     string                   `json:"category" enum:"workshop,talk,competition,career,social,trip,sports,culture,volunteering,other"`
	Evidence     string                   `json:"evidence" doc:"The words the draft was read from: a quote of the text, or the poster's words"`
	Verified     bool                     `json:"verified" doc:"evidence is a quote of the pasted text; false: read from the poster, check every field"`
	Confidence   QuickImportConfidenceDTO `json:"confidence"`
}

// QuickImportResultDTO is the answer of a quick import.
type QuickImportResultDTO struct {
	Drafts []QuickImportDraftDTO `json:"drafts" doc:"At most 5, usually one; empty when nothing could be read (type the event in)"`
	// ImagesRead is false when posters were given but not read.
	ImagesRead bool `json:"images_read" doc:"false with file_ids: this environment's extractor does not read images (development)"`
}

func toQuickImportDTO(r QuickImportResult) QuickImportResultDTO {
	out := QuickImportResultDTO{Drafts: make([]QuickImportDraftDTO, len(r.Drafts)), ImagesRead: r.ImagesRead}
	for i, d := range r.Drafts {
		format := events.FormatInPerson
		if d.Online {
			format = events.FormatOnline
		}
		out.Drafts[i] = QuickImportDraftDTO{
			Title: d.Title, StartsAt: d.StartsAt, EndsAt: d.EndsAt, AllDay: d.AllDay, Format: string(format),
			LocationName: d.Location, Summary: d.Summary, Category: string(d.Category), Evidence: d.Evidence,
			Verified: d.Verified,
			Confidence: QuickImportConfidenceDTO{Title: round2(d.Confidence.Title), StartsAt: round2(d.Confidence.Start),
				EndsAt: round2(d.Confidence.End), Location: round2(d.Confidence.Location),
				Summary: round2(d.Confidence.Summary), Category: round2(d.Confidence.Category)},
		}
	}
	return out
}

// SocialOptOutDTO says what an opt-out changed (BE-221).
type SocialOptOutDTO struct {
	Platform      string `json:"platform" enum:"instagram,x,facebook,tiktok,linkedin,youtube,luma,meetup"`
	Handle        string `json:"handle"`
	Created       bool   `json:"created" doc:"false: the account had opted out already"`
	SourcesPaused int    `json:"sources_paused"`
	EventsHidden  int    `json:"events_hidden"`
}

// SocialOptOutItemDTO is one account that asked not to be read (BE-253).
type SocialOptOutItemDTO struct {
	Platform  string    `json:"platform" enum:"instagram,x,facebook,tiktok,linkedin,youtube,luma,meetup"`
	Handle    string    `json:"handle"`
	CreatedAt time.Time `json:"created_at"`
	Sources   int       `json:"sources" doc:"The collection sources it holds; 0: never a source, or a mistyped name"`
}

// SocialOptOutList is a page of them.
type SocialOptOutList struct {
	Items      []SocialOptOutItemDTO `json:"items"`
	NextCursor string                `json:"next_cursor,omitempty"`
}

// SocialOptOutWithdrawalDTO says what taking an opt-out back left (BE-253).
type SocialOptOutWithdrawalDTO struct {
	Platform      string `json:"platform" enum:"instagram,x,facebook,tiktok,linkedin,youtube,luma,meetup"`
	Handle        string `json:"handle"`
	SourcesPaused int    `json:"sources_paused" doc:"The account's sources, still paused (admin): enable them one by one"`
}

// BulkSocialSourceDTO is one row of adminBulkAddSocialSources (BE-222).
type BulkSocialSourceDTO struct {
	UniversityID string `json:"university_id" format:"uuid"`
	ClubID       string `json:"club_id,omitempty" format:"uuid" doc:"The club; or club_name"`
	ClubName     string `json:"club_name,omitempty" maxLength:"200" doc:"The club's name, matched within the university (kulübü, topluluğu, the parenthesised abbreviation and case ignored); used without club_id"`
	Platform     string `json:"platform,omitempty" enum:"instagram,x,facebook,tiktok,linkedin,linktree" doc:"Default instagram. linktree: the club's Linktree page, read once for the accounts it links (they wait for their match) where that is turned on, else paused (robots)"`
	Handle       string `json:"handle" minLength:"1" maxLength:"300" doc:"The account name, @name or the profile URL (linktree: the page's name or URL)"`
}

// BulkSocialRowDTO is the outcome of one row.
type BulkSocialRowDTO struct {
	Index        int        `json:"index" doc:"The row's position in the request, from 0 (adminImportSocialSources: the account's position in the file's order)"`
	Line         int        `json:"line,omitempty" doc:"adminImportSocialSources: the CSV line of the account (the header is line 1)"`
	Column       string     `json:"column,omitempty" doc:"adminImportSocialSources: the CSV column of the account"`
	Handle       string     `json:"handle,omitempty" doc:"The account read; absent when unreadable"`
	Status       string     `json:"status" enum:"created,existing,skipped"`
	Reason       string     `json:"reason,omitempty" enum:"bad_handle,university_not_found,club_missing,club_not_found,club_ambiguous,club_university_mismatch,opted_out,invalid" doc:"Why a row was skipped"`
	ClubID       *uuid.UUID `json:"club_id,omitempty"`
	ClubVerified bool       `json:"club_verified" doc:"true: the row named the club by its ID; false: matched by name (what the source finds waits for review)"`
	SourceID     *uuid.UUID `json:"source_id,omitempty"`
}

// SocialImportDTO is the body of adminImportSocialSources (BE-223).
type SocialImportDTO struct {
	UniversityID string `json:"university_id" format:"uuid" doc:"The university of every row (the file's own university column is ignored)"`
	CSV          string `json:"csv" minLength:"1" maxLength:"1048576" doc:"The research's club CSV with its header row: kulup_adi or club_name (club_id optional) and the platform columns instagram, x_twitter (x, twitter), facebook, linkedin, tiktok, linktree; other columns are ignored. A cell may hold several accounts separated by ';'; a note after a link is dropped; a cell that opens with '(' is a note"`
}

// BulkSocialResultDTO is the answer of adminBulkAddSocialSources.
type BulkSocialResultDTO struct {
	Created  int                `json:"created"`
	Existing int                `json:"existing"`
	Skipped  int                `json:"skipped"`
	Rows     []BulkSocialRowDTO `json:"rows"`
}
