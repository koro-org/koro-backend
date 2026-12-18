package ingest

import (
	"context"
	"encoding/hex"
	"time"
	"uuid"

	"gorm.io/gorm/clause"

	"koro/internal/platform/db"
)

// The social tables of 000196 (BE-221) on PostgreSQL. None is an org's
// tenant data: the platform's collection (worker, admin surface).

// DueSocialSources implements Store.
//
// cross-org: the worker's due social sources.
func (s gormStore) DueSocialSources(ctx context.Context, adapters []AdapterName, now time.Time, limit int) ([]Source, error) {
	var out []Source
	if len(adapters) == 0 {
		return out, nil
	}
	names := make([]string, len(adapters))
	for i, a := range adapters {
		names[i] = string(a)
	}
	err := db.Conn(ctx, s.orm).Model(&Source{}).Select(sourceCols).
		Where("enabled AND kind = 'social' AND adapter IN ? AND next_run_at <= ?", names, now).
		Order("next_run_at, id").Limit(limit).Find(&out).Error
	if err != nil {
		return nil, wrap("due social sources", err)
	}
	return out, nil
}

// SeenSocialPosts implements Store.
//
// cross-org: the platform's processed posts.
func (s gormStore) SeenSocialPosts(ctx context.Context, p Platform, ids []string) (map[string]SocialPostRow, error) {
	out := map[string]SocialPostRow{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []SocialPostRow
	err := db.Conn(ctx, s.orm).Select("platform, external_id, source_id, posted_at, caption_sha256, processed_at, outcome").
		Where("platform = ? AND external_id IN ?", string(p), ids).Find(&rows).Error
	if err != nil {
		return nil, wrap("seen social posts", err)
	}
	for _, r := range rows {
		out[r.ExternalID] = r
	}
	return out, nil
}

// UpsertSocialPost implements Store.
//
// cross-org: the platform's processed posts.
func (s gormStore) UpsertSocialPost(ctx context.Context, r SocialPostRow) error {
	err := db.Conn(ctx, s.orm).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "platform"}, {Name: "external_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"source_id", "posted_at", "caption_sha256", "processed_at",
			"outcome"}),
	}).Create(&r).Error
	if err != nil {
		return wrap("upsert social post", err)
	}
	return nil
}

// DeleteSocialPostsBefore implements Store.
//
// cross-org: the purge of the processed posts.
func (s gormStore) DeleteSocialPostsBefore(ctx context.Context, before time.Time, limit int) (int, error) {
	res := db.Conn(ctx, s.orm).Exec(`DELETE FROM ingest_social_posts WHERE (platform, external_id) IN (
		SELECT platform, external_id FROM ingest_social_posts WHERE processed_at < ? LIMIT ?)`, before, limit)
	if res.Error != nil {
		return 0, wrap("delete social posts", res.Error)
	}
	return int(res.RowsAffected), nil
}

// AddEventSource implements Store.
//
// cross-org: the sources of a public imported event.
func (s gormStore) AddEventSource(ctx context.Context, r ImportedEventSource) error {
	err := db.Conn(ctx, s.orm).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "imported_event_id"}, {Name: "source_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"url", "seen_at"}),
	}).Create(&r).Error
	if err != nil {
		return wrap("add event source", err)
	}
	return nil
}

// ListEventSources implements Store.
//
// cross-org: the sources of a public imported event.
func (s gormStore) ListEventSources(ctx context.Context, eventID uuid.UUID) ([]ImportedEventSource, error) {
	var out []ImportedEventSource
	err := db.Conn(ctx, s.orm).Select("imported_event_id, source_id, url, seen_at").
		Where("imported_event_id = ?", eventID).Order("seen_at, source_id").Find(&out).Error
	if err != nil {
		return nil, wrap("list event sources", err)
	}
	return out, nil
}

// OptedOut implements Store.
//
// cross-org: the platform's opt-out list.
func (s gormStore) OptedOut(ctx context.Context, p Platform, handles []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(handles) == 0 {
		return out, nil
	}
	var found []string
	err := db.Conn(ctx, s.orm).Model(&SocialOptOut{}).Where("platform = ? AND handle IN ?", string(p), handles).
		Pluck("handle", &found).Error
	if err != nil {
		return nil, wrap("opted out", err)
	}
	for _, h := range found {
		out[h] = true
	}
	return out, nil
}

// AccountOptedOut implements Store: accountKey over the list, which is short.
//
// cross-org: the platform's opt-out list.
func (s gormStore) AccountOptedOut(ctx context.Context, key []byte) (bool, error) {
	var out bool
	err := db.Conn(ctx, s.orm).Raw(`SELECT EXISTS (SELECT 1 FROM ingest_social_optouts
		WHERE sha256(convert_to(platform || ':' || handle, 'UTF8')) = ?)`, key).Scan(&out).Error
	if err != nil {
		return false, wrap("account opted out", err)
	}
	return out, nil
}

// LockAccount implements Store with a transaction-scoped advisory lock.
//
// cross-org: an account of the platform's opt-out list.
func (s gormStore) LockAccount(ctx context.Context, key []byte) error {
	err := db.Conn(ctx, s.orm).Exec(`SELECT pg_advisory_xact_lock(hashtextextended( ?, 0))`,
		"ingest.account:"+hex.EncodeToString(key)).Error
	if err != nil {
		return wrap("lock account", err)
	}
	return nil
}

// InsertOptOut implements Store.
//
// cross-org: the platform's opt-out list.
func (s gormStore) InsertOptOut(ctx context.Context, o SocialOptOut) (bool, error) {
	q := db.Conn(ctx, s.orm).Clauses(clause.OnConflict{DoNothing: true})
	if o.CreatedAt.IsZero() {
		q = q.Omit("created_at")
	}
	res := q.Create(&o)
	if res.Error != nil {
		return false, wrap("insert opt-out", res.Error)
	}
	return res.RowsAffected == 1, nil
}

// ListOptOuts implements Store.
//
// cross-org: the platform's opt-out list.
func (s gormStore) ListOptOuts(ctx context.Context, f OptOutFilter, after *OptOutAfter, limit int) ([]SocialOptOut, error) {
	q := db.Conn(ctx, s.orm).Select("platform, handle, created_at")
	if f.Platform != "" {
		q = q.Where("platform = ?", string(f.Platform))
	}
	if after != nil {
		q = q.Where(`( created_at, platform COLLATE "C", handle COLLATE "C") < ( ?, ?, ?)`,
			after.CreatedAt, string(after.Platform), after.Handle)
	}
	var out []SocialOptOut
	err := q.Order(`created_at DESC, platform COLLATE "C" DESC, handle COLLATE "C" DESC`).Limit(limit).Find(&out).Error
	if err != nil {
		return nil, wrap("list opt-outs", err)
	}
	return out, nil
}

// DeleteOptOut implements Store.
//
// cross-org: the platform's opt-out list.
func (s gormStore) DeleteOptOut(ctx context.Context, p Platform, handle string) (bool, error) {
	res := db.Conn(ctx, s.orm).Exec(`DELETE FROM ingest_social_optouts WHERE platform = ? AND handle = ?`, string(p), handle)
	if res.Error != nil {
		return false, wrap("delete opt-out", res.Error)
	}
	return res.RowsAffected == 1, nil
}

// ForgetSourcePosts implements Store.
//
// cross-org: an opted-out account's rows.
func (s gormStore) ForgetSourcePosts(ctx context.Context, sourceID uuid.UUID) (int, error) {
	posts := db.Conn(ctx, s.orm).Exec(`DELETE FROM ingest_social_posts WHERE source_id = ?`, sourceID)
	if posts.Error != nil {
		return 0, wrap("forget source posts", posts.Error)
	}
	seen := db.Conn(ctx, s.orm).Exec(`DELETE FROM imported_event_sources WHERE source_id = ?`, sourceID)
	if seen.Error != nil {
		return 0, wrap("forget source sightings", seen.Error)
	}
	recs := db.Conn(ctx, s.orm).Exec(`DELETE FROM imported_event_records WHERE source_id = ?`, sourceID)
	if recs.Error != nil {
		return 0, wrap("forget source records", recs.Error)
	}
	return int(posts.RowsAffected + seen.RowsAffected + recs.RowsAffected), nil
}
