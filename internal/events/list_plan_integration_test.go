//go:build integration

package events_test

import (
	"context"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"gorm.io/gorm"

	"koro/internal/events"
	"koro/internal/platform/db"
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

// TestPublishedEvents_ReadTheCatalogIndex_Postgres (BE-309): the reads of
// published events alone, which events_listing_idx (dropped by 000228) could
// serve, can be served by events_catalog_idx: its predicate covers theirs.
func TestPublishedEvents_ReadTheCatalogIndex_Postgres(t *testing.T) {
	t.Parallel()
	d := testutil.NewDB(t)
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	user := uuid.NewV7()
	for name, read := range map[string]func(ctx context.Context, orm *gorm.DB) error{
		"door list": func(ctx context.Context, orm *gorm.DB) error {
			_, err := events.NewGormStore(orm).ListStaffEvents(ctx,
				events.StaffEventFilter{UserID: user, OrgIDs: []uuid.UUID{uuid.NewV7()}, EndsAfter: now}, nil, 21)
			return err
		},
		"recommendations": func(ctx context.Context, orm *gorm.DB) error {
			_, err := events.NewGormStore(orm).RecommendableEvents(ctx, events.RecommendFilter{UserID: user, From: now,
				To: now.AddDate(0, 1, 0), Categories: []events.Category{events.CategoryWorkshop}}, 21)
			return err
		},
		"complete ended": func(ctx context.Context, orm *gorm.DB) error {
			_, err := events.NewGormStore(orm).CompleteEnded(ctx, now, 100)
			return err
		},
	} {
		if plan := testutil.Plan(t, d, read); !strings.Contains(plan, "events_catalog_idx") {
			t.Errorf("%s: the plan does not read events_catalog_idx:\n%s", name, plan)
		}
	}
}

// TestListEvents_SearchDoesNotWalkTheList_Postgres (BE-306): the matches of
// a text search come from the trigram and full-text indexes and are sorted
// afterwards. In list order the planner would read every upcoming event for
// a word whose matches the visitor cannot see: here "Robotik" is a tenth of
// the upcoming events, all of them members-only.
func TestListEvents_SearchDoesNotWalkTheList_Postgres(t *testing.T) {
	t.Parallel()
	d := testutil.NewDB(t)
	w := pgWorld(d)
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	if _, err := d.Pool.Exec(t.Context(), `INSERT INTO events (org_id, created_by, title, slug, category, format, starts_at, ends_at,
			visibility, status, published_at)
		SELECT $1, $2, CASE WHEN g % 10 = 0 THEN 'Robotik Atölyesi ' ELSE 'Satranç Turnuvası ' END || g, 'e-' || g, 'other', 'in_person',
			$3::timestamptz + make_interval(hours => g), $3::timestamptz + make_interval(hours => g + 2),
			CASE WHEN g % 10 = 0 THEN 'members' ELSE 'public' END, 'published', $3::timestamptz
		FROM generate_series(1, 4000) g`, w.org(t), w.user(t), now); err != nil {
		t.Fatal(err)
	}
	analyzeEvents(t, d)
	for _, c := range []struct {
		name string
		f    events.ListFilter
	}{
		{"matches not visible", events.ListFilter{EndsAfter: &now, Q: "Robotik"}},
		{"frequent word", events.ListFilter{EndsAfter: &now, Q: "satranç"}},
		{"no match", events.ListFilter{EndsAfter: &now, Q: "zzqxw"}},
		{"newest publication", events.ListFilter{EndsAfter: &now, Q: "Robotik", Sort: events.SortPublishedNew}},
	} {
		plan := testutil.Plan(t, d, func(ctx context.Context, orm *gorm.DB) error {
			_, err := events.NewGormStore(orm).ListEvents(ctx, c.f, nil, 21)
			return err
		})
		if strings.Contains(plan, "Index Scan using events_catalog_idx") || !strings.Contains(plan, "Sort Key") {
			t.Errorf("%s: the plan walks the list order:\n%s", c.name, plan)
		}
	}
}

// analyzeEvents gives the planner the statistics of events, as its owner:
// app_rw may not ANALYZE.
func analyzeEvents(t *testing.T, d *db.DB) {
	t.Helper()
	cfg := d.Pool.Config().ConnConfig
	cfg.User, cfg.Password = "app_owner", testutil.RolePassword
	conn, err := pgx.ConnectConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(t.Context(), `ANALYZE events`); err != nil {
		t.Fatal(err)
	}
}
