package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/orgs"
	"koro/internal/platform/httpx"
	"koro/internal/platform/obs"
	"koro/internal/stats"
)

// useMemStore: stats owns no store and no seam (BE-163); its ports are the
// other modules' services, which their own useMemStore installs.
func (w *statsWiring) useMemStore() {}

// TestWire_StatsReadsEveryModuleAndRoutes (BE-163): stats builds over the
// Statistics reads of the modules that own the rows (each asserted on its
// service), answers the platform panel over the in-memory stores and
// registers its read operations on the admin and org surfaces.
func TestWire_StatsReadsEveryModuleAndRoutes(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	if c.stats.svc == nil {
		t.Fatal("stats did not set its service")
	}
	pad, _ := authztest.Get("platform_admin")
	st, err := c.stats.svc.Platform(t.Context(), pad.Actor, stats.RangeQuery{})
	if err != nil {
		t.Fatalf("Platform: %v", err)
	}
	if st.Range.From == "" || st.Users.ByStatus == nil || st.Orgs.ByKind == nil {
		t.Fatalf("platform stats = %+v", st)
	}

	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: c.actors})
	if err != nil {
		t.Fatal(err)
	}
	c.registerRoutes(app.V1)
	paths := app.API.OpenAPI().Paths
	for _, tc := range []struct{ path, id, surface string }{
		{"/api/v1/admin/stats", "getAdminStats", "admin"},
		{"/api/v1/admin/queues", "getAdminQueues", "admin"},
		{"/api/v1/orgs/{org_id}/stats/club", "getClubStats", "org"},
		{"/api/v1/orgs/{org_id}/stats/club/registrations", "getClubRegistrationTrend", "org"},
		{"/api/v1/orgs/{org_id}/stats/company", "getCompanyStats", "org"},
		{"/api/v1/orgs/{org_id}/stats/university", "getUniversityStats", "org"},
		{"/api/v1/orgs/{org_id}/stats/home", "getOrgHomeSummary", "org"},
	} {
		p := paths[tc.path]
		if p == nil || p.Get == nil || p.Get.OperationID != tc.id {
			t.Fatalf("%s: operation %s not registered", tc.path, tc.id)
		}
		if s := fmt.Sprint(p.Get.Extensions["x-koro-surface"]); s != tc.surface {
			t.Fatalf("%s: surface %s, want %s", tc.id, s, tc.surface)
		}
		if len(p.Get.Tags) != 1 || p.Get.Tags[0] != "stats" {
			t.Fatalf("%s: tags %v", tc.id, p.Get.Tags)
		}
	}
}

// TestWire_StatsNeedsEveryRead: a module that stops offering the read stats
// needs stops the build instead of answering a panel without it.
func TestWire_StatsNeedsEveryRead(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	c.orders.svc = nil
	if err := c.stats.build(c); err == nil {
		t.Fatal("stats built without the orders read")
	}
}

// TestWire_StatsQueuesGatedByTheModules (BE-196, 03 k37): over the real
// modules (in-memory stores), every platform role reads the queue sizes
// and each counter is a number only for the roles the queue's own list
// action admits: the kvkk and identity counters are those modules' own
// gated counts (BE-192), the other three stats' gate on the modules'
// list actions.
func TestWire_StatsQueuesGatedByTheModules(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		persona string
		want    string // the non-null counters: o(rg reviews) t(ax id reviews) c(lub claims) r(eports) k(vkk) d(ocuments)
	}{
		{"moderator", "otr"}, {"support", "otcd"}, {"dpo", "k"}, {"platform_admin", "otcrkd"},
		{"finance_admin", ""}, {"talent_auditor", ""},
	} {
		p, _ := authztest.Get(tc.persona)
		q, err := c.stats.svc.Queues(t.Context(), p.Actor)
		if err != nil {
			t.Fatalf("%s: Queues: %v", tc.persona, err)
		}
		var got strings.Builder
		for _, x := range []struct {
			key string
			n   *int
		}{{"o", q.OrgReviews}, {"t", q.TaxIDReviews}, {"c", q.ClubClaims}, {"r", q.ContentReports}, {"k", q.KvkkRequests},
			{"d", q.StudentDocuments}} {
			if x.n != nil {
				got.WriteString(x.key)
			}
		}
		if got.String() != tc.want {
			t.Errorf("%s: non-null counters %q, want %q", tc.persona, got.String(), tc.want)
		}
	}
	for _, name := range []string{"student", "club_admin", "university_rep", "company_admin"} {
		p, _ := authztest.Get(name)
		if _, err := c.stats.svc.Queues(t.Context(), p.Actor); !errors.Is(err, authz.ErrForbidden) {
			t.Errorf("%s: Queues err = %v, want 403", name, err)
		}
	}
}

// TestWire_StatsHomeReadsTheModulesGatedReads (BE-234, k40): over the real
// modules (in-memory stores), a club_admin's home page holds every to-do
// item of the club, its event suggestions through ingest's own gated read
// resolved at call time (ingest is built after stats); without ingest the
// item is left out, not an error.
func TestWire_StatsHomeReadsTheModulesGatedReads(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	club, now := authztest.ID("club_a"), c.infra.clock.Now()
	if _, ok, err := c.orgs.store.InsertOrg(t.Context(), orgs.Org{ID: club, Kind: orgs.KindClub, Name: "Ana Sayfa Kulübü",
		Slug: "ana-sayfa-kulubu", Status: orgs.StatusActive, VerifiedAt: &now, CreatedAt: now, UpdatedAt: now}); err != nil || !ok {
		t.Fatalf("org: %v %v", ok, err)
	}
	admin, _ := authztest.Get("club_admin")
	keys := func() string {
		t.Helper()
		h, err := c.stats.svc.Home(t.Context(), admin.Actor, club)
		if err != nil {
			t.Fatalf("Home: %v", err)
		}
		var ks []string
		for _, td := range h.Todos {
			ks = append(ks, td.Key)
		}
		if h.Metrics == nil {
			t.Fatal("no metrics for the club_admin")
		}
		return strings.Join(ks, " ")
	}
	if got, want := keys(), "membership_requests event_suggestions orders_to_deliver payout_account_missing"; got != want {
		t.Fatalf("todos %q, want %q", got, want)
	}
	c.ingest.svc = nil
	if got, want := keys(), "membership_requests orders_to_deliver payout_account_missing"; got != want {
		t.Fatalf("without ingest: todos %q, want %q", got, want)
	}
}

// TestWire_StatsPublicSummary (BE-232): getPublicSummary is on the public
// surface, answers an anonymous caller over the real modules (ingest's
// count bound late: ingest is built after stats) with a shared
// Cache-Control, 422 for a malformed university_id and 404 for an unknown
// one; without ingest's service the count fails instead of reading 0.
func TestWire_StatsPublicSummary(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: c.actors})
	if err != nil {
		t.Fatal(err)
	}
	c.registerRoutes(app.V1)
	p := app.API.OpenAPI().Paths["/api/v1/public/summary"]
	if p == nil || p.Get == nil || p.Get.OperationID != "getPublicSummary" ||
		fmt.Sprint(p.Get.Extensions["x-koro-surface"]) != "public" {
		t.Fatal("getPublicSummary is not registered on the public surface")
	}
	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		return rec
	}
	rec := get("/api/v1/public/summary")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /public/summary = %d %s", rec.Code, rec.Body)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=300" {
		t.Fatalf("Cache-Control = %q", cc)
	}
	var body map[string]int
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"upcoming_events", "koro_events", "imported_events", "clubs", "universities"} {
		if _, ok := body[k]; !ok {
			t.Fatalf("body %s has no %s", rec.Body, k)
		}
	}
	if rec := get("/api/v1/public/summary?university_id=x"); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("malformed university_id = %d %s", rec.Code, rec.Body)
	}
	if rec := get("/api/v1/public/summary?university_id=00000000-0000-7000-8000-0000000000e1"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown university = %d %s", rec.Code, rec.Body)
	}

	c.ingest.svc = nil
	if _, err := c.stats.svc.Public(t.Context(), authz.Anonymous(), nil); err == nil {
		t.Fatal("the public summary answered without ingest's count")
	}
}
