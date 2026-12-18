//go:build integration

package testutil

import (
	"context"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"koro/internal/platform/db"
)

// sqlRecorder is a GORM logger that keeps the statements it traces, their
// parameters written in.
type sqlRecorder struct {
	logger.Interface
	stmts []string
}

func (r *sqlRecorder) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	r.stmts = append(r.stmts, sql)
}

// Plan runs read once on an ORM of d and returns the EXPLAIN plan of the
// one statement it sent, with sequential scans disabled: the plan of an
// (almost) empty test table then shows whether an index can serve the query
// at all, not whether it would pay off yet. read must use the ORM it is
// given and build its store from it:
//
//	plan := testutil.Plan(t, d, func(ctx context.Context, orm *gorm.DB) error {
//		_, err := orders.NewGormStore(orm).ListOrgOrders(ctx, org, f, nil, 26)
//		return err
//	})
func Plan(t testing.TB, d *db.DB, read func(ctx context.Context, orm *gorm.DB) error) string {
	t.Helper()
	rec := &sqlRecorder{Interface: logger.Discard}
	if err := read(t.Context(), d.ORM.Session(&gorm.Session{Logger: rec})); err != nil {
		t.Fatal(err)
	}
	if len(rec.stmts) != 1 {
		t.Fatalf("read sent %d statements, want 1: %q", len(rec.stmts), rec.stmts)
	}
	var plan []string
	err := d.Tx.WithTx(t.Context(), func(ctx context.Context) error {
		conn := db.Conn(ctx, d.ORM)
		if err := conn.Exec(`SET LOCAL enable_seqscan = off`).Error; err != nil {
			return err
		}
		return conn.Raw(`EXPLAIN ` + rec.stmts[0]).Scan(&plan).Error
	})
	if err != nil {
		t.Fatalf("explain %s: %v", rec.stmts[0], err)
	}
	return strings.Join(plan, "\n")
}
