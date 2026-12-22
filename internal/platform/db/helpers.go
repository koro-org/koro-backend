package db

import (
	"context"
	"encoding/hex"
	"slices"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// LockIf adds FOR UPDATE to q when lock is set (a read that a write in the
// same transaction depends on, 05 §5.4).
func LockIf(q *gorm.DB, lock bool) *gorm.DB {
	if lock {
		return q.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate})
	}
	return q
}

// LockIndex holds the blind indexes of one value (crypto.Index.All) for the
// rest of the transaction carried by ctx, so that of two writers of the same
// value the second one sees the row of the first, whichever key each of them
// writes with. It locks no row and creates none.
//
// cross-org: digests; no table is read.
func LockIndex(ctx context.Context, orm *gorm.DB, sums [][]byte) error {
	names := make([]string, len(sums))
	for i, s := range sums {
		names[i] = hex.EncodeToString(s)
	}
	slices.Sort(names) // one order for everybody: no deadlock
	for _, n := range names {
		if err := Conn(ctx, orm).Exec(`SELECT pg_advisory_xact_lock(hashtextextended( ?, 0))`, "blind_index:"+n).Error; err != nil {
			return Translate(err)
		}
	}
	return nil
}

// UTCPtr returns t in UTC (nil stays nil): timestamps leave the service and
// enter the database in UTC.
func UTCPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// Nullable maps "" to NULL for an optional text column.
func Nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
