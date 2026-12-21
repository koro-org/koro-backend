package pipeline_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit/audittest"
	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/directory"
	"koro/internal/events"
	"koro/internal/identity"
	"koro/internal/messaging"
	"koro/internal/notify"
	"koro/internal/orders"
	"koro/internal/orgs"
	"koro/internal/pipeline"
	"koro/internal/platform/clock"
	"koro/internal/platform/db"
	"koro/internal/platform/httpx"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/obs"
	"koro/internal/platform/problem"
)

// t0 is the test clock: 2026-12-21 09:00 in Istanbul (06:00 UTC).
var t0 = time.Date(2026, 12, 21, 6, 0, 0, 0, time.UTC)

var (
	companyA   = authztest.ID("company_a")
	companyB   = authztest.ID("company_b")
	clubA      = authztest.ID("club_a")
	clubB      = authztest.ID("club_b")
	clubSusp   = authztest.ID("club_suspended")
	uniA       = authztest.ID("uni_a")
	platformID = authztest.ID("platform_org")

	eventA       = authztest.ID("event_a")         // club_a, public, published
	eventB       = authztest.ID("event_b")         // club_b, public, published
	eventUni     = authztest.ID("event_uni")       // uni_a, public, published
	eventDraft   = authztest.ID("event_draft")     // club_a, draft
	eventCancel  = authztest.ID("event_cancelled") // club_a, public, cancelled
	eventMembers = authztest.ID("event_members")   // club_a, members only
	eventCompany = authztest.ID("event_company")   // company_b's own public event
	eventPast    = authztest.ID("event_past")      // club_b, public, completed

	recruiter = actor("company_member")       // company_a recruiter
	admin     = actor("company_admin")        // company_a admin (MFA)
	owner     = actor("company_owner_a")      // company_a owner (MFA)
	otherCo   = actor("other_company_member") // company_b admin
	clubAdmin = actor("club_admin")           // club_a admin
	padmin    = actor("platform_admin")
)

func actor(name string) authz.Actor {
	p, ok := authztest.Get(name)
	if !ok {
		panic("unknown persona " + name)
	}
	return p.Actor
}

// ---- fakes

type fakeEvents struct {
	mu   sync.Mutex
	rows map[uuid.UUID]events.Event
	orgs *fakeOrgs
	// lists records the actors and queries of ListEvents.
	lists []events.ListQuery
	kinds []authz.Kind
}

func (f *fakeEvents) put(e events.Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[e.ID] = e
}

func (f *fakeEvents) get(id uuid.UUID) (events.Event, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.rows[id]
	return e, ok
}

// GetEvent is events.event.read in short: a draft or a non-public event is
// the organiser's members' only.
func (f *fakeEvents) GetEvent(_ context.Context, a authz.Actor, id uuid.UUID) (events.EventView, error) {
	e, ok := f.get(id)
	if !ok {
		return events.EventView{}, events.ErrNotFound
	}
	if (e.Status == events.StatusDraft || e.Visibility != events.VisibilityPublic) && !a.MemberOf(e.OrgID) {
		return events.EventView{}, events.ErrNotFound
	}
	return events.EventView{Event: e, CoverPublicURL: "https://media.example.test/" + e.Slug + ".webp"}, nil
}

func (f *fakeEvents) Get(_ context.Context, id uuid.UUID) (events.EventSummary, error) {
	e, ok := f.get(id)
	if !ok {
		return events.EventSummary{}, events.ErrNotFound
	}
	return events.EventSummary{ID: e.ID, OrgID: e.OrgID, Title: e.Title, Slug: e.Slug, Status: e.Status,
		StartsAt: e.StartsAt, EndsAt: e.EndsAt, Visibility: e.Visibility}, nil
}

// ListEvents is listEvents in short over published and completed events
// (the fake does not apply the viewer: the calendar must keep the public
// ones itself), soonest first, by organiser and start window, keyset paged.
func (f *fakeEvents) ListEvents(ctx context.Context, a authz.Actor, q events.ListQuery) (events.EventPage, error) {
	f.mu.Lock()
	f.lists, f.kinds = append(f.lists, q), append(f.kinds, a.Kind)
	var rows []events.Event
	for _, e := range f.rows {
		switch {
		case e.Status != events.StatusPublished && e.Status != events.StatusCompleted,
			q.OrgIDs != nil && !slices.Contains(q.OrgIDs, e.OrgID),
			q.StartsFrom != nil && e.StartsAt.Before(*q.StartsFrom),
			q.StartsTo != nil && !e.StartsAt.Before(*q.StartsTo),
			q.After != nil && (e.StartsAt.Before(q.After.At) || e.StartsAt.Equal(q.After.At) && e.ID.String() <= q.After.ID.String()):
			continue
		}
		rows = append(rows, e)
	}
	f.mu.Unlock()
	slices.SortFunc(rows, func(a, b events.Event) int {
		if c := a.StartsAt.Compare(b.StartsAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID.String(), b.ID.String())
	})
	p := events.EventPage{Items: []events.EventView{}, Sort: events.SortStartsAt}
	if len(rows) > q.Limit {
		rows = rows[:q.Limit]
		last := rows[len(rows)-1]
		p.Next = &events.After{At: last.StartsAt, ID: last.ID}
	}
	for _, e := range rows {
		o, err := f.orgs.Get(ctx, e.OrgID)
		if err != nil {
			return events.EventPage{}, err
		}
		p.Items = append(p.Items, events.EventView{Event: e, Org: o, CoverPublicURL: "https://media.example.test/" + e.Slug + ".webp"})
	}
	return p, nil
}

// fakeCommerce answers the calendar's commerce marks.
type fakeCommerce struct {
	sponsored map[uuid.UUID]bool // events company_a bought at
	offered   map[uuid.UUID]bool // events with a package on sale
	asked     int
}

func (c *fakeCommerce) SponsoredEvents(_ context.Context, buyer uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	c.asked++
	out := map[uuid.UUID]bool{}
	for _, id := range ids {
		if buyer == companyA && c.sponsored[id] {
			out[id] = true
		}
	}
	return out, nil
}

func (c *fakeCommerce) EventsWithOpenOfferings(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	out := map[uuid.UUID]bool{}
	for _, id := range ids {
		if c.offered[id] {
			out[id] = true
		}
	}
	return out, nil
}

type fakeOrgs struct {
	mu      sync.Mutex
	rows    map[uuid.UUID]orgs.OrgSummary
	members map[uuid.UUID]map[uuid.UUID]authz.MemberRole // org → user → role
}

func (o *fakeOrgs) set(id uuid.UUID, kind orgs.Kind, st orgs.Status) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.rows[id] = orgs.OrgSummary{ID: id, Kind: kind, Name: "Org " + id.String()[:8], Slug: "org-" + id.String()[:8], Status: st}
}

func (o *fakeOrgs) Get(_ context.Context, id uuid.UUID) (orgs.OrgSummary, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	s, ok := o.rows[id]
	if !ok {
		return orgs.OrgSummary{}, orgs.ErrNotFound
	}
	return s, nil
}

func (o *fakeOrgs) GetMany(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]orgs.OrgSummary, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := map[uuid.UUID]orgs.OrgSummary{}
	for _, id := range ids {
		if s, ok := o.rows[id]; ok {
			out[id] = s
		}
	}
	return out, nil
}

func (o *fakeOrgs) HasRole(_ context.Context, orgID, userID uuid.UUID, roles ...authz.MemberRole) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	r, ok := o.members[orgID][userID]
	return ok && slices.Contains(roles, r), nil
}

func (o *fakeOrgs) ActiveMemberIDs(_ context.Context, orgID uuid.UUID) ([]uuid.UUID, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []uuid.UUID
	for id := range o.members[orgID] {
		out = append(out, id)
	}
	slices.SortFunc(out, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	return out, nil
}

// leave drops a member from an org.
func (o *fakeOrgs) leave(orgID, userID uuid.UUID) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.members[orgID], userID)
}

func (o *fakeOrgs) PublicLogoURLs(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	out := map[uuid.UUID]string{}
	for _, id := range ids {
		if id == clubA {
			out[id] = "https://media.example.test/club-a.webp"
		}
	}
	return out, nil
}

type fakeClubs struct{}

func (fakeClubs) GetClub(_ context.Context, orgID uuid.UUID) (directory.Club, error) {
	switch orgID {
	case clubA:
		return directory.Club{OrgID: orgID, UniversityID: uniA, ClaimStatus: directory.ClaimClaimed}, nil
	case clubB, clubSusp:
		return directory.Club{OrgID: orgID, UniversityID: uniA, ClaimStatus: directory.ClaimUnclaimed}, nil
	}
	return directory.Club{}, directory.ErrNotFound
}

func (fakeClubs) ClubUniversities(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]directory.University, error) {
	short := "BOUN"
	out := map[uuid.UUID]directory.University{}
	for _, id := range ids {
		if id == clubA || id == clubB {
			out[id] = directory.University{ID: authztest.UniversityID("uni_a"), Name: "Matris Üniversitesi", ShortName: &short}
		}
	}
	return out, nil
}

type fakeUsers struct{ erased map[uuid.UUID]bool }

func (u fakeUsers) GetMany(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]identity.UserSummary, error) {
	out := map[uuid.UUID]identity.UserSummary{}
	for _, id := range ids {
		if u.erased[id] {
			out[id] = identity.UserSummary{ID: id, Status: identity.StatusErased}
			continue
		}
		out[id] = identity.UserSummary{ID: id, Status: identity.StatusActive, FirstName: "Ayşe", LastName: "Kaya"}
	}
	return out, nil
}

// fakeOrders holds orders with their lines (the links' system read) and
// answers the record's card with orders.order.list in short: a company
// admin of the buyer.
type fakeOrders struct {
	mu    sync.Mutex
	rows  map[uuid.UUID]orders.Order
	lines map[uuid.UUID][]orders.Line
}

func (f *fakeOrders) put(o orders.Order, lines ...orders.Line) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[o.ID], f.lines[o.ID] = o, lines
}

func (f *fakeOrders) ForBilling(_ context.Context, id uuid.UUID) (orders.Order, []orders.Line, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.rows[id]
	if !ok {
		return orders.Order{}, nil, orders.ErrNotFound
	}
	return o, slices.Clone(f.lines[id]), nil
}

func buyerAdmin(a authz.Actor, orgID uuid.UUID) bool {
	return a.HasOrgRole(orgID, authz.MemberCompanyAdmin, authz.MemberCompanyOwner)
}

func (f *fakeOrders) ListOrgOrders(_ context.Context, a authz.Actor, orgID uuid.UUID, q orders.ListQuery) (orders.OrderPage, error) {
	if !buyerAdmin(a, orgID) {
		return orders.OrderPage{}, problem.ErrForbidden
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	p := orders.OrderPage{}
	for id, o := range f.rows {
		if o.OrgID != orgID || q.EventID != nil && !slices.ContainsFunc(f.lines[id], func(l orders.Line) bool {
			return l.EventID != nil && *l.EventID == *q.EventID
		}) {
			continue
		}
		p.Items = append(p.Items, o)
	}
	slices.SortFunc(p.Items, func(a, b orders.Order) int { return b.PlacedAt.Compare(a.PlacedAt) })
	return p, nil
}

func (f *fakeOrders) GetOrder(_ context.Context, a authz.Actor, id uuid.UUID) (orders.OrderView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.rows[id]
	if !ok || !buyerAdmin(a, o.OrgID) {
		return orders.OrderView{}, orders.ErrNotFound
	}
	return orders.OrderView{Order: o, Lines: slices.Clone(f.lines[id])}, nil
}

// fakeInquiries is messaging's InquiryFacts: the company's inquiries;
// closed is the feature's gate (nothing is known behind it).
type fakeInquiries struct {
	mu     sync.Mutex
	rows   map[uuid.UUID]messaging.InquiryFacts
	links  []messaging.InquiryLink // the current ones, of company_a
	asked  int                     // how often they were read
	closed bool
}

// CurrentInquiries is messaging's: the links to the targets asked for.
func (f *fakeInquiries) CurrentInquiries(_ context.Context, orgID uuid.UUID, eventIDs, hostIDs []uuid.UUID) ([]messaging.InquiryLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked++
	var out []messaging.InquiryLink
	for _, l := range f.links {
		if f.closed || orgID != companyA || l.EventID != nil && !slices.Contains(eventIDs, *l.EventID) ||
			l.EventID == nil && !slices.Contains(hostIDs, l.HostOrgID) {
			continue
		}
		out = append(out, l)
	}
	return out, nil
}

func (f *fakeInquiries) put(q messaging.InquiryFacts) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[q.ID] = q
}

func (f *fakeInquiries) InquiryFacts(_ context.Context, id uuid.UUID) (messaging.InquiryFacts, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	q, ok := f.rows[id]
	if !ok || f.closed {
		return messaging.InquiryFacts{}, messaging.ErrNotFound
	}
	return q, nil
}

// fakeSender records the notices, deduplicated like notify.
type fakeSender struct {
	mu   sync.Mutex
	sent []notify.Message
	keys map[string]bool
	fail error // the next Send fails with it
}

func (f *fakeSender) Send(_ context.Context, m notify.Message) (uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail; err != nil {
		f.fail = nil
		return uuid.Nil(), err
	}
	if f.keys[m.DedupeKey] {
		return uuid.NewV7(), nil
	}
	f.keys[m.DedupeKey] = true
	f.sent = append(f.sent, m)
	return uuid.NewV7(), nil
}

// to returns the recipients of tmpl, in order.
func (f *fakeSender) to(tmpl string) []uuid.UUID {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []uuid.UUID
	for _, m := range f.sent {
		if m.Template == tmpl {
			out = append(out, *m.UserID)
		}
	}
	return out
}

// ---- env

type env struct {
	clk    *clock.Fake
	store  pipeline.Store
	events *fakeEvents
	orgs   *fakeOrgs
	shop   *fakeCommerce
	orders *fakeOrders
	sender *fakeSender
	audit  *audittest.Recorder
	mod    pipeline.Module
	svc    pipeline.Service

	inquiries *fakeInquiries
}

func newEnv(t *testing.T) *env {
	t.Helper()
	clk := clock.NewFake(t0)
	return newEnvWith(t, clk, pipeline.NewMemStore(clk.Now), db.NopTx{}, idempotency.NewMemStore())
}

func newEnvWith(t *testing.T, clk *clock.Fake, store pipeline.Store, tx db.TxManager, keys idempotency.Store) *env {
	t.Helper()
	e := &env{
		clk: clk, store: store, audit: &audittest.Recorder{},
		events: &fakeEvents{rows: map[uuid.UUID]events.Event{}},
		orgs:   &fakeOrgs{rows: map[uuid.UUID]orgs.OrgSummary{}, members: map[uuid.UUID]map[uuid.UUID]authz.MemberRole{}},
		shop:   &fakeCommerce{sponsored: map[uuid.UUID]bool{}, offered: map[uuid.UUID]bool{}},
		orders: &fakeOrders{rows: map[uuid.UUID]orders.Order{}, lines: map[uuid.UUID][]orders.Line{}},
		sender: &fakeSender{keys: map[string]bool{}}, inquiries: &fakeInquiries{rows: map[uuid.UUID]messaging.InquiryFacts{}},
	}
	e.events.orgs = e.orgs
	for id, kind := range map[uuid.UUID]orgs.Kind{
		companyA: orgs.KindCompany, companyB: orgs.KindCompany, clubA: orgs.KindClub, clubB: orgs.KindClub,
		clubSusp: orgs.KindClub, uniA: orgs.KindUniversity, platformID: orgs.KindPlatform,
	} {
		e.orgs.set(id, kind, orgs.StatusActive)
	}
	e.orgs.set(clubSusp, orgs.KindClub, orgs.StatusSuspended)
	e.orgs.members[companyA] = map[uuid.UUID]authz.MemberRole{
		recruiter.UserID: authz.MemberRecruiter, admin.UserID: authz.MemberCompanyAdmin, owner.UserID: authz.MemberCompanyOwner,
	}
	e.orgs.members[companyB] = map[uuid.UUID]authz.MemberRole{otherCo.UserID: authz.MemberCompanyAdmin}
	start := time.Date(2027, 1, 15, 15, 0, 0, 0, time.UTC)
	city := "İstanbul"
	for _, ev := range []events.Event{
		{ID: eventA, OrgID: clubA, Title: "Kariyer Günü", Slug: "kariyer-gunu", Status: events.StatusPublished, Visibility: events.VisibilityPublic,
			Category: "career", Format: "in_person", City: &city},
		{ID: eventB, OrgID: clubB, Title: "Hackathon", Slug: "hackathon", Status: events.StatusPublished, Visibility: events.VisibilityPublic},
		{ID: eventUni, OrgID: uniA, Title: "Bahar Şenliği", Slug: "bahar", Status: events.StatusPublished, Visibility: events.VisibilityPublic},
		{ID: eventDraft, OrgID: clubA, Title: "Taslak", Slug: "taslak", Status: events.StatusDraft, Visibility: events.VisibilityPublic},
		{ID: eventCancel, OrgID: clubA, Title: "İptal", Slug: "iptal", Status: events.StatusCancelled, Visibility: events.VisibilityPublic},
		{ID: eventMembers, OrgID: clubA, Title: "Üyelere", Slug: "uyelere", Status: events.StatusPublished, Visibility: events.VisibilityMembers},
		{ID: eventCompany, OrgID: companyB, Title: "Şirket etkinliği", Slug: "sirket", Status: events.StatusPublished, Visibility: events.VisibilityPublic},
		{ID: eventPast, OrgID: clubB, Title: "Geçmiş", Slug: "gecmis", Status: events.StatusCompleted, Visibility: events.VisibilityPublic},
	} {
		ev.StartsAt, ev.EndsAt = start, start.Add(2*time.Hour)
		start = start.Add(24 * time.Hour)
		e.events.put(ev)
	}
	idem := idempotency.New(idempotency.Deps{Tx: tx, Store: keys, Clock: clk, Log: obs.Discard()})
	mod, err := pipeline.New(pipeline.Deps{
		Store: store, Tx: tx, Audit: e.audit, Idempotency: idem, Clock: clk, Log: obs.Discard(),
		Events: e.events, Orgs: e.orgs, Clubs: fakeClubs{}, Users: fakeUsers{}, Purchases: e.shop, Offerings: e.shop,
		Orders: e.orders, Sender: e.sender, Inquiries: e.inquiries,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.mod, e.svc = mod, mod.Service
	return e
}

// follow opens a record of an event (or a club without one) as a.
func (e *env) follow(t *testing.T, a authz.Actor, org uuid.UUID, in pipeline.CreateInput) pipeline.ItemView {
	t.Helper()
	v, err := e.svc.CreateItem(t.Context(), a, org, in)
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	return v
}

func ptr[T any](v T) *T { return &v }

// timeline returns every entry of a record, newest first.
func (e *env) timeline(t *testing.T, a authz.Actor, org, id uuid.UUID) []pipeline.EntryView {
	t.Helper()
	p, err := e.svc.Timeline(t.Context(), a, org, id, nil, 100)
	if err != nil {
		t.Fatalf("Timeline: %v", err)
	}
	return p.Items
}

// kinds lists the kinds of entries, newest first.
func kinds(es []pipeline.EntryView) []string {
	out := make([]string, len(es))
	for i, en := range es {
		out[i] = en.Kind
	}
	return out
}

// ---- HTTP

// newHTTP serves the pipeline operations of e with the persona resolver
// and the Idempotency-Key middleware (as cmd/koro does).
func newHTTP(t *testing.T, e *env) *httpx.App {
	t.Helper()
	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: authztest.NewResolver(append(authztest.Personas(), authztest.Helpers()...)...)})
	if err != nil {
		t.Fatal(err)
	}
	app.API.UseMiddleware(idempotency.Middleware(app.API))
	pipeline.Register(app.V1, e.svc)
	return app
}

func call(t *testing.T, app *httpx.App, persona, method, path string, body any, hdr map[string]string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequestWithContext(t.Context(), method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	if p, _ := authztest.Get(persona); p.Token != "" {
		req.Header.Set("Authorization", "Bearer "+p.Token)
	}
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func itemsPath(org uuid.UUID) string { return "/api/v1/orgs/" + org.String() + "/pipeline/items" }

func mustID(t *testing.T, s string) uuid.UUID {
	t.Helper()
	id, err := uuid.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
