package events_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"testing"
	"time"
	"uuid"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"koro/internal/events"
)

// oneRow is a database that answers every query with one row of columns
// no destination has (two: GORM scans a lone one into the destination itself). It says nothing about the SQL (the store contract on
// PostgreSQL does), but GORM parses the type a query is scanned into when a
// row arrives, so a type it cannot map fails here without a database.
type oneRow struct{}

func (oneRow) Connect(context.Context) (driver.Conn, error) { return oneRowConn{}, nil }
func (oneRow) Driver() driver.Driver                        { return nil }

type oneRowConn struct{}

func (oneRowConn) Prepare(string) (driver.Stmt, error)      { return nil, driver.ErrSkip }
func (oneRowConn) Begin() (driver.Tx, error)                { return nil, driver.ErrSkip }
func (oneRowConn) Close() error                             { return nil }
func (oneRowConn) CheckNamedValue(*driver.NamedValue) error { return nil }
func (oneRowConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &oneRowRows{}, nil
}

type oneRowRows struct{ read bool }

func (*oneRowRows) Columns() []string { return []string{"unmapped_a", "unmapped_b"} }
func (*oneRowRows) Close() error      { return nil }
func (r *oneRowRows) Next(dest []driver.Value) error {
	if r.read {
		return io.EOF
	}
	r.read = true
	dest[0], dest[1] = int64(1), int64(1)
	return nil
}

// TestStatsStore_GormScansItsRows (BE-291): GORM can map every type the
// panel reads are scanned into (a nested struct is a relation to it).
func TestStatsStore_GormScansItsRows(t *testing.T) {
	t.Parallel()
	sqlDB := sql.OpenDB(oneRow{})
	t.Cleanup(func() { _ = sqlDB.Close() })
	orm, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{DisableAutomaticPing: true, SkipDefaultTransaction: true})
	if err != nil {
		t.Fatal(err)
	}
	s, ctx := events.NewGormStore(orm), t.Context()
	from, to, orgs := t0, t0.Add(time.Hour), []uuid.UUID{uuid.NewV7()}
	if _, err := s.EventStats(ctx, from, to, to); err != nil {
		t.Errorf("EventStats: %v", err)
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
