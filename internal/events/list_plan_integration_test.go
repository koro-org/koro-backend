//go:build integration

package events_test

import (
	"context"
	"strings"
	"testing"
	"time"
	"uuid"

	"gorm.io/gorm"

	"koro/internal/events"
	"koro/internal/platform/testutil"
)

// TestListEvents_ReadsTheCatalogIndex_Postgres (BE-301): a page of the
// public list comes from events_catalog_idx in list order, for an anonymous
// visitor and for a student, and the ended events and the other cities are
// skipped inside the index: their conditions are index conditions.
func TestListEvents_ReadsTheCatalogIndex_Postgres(t *testing.T) {
	t.Parallel()
	d := testutil.NewDB(t)
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	uni, user := uuid.NewV7(), uuid.NewV7()
	student := events.Viewer{UniversityID: &uni, MemberOrgs: []uuid.UUID{uuid.NewV7()}, UserID: &user}
	for _, c := range []struct {
		name  string
		f     events.ListFilter
		after *events.After
		conds []string
	}{
		{name: "first page", f: events.ListFilter{EndsAfter: &now}, conds: []string{"ends_at >"}},
		{name: "student", f: events.ListFilter{EndsAfter: &now, Viewer: student}, conds: []string{"ends_at >"}},
		{name: "city", f: events.ListFilter{EndsAfter: &now, City: "İstanbul"}, conds: []string{"ends_at >", "koro_norm(city) ="}},
		{name: "date range", f: events.ListFilter{StartsFrom: &now}, conds: []string{"starts_at >="}},
		{name: "after a cursor", f: events.ListFilter{EndsAfter: &now}, after: &events.After{At: now, ID: uuid.NewV7()},
			conds: []string{"ROW(starts_at, id) >", "ends_at >"}},
	} {
		plan := testutil.Plan(t, d, func(ctx context.Context, orm *gorm.DB) error {
			_, err := events.NewGormStore(orm).ListEvents(ctx, c.f, c.after, 21)
			return err
		})
		if !strings.Contains(plan, "events_catalog_idx") {
			t.Errorf("%s: the plan does not read events_catalog_idx:\n%s", c.name, plan)
			continue
		}
		// After a cursor the planner may sort the few rows of an empty table.
		if c.after == nil && strings.Contains(plan, "Sort") {
			t.Errorf("%s: the plan sorts:\n%s", c.name, plan)
		}
		_, cond, _ := strings.Cut(plan, "Index Cond:")
		cond, _, _ = strings.Cut(cond, "\n")
		for _, want := range c.conds {
			if !strings.Contains(cond, want) {
				t.Errorf("%s: index condition lacks %q:\n%s", c.name, want, plan)
			}
		}
	}
}
