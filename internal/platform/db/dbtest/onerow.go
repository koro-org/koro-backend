package dbtest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"strings"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// OneRowORM returns a GORM handle over a database that answers every query
// with one row of columns no destination has (two: GORM scans a lone one
// into the destination itself), a plain count (SELECT count(*) FROM …) with
// 1 and every other statement with one row affected. It says nothing about the SQL (a store's contract on PostgreSQL
// does), but it finds without a database what GORM trips over: it parses the
// type a query is scanned into when a row arrives, so a type it cannot map
// fails (a nested struct is a relation to it; BE-291), and a named parameter
// it did not recognise ("@ids::uuid[]") reaches the driver, which fails t.
func OneRowORM(t testing.TB) *gorm.DB {
	t.Helper()
	sqlDB := sql.OpenDB(oneRow{t})
	t.Cleanup(func() { _ = sqlDB.Close() })
	orm, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{DisableAutomaticPing: true, SkipDefaultTransaction: true})
	if err != nil {
		t.Fatal(err)
	}
	return orm
}

type oneRow struct{ t testing.TB }

func (o oneRow) Connect(context.Context) (driver.Conn, error) { return oneRowConn(o), nil }
func (oneRow) Driver() driver.Driver                          { return nil }

type oneRowConn struct{ t testing.TB }

func (oneRowConn) Prepare(string) (driver.Stmt, error)      { return nil, driver.ErrSkip }
func (oneRowConn) Begin() (driver.Tx, error)                { return nil, driver.ErrSkip }
func (oneRowConn) Close() error                             { return nil }
func (oneRowConn) CheckNamedValue(*driver.NamedValue) error { return nil }

func (c oneRowConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.check(query)
	if strings.HasPrefix(query, "SELECT count(*) FROM") {
		return &oneRowRows{columns: []string{"count"}}, nil
	}
	return &oneRowRows{columns: []string{"unmapped_a", "unmapped_b"}}, nil
}

func (c oneRowConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.check(query)
	return driver.RowsAffected(1), nil
}

// check fails the test on a named parameter GORM left in the statement.
func (c oneRowConn) check(query string) {
	if _, after, found := strings.Cut(query, "@"); found {
		name, _, _ := strings.Cut(after, " ")
		c.t.Errorf("GORM did not bind the parameter @%s (it ends a name at a space, a comma, a parenthesis, a quote or a semicolon): %s", name, query)
	}
}

type oneRowRows struct {
	columns []string
	read    bool
}

func (r *oneRowRows) Columns() []string { return r.columns }
func (*oneRowRows) Close() error        { return nil }
func (r *oneRowRows) Next(dest []driver.Value) error {
	if r.read {
		return io.EOF
	}
	r.read = true
	for i := range dest {
		dest[i] = int64(1)
	}
	return nil
}
