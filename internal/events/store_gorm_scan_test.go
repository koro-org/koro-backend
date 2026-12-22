package events_test

import (
	"testing"
	"time"
	"uuid"

	"koro/internal/events"
	"koro/internal/platform/db/dbtest"
)

// TestStatsStore_GormScansItsRows (BE-291): GORM can map every type the
// panel reads are scanned into (a nested struct is a relation to it).
func TestStatsStore_GormScansItsRows(t *testing.T) {
	t.Parallel()
	s, ctx := events.NewGormStore(dbtest.OneRowORM(t)), t.Context()
	from, to, orgs := t0, t0.Add(time.Hour), []uuid.UUID{uuid.NewV7()}
	if _, err := s.EventStats(ctx, orgs, from, to, to); err != nil {
		t.Errorf("EventStats: %v", err)
	}
	if rows, err := s.Organisers(ctx, from, to); err != nil || len(rows) != 1 {
		t.Errorf("Organisers = %d rows, %v", len(rows), err)
	}
	if rows, err := s.OrgEventFigures(ctx, orgs, from, to, true, 10); err != nil || len(rows) != 1 {
		t.Errorf("OrgEventFigures = %d rows, %v", len(rows), err)
	}
	if rows, err := s.OrgEventTotals(ctx, orgs, from, to, to); err != nil || len(rows) != 1 {
		t.Errorf("OrgEventTotals = %d rows, %v", len(rows), err)
	}
	// BE-293.
	if rows, err := s.ActiveOrgs(ctx, from, to, to); err != nil || len(rows) != 1 {
		t.Errorf("ActiveOrgs = %d rows, %v", len(rows), err)
	}
	if _, ok, err := s.NextTrendEvent(ctx, orgs[0], events.TrendFilter{From: from, To: to}); err != nil || !ok {
		t.Errorf("NextTrendEvent = %v, %v", ok, err)
	}
	if _, ok, err := s.LastTrendEvent(ctx, orgs[0], events.TrendFilter{From: from, To: to}, to, 1); err != nil || !ok {
		t.Errorf("LastTrendEvent = %v, %v", ok, err)
	}
	if rows, err := s.RegistrationChanges(ctx, orgs[0], orgs[0], to); err != nil || len(rows) != 1 {
		t.Errorf("RegistrationChanges = %d rows, %v", len(rows), err)
	}
}
