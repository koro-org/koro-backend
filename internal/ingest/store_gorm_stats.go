package ingest

import (
	"context"
	"database/sql"
	"time"
	"uuid"

	"gorm.io/gorm"

	"koro/internal/platform/db"
)

// The PostgreSQL side of the admin's numbers and of the usage ledger
// (BE-231; 000193). Every table here is the platform's (admin surface,
// worker): no org scope.

// whereHealth is Source.Health in SQL: the sources of health h.
func whereHealth(q *gorm.DB, h SourceHealth, silentAfter int) *gorm.DB {
	switch h {
	case HealthPaused:
		return q.Where("NOT enabled")
	case HealthFailing:
		return q.Where("enabled AND fail_count > 0")
	case HealthSilent:
		return q.Where("enabled AND fail_count = 0 AND zero_yield_runs >= ?", silentAfter)
	}
	return q.Where("enabled AND fail_count = 0 AND zero_yield_runs < ?", silentAfter)
}

// SourcesByID implements Store.
//
// cross-org: platform sources (the admin's run list).
func (s gormStore) SourcesByID(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]Source, error) {
	out := make(map[uuid.UUID]Source, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var rows []Source
	if err := db.Conn(ctx, s.orm).Model(&Source{}).Select(sourceCols).Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, wrap("sources by id", err)
	}
	for _, r := range rows {
		out[r.ID] = r
	}
	return out, nil
}

// CountSourcesByHealth implements Store.
//
// cross-org: every platform source (the admin's summary).
func (s gormStore) CountSourcesByHealth(ctx context.Context, silentAfter int) (HealthCounts, error) {
	var row struct {
		Healthy int `gorm:"column:healthy"`
		Silent  int `gorm:"column:silent"`
		Failing int `gorm:"column:failing"`
		Paused  int `gorm:"column:paused"`
	}
	err := db.Conn(ctx, s.orm).Raw(`SELECT
		count(*) FILTER (WHERE enabled AND fail_count = 0 AND zero_yield_runs < ?) AS healthy,
		count(*) FILTER (WHERE enabled AND fail_count = 0 AND zero_yield_runs >= ?) AS silent,
		count(*) FILTER (WHERE enabled AND fail_count > 0) AS failing,
		count(*) FILTER (WHERE NOT enabled) AS paused
		FROM ingest_sources`, silentAfter, silentAfter).Scan(&row).Error
	if err != nil {
		return HealthCounts{}, wrap("count sources by health", err)
	}
	return HealthCounts{Healthy: row.Healthy, Silent: row.Silent, Failing: row.Failing, Paused: row.Paused}, nil
}

// ListAllRuns implements Store.
//
// cross-org: the runs of every platform source (the admin's run list).
func (s gormStore) ListAllRuns(ctx context.Context, f RunFilter, after *RunAfter, limit int) ([]Run, error) {
	q := db.Conn(ctx, s.orm).Model(&Run{}).Select(runCols)
	if len(f.Outcomes) > 0 {
		outcomes := make([]string, len(f.Outcomes))
		for i, o := range f.Outcomes {
			outcomes[i] = string(o)
		}
		q = q.Where("outcome IN ?", outcomes)
	}
	if f.SourceID != nil {
		q = q.Where("source_id = ?", *f.SourceID)
	}
	if f.UniversityID != nil {
		q = q.Where("source_id IN (SELECT id FROM ingest_sources WHERE university_id = ?)", *f.UniversityID)
	}
	if f.From != nil {
		q = q.Where("started_at >= ?", *f.From)
	}
	if f.To != nil {
		q = q.Where("started_at < ?", *f.To)
	}
	if after != nil {
		q = q.Where("( started_at, id) < ( ?, ?)", after.StartedAt, after.ID)
	}
	var out []Run
	if err := q.Order("started_at DESC, id DESC").Limit(limit).Find(&out).Error; err != nil {
		return nil, wrap("list all runs", err)
	}
	return out, nil
}

// LastRunStarts implements Store.
//
// cross-org: platform sources' runs.
func (s gormStore) LastRunStarts(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]time.Time, error) {
	out := make(map[uuid.UUID]time.Time, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var rows []struct {
		SourceID uuid.UUID `gorm:"type:uuid;column:source_id"`
		Last     time.Time `gorm:"column:last"`
	}
	err := db.Conn(ctx, s.orm).Model(&Run{}).Select("source_id, max(started_at) AS last").
		Where("source_id IN ?", ids).Group("source_id").Scan(&rows).Error
	if err != nil {
		return nil, wrap("last run starts", err)
	}
	for _, r := range rows {
		out[r.SourceID] = r.Last
	}
	return out, nil
}

// LastRunAt implements Store.
//
// cross-org: every platform source's runs.
func (s gormStore) LastRunAt(ctx context.Context) (*time.Time, error) {
	var last sql.NullTime
	if err := db.Conn(ctx, s.orm).Raw(`SELECT max(started_at) FROM ingest_runs`).Row().Scan(&last); err != nil {
		return nil, wrap("last run", err)
	}
	if !last.Valid {
		return nil, nil
	}
	return &last.Time, nil
}

// CountEvents implements Store.
//
// cross-org: the platform's imported events (the admin's summary).
func (s gormStore) CountEvents(ctx context.Context, f EventFilter) (int, error) {
	var n int64
	if err := eventWhere(db.Conn(ctx, s.orm).Model(&ImportedEvent{}), f).Count(&n).Error; err != nil {
		return 0, wrap("count imported events", err)
	}
	return int(n), nil
}

// ---- usage ledger

// InsertUsage implements Store.
//
// cross-org: the platform's usage ledger.
func (s gormStore) InsertUsage(ctx context.Context, u Usage) error {
	if err := db.Conn(ctx, s.orm).Create(&u).Error; err != nil {
		return wrap("insert usage", err)
	}
	return nil
}

// UsageSince implements Store.
//
// cross-org: the platform's usage ledger.
func (s gormStore) UsageSince(ctx context.Context, since time.Time) (UsageTotals, error) {
	var row struct {
		Cost  int64 `gorm:"column:cost"`
		Calls int   `gorm:"column:calls"`
	}
	err := db.Conn(ctx, s.orm).Raw(`SELECT COALESCE(sum(cost_usd_micros), 0)::bigint AS cost,
		COALESCE(sum(calls), 0)::bigint AS calls FROM ingest_usage WHERE occurred_at >= ?`, since).Scan(&row).Error
	if err != nil {
		return UsageTotals{}, wrap("usage since", err)
	}
	return UsageTotals{CostUSDMicros: row.Cost, Calls: row.Calls}, nil
}

// SourceCallsSince implements Store.
//
// cross-org: the platform's usage ledger.
func (s gormStore) SourceCallsSince(ctx context.Context, ids []uuid.UUID, since time.Time) (map[uuid.UUID]int, error) {
	out := make(map[uuid.UUID]int, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var rows []struct {
		SourceID uuid.UUID `gorm:"type:uuid;column:source_id"`
		Calls    int       `gorm:"column:calls"`
	}
	err := db.Conn(ctx, s.orm).Model(&Usage{}).Select("source_id, sum(calls)::bigint AS calls").
		Where("source_id IN ? AND occurred_at >= ?", ids, since).Group("source_id").Scan(&rows).Error
	if err != nil {
		return nil, wrap("source calls since", err)
	}
	for _, r := range rows {
		out[r.SourceID] = r.Calls
	}
	return out, nil
}

// DeleteUsageBefore implements Store. ingest_usage is append-only (no
// UPDATE for app_rw), so the batch takes no row lock (DeleteRunsBefore).
//
// cross-org: the worker's purge.
func (s gormStore) DeleteUsageBefore(ctx context.Context, before time.Time, limit int) (int, error) {
	res := db.Conn(ctx, s.orm).Exec(`DELETE FROM ingest_usage WHERE id IN (
		SELECT id FROM ingest_usage WHERE occurred_at < ? ORDER BY occurred_at, id LIMIT ?)`, before, limit)
	if res.Error != nil {
		return 0, wrap("delete usage", res.Error)
	}
	return int(res.RowsAffected), nil
}
