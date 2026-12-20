//go:build integration

package pipeline_test

import (
	"errors"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/events"
	"koro/internal/orgs"
	"koro/internal/pipeline"
	"koro/internal/platform/civil"
	"koro/internal/platform/clock"
	"koro/internal/platform/db"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/httpx"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/privacy"
	"koro/internal/platform/testutil"
)

func TestMain(m *testing.M) { os.Exit(testutil.Run(m)) }

var seq atomic.Int64

func nextN() string { return strconv.FormatInt(seq.Add(1), 10) }

// pgWorld inserts the parent rows (organizations, users, events) as app_rw.
func pgWorld(d *db.DB) world {
	exec := func(t *testing.T, sql string, args ...any) {
		t.Helper()
		if _, err := d.Pool.Exec(t.Context(), sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	org := func(kind string) func(t *testing.T) uuid.UUID {
		return func(t *testing.T) uuid.UUID {
			id, n := uuid.NewV7(), nextN()
			exec(t, `INSERT INTO organizations (id, kind, name, slug) VALUES ($1, $2, $3, $4)`, id, kind, "Org "+n, kind+"-"+n)
			return id
		}
	}
	user := func(t *testing.T) uuid.UUID {
		id := uuid.NewV7()
		exec(t, `INSERT INTO users (id, status, email, email_normalized, first_name, last_name, signup_persona)
			VALUES ($1, 'active', $2, $2, 'Ada', 'Yılmaz', 'company')`, id, "p"+nextN()+"@example.test")
		return id
	}
	return world{
		company: org("company"), club: org("club"), user: user,
		event: func(t *testing.T, host uuid.UUID) uuid.UUID {
			id := uuid.NewV7()
			exec(t, `INSERT INTO events (id, org_id, created_by, title, slug, category, format, starts_at, ends_at, status, published_at)
				VALUES ($1, $2, $3, 'Kariyer Günü', $4, 'career', 'in_person', now() + interval '30 days', now() + interval '31 days',
				'published', now())`, id, host, user(t), "e-"+nextN())
			return id
		},
	}
}

func TestStore_Contract_Gorm(t *testing.T) {
	t.Parallel()
	storeContract(t, func(t *testing.T) (pipeline.Store, world) {
		d := testutil.NewDB(t)
		return pipeline.NewGormStore(d.ORM), pgWorld(d)
	})
}

// TestPipeline_Postgres_Checks (000222): the CHECKs refuse a closed stage
// without closed_at, an open one with it, a lost reason off lost and a text
// over its limit; app_rw may not edit a note or a history row's codes (the
// rest of the schema: db/migrations TestSchema_Pipeline).
func TestPipeline_Postgres_Checks(t *testing.T) {
	t.Parallel()
	d := testutil.NewDB(t)
	w := pgWorld(d)
	ctx := t.Context()
	co, club, by := w.company(t), w.club(t), w.user(t)
	ev := w.event(t, club)
	s := pipeline.NewGormStore(d.ORM)
	it, err := s.InsertItem(ctx, newItem(co, club, &ev, by, time.Now().UTC()))
	if err != nil {
		t.Fatal(err)
	}
	for name, sql := range map[string]string{
		"won without closed_at":   `UPDATE pipeline_items SET stage = 'won' WHERE id = $1`,
		"open with closed_at":     `UPDATE pipeline_items SET closed_at = now() WHERE id = $1`,
		"lost reason off lost":    `UPDATE pipeline_items SET lost_reason = 'budget' WHERE id = $1`,
		"next step over 200":      `UPDATE pipeline_items SET next_step = repeat('a', 201) WHERE id = $1`,
		"unknown stage":           `UPDATE pipeline_items SET stage = 'maybe' WHERE id = $1`,
		"host is a company":       `UPDATE pipeline_items SET host_org_id = org_id, host_org_kind = 'club' WHERE id = $1`,
		"note over 2000":          `INSERT INTO pipeline_notes (item_id, org_id, kind, body) VALUES ($1, '` + co.String() + `', 'note', repeat('a', 2001))`,
		"history with free text":  `INSERT INTO pipeline_activities (item_id, org_id, kind, to_value) VALUES ($1, '` + co.String() + `', 'created', repeat('a', 41))`,
		"history of unknown kind": `INSERT INTO pipeline_activities (item_id, org_id, kind) VALUES ($1, '` + co.String() + `', 'commented')`,
	} {
		if _, err := d.Pool.Exec(ctx, sql, it.ID); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	n, err := s.InsertNote(ctx, pipeline.Note{ID: uuid.NewV7(), ItemID: it.ID, OrgID: co, AuthorUserID: &by, Kind: pipeline.NoteNote, Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx, `UPDATE pipeline_notes SET body = 'y' WHERE id = $1`, n.ID); err == nil {
		t.Error("app_rw edited a note")
	}
	if _, err := d.Pool.Exec(ctx, `UPDATE pipeline_activities SET kind = 'created' WHERE item_id = $1`, it.ID); err == nil {
		t.Error("app_rw edited a history row's kind")
	}
}

// TestPipeline_Postgres_Service runs the service over PostgreSQL (READ
// COMMITTED transactions of the app_rw pool): a record and its first note,
// an update under If-Match, a note that keeps the ETag, the timeline, the
// KVKK erasure and the retention sweep.
func TestPipeline_Postgres_Service(t *testing.T) {
	t.Parallel()
	d := testutil.NewDB(t)
	w := pgWorld(d)
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Microsecond))
	e := newEnvWith(t, clk, pipeline.NewGormStore(d.ORM), d.Tx, idempotency.NewGormStore(d.ORM))
	ctx := t.Context()
	// The service's fakes name the persona orgs; PostgreSQL needs the rows.
	co, club, me := w.company(t), w.club(t), w.user(t)
	e.orgs.set(co, "company", "active")
	e.orgs.set(club, "club", "active")
	e.orgs.members[co] = map[uuid.UUID]authz.MemberRole{me: authz.MemberCompanyAdmin}
	a := authz.Actor{Kind: authz.KindUser, UserID: me, SessionID: uuid.NewV7(), MFAVerified: true,
		Memberships: []authz.Membership{{OrgID: co, OrgKind: authz.OrgCompany, Role: authz.MemberCompanyAdmin}}}
	v, err := e.svc.CreateItem(ctx, a, co, pipeline.CreateInput{HostOrgID: &club, Note: ptr("İlk görüşme")})
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Minute)
	if _, err := e.svc.AddNote(ctx, a, co, v.Item.ID, pipeline.NoteInput{Kind: pipeline.NoteCall, Body: "Aradık"}); err != nil {
		t.Fatal(err)
	}
	won, err := e.svc.UpdateItem(ctx, a, co, v.Item.ID, v.ETag, pipeline.Patch{Stage: ptr(pipeline.StageWon)})
	if err != nil {
		t.Fatalf("update with the ETag read before the note: %v", err)
	}
	if won.Item.ClosedAt == nil || won.ETag == v.ETag {
		t.Fatalf("won = %+v", won.Item)
	}
	if _, err := e.svc.UpdateItem(ctx, a, co, v.Item.ID, v.ETag, pipeline.Patch{Stage: ptr(pipeline.StageLost)}); err == nil {
		t.Fatal("a stale ETag passed")
	}
	if tl := e.timeline(t, a, co, v.Item.ID); len(tl) < 4 {
		t.Fatalf("timeline = %v", kinds(tl))
	}
	res, err := e.mod.Privacy.Erase(ctx, me)
	if err != nil || res.Deleted != 2 || res.Retained != 1 {
		t.Fatalf("erase = %+v, %v", res, err)
	}
	if notes, _ := e.store.NotesBy(ctx, me); len(notes) != 0 {
		t.Fatalf("notes left: %v", notes)
	}
	sw, err := e.mod.Sweeper.Sweep(ctx, privacy.RetentionPolicy{Code: pipeline.PolicyItemClosed, Retention: time.Nanosecond,
		LegalApproved: true}, time.Now().Add(time.Hour))
	if err != nil || sw.Count != 1 {
		t.Fatalf("sweep = %+v, %v", sw, err)
	}
	if _, err := e.store.GetItem(ctx, co, v.Item.ID); !errors.Is(err, pipeline.ErrNotFound) {
		t.Fatalf("the swept record: %v", err)
	}
}

// TestPipeline_Postgres_Links runs Koro's own events over PostgreSQL
// (BE-288): an order opens a record under the row lock, a redelivery
// writes nothing twice, a cancelled event and a member who left write
// their lines, and the morning job finds the due step across companies.
func TestPipeline_Postgres_Links(t *testing.T) {
	t.Parallel()
	d := testutil.NewDB(t)
	w := pgWorld(d)
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Microsecond))
	e := newEnvWith(t, clk, pipeline.NewGormStore(d.ORM), d.Tx, idempotency.NewGormStore(d.ORM))
	ctx := t.Context()
	co, club, me := w.company(t), w.club(t), w.user(t)
	ev := w.event(t, club)
	e.orgs.set(co, "company", "active")
	e.orgs.set(club, "club", "active")
	e.orgs.members[co] = map[uuid.UUID]authz.MemberRole{me: authz.MemberCompanyAdmin}
	starts := clk.Now().Add(30 * 24 * time.Hour)
	e.events.put(events.Event{ID: ev, OrgID: club, Title: "Kariyer Günü", Slug: "kariyer", Status: events.StatusPublished,
		Visibility: events.VisibilityPublic, StartsAt: starts, EndsAt: starts.Add(time.Hour)})
	a := authz.Actor{Kind: authz.KindUser, UserID: me, SessionID: uuid.NewV7(), MFAVerified: true,
		Memberships: []authz.Membership{{OrgID: co, OrgKind: authz.OrgCompany, Role: authz.MemberCompanyAdmin}}}

	oid := e.order(co, orgs.KindCompany, me, eventLine(ev, club), clubLine(club))
	env := e.deliver(t, domainevent.OrderPlaced{OrderID: oid, OrgID: co})
	if err := e.run(t, env); err != nil {
		t.Fatal(err)
	}
	items, err := e.store.AssignedItems(ctx, co, me)
	if err != nil || len(items) != 2 {
		t.Fatalf("records opened = %d, %v", len(items), err)
	}
	for _, it := range items {
		if it.Stage != pipeline.StageNegotiating {
			t.Fatalf("stage %s", it.Stage)
		}
		if ks := systemKinds(e.timeline(t, a, co, it.ID)); count(ks, "order_placed") != 1 {
			t.Fatalf("timeline %v", ks)
		}
	}
	got, _ := e.events.get(ev)
	got.Status = events.StatusCancelled
	e.events.put(got)
	e.deliver(t, domainevent.EventCancelled{EventID: ev, OrgID: club})
	evItem, err := e.store.LockEventItem(ctx, co, ev)
	if err != nil {
		t.Fatal(err)
	}
	if ks := systemKinds(e.timeline(t, a, co, evItem.ID)); count(ks, "event_cancelled") != 1 {
		t.Fatalf("timeline %v", ks)
	}
	if _, err := e.svc.UpdateItem(ctx, a, co, evItem.ID, httpx.ETag(evItem.UpdatedAt),
		pipeline.Patch{NextStepOn: ptr(civil.Today(clk.Now()))}); err != nil {
		t.Fatal(err)
	}
	if err := e.mod.Jobs()[0].Handle(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.sender.to("pipeline.due_steps"); len(got) != 1 || got[0] != me {
		t.Fatalf("reminded %v", got)
	}
	delete(e.orgs.members[co], me)
	e.deliver(t, domainevent.MembershipEnded{OrgID: co, OrgKind: "company", UserID: me, Role: "company_admin"})
	if left, _ := e.store.AssignedItems(ctx, co, me); len(left) != 0 {
		t.Fatalf("records still assigned: %d", len(left))
	}
}
