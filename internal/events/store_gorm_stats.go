package events

import (
	"context"
	"fmt"
	"time"
	"uuid"

	"koro/internal/platform/db"
)

// Organisers implements StatsStore: a scan of the events, like EventStats.
//
// cross-org: the organisers behind the platform panel's counts; only org
// IDs leave.
func (s gormStore) Organisers(ctx context.Context, from, to time.Time) ([]uuid.UUID, error) {
	out, err := s.orgIDs(ctx, `SELECT DISTINCT org_id FROM events
	  WHERE status <> 'draft' AND starts_at >= ? AND starts_at < ? ORDER BY org_id`, from, to)
	if err != nil {
		return nil, fmt.Errorf("events: organisers: %w", err)
	}
	return out, nil
}

// orgIDs reads the org_id column of a query.
//
// cross-org: Organisers and ActiveOrgs, the platform panel's; only org IDs
// leave.
func (s gormStore) orgIDs(ctx context.Context, sql string, args ...any) ([]uuid.UUID, error) {
	var rows []struct{ OrgID uuid.UUID }
	if err := db.Conn(ctx, s.orm).Raw(sql, args...).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		out[i] = r.OrgID
	}
	return out, nil
}

// EventStats implements StatsStore.
//
// cross-org: the platform panel's counts of every event.
func (s gormStore) EventStats(ctx context.Context, orgIDs []uuid.UUID, from, to, now time.Time) (EventStats, error) {
	conn, open := db.Conn(ctx, s.orm), db.UUIDArray(orgIDs)
	var counts struct {
		Upcoming  int
		Held      int
		Cancelled int
	}
	if err := conn.Raw(`SELECT count(*) FILTER (WHERE status = 'published' AND starts_at > ?) AS upcoming,
	        count(*) FILTER (WHERE status IN ('published','completed') AND NOT is_sensitive_category AND org_id = ANY( ?)
	                           AND starts_at >= ? AND starts_at < ? AND starts_at <= ?) AS held,
	        count(*) FILTER (WHERE status = 'cancelled' AND NOT is_sensitive_category AND org_id = ANY( ?)
	                           AND starts_at >= ? AND starts_at < ?) AS cancelled
	   FROM events`, now, open, from, to, now, open, from, to).Scan(&counts).Error; err != nil {
		return EventStats{}, fmt.Errorf("events: event stats: %w", err)
	}
	var part struct {
		Registered           int
		CheckedIn            int
		AttendanceRegistered int
		AttendanceCheckedIn  int
	}
	if err := conn.Raw(`SELECT count(*) FILTER (WHERE r.status IN ('confirmed','checked_in','no_show')) AS registered,
	        count(*) FILTER (WHERE r.status = 'checked_in') AS checked_in,
	        count(*) FILTER (WHERE e.checkin_enabled AND r.status IN ('confirmed','checked_in','no_show')) AS attendance_registered,
	        count(*) FILTER (WHERE e.checkin_enabled AND r.status = 'checked_in') AS attendance_checked_in
	   FROM event_registrations r JOIN events e ON e.id = r.event_id
	  WHERE e.status IN ('published','completed') AND NOT e.is_sensitive_category AND e.org_id = ANY( ?)
	    AND e.starts_at >= ? AND e.starts_at < ? AND e.starts_at <= ?`,
		open, from, to, now).Scan(&part).Error; err != nil {
		return EventStats{}, fmt.Errorf("events: participation stats: %w", err)
	}
	return EventStats{Upcoming: counts.Upcoming, Held: counts.Held, Cancelled: counts.Cancelled,
		Registered: part.Registered, CheckedIn: part.CheckedIn,
		Attendance: Attendance{Registered: part.AttendanceRegistered, CheckedIn: part.AttendanceCheckedIn}}, nil
}

// OrgEventFigures implements StatsStore (events_org_idx).
//
// cross-org: keyed by the orgs the caller resolved for its own panel (one
// club); registrants never leave, only counts.
func (s gormStore) OrgEventFigures(ctx context.Context, orgIDs []uuid.UUID, from, to time.Time, sensitive bool, limit int) ([]EventFigures, error) {
	var rows []EventFigures
	err := db.Conn(ctx, s.orm).Raw(`SELECT e.id AS event_id, e.org_id, e.title, e.status, e.starts_at, e.ends_at,
	        e.is_sensitive_category AS sensitive, e.checkin_enabled,
	        count(r.id) FILTER (WHERE r.status IN ('confirmed','checked_in','no_show')) AS registered,
	        count(r.id) FILTER (WHERE r.status = 'checked_in') AS checked_in,
	        count(r.id) FILTER (WHERE r.status = 'no_show') AS no_show
	   FROM events e LEFT JOIN event_registrations r ON r.event_id = e.id AND r.org_id = e.org_id
	  WHERE e.org_id IN ? AND e.status <> 'draft' AND e.starts_at >= ? AND e.starts_at < ?
	    AND ( ? OR NOT e.is_sensitive_category)
	  GROUP BY e.id ORDER BY e.starts_at DESC, e.id DESC LIMIT ?`, orgIDs, from, to, sensitive, limit).Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("events: org event figures: %w", err)
	}
	if rows == nil {
		rows = []EventFigures{}
	}
	return rows, nil
}

// OrgEventTotals implements StatsStore (events_org_idx).
//
// cross-org: keyed by the orgs the caller resolved for its own panel (the
// clubs of one university); only counts leave.
func (s gormStore) OrgEventTotals(ctx context.Context, orgIDs []uuid.UUID, from, to, now time.Time) (map[uuid.UUID]EventTotals, error) {
	var rows []struct {
		OrgID      uuid.UUID
		Events     int
		Registered int
	}
	err := db.Conn(ctx, s.orm).Raw(`SELECT e.org_id, count(DISTINCT e.id) AS events,
	        count(r.id) FILTER (WHERE e.starts_at <= ? AND r.status IN ('confirmed','checked_in','no_show')) AS registered
	   FROM events e LEFT JOIN event_registrations r ON r.event_id = e.id AND r.org_id = e.org_id
	  WHERE e.org_id IN ? AND e.status IN ('published','completed') AND NOT e.is_sensitive_category
	    AND e.starts_at >= ? AND e.starts_at < ?
	  GROUP BY e.org_id`, now, orgIDs, from, to).Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("events: org event totals: %w", err)
	}
	out := make(map[uuid.UUID]EventTotals, len(rows))
	for _, r := range rows {
		out[r.OrgID] = EventTotals{Events: r.Events, Registered: r.Registered}
	}
	return out, nil
}

// ActiveOrgs implements StatsStore. No index serves the range over every
// org (events_listing_idx holds published events only): it reads the events
// table once, like EventStats.
//
// cross-org: the platform panel's active clubs; only org IDs leave.
func (s gormStore) ActiveOrgs(ctx context.Context, from, to, now time.Time) ([]uuid.UUID, error) {
	out, err := s.orgIDs(ctx, `SELECT DISTINCT org_id FROM events
	  WHERE status IN ('published','completed') AND NOT is_sensitive_category
	    AND starts_at >= ? AND starts_at < ? AND starts_at <= ? ORDER BY org_id`, from, to, now)
	if err != nil {
		return nil, fmt.Errorf("events: active orgs: %w", err)
	}
	return out, nil
}
