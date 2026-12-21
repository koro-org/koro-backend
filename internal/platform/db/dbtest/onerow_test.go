package dbtest_test

import (
	"testing"

	"koro/internal/platform/db/dbtest"
)

// spyTB records whether the code under test failed it.
type spyTB struct {
	testing.TB
	failed bool
}

func (s *spyTB) Errorf(string, ...any) { s.failed = true }
func (s *spyTB) Cleanup(f func())      { s.TB.Cleanup(f) }

func TestOneRowORM_FindsWhatGormTripsOver(t *testing.T) {
	t.Parallel()
	type inner struct{ A int }
	type flat struct {
		A int `gorm:"column:a"`
	}
	type nested struct {
		In inner
	}
	args := map[string]any{"ids": 1}
	for name, tc := range map[string]struct {
		sql    string
		dest   any
		wantOK bool
	}{
		"a flat row":             {`SELECT a FROM t WHERE id = CAST( @ids AS int)`, &[]flat{}, true},
		"a nested struct":        {`SELECT a FROM t WHERE id = CAST( @ids AS int)`, &[]nested{}, false},
		"a parameter and a cast": {`SELECT a FROM t WHERE id = @ids::int`, &[]flat{}, false},
	} {
		spy := &spyTB{TB: t}
		err := dbtest.OneRowORM(spy).Raw(tc.sql, args).Scan(tc.dest).Error
		if ok := err == nil && !spy.failed; ok != tc.wantOK {
			t.Errorf("%s: ok = %v (%v), want %v", name, ok, err, tc.wantOK)
		}
	}
	spy := &spyTB{TB: t}
	if res := dbtest.OneRowORM(spy).Exec(`DELETE FROM t WHERE id = @ids`, args); res.Error != nil || res.RowsAffected != 1 || spy.failed {
		t.Errorf("a statement: %v, %d rows, failed %v", res.Error, res.RowsAffected, spy.failed)
	}
}
