//go:build integration

package ingest_test

import (
	"testing"

	"koro/internal/ingest"
)

// TestStore_RecordsContract_Gorm (BE-250): the records contract over
// PostgreSQL (000203).
func TestStore_RecordsContract_Gorm(t *testing.T) {
	t.Parallel()
	storeRecordsContract(t, func(t *testing.T) (ingest.Store, world) {
		p := newPGModules(t)
		return ingest.NewGormStore(p.d.ORM), p.world()
	})
}

// TestChanges_Gorm (BE-250): a source moves, withdraws and lists its event
// again over PostgreSQL, in one row and in real transactions.
func TestChanges_Gorm(t *testing.T) {
	t.Parallel()
	p := newPGModules(t)
	ctx := t.Context()
	uni := p.world().uni(t)
	mod, fetch, tick := pgPipeline(t, p, nil)
	if _, err := mod.Service.AdminCreateSource(ctx, admin(t), ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterRSS,
		URL: lumaFeed, Label: "Takvim", UniversityID: uni}); err != nil {
		t.Fatal(err)
	}
	sources, err := mod.Service.AdminListSources(ctx, admin(t), ingest.SourceQuery{Limit: 10})
	if err != nil || len(sources.Items) != 1 {
		t.Fatalf("sources = %+v %v", sources, err)
	}
	const moved = "UID:1@k\nSUMMARY:Robotik Atölyesi\nDTSTART:20261127T150000Z"
	for _, step := range []struct{ vevent, want string }{
		{atolye, "2026-11-20 imported"},
		{moved, "2026-11-27 imported"},
		{moved + "\nSTATUS:CANCELLED", "2026-11-27 hidden:source_cancelled"},
		{moved + "\nCLASS:PRIVATE", "2026-11-27 hidden:source_withdrawn"},
		{atolye, "2026-11-20 imported"},
	} {
		fetch.Set(lumaFeed, calendar(step.vevent))
		if _, err := mod.Service.AdminRunSource(ctx, admin(t), sources.Items[0].ID); err != nil {
			t.Fatal(err)
		}
		tick()
		if n := pgCount(t, p, `SELECT count(*) FROM imported_events WHERE university_id = $1`, uni); n != 1 {
			t.Fatalf("%q: events = %d", step.vevent, n)
		}
		if n := pgCount(t, p, `SELECT count(*) FROM imported_events WHERE university_id = $1
			AND to_char(starts_at, 'YYYY-MM-DD') || ' ' || status || coalesce(':' || hidden_reason, '') = $2`, uni, step.want); n != 1 {
			t.Fatalf("%q: not %s", step.vevent, step.want)
		}
	}
	if n := pgCount(t, p, `SELECT count(*) FROM imported_event_records WHERE kind = 'former'`); n != 2 {
		t.Fatalf("former fingerprints = %d", n)
	}
}
