package ingest

import (
	"context"
	"errors"
	"time"
	"uuid"
)

// ErrNotFound is returned by the stores for a missing row; the service maps
// it to the 404 of the operation.
var errNotFound = errors.New("ingest: not found")

// Store is the persistence of the ingest module, split by aggregate (05 §2.2:
// the sources and their runs, the imported clubs, the imported events). The
// GORM store (store_gorm.go) and the in-memory store (store_mem.go) pass the
// same contract suite (store_contract_test.go). Every store method joins the
// transaction carried by ctx (db.Conn).
type Store interface {
	SourceStore
	RunStore
	ClubStore
	EventStore
	RecordStore
	UsageStore
	SocialStore
	OptOutStore
	InstagramStore
}

// SourceFilter narrows ListSources (adminListIngestSources).
type SourceFilter struct {
	UniversityID *uuid.UUID
	ClubOrgID    *uuid.UUID
	Kind         Kind
	Enabled      *bool
	// Health keeps the sources of one health (BE-231); SilentAfter is the
	// zero-yield run count from which a source is silent (Source.Health).
	Health      SourceHealth
	SilentAfter int
	// Handle keeps the social sources of one account (BE-221).
	Handle string
	// ClubVerified keeps the club sources whose match to the club is (true)
	// or is not (false: the match queue; BE-223) verified.
	ClubVerified *bool
	// ClubMatchRefused keeps the club sources whose match a platform admin
	// withdrew (true) or did not (false); BE-273.
	ClubMatchRefused *bool
	// Domains keeps the sources whose host is one of the domains or a
	// subdomain of one (BE-225: the sources on a feed platform).
	Domains []string
}

// SourceStore persists ingest_sources.
type SourceStore interface {
	// InsertSource writes s unless a source with its URL exists; created
	// reports which, and the stored row is returned either way.
	InsertSource(ctx context.Context, s Source) (row Source, created bool, err error)
	// GetSource returns a source or errNotFound.
	GetSource(ctx context.Context, id uuid.UUID) (Source, error)
	// LockSource returns a source locked against other writers (in a
	// transaction; a row that refers to it may still be written) or errNotFound.
	LockSource(ctx context.Context, id uuid.UUID) (Source, error)
	// ListSources returns the sources after the ID after (creation order).
	ListSources(ctx context.Context, f SourceFilter, after *uuid.UUID, limit int) ([]Source, error)
	// LockDescendants returns the sources id named, the ones those named and
	// so on (parent_id), by ID and locked in that order as LockSource does.
	LockDescendants(ctx context.Context, id uuid.UUID) ([]Source, error)
	// DueSources returns enabled sources whose next_run_at is at or before
	// now, earliest first.
	DueSources(ctx context.Context, now time.Time, limit int) ([]Source, error)
	// HostLastFetched returns the latest last_fetched_at of the sources of
	// each host (a host never fetched has no key): the per-host gap.
	HostLastFetched(ctx context.Context, hosts []string) (map[string]time.Time, error)
	// UpdateSource writes the mutable columns of s (schedule, state,
	// counters, enabled/paused_reason, the club match's verification).
	UpdateSource(ctx context.Context, s Source) error
	// SetClubMatch writes the club match of the sources ids: verified or not,
	// refused or not. Whose decision it was stays as it is.
	SetClubMatch(ctx context.Context, ids []uuid.UUID, verified, refused bool) error
	// PauseClubSources disables the enabled sources of a club with reason
	// and returns how many it changed; not its connected Instagram account, which
	// goes by its connection (BE-226).
	PauseClubSources(ctx context.Context, clubOrgID uuid.UUID, reason PausedReason) (int, error)
	// DeleteFetchedChildren deletes up to limit one-off sources a sitemap
	// named (parent_id set, interval 0) last fetched before before. One whose
	// match an admin decided on stays (ClubMatchDecided): named again, it
	// would be new and go by its parent's.
	DeleteFetchedChildren(ctx context.Context, before time.Time, limit int) (int, error)
	// SourcesByID returns the sources of ids that exist (BE-231: the
	// sources of a page of runs).
	SourcesByID(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]Source, error)
	// CountSourcesByHealth counts every source by its health
	// (Source.Health with silentAfter).
	CountSourcesByHealth(ctx context.Context, silentAfter int) (HealthCounts, error)
}

// RunAfter is the keyset position of the run list, newest first
// (started_at DESC, id DESC).
type RunAfter struct {
	StartedAt time.Time
	ID        uuid.UUID
}

// RunFilter narrows ListAllRuns (adminListIngestRuns). Outcomes empty: any.
type RunFilter struct {
	Outcomes     []Outcome
	SourceID     *uuid.UUID
	UniversityID *uuid.UUID // the source's university
	From         *time.Time // started_at ≥ From
	To           *time.Time // started_at < To
}

// RunStore persists ingest_runs.
type RunStore interface {
	// InsertRun writes one run.
	InsertRun(ctx context.Context, r Run) error
	// ListRuns returns the latest runs of a source, newest first.
	ListRuns(ctx context.Context, sourceID uuid.UUID, limit int) ([]Run, error)
	// DeleteRunsBefore deletes up to limit runs started before before.
	DeleteRunsBefore(ctx context.Context, before time.Time, limit int) (int, error)
	// ListAllRuns returns the runs of every source matching f after after,
	// newest first (BE-231).
	ListAllRuns(ctx context.Context, f RunFilter, after *RunAfter, limit int) ([]Run, error)
	// LastRunStarts returns the latest started_at of the runs of each
	// source of ids (a source without a run has no key).
	LastRunStarts(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]time.Time, error)
	// LastRunAt returns the latest started_at of every run (nil: none).
	LastRunAt(ctx context.Context) (*time.Time, error)
}

// ImportedClubFilter narrows ListImportedClubs.
type ImportedClubFilter struct {
	UniversityID *uuid.UUID
	NeedsReview  *bool
}

// ClubStore persists imported_clubs.
type ClubStore interface {
	// GetImportedClub returns the row of a club or errNotFound.
	GetImportedClub(ctx context.Context, clubOrgID uuid.UUID) (ImportedClub, error)
	// FindImportedClub returns the row of a university's club by its name
	// key (directory.ClubNameKey) or errNotFound.
	FindImportedClub(ctx context.Context, universityID uuid.UUID, nameKey string) (ImportedClub, error)
	// ListImportedClubs returns the rows matching f after the club after
	// (by club_org_id).
	ListImportedClubs(ctx context.Context, f ImportedClubFilter, after *uuid.UUID, limit int) ([]ImportedClub, error)
	// MarkClubReviewed clears needs_review of a club (errNotFound when the
	// club has no row).
	MarkClubReviewed(ctx context.Context, clubOrgID uuid.UUID) error
	// UpsertImportedClub inserts c or updates the row of its club (source,
	// key, labels, e-mail, last_seen_at; missing_since cleared; first_seen_at
	// and needs_review kept once set unless c clears review).
	UpsertImportedClub(ctx context.Context, c ImportedClub) error
	// MarkMissingClubs sets missing_since = now on the clubs of a source not
	// seen since seenBefore (the list dropped them) and returns how many.
	MarkMissingClubs(ctx context.Context, sourceID uuid.UUID, seenBefore, now time.Time) (int, error)
}

// EventAfter is the keyset position of the event lists (starts_at, id).
type EventAfter struct {
	StartsAt time.Time
	ID       uuid.UUID
}

// EventFilter narrows the imported event lists. Statuses empty: any.
type EventFilter struct {
	Statuses     []Status
	UniversityID *uuid.UUID
	ClubOrgID    *uuid.UUID
	SourceID     *uuid.UUID
	SourceIDs    []uuid.UUID // any of them (empty: any source)
	From         *time.Time  // starts_at ≥ From
	To           *time.Time  // starts_at < To
	// EndsAfter keeps events whose end (ends_at, else starts_at) is after it.
	EndsAfter *time.Time
	// Category keeps one category; TitleQuery keeps the titles that hold it
	// (normalised: Turkish case and accents folded; BE-230, 2–100
	// characters, checked by the service).
	Category   *Category
	TitleQuery string
	// OwnerKey keeps the events read from the posts of an account on another
	// one's page (BE-260).
	OwnerKey []byte
}

// EventStore persists imported_events.
type EventStore interface {
	// EventByFingerprint returns the event of a fingerprint or errNotFound.
	EventByFingerprint(ctx context.Context, fp []byte) (ImportedEvent, error)
	// InsertEvent writes a new event.
	InsertEvent(ctx context.Context, e ImportedEvent) error
	// RefreshEvent updates the facts a later sighting may complete (ends_at,
	// location_text, category, expires_at) and last_seen_at.
	RefreshEvent(ctx context.Context, e ImportedEvent) error
	// UpdateEvent writes what a source's change touches (BE-250): the source
	// columns with the post's owner, the club with its university (BE-261), the facts, the fingerprint, the evidence,
	// expires_at, last_seen_at, the status with its hidden_reason and the review reasons;
	// never the poster with its source, the reject reason or the promoted event.
	UpdateEvent(ctx context.Context, e ImportedEvent) error
	// GetEvent returns an event or errNotFound.
	GetEvent(ctx context.Context, id uuid.UUID) (ImportedEvent, error)
	// LockEvent returns an event FOR UPDATE (in a transaction) or errNotFound.
	LockEvent(ctx context.Context, id uuid.UUID) (ImportedEvent, error)
	// SetEventStatus writes status, hidden_reason and promoted_event_id.
	SetEventStatus(ctx context.Context, id uuid.UUID, st Status, reason *HiddenReason, promoted *uuid.UUID) error
	// DeleteEvent deletes an event (no error when it is gone).
	DeleteEvent(ctx context.Context, id uuid.UUID) error
	// ListEvents returns the events matching f after after, by (starts_at, id).
	ListEvents(ctx context.Context, f EventFilter, after *EventAfter, limit int) ([]ImportedEvent, error)
	// CountClubEvents counts a club's events in status st ending after now.
	CountClubEvents(ctx context.Context, clubOrgID uuid.UUID, st Status, now time.Time) (int, error)
	// DeleteExpiredEvents deletes up to limit events whose expires_at is at
	// or before now.
	DeleteExpiredEvents(ctx context.Context, now time.Time, limit int) (int, error)
	// CountEvents counts the events matching f (BE-231; BE-232's public
	// summary). The review queue's size is CountReviewQueue.
	CountEvents(ctx context.Context, f EventFilter) (int, error)
	ReviewQueueStore
	// SetEventImage writes the poster (image_file_id), the source it was
	// copied from (image_source_id, BE-257) and the owner of the post when that
	// is another account (image_owner_key, BE-260), all nil to clear them
	// (BE-238), or returns errNotFound.
	SetEventImage(ctx context.Context, id uuid.UUID, fileID, sourceID *uuid.UUID, ownerKey []byte) error
	// StaleEventImages returns up to limit posters that are not kept, locked in
	// the transaction: those of the events whose expires_at is at or before now
	// (BE-238: the purge drops the posters before the events) and those whose
	// source is not known (BE-257).
	StaleEventImages(ctx context.Context, now time.Time, limit int) ([]EventImage, error)
	// SourceEventImages returns up to limit posters copied from the sources of
	// ids, from the posts of the account ownerKey wherever they were read, or
	// from a source that is not known, whatever the event's own source and
	// status, locked in the transaction (BE-257, BE-260: an opt-out).
	SourceEventImages(ctx context.Context, ids []uuid.UUID, ownerKey []byte, limit int) ([]EventImage, error)
	// SharedEventSources returns the sources that brought an event or a poster
	// from the posts of the account ownerKey, by ID (BE-260).
	SharedEventSources(ctx context.Context, ownerKey []byte) ([]uuid.UUID, error)
}

// RecordStore persists imported_event_records (BE-250): what each source last
// said of an event.
type RecordStore interface {
	// SourceRecords returns the records (kind record) of a source.
	SourceRecords(ctx context.Context, sourceID uuid.UUID) ([]EventRecord, error)
	// UpsertRecord writes a record (a later statement replaces it).
	UpsertRecord(ctx context.Context, r EventRecord) error
	// EventByFormerFingerprint returns the event that had the fingerprint fp
	// before a source moved it, and that source; or errNotFound.
	EventByFormerFingerprint(ctx context.Context, fp []byte) (e ImportedEvent, movedBy uuid.UUID, err error)
}

// EventImage is an imported event's poster reference.
type EventImage struct {
	EventID uuid.UUID
	FileID  uuid.UUID
}

// UsageStore persists ingest_usage, the usage ledger (BE-231; usage.go).
type UsageStore interface {
	// InsertUsage writes one ledger row.
	InsertUsage(ctx context.Context, u Usage) error
	// UsageSince sums the cost and the calls of the rows since since.
	UsageSince(ctx context.Context, since time.Time) (UsageTotals, error)
	// SourceCallsSince sums the calls of each source of ids since since (a
	// source without a call has no key).
	SourceCallsSince(ctx context.Context, ids []uuid.UUID, since time.Time) (map[uuid.UUID]int, error)
	// DeleteUsageBefore deletes up to limit rows that occurred before before.
	DeleteUsageBefore(ctx context.Context, before time.Time, limit int) (int, error)
}

// ReviewQueueStore is the review queue of the imported events (Q-82,
// BE-233): the events in pending_review that have not ended, oldest first.
type ReviewQueueStore interface {
	// ListEventsByID returns the events matching f after the ID after, by
	// ID: the order they were first stored (UUIDv7), oldest first.
	ListEventsByID(ctx context.Context, f EventFilter, after *uuid.UUID, limit int) ([]ImportedEvent, error)
	// CountReviewQueue counts the events waiting for review
	// (pending_review) whose end (ends_at, else starts_at) is after now:
	// the size of the review queue (adminListImportedEvents?status=
	// pending_review lists the same rows). Stable for the admin summary
	// (BE-231).
	CountReviewQueue(ctx context.Context, now time.Time) (int, error)
	// SetReviewDecision writes the platform admin's decision on an event:
	// status (imported or rejected) and reject_reason (nil unless
	// rejected); hidden_reason and promoted_event_id are cleared.
	SetReviewDecision(ctx context.Context, id uuid.UUID, st Status, reject *RejectReason) error
}

// SocialStore persists what the social collection keeps (BE-221; 000196):
// the processed posts (no text: key, time, caption hash, outcome), the
// other sources of a merged event.
type SocialStore interface {
	// DueSocialSources returns the enabled social sources of adapters whose
	// next_run_at is at or before now, earliest first (DueSources never
	// returns a social source).
	DueSocialSources(ctx context.Context, adapters []AdapterName, now time.Time, limit int) ([]Source, error)
	// SeenSocialPosts returns the row of each post of ids already processed (a
	// post never processed has no key).
	SeenSocialPosts(ctx context.Context, p Platform, ids []string) (map[string]SocialPostRow, error)
	// UpsertSocialPost writes a processed post (a later read replaces it).
	UpsertSocialPost(ctx context.Context, r SocialPostRow) error
	// DeleteSocialPostsBefore deletes up to limit posts processed before
	// before.
	DeleteSocialPostsBefore(ctx context.Context, before time.Time, limit int) (int, error)
	// AddEventSource records that a source also saw an event (a later
	// sighting by the same source replaces its link and time).
	AddEventSource(ctx context.Context, r ImportedEventSource) error
	// ListEventSources returns the other sources of an event, oldest first.
	ListEventSources(ctx context.Context, eventID uuid.UUID) ([]ImportedEventSource, error)
	// ForgetSourcePosts deletes what a source's account left: its
	// processed posts, its sightings of other sources' events and its
	// records (an opt-out; Meta Platform Terms 3.d: delete on request). It returns how
	// many rows went.
	ForgetSourcePosts(ctx context.Context, sourceID uuid.UUID) (int, error)
}

// OptOutStore persists ingest_social_optouts (BE-221, BE-225; optouts.go): the
// accounts whose owner asked that they not be read.
type OptOutStore interface {
	// OptedOut returns the handles of p among handles that opted out.
	OptedOut(ctx context.Context, p Platform, handles []string) (map[string]bool, error)
	// AccountOptedOut reports whether the account of key (accountKey) opted out
	// (BE-260).
	AccountOptedOut(ctx context.Context, key []byte) (bool, error)
	// LockAccount makes the transactions about the account of key wait for each
	// other: its opt-out, and one that stores something of its posts (an
	// advisory lock: no row is created; BE-260).
	LockAccount(ctx context.Context, key []byte) error
	// InsertOptOut records an opt-out; created is false when it existed.
	InsertOptOut(ctx context.Context, o SocialOptOut) (created bool, err error)
	// ListOptOuts returns the opt-outs matching f after after, newest first
	// (BE-253).
	ListOptOuts(ctx context.Context, f OptOutFilter, after *OptOutAfter, limit int) ([]SocialOptOut, error)
	// DeleteOptOut takes an opt-out back; deleted is false when there was none
	// (BE-253).
	DeleteOptOut(ctx context.Context, p Platform, handle string) (deleted bool, err error)
}

// InstagramStore persists the clubs' Instagram connections (BE-226; 000219) and
// what they ask of the sources.
type InstagramStore interface {
	// InsertInstagramState records a connect attempt by the hash that binds its
	// state to who started it.
	InsertInstagramState(ctx context.Context, hash []byte, expiresAt time.Time) error
	// TakeInstagramState uses an attempt up: true once, before its expiry.
	TakeInstagramState(ctx context.Context, hash []byte, now time.Time) (bool, error)
	// DeleteInstagramStatesBefore deletes up to limit attempts that expired
	// before before.
	DeleteInstagramStatesBefore(ctx context.Context, before time.Time, limit int) (int, error)

	// PutInstagramConnection writes the connection of its source, whole. A club
	// or an account with another active connection is problem.ErrConflict.
	PutInstagramConnection(ctx context.Context, c InstagramConnection) error
	// LockInstagramConnection returns the connection of a source locked against
	// other writers (in a transaction) or errNotFound.
	LockInstagramConnection(ctx context.Context, sourceID uuid.UUID) (InstagramConnection, error)
	// ClubInstagramConnection returns a club's connection: the active one, else
	// the one that ended last; or errNotFound.
	ClubInstagramConnection(ctx context.Context, clubOrgID uuid.UUID) (InstagramConnection, error)
	// InstagramConnectionsOf returns the connections of an account, active or
	// not, by either of its IDs.
	InstagramConnectionsOf(ctx context.Context, id string) ([]InstagramConnection, error)
	// InstagramConnected reports whether an account of that name is connected.
	InstagramConnected(ctx context.Context, username string) (bool, error)
	// ActiveInstagramConnections returns the active connections after the source
	// after, by source.
	ActiveInstagramConnections(ctx context.Context, after *uuid.UUID, limit int) ([]InstagramConnection, error)
	// UntoldInstagramBreaks returns the connections that broke
	// (EndedReason.Broken) and whose club was not told, by source.
	UntoldInstagramBreaks(ctx context.Context, limit int) ([]InstagramConnection, error)
	// MarkInstagramBreakTold sets told_at of the break that ended at endedAt.
	MarkInstagramBreakTold(ctx context.Context, sourceID uuid.UUID, endedAt, now time.Time) error
	// SetInstagramIdle records since when the active connection of a source is
	// not read (nil: it is read).
	SetInstagramIdle(ctx context.Context, sourceID uuid.UUID, since *time.Time) error
	// DeleteEndedInstagramConnections deletes up to limit connections that ended
	// before before, with their sources (DeleteSource): nothing keeps the
	// account's name and number then. One an event was read from waits for the
	// event to go.
	DeleteEndedInstagramConnections(ctx context.Context, before time.Time, limit int) (int, error)

	// PutInstagramWithdrawal records that an account is not read by itself; a
	// final one stays final. others are the account's keys under the other blind
	// index keys (crypto.Index.Others): a record under one of them is the same
	// one and moves to w's. With others the caller holds a transaction.
	PutInstagramWithdrawal(ctx context.Context, w InstagramWithdrawal, others ...[]byte) error
	// InstagramWithdrawal returns the record of an account by one of its keys
	// or errNotFound.
	InstagramWithdrawal(ctx context.Context, keys ...[]byte) (InstagramWithdrawal, error)
	// DeleteInstagramWithdrawal lifts it (no error when there is none).
	DeleteInstagramWithdrawal(ctx context.Context, keys ...[]byte) error

	// InsertInstagramDeletion records a data deletion request.
	InsertInstagramDeletion(ctx context.Context, d InstagramDeletionRequest) error
	// PendingInstagramDeletions returns the requests not done, oldest first.
	PendingInstagramDeletions(ctx context.Context, limit int) ([]InstagramDeletionRequest, error)
	// PendingInstagramDeletionsOf returns the requests not done of an account, by
	// either of its IDs ("" none), oldest first.
	PendingInstagramDeletionsOf(ctx context.Context, ids []string) ([]InstagramDeletionRequest, error)
	// FinishInstagramDeletion marks a request done and forgets its account.
	FinishInstagramDeletion(ctx context.Context, code string, now time.Time) error
	// DeleteInstagramDeletionsBefore deletes up to limit requests done before
	// before.
	DeleteInstagramDeletionsBefore(ctx context.Context, before time.Time, limit int) (int, error)

	// RenameSource writes a social source's account name, address and label; a
	// name another source of the adapter has is ErrSourceExists.
	RenameSource(ctx context.Context, id uuid.UUID, handle, url, label string) error
	// DeleteSource deletes a source with its runs, posts, records, sightings and
	// connection (no error when it is gone); its events stay without one.
	DeleteSource(ctx context.Context, id uuid.UUID) error
	// HandOverSource gives a source's events, posters, records and posts to
	// another one (one account, read another way); what it saw of other sources'
	// events it keeps.
	HandOverSource(ctx context.Context, from, to uuid.UUID) error
}
