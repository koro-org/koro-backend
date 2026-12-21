package events

import (
	"context"
	"fmt"
	"time"
	"uuid"

	"gorm.io/gorm"

	"koro/internal/platform/db"
)

// trendEventSQL selects the events of a TrendFilter; each query adds its
// org scope.
const trendEventSQL = `SELECT e.id AS event_id, e.title, e.starts_at FROM events e
		  WHERE e.starts_at >= @from AND e.starts_at < @to AND e.requires_registration
		    AND ( @sensitive OR NOT e.is_sensitive_category)`

// NextTrendEvent implements TrendStore (events_org_idx).
func (s gormStore) NextTrendEvent(ctx context.Context, orgID uuid.UUID, f TrendFilter) (TrendEvent, bool, error) {
	return firstTrendEvent(db.Conn(ctx, s.orm).Raw(trendEventSQL+` AND e.org_id = @org_id AND e.status = 'published'
		  ORDER BY e.starts_at, e.id LIMIT 1`, map[string]any{
		"org_id": orgID, "from": f.From, "to": f.To, "sensitive": f.Sensitive}))
}

// LastTrendEvent implements TrendStore. It walks events_org_idx from the
// latest event and counts one event's places at a time
// (event_registrations_event_idx) until one has enough.
func (s gormStore) LastTrendEvent(ctx context.Context, orgID uuid.UUID, f TrendFilter, endedBy time.Time, minPlaces int) (TrendEvent, bool, error) {
	return firstTrendEvent(db.Conn(ctx, s.orm).Raw(trendEventSQL+` AND e.org_id = @org_id AND e.status IN ('published','completed')
		    AND e.ends_at <= @ended_by
		    AND (SELECT count(*) FROM event_registrations r
		          WHERE r.event_id = e.id AND r.org_id = e.org_id AND r.status IN ('confirmed','checked_in','no_show')) >= @min_places
		  ORDER BY e.starts_at DESC, e.id DESC LIMIT 1`, map[string]any{
		"org_id": orgID, "from": f.From, "to": f.To, "sensitive": f.Sensitive, "ended_by": endedBy, "min_places": minPlaces}))
}

// firstTrendEvent reads the one row of q, if any.
func firstTrendEvent(q *gorm.DB) (TrendEvent, bool, error) {
	var rows []struct {
		EventID  uuid.UUID
		Title    string
		StartsAt time.Time
	}
	if err := q.Scan(&rows).Error; err != nil {
		return TrendEvent{}, false, fmt.Errorf("events: trend event: %w", err)
	}
	if len(rows) == 0 {
		return TrendEvent{}, false, nil
	}
	return TrendEvent(rows[0]), true, nil
}

// RegistrationChanges implements TrendStore: one event's registrations
// (event_registrations_event_idx), added up in the database.
func (s gormStore) RegistrationChanges(ctx context.Context, orgID, eventID uuid.UUID, until time.Time) ([]DayChange, error) {
	var rows []DayChange
	err := db.Conn(ctx, s.orm).Raw(`WITH r AS (
		  SELECT confirmed_at, cancelled_at FROM event_registrations
		   WHERE event_id = @event_id AND org_id = @org_id AND confirmed_at <= @until
		), c AS (
		  SELECT (confirmed_at AT TIME ZONE 'Europe/Istanbul')::date AS day, 1 AS change FROM r
		  UNION ALL
		  SELECT (cancelled_at AT TIME ZONE 'Europe/Istanbul')::date, -1 FROM r WHERE cancelled_at <= @until
		)
		SELECT day, sum(change) AS change FROM c GROUP BY day ORDER BY day`,
		map[string]any{"org_id": orgID, "event_id": eventID, "until": until}).Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("events: registration changes: %w", err)
	}
	return rows, nil
}
