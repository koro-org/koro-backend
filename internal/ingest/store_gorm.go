package ingest

import (
	"cmp"
	"context"
	"fmt"
	"time"
	"uuid"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"koro/internal/platform/db"
	"koro/internal/platform/problem"
	"koro/internal/platform/textx"
)

// NewGormStore returns the PostgreSQL store over the ingest tables (000187).
// None of them is an org's tenant data: the sources, runs and imported rows
// are the platform's (admin surface, worker) or public; every method says
// so with a "cross-org:" note (05 §5.5).
func NewGormStore(orm *gorm.DB) Store { return gormStore{orm: orm} }

type gormStore struct{ orm *gorm.DB }

// Column lists.
const (
	sourceCols = `id, kind, adapter, url, host, label, university_id, club_org_id, parent_id, interval_seconds, enabled,
		paused_reason, next_run_at, etag, last_modified, content_hash, fail_count, zero_yield_runs, last_error,
		last_status, last_yield, last_fetched_at, last_ok_at, club_verified, club_match_refused, club_match_decided, found_via, club_match_score, handle, provider_hint,
		platform_account_id, cursor_at,
		created_at, updated_at`
	runCols = `id, source_id, started_at, finished_at, outcome, http_status, bytes, found, created, updated, rejected,
		input_tokens, output_tokens, error_code`
	clubCols = `club_org_id, university_id, source_id, name_key, source_category, needs_review, contact_email,
		first_seen_at, last_seen_at, missing_since, created_at, updated_at`
	eventCols = `id, source_id, university_id, club_org_id, status, hidden_reason, title, starts_at, ends_at, all_day,
		location_text, category, source_url, evidence, confidence, fingerprint, promoted_event_id, expires_at,
		last_seen_at, review_reasons, reject_reason, created_at, updated_at, source_kind, source_handle,
		source_published_at, registration_url, image_file_id, image_source_id, owner_key, image_owner_key`
)

// constraints maps the named constraints of 000187 onto module errors.
var constraints = db.Constraints{
	"ingest_sources_url_uq":                  ErrSourceExists,
	"ingest_sources_university_id_fkey":      problem.ErrNotFound,
	"ingest_sources_club_org_id_fkey":        problem.ErrNotFound,
	"ingest_sources_parent_id_fkey":          problem.ErrNotFound,
	"imported_events_fingerprint_uq":         problem.ErrConflict,
	"imported_clubs_name_uq":                 problem.ErrConflict,
	"imported_events_promoted_event_id_fkey": problem.ErrNotFound,
	// 000196 (BE-221)
	"ingest_sources_handle_uq":                      ErrSourceExists,
	"ingest_social_posts_source_id_fkey":            problem.ErrNotFound,
	"imported_event_sources_imported_event_id_fkey": problem.ErrNotFound,
	"imported_event_sources_source_id_fkey":         problem.ErrNotFound,
	// 000203 (BE-250)
	"imported_event_records_source_id_fkey":         problem.ErrNotFound,
	"imported_event_records_imported_event_id_fkey": problem.ErrNotFound,
	// 000219 (BE-226)
	"ingest_instagram_connections_club_uq":          problem.ErrConflict,
	"ingest_instagram_connections_account_uq":       problem.ErrConflict,
	"ingest_instagram_connections_source_id_fkey":   problem.ErrNotFound,
	"ingest_instagram_connections_club_org_id_fkey": problem.ErrNotFound,
}

func wrap(op string, err error) error {
	return fmt.Errorf("ingest: %s: %w", op, constraints.Translate(err))
}

// take reads one row of q into T or errNotFound.
func take[T any](op, cols string, q *gorm.DB) (T, error) {
	var v T
	err := q.Select(cols).Take(&v).Error
	switch {
	case db.IsNotFound(err):
		return v, errNotFound
	case err != nil:
		return v, wrap(op, err)
	}
	return v, nil
}

func locked(q *gorm.DB) *gorm.DB {
	return q.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate})
}

// ---- sources

// InsertSource implements Store.
//
// cross-org: platform sources (admin surface, worker).
func (s gormStore) InsertSource(ctx context.Context, r Source) (Source, bool, error) {
	res := db.Conn(ctx, s.orm).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "url"}}, DoNothing: true}).
		Omit("created_at", "updated_at").Create(&r)
	if res.Error != nil {
		return Source{}, false, wrap("insert source", res.Error)
	}
	row, err := take[Source]("get source", sourceCols, db.Conn(ctx, s.orm).Where("url = ?", r.URL))
	return row, res.RowsAffected == 1, err
}

// GetSource implements Store.
//
// cross-org: platform sources.
func (s gormStore) GetSource(ctx context.Context, id uuid.UUID) (Source, error) {
	return take[Source]("get source", sourceCols, db.Conn(ctx, s.orm).Where("id = ?", id))
}

// LockSource implements Store. FOR NO KEY UPDATE: a run that holds the source
// while it stores an event must not block another source's, which may refer to
// this one (imported_event_sources' foreign key), or the two would deadlock.
//
// cross-org: platform sources.
func (s gormStore) LockSource(ctx context.Context, id uuid.UUID) (Source, error) {
	return take[Source]("lock source", sourceCols,
		db.Conn(ctx, s.orm).Clauses(clause.Locking{Strength: "NO KEY UPDATE"}).Where("id = ?", id))
}

// ListSources implements Store.
//
// cross-org: the admin list of every source.
func (s gormStore) ListSources(ctx context.Context, f SourceFilter, after *uuid.UUID, limit int) ([]Source, error) {
	q := db.Conn(ctx, s.orm).Model(&Source{}).Select(sourceCols)
	if f.UniversityID != nil {
		q = q.Where("university_id = ?", *f.UniversityID)
	}
	if f.ClubOrgID != nil {
		q = q.Where("club_org_id = ?", *f.ClubOrgID)
	}
	if f.Kind != "" {
		q = q.Where("kind = ?", string(f.Kind))
	}
	if f.Enabled != nil {
		q = q.Where("enabled = ?", *f.Enabled)
	}
	if f.Health != "" {
		q = whereHealth(q, f.Health, f.SilentAfter)
	}
	if f.Handle != "" {
		q = q.Where("handle = ?", f.Handle)
	}
	if f.ClubVerified != nil {
		q = q.Where("club_org_id IS NOT NULL AND club_verified = ?", *f.ClubVerified)
	}
	if f.ClubMatchRefused != nil {
		q = q.Where("club_org_id IS NOT NULL AND club_match_refused = ?", *f.ClubMatchRefused)
	}
	if len(f.Domains) > 0 {
		subs := make(db.TextArray, len(f.Domains))
		for i, d := range f.Domains {
			subs[i] = "%." + d
		}
		q = q.Where("(host = ANY( ?) OR host LIKE ANY( ?))", db.TextArray(f.Domains), subs)
	}
	if after != nil {
		q = q.Where("id > ?", *after)
	}
	var out []Source
	if err := q.Order("id").Limit(limit).Find(&out).Error; err != nil {
		return nil, wrap("list sources", err)
	}
	return out, nil
}

// DueSources implements Store.
//
// cross-org: the worker's due sources.
func (s gormStore) DueSources(ctx context.Context, now time.Time, limit int) ([]Source, error) {
	var out []Source
	err := db.Conn(ctx, s.orm).Model(&Source{}).Select(sourceCols).
		Where("enabled AND kind <> 'social' AND next_run_at <= ?", now).Order("next_run_at, id").Limit(limit).Find(&out).Error
	if err != nil {
		return nil, wrap("due sources", err)
	}
	return out, nil
}

// HostLastFetched implements Store.
//
// cross-org: the per-host politeness gap.
func (s gormStore) HostLastFetched(ctx context.Context, hosts []string) (map[string]time.Time, error) {
	out := map[string]time.Time{}
	if len(hosts) == 0 {
		return out, nil
	}
	var rows []struct {
		Host string    `gorm:"column:host"`
		Last time.Time `gorm:"column:last"`
	}
	err := db.Conn(ctx, s.orm).Raw(`SELECT host, max(last_fetched_at) AS last FROM ingest_sources
		WHERE host IN ? AND last_fetched_at IS NOT NULL GROUP BY host`, hosts).Scan(&rows).Error
	if err != nil {
		return nil, wrap("host last fetched", err)
	}
	for _, r := range rows {
		out[r.Host] = r.Last
	}
	return out, nil
}

// UpdateSource implements Store.
//
// cross-org: platform sources.
func (s gormStore) UpdateSource(ctx context.Context, r Source) error {
	res := db.Conn(ctx, s.orm).Exec(`UPDATE ingest_sources SET interval_seconds = @interval, enabled = @enabled,
		paused_reason = @paused, next_run_at = @next, etag = @etag, last_modified = @last_modified,
		content_hash = @hash, fail_count = @fails, zero_yield_runs = @zero, last_error = @last_error,
		last_status = @last_status, last_yield = @last_yield, last_fetched_at = @fetched, last_ok_at = @ok,
		provider_hint = @hint, platform_account_id = @account, cursor_at = @cursor, club_verified = @verified,
		club_match_refused = @refused, club_match_decided = @decided
		WHERE id = @id`, map[string]any{
		"id": r.ID, "interval": r.IntervalSeconds, "enabled": r.Enabled, "paused": pausedArg(r.PausedReason),
		"next": r.NextRunAt, "etag": r.ETag, "last_modified": r.LastModified, "hash": r.ContentHash,
		"fails": r.FailCount, "zero": r.ZeroYieldRuns, "last_error": r.LastError, "last_status": r.LastStatus,
		"last_yield": r.LastYield, "fetched": r.LastFetchedAt, "ok": r.LastOKAt, "hint": r.ProviderHint,
		"cursor": r.CursorAt, "verified": r.ClubVerified, "refused": r.ClubMatchRefused,
		"decided": r.ClubMatchDecided, "account": r.PlatformAccountID,
	})
	if res.Error != nil {
		return wrap("update source", res.Error)
	}
	if res.RowsAffected == 0 {
		return errNotFound
	}
	return nil
}

func pausedArg(p *PausedReason) *string {
	if p == nil {
		return nil
	}
	v := string(*p)
	return &v
}

// LockDescendants implements Store. The IDs first, then the rows locked by ID:
// a source named meanwhile is its run's to judge (settleMatch).
//
// cross-org: platform sources.
func (s gormStore) LockDescendants(ctx context.Context, id uuid.UUID) ([]Source, error) {
	var ids []uuid.UUID
	err := db.Conn(ctx, s.orm).Raw(`WITH RECURSIVE line AS (
		SELECT id FROM ingest_sources WHERE parent_id = ?
		UNION SELECT c.id FROM ingest_sources c JOIN line ON c.parent_id = line.id)
		SELECT id FROM line`, id).Scan(&ids).Error
	if err != nil {
		return nil, wrap("descendants of a source", err)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	var out []Source
	if err := db.Conn(ctx, s.orm).Model(&Source{}).Select(sourceCols).Where("id IN ?", ids).Order("id").
		Clauses(clause.Locking{Strength: "NO KEY UPDATE"}).Find(&out).Error; err != nil {
		return nil, wrap("lock descendants", err)
	}
	return out, nil
}

// SetClubMatch implements Store.
//
// cross-org: platform sources.
func (s gormStore) SetClubMatch(ctx context.Context, ids []uuid.UUID, verified, refused bool) error {
	if len(ids) == 0 {
		return nil
	}
	err := db.Conn(ctx, s.orm).Exec(`UPDATE ingest_sources SET club_verified = ?, club_match_refused = ? WHERE id IN ?`,
		verified, refused, ids).Error
	if err != nil {
		return wrap("set club match", err)
	}
	return nil
}

// PauseClubSources implements Store. The rows are locked by ID first, the order
// of every other writer of several sources (LockDescendants, the opt-out).
//
// cross-org: the sources of one club (club_org_id is not a tenant scope here).
func (s gormStore) PauseClubSources(ctx context.Context, clubOrgID uuid.UUID, reason PausedReason) (int, error) {
	res := db.Conn(ctx, s.orm).Exec(`UPDATE ingest_sources SET enabled = false, paused_reason = ?
		WHERE id IN (SELECT id FROM ingest_sources WHERE club_org_id = ? AND enabled AND adapter <> 'instagram_graph'
			ORDER BY id FOR NO KEY UPDATE)`,
		string(reason), clubOrgID)
	if res.Error != nil {
		return 0, wrap("pause club sources", res.Error)
	}
	return int(res.RowsAffected), nil
}

// DeleteFetchedChildren implements Store.
//
// cross-org: the worker's purge.
func (s gormStore) DeleteFetchedChildren(ctx context.Context, before time.Time, limit int) (int, error) {
	res := db.Conn(ctx, s.orm).Exec(`DELETE FROM ingest_sources WHERE id IN (
		SELECT id FROM ingest_sources WHERE parent_id IS NOT NULL AND interval_seconds = 0
		AND NOT club_match_decided AND last_fetched_at < ? ORDER BY last_fetched_at LIMIT ? FOR UPDATE SKIP LOCKED)`, before, limit)
	if res.Error != nil {
		return 0, wrap("delete fetched children", res.Error)
	}
	return int(res.RowsAffected), nil
}

// ---- runs

// InsertRun implements Store.
//
// cross-org: the worker's run log.
func (s gormStore) InsertRun(ctx context.Context, r Run) error {
	if err := db.Conn(ctx, s.orm).Create(&r).Error; err != nil {
		return wrap("insert run", err)
	}
	return nil
}

// ListRuns implements Store.
//
// cross-org: the admin's view of one source.
func (s gormStore) ListRuns(ctx context.Context, sourceID uuid.UUID, limit int) ([]Run, error) {
	var out []Run
	err := db.Conn(ctx, s.orm).Model(&Run{}).Select(runCols).Where("source_id = ?", sourceID).
		Order("started_at DESC, id DESC").Limit(limit).Find(&out).Error
	if err != nil {
		return nil, wrap("list runs", err)
	}
	return out, nil
}

// DeleteRunsBefore implements Store. ingest_runs is append-only (app_rw has
// no UPDATE on it), so the batch takes no row lock: SELECT … FOR UPDATE needs
// the UPDATE privilege (the unsubscribe_links / iys_netgsm_events purges do
// the same). Nothing else writes an old run, and purge_expired is a unique job.
//
// cross-org: the worker's purge.
func (s gormStore) DeleteRunsBefore(ctx context.Context, before time.Time, limit int) (int, error) {
	res := db.Conn(ctx, s.orm).Exec(`DELETE FROM ingest_runs WHERE id IN (
		SELECT id FROM ingest_runs WHERE started_at < ? ORDER BY started_at, id LIMIT ?)`, before, limit)
	if res.Error != nil {
		return 0, wrap("delete runs", res.Error)
	}
	return int(res.RowsAffected), nil
}

// ---- imported clubs

// GetImportedClub implements Store.
//
// cross-org: the platform's import record of a club.
func (s gormStore) GetImportedClub(ctx context.Context, clubOrgID uuid.UUID) (ImportedClub, error) {
	return take[ImportedClub]("get imported club", clubCols, db.Conn(ctx, s.orm).Where("club_org_id = ?", clubOrgID))
}

// FindImportedClub implements Store.
//
// cross-org: the platform's import record of a club, by its key.
func (s gormStore) FindImportedClub(ctx context.Context, universityID uuid.UUID, nameKey string) (ImportedClub, error) {
	return take[ImportedClub]("find imported club", clubCols,
		db.Conn(ctx, s.orm).Where("university_id = ? AND name_key = ?", universityID, nameKey))
}

// UpsertImportedClub implements Store.
//
// cross-org: the platform's import record of a club.
func (s gormStore) UpsertImportedClub(ctx context.Context, c ImportedClub) error {
	err := db.Conn(ctx, s.orm).Exec(`INSERT INTO imported_clubs (club_org_id, university_id, source_id, name_key,
		source_category, needs_review, contact_email, first_seen_at, last_seen_at)
		VALUES ( @club, @uni, @source, @key, @category, @review, @email, @seen, @seen)
		ON CONFLICT (club_org_id) DO UPDATE SET source_id = EXCLUDED.source_id, name_key = EXCLUDED.name_key,
		source_category = EXCLUDED.source_category, last_seen_at = EXCLUDED.last_seen_at, missing_since = NULL,
		contact_email = COALESCE(EXCLUDED.contact_email, imported_clubs.contact_email)`, map[string]any{
		"club": c.ClubOrgID, "uni": c.UniversityID, "source": c.SourceID, "key": c.NameKey,
		"category": c.SourceCategory, "review": c.NeedsReview, "email": c.ContactEmail, "seen": c.LastSeenAt,
	}).Error
	if err != nil {
		return wrap("upsert imported club", err)
	}
	return nil
}

// MarkMissingClubs implements Store.
//
// cross-org: the clubs of one official list.
func (s gormStore) MarkMissingClubs(ctx context.Context, sourceID uuid.UUID, seenBefore, now time.Time) (int, error) {
	res := db.Conn(ctx, s.orm).Exec(`UPDATE imported_clubs SET missing_since = ?
		WHERE source_id = ? AND last_seen_at < ? AND missing_since IS NULL`, now, sourceID, seenBefore)
	if res.Error != nil {
		return 0, wrap("mark missing clubs", res.Error)
	}
	return int(res.RowsAffected), nil
}

// ListImportedClubs implements Store.
//
// cross-org: the admin's review list.
func (s gormStore) ListImportedClubs(ctx context.Context, f ImportedClubFilter, after *uuid.UUID, limit int) ([]ImportedClub, error) {
	q := db.Conn(ctx, s.orm).Model(&ImportedClub{}).Select(clubCols)
	if f.UniversityID != nil {
		q = q.Where("university_id = ?", *f.UniversityID)
	}
	if f.NeedsReview != nil {
		q = q.Where("needs_review = ?", *f.NeedsReview)
	}
	if after != nil {
		q = q.Where("club_org_id > ?", *after)
	}
	var out []ImportedClub
	if err := q.Order("club_org_id").Limit(limit).Find(&out).Error; err != nil {
		return nil, wrap("list imported clubs", err)
	}
	return out, nil
}

// MarkClubReviewed implements Store.
//
// cross-org: the admin's review of a club's category.
func (s gormStore) MarkClubReviewed(ctx context.Context, clubOrgID uuid.UUID) error {
	res := db.Conn(ctx, s.orm).Exec(`UPDATE imported_clubs SET needs_review = false WHERE club_org_id = ?`, clubOrgID)
	if res.Error != nil {
		return wrap("mark club reviewed", res.Error)
	}
	if res.RowsAffected == 0 {
		return errNotFound
	}
	return nil
}

// ---- imported events

// EventByFingerprint implements Store.
//
// cross-org: public imported events.
func (s gormStore) EventByFingerprint(ctx context.Context, fp []byte) (ImportedEvent, error) {
	return take[ImportedEvent]("event by fingerprint", eventCols, db.Conn(ctx, s.orm).Where("fingerprint = ?", fp))
}

// InsertEvent implements Store.
//
// cross-org: public imported events.
func (s gormStore) InsertEvent(ctx context.Context, e ImportedEvent) error {
	e.SourceKind = cmp.Or(e.SourceKind, SourceKindWeb)
	if err := db.Conn(ctx, s.orm).Omit("created_at", "updated_at").Create(&e).Error; err != nil {
		return wrap("insert imported event", err)
	}
	return nil
}

// RefreshEvent implements Store.
//
// cross-org: public imported events.
func (s gormStore) RefreshEvent(ctx context.Context, e ImportedEvent) error {
	res := db.Conn(ctx, s.orm).Exec(`UPDATE imported_events SET ends_at = @ends, location_text = @loc,
		category = @cat, expires_at = @expires, last_seen_at = @seen WHERE id = @id`, map[string]any{
		"id": e.ID, "ends": e.EndsAt, "loc": e.LocationText, "cat": string(e.Category), "expires": e.ExpiresAt,
		"seen": e.LastSeenAt,
	})
	if res.Error != nil {
		return wrap("refresh imported event", res.Error)
	}
	if res.RowsAffected == 0 {
		return errNotFound
	}
	return nil
}

// GetEvent implements Store.
//
// cross-org: public imported events.
func (s gormStore) GetEvent(ctx context.Context, id uuid.UUID) (ImportedEvent, error) {
	return take[ImportedEvent]("get imported event", eventCols, db.Conn(ctx, s.orm).Where("id = ?", id))
}

// LockEvent implements Store.
//
// cross-org: public imported events.
func (s gormStore) LockEvent(ctx context.Context, id uuid.UUID) (ImportedEvent, error) {
	return take[ImportedEvent]("lock imported event", eventCols, locked(db.Conn(ctx, s.orm)).Where("id = ?", id))
}

// SetEventStatus implements Store.
//
// cross-org: public imported events.
func (s gormStore) SetEventStatus(ctx context.Context, id uuid.UUID, st Status, reason *HiddenReason, promoted *uuid.UUID) error {
	var r *string
	if reason != nil {
		v := string(*reason)
		r = &v
	}
	res := db.Conn(ctx, s.orm).Exec(`UPDATE imported_events SET status = ?, hidden_reason = ?, promoted_event_id = ?
		WHERE id = ?`, string(st), r, promoted, id)
	if res.Error != nil {
		return wrap("set imported event status", res.Error)
	}
	if res.RowsAffected == 0 {
		return errNotFound
	}
	return nil
}

// SetEventImage implements Store.
//
// cross-org: public imported events.
func (s gormStore) SetEventImage(ctx context.Context, id uuid.UUID, fileID, sourceID *uuid.UUID, ownerKey []byte) error {
	res := db.Conn(ctx, s.orm).Exec(`UPDATE imported_events SET image_file_id = ?, image_source_id = ?, image_owner_key = ?
		WHERE id = ?`, fileID, sourceID, ownerKey, id)
	if res.Error != nil {
		return wrap("set imported event image", res.Error)
	}
	if res.RowsAffected == 0 {
		return errNotFound
	}
	return nil
}

// StaleEventImages implements Store.
//
// cross-org: the platform-wide retention purge.
func (s gormStore) StaleEventImages(ctx context.Context, now time.Time, limit int) ([]EventImage, error) {
	return s.eventImages(ctx, "stale imported event images", `(expires_at <= ? OR image_source_id IS NULL)
		ORDER BY expires_at, id LIMIT ? FOR UPDATE SKIP LOCKED`, now, limit)
}

// SourceEventImages implements Store. It waits for a locked event: a poster
// left out would outlive the opt-out.
//
// cross-org: an opted-out account's posters.
func (s gormStore) SourceEventImages(ctx context.Context, ids []uuid.UUID, ownerKey []byte, limit int) ([]EventImage, error) {
	return s.eventImages(ctx, "imported event images of sources", `(image_source_id IN ? OR image_owner_key = ?
		OR image_source_id IS NULL) ORDER BY starts_at, id LIMIT ? FOR UPDATE`, ids, ownerKey, limit)
}

// SharedEventSources implements Store.
//
// cross-org: the sources that read an account's shared posts.
func (s gormStore) SharedEventSources(ctx context.Context, ownerKey []byte) ([]uuid.UUID, error) {
	var out []uuid.UUID
	err := db.Conn(ctx, s.orm).Raw(`SELECT source_id FROM imported_events WHERE owner_key = ? AND source_id IS NOT NULL
		UNION SELECT image_source_id FROM imported_events WHERE image_owner_key = ? AND image_source_id IS NOT NULL
		ORDER BY 1`, ownerKey, ownerKey).Scan(&out).Error
	if err != nil {
		return nil, wrap("sources of shared posts", err)
	}
	return out, nil
}

// eventImages returns the posters that rest (conditions, order, lock) selects.
//
// cross-org: public imported events.
func (s gormStore) eventImages(ctx context.Context, op, rest string, args ...any) ([]EventImage, error) {
	var rows []ImportedEvent
	err := db.Conn(ctx, s.orm).Raw(`SELECT id, image_file_id FROM imported_events WHERE image_file_id IS NOT NULL AND `+rest,
		args...).Scan(&rows).Error
	if err != nil {
		return nil, wrap(op, err)
	}
	out := make([]EventImage, 0, len(rows))
	for _, r := range rows {
		if r.ImageFileID != nil {
			out = append(out, EventImage{EventID: r.ID, FileID: *r.ImageFileID})
		}
	}
	return out, nil
}

// DeleteEvent implements Store.
//
// cross-org: public imported events.
func (s gormStore) DeleteEvent(ctx context.Context, id uuid.UUID) error {
	if err := db.Conn(ctx, s.orm).Exec(`DELETE FROM imported_events WHERE id = ?`, id).Error; err != nil {
		return wrap("delete imported event", err)
	}
	return nil
}

// ListEvents implements Store.
//
// cross-org: public imported events (and the admin's list).
func (s gormStore) ListEvents(ctx context.Context, f EventFilter, after *EventAfter, limit int) ([]ImportedEvent, error) {
	q := eventWhere(db.Conn(ctx, s.orm).Model(&ImportedEvent{}).Select(eventCols), f)
	if after != nil {
		q = q.Where("( starts_at, id) > ( ?, ?)", after.StartsAt, after.ID)
	}
	var out []ImportedEvent
	if err := q.Order("starts_at, id").Limit(limit).Find(&out).Error; err != nil {
		return nil, wrap("list imported events", err)
	}
	return out, nil
}

// ListEventsByID implements Store (BE-233: the review queue).
//
// cross-org: the admin's list.
func (s gormStore) ListEventsByID(ctx context.Context, f EventFilter, after *uuid.UUID, limit int) ([]ImportedEvent, error) {
	q := eventWhere(db.Conn(ctx, s.orm).Model(&ImportedEvent{}).Select(eventCols), f)
	if after != nil {
		q = q.Where("id > ?", *after)
	}
	var out []ImportedEvent
	if err := q.Order("id").Limit(limit).Find(&out).Error; err != nil {
		return nil, wrap("list imported events by id", err)
	}
	return out, nil
}

// CountReviewQueue implements Store (BE-233).
//
// cross-org: the platform's review queue.
func (s gormStore) CountReviewQueue(ctx context.Context, now time.Time) (int, error) {
	var n int64
	err := db.Conn(ctx, s.orm).Model(&ImportedEvent{}).
		Where("status = ? AND COALESCE(ends_at, starts_at) > ?", string(StatusPendingReview), now).Count(&n).Error
	if err != nil {
		return 0, wrap("count review queue", err)
	}
	return int(n), nil
}

// SetReviewDecision implements Store (BE-233).
//
// cross-org: the platform admin's review.
func (s gormStore) SetReviewDecision(ctx context.Context, id uuid.UUID, st Status, reject *RejectReason) error {
	var r *string
	if reject != nil {
		v := string(*reject)
		r = &v
	}
	res := db.Conn(ctx, s.orm).Exec(`UPDATE imported_events SET status = ?, reject_reason = ?, hidden_reason = NULL,
		promoted_event_id = NULL WHERE id = ?`, string(st), r, id)
	if res.Error != nil {
		return wrap("set review decision", res.Error)
	}
	if res.RowsAffected == 0 {
		return errNotFound
	}
	return nil
}

// eventWhere applies f to a query of imported_events.
func eventWhere(q *gorm.DB, f EventFilter) *gorm.DB {
	if len(f.Statuses) > 0 {
		sts := make([]string, len(f.Statuses))
		for i, st := range f.Statuses {
			sts[i] = string(st)
		}
		q = q.Where("status IN ?", sts)
	}
	if f.UniversityID != nil {
		q = q.Where("university_id = ?", *f.UniversityID)
	}
	if f.ClubOrgID != nil {
		q = q.Where("club_org_id = ?", *f.ClubOrgID)
	}
	if f.SourceID != nil {
		q = q.Where("source_id = ?", *f.SourceID)
	}
	if len(f.SourceIDs) > 0 {
		q = q.Where("source_id IN ?", f.SourceIDs)
	}
	if f.OwnerKey != nil {
		q = q.Where("owner_key = ?", f.OwnerKey)
	}
	if f.From != nil {
		q = q.Where("starts_at >= ?", *f.From)
	}
	if f.To != nil {
		q = q.Where("starts_at < ?", *f.To)
	}
	if f.EndsAfter != nil {
		q = q.Where("COALESCE(ends_at, starts_at) > ?", *f.EndsAfter)
	}
	if f.Category != nil {
		q = q.Where("category = ?", string(*f.Category))
	}
	if f.TitleQuery != "" {
		// A substring of the normalised title (koro_norm: tr-TR lower case +
		// unaccent; imported_events_title_trgm_idx).
		q = q.Where(`public.koro_norm(title) LIKE '%' || public.koro_norm( ?) || '%'`, textx.EscapeLike(f.TitleQuery))
	}
	return q
}

// CountClubEvents implements Store.
//
// cross-org: the imported events of one club (club_org_id is not a tenant scope here).
func (s gormStore) CountClubEvents(ctx context.Context, clubOrgID uuid.UUID, st Status, now time.Time) (int, error) {
	var n int64
	err := db.Conn(ctx, s.orm).Model(&ImportedEvent{}).
		Where("club_org_id = ? AND status = ? AND COALESCE(ends_at, starts_at) > ?", clubOrgID, string(st), now).
		Count(&n).Error
	if err != nil {
		return 0, wrap("count club events", err)
	}
	return int(n), nil
}

// DeleteExpiredEvents implements Store.
//
// cross-org: the worker's purge.
func (s gormStore) DeleteExpiredEvents(ctx context.Context, now time.Time, limit int) (int, error) {
	res := db.Conn(ctx, s.orm).Exec(`DELETE FROM imported_events WHERE id IN (
		SELECT id FROM imported_events WHERE expires_at <= ? ORDER BY expires_at LIMIT ? FOR UPDATE SKIP LOCKED)`, now, limit)
	if res.Error != nil {
		return 0, wrap("delete expired imported events", res.Error)
	}
	return int(res.RowsAffected), nil
}
