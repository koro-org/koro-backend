package stats_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/catalog"
	"koro/internal/directory"
	"koro/internal/events"
	"koro/internal/feed"
	"koro/internal/messaging"
	"koro/internal/orders"
	"koro/internal/orgs"
	"koro/internal/parties"
	"koro/internal/stats"
)

// PendingSuggestions gates like ingest's listClubImportedEvents does
// (ingest.suggestion.list on the club's org resource), then answers the
// fake's count or failure.
func (f *fake) PendingSuggestions(ctx context.Context, a authz.Actor, orgID uuid.UUID, _ int) (int, bool, error) {
	o, ok := f.orgs[orgID]
	if !ok || o.Kind != orgs.KindClub {
		return 0, false, orgs.ErrNotFound
	}
	if err := authz.Can(ctx, a, authz.IngestSuggestionList, authz.OrgResource(o.ID, string(o.Kind), string(o.Status))); err != nil {
		return 0, false, err
	}
	f.reads["PendingSuggestions"]++
	return f.suggestions, f.moreSuggestions, f.suggestionsErr
}

// ListOrgPayees gates like parties does (parties.payee.list on the org's
// payees).
func (f *fake) ListOrgPayees(ctx context.Context, a authz.Actor, orgID uuid.UUID) ([]parties.PayeeView, error) {
	org := orgID
	if err := authz.Can(ctx, a, authz.PartiesPayeeList, authz.Resource{Type: authz.TypePayee, OrgID: &org}); err != nil {
		return nil, err
	}
	f.reads["ListOrgPayees"]++
	return f.payees, nil
}

// ListOrgOfferings gates like catalog does (catalog.offering.list_org on
// the org's resource).
func (f *fake) ListOrgOfferings(ctx context.Context, a authz.Actor, orgID uuid.UUID, q catalog.OrgQuery) (catalog.OfferingPage, error) {
	o := f.orgs[orgID]
	if err := authz.Can(ctx, a, authz.CatalogOfferingListOrg, authz.OrgResource(o.ID, string(o.Kind), string(o.Status))); err != nil {
		return catalog.OfferingPage{}, err
	}
	f.reads["ListOrgOfferings"]++
	out := catalog.OfferingPage{Items: []catalog.OfferingView{}}
	for range min(f.orgOffers, q.Limit) {
		out.Items = append(out.Items, catalog.OfferingView{})
	}
	return out, nil
}

// DueSteps gates like pipeline does (pipeline.item.list on the company's
// follow-up surface), then answers the fake's count.
func (f *fake) DueSteps(ctx context.Context, a authz.Actor, orgID uuid.UUID) (int, error) {
	org, nobody := orgID, uuid.Nil()
	if err := authz.Can(ctx, a, authz.PipelineItemList, authz.Resource{Type: authz.TypePipelineItem, OrgID: &org,
		OwnerUserID: &nobody, Attrs: map[string]string{authz.AttrPipelineStage: ""}}); err != nil {
		return 0, err
	}
	if o, ok := f.orgs[orgID]; !ok || o.Kind != orgs.KindCompany {
		return 0, orgs.ErrNotFound
	}
	f.reads["DueSteps"]++
	f.dueAsk = a.UserID
	return f.dueSteps, nil
}

// todos reads the to-do items as "key=count" ("+" when more), in order.
func todos(h stats.HomeSummary) string {
	var b []string
	for _, t := range h.Todos {
		more := ""
		if t.More {
			more = "+"
		}
		b = append(b, fmt.Sprintf("%s=%d%s", t.Key, t.Count, more))
	}
	return strings.Join(b, " ")
}

// metrics reads the metrics as "key=value" (null: "-"), in order.
func metrics(h stats.HomeSummary) string {
	var b []string
	for _, m := range h.Metrics {
		v := "-"
		if m.Value != nil {
			v = fmt.Sprint(*m.Value)
		}
		b = append(b, fmt.Sprintf("%s=%s", m.Key, v))
	}
	return strings.Join(b, " ")
}

// clubFixture fills the fake with a club's work and figures.
func clubFixture(f *fake) {
	f.members = orgs.MemberStats{Active: 42, Pending: 3}
	f.suggestions, f.moreSuggestions = 100, true
	f.sales = orders.SalesStats{Orders: 6, ByStatus: map[orders.Status]int{orders.StatusPaid: 2, orders.StatusInFulfilment: 1,
		orders.StatusAwaitingPayment: 2, orders.StatusCompleted: 1}}
	f.orgOffers = 2
	f.payees = []parties.PayeeView{{Payee: parties.Payee{Status: parties.PayeeActive, ValidFrom: now.AddDate(-1, 0, 0)}}} // no approved account
	club := authztest.ID("club_a")
	ev := func(n int, status events.Status, start time.Duration, reg, in int) events.EventFigures {
		return events.EventFigures{EventID: authztest.ID(fmt.Sprintf("event_%d", n)), OrgID: club, Title: fmt.Sprintf("Etkinlik %d", n),
			Status: status, StartsAt: now.Add(start), EndsAt: now.Add(start + 2*time.Hour), CheckinEnabled: true, Registered: reg, CheckedIn: in}
	}
	f.figures = []events.EventFigures{ // latest start first, like the store
		ev(4, events.StatusPublished, 72*time.Hour, 30, 0),
		ev(3, events.StatusCancelled, 24*time.Hour, 0, 0),
		ev(2, events.StatusPublished, -time.Hour, 20, 10), // under way: the next one
		ev(1, events.StatusCompleted, -72*time.Hour, 20, 14),
	}
}

// TestHome_ClubTodosNextEventAndMetrics (BE-234): a club_admin's home page
// holds the club's to-do counts in order (join requests, the first 100
// suggestions with more, the orders paid or in fulfilment, the payout set-up
// gap), its next event (the published one under way, not the cancelled
// nor the later one) and the four figures of the last 30 days (members,
// places kept and attendance of the events held, sponsorship orders); the
// answer names no person.
func TestHome_ClubTodosNextEventAndMetrics(t *testing.T) {
	t.Parallel()
	f, svc := world(t)
	clubFixture(f)
	h, err := svc.Home(t.Context(), persona(t, "club_admin"), authztest.ID("club_a"))
	if err != nil {
		t.Fatal(err)
	}
	if h.OrgKind != "club" || h.Range.From != "2026-10-02" || h.Range.To != "2026-10-31" {
		t.Fatalf("kind/range = %s %+v", h.OrgKind, h.Range)
	}
	if got, want := todos(h), "membership_requests=3 event_suggestions=100+ orders_to_deliver=3 payout_account_missing=1"; got != want {
		t.Fatalf("todos = %q, want %q", got, want)
	}
	if n := h.NextEvent; n == nil || n.EventID != authztest.ID("event_2").String() || n.Title != "Etkinlik 2" || n.Registered != 20 ||
		!n.StartsAt.Equal(now.Add(-time.Hour)) {
		t.Fatalf("next event = %+v", h.NextEvent)
	}
	if got, want := metrics(h), "members=42 registrations=40 attendance_rate=0.6 sponsorship_orders=6"; got != want {
		t.Fatalf("metrics = %q, want %q", got, want)
	}
	for _, m := range h.Metrics {
		if want := map[string]string{"attendance_rate": stats.FormatRate}[m.Key]; want != "" && m.Format != want ||
			want == "" && m.Format != stats.FormatCount {
			t.Fatalf("metric %s format %s", m.Key, m.Format)
		}
	}
	b, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"user_id", "email", "name\""} {
		if strings.Contains(string(b), leak) {
			t.Fatalf("answer carries %q: %s", leak, b)
		}
	}
}

// TestHome_NothingToDoAndNoNextEvent: a club without work answers its
// items with 0 (the caller may work them: the web hides the rows), no next
// event (missing, not null) and a null attendance rate without a
// registration.
func TestHome_NothingToDoAndNoNextEvent(t *testing.T) {
	t.Parallel()
	_, svc := world(t)
	h, err := svc.Home(t.Context(), persona(t, "club_admin"), authztest.ID("club_a"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := todos(h), "membership_requests=0 event_suggestions=0 orders_to_deliver=0 payout_account_missing=0"; got != want {
		t.Fatalf("todos = %q, want %q", got, want)
	}
	if got, want := metrics(h), "members=0 registrations=0 attendance_rate=- sponsorship_orders=0"; got != want {
		t.Fatalf("metrics = %q, want %q", got, want)
	}
	b, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "next_event") {
		t.Fatalf("next_event in %s", b)
	}
}

// TestHome_PayoutAccountMissingOnlyForASellingClubWithoutAPayableAccount:
// the set-up gap is 1 only when the club has an offering and no payee that
// can be paid now (active, in its validity, with an approved account).
func TestHome_PayoutAccountMissingOnlyForASellingClubWithoutAPayableAccount(t *testing.T) {
	t.Parallel()
	active := parties.Payee{Status: parties.PayeeActive, ValidFrom: now.AddDate(-1, 0, 0)}
	expired := active
	expired.ValidTo = new(now.Add(-time.Hour))
	approved := &parties.BankAccount{}
	for _, tc := range []struct {
		name   string
		offers int
		payees []parties.PayeeView
		want   int
	}{
		{"no offering", 0, nil, 0},
		{"offering, no payee", 1, nil, 1},
		{"offering, payee without an approved account", 1, []parties.PayeeView{{Payee: active}}, 1},
		{"offering, expired payee", 1, []parties.PayeeView{{Payee: expired, Approved: approved}}, 1},
		{"offering, payable payee", 1, []parties.PayeeView{{Payee: expired, Approved: approved}, {Payee: active, Approved: approved}}, 0},
	} {
		f, svc := world(t)
		f.orgOffers, f.payees = tc.offers, tc.payees
		h, err := svc.Home(t.Context(), persona(t, "club_admin"), authztest.ID("club_a"))
		if err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("payout_account_missing=%d", tc.want); !strings.Contains(todos(h), want) {
			t.Errorf("%s: todos %q, want %s", tc.name, todos(h), want)
		}
	}
}

// TestHome_CompanyTodosAndMetrics: a company's home page holds its orders
// awaiting payment and the lines marked delivered awaiting its
// confirmation (every order, whenever placed), and its figures of the
// range; no next event.
func TestHome_CompanyTodosAndMetrics(t *testing.T) {
	t.Parallel()
	f, svc := world(t)
	f.purchases = orders.PurchaseStats{Orders: 5, ByStatus: map[orders.Status]int{orders.StatusAwaitingPayment: 2, orders.StatusPaid: 3},
		ByFulfillment:  map[orders.Fulfillment]int{orders.FulfillMarked: 5, orders.FulfillPending: 1},
		OpenDeliveries: map[orders.Fulfillment]int{orders.FulfillMarked: 4, orders.FulfillPending: 1}}
	f.posts = feed.OrgPostStats{Published: 7}
	f.dueSteps = 3
	f.contacts = messaging.ContactRequestStats{Sent: 9, ByStatus: map[messaging.Status]int{messaging.StatusAccepted: 3,
		messaging.StatusDeclined: 1, messaging.StatusPending: 5}}
	h, err := svc.Home(t.Context(), persona(t, "company_admin"), authztest.ID("company_a"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := todos(h), "orders_awaiting_payment=2 deliveries_to_confirm=4 pipeline_due=3"; got != want {
		t.Fatalf("todos = %q, want %q", got, want)
	}
	if f.dueAsk != authztest.ID("company_admin") {
		t.Fatalf("due steps asked for %v, want the caller", f.dueAsk)
	}
	if got, want := metrics(h), "posts_published=7 contact_requests_sent=9 contact_acceptance_rate=0.75 orders_placed=5"; got != want {
		t.Fatalf("metrics = %q, want %q", got, want)
	}
	if h.OrgKind != "company" || h.NextEvent != nil {
		t.Fatalf("home = %+v", h)
	}
}

// TestHome_UniversityTodosAndMetrics: a university's home page holds the
// offerings of its clubs awaiting its decision and its representative's
// claim queue, and its clubs' figures without the sensitive clubs; the
// participants are an estimate (null below 10), read like the panel's
// (BE-326).
func TestHome_UniversityTodosAndMetrics(t *testing.T) {
	t.Parallel()
	f, svc := world(t)
	a, s, u := authztest.ID("club_a"), authztest.ID("club_sensitive"), authztest.ID("club_unclaimed")
	f.uniClubs = directory.UniversityClubs{UniversityID: authztest.UniversityID("uni_a"), PendingClaims: 2,
		Clubs: []directory.ClubBrief{{OrgID: a, Claimed: true}, {OrgID: s, Claimed: true, Sensitive: true}, {OrgID: u}}}
	f.offerings = 4
	f.totals = map[uuid.UUID]events.EventTotals{a: {Events: 3, Registered: 7}, s: {Events: 9, Registered: 90}}
	h, err := svc.Home(t.Context(), persona(t, "university_rep"), authztest.ID("uni_a"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := todos(h), "offering_approvals=4 club_claims=2"; got != want {
		t.Fatalf("todos = %q, want %q", got, want)
	}
	if got, want := metrics(h), "clubs=3 active_clubs=1 club_events=3 participants=-"; got != want {
		t.Fatalf("metrics = %q, want %q", got, want)
	}
	if len(f.offerAsk) != 3 || len(f.totalsAsk) != 2 || f.totalsAsk[0] != a || f.totalsAsk[1] != u {
		t.Fatalf("asked offerings of %v, totals of %v", f.offerAsk, f.totalsAsk)
	}
	f.totals[a] = events.EventTotals{Events: 3, Registered: 57}
	if h, err = svc.Home(t.Context(), persona(t, "university_rep"), authztest.ID("uni_a")); err != nil {
		t.Fatal(err)
	}
	if got := metrics(h); !strings.HasSuffix(got, "participants=40") {
		t.Fatalf("metrics = %q, want participants=40", got)
	}
	f.earlier = map[uuid.UUID]events.EventTotals{a: {Events: 2, Registered: 13}, u: {Events: 1, Registered: 6}}
	if h, err = svc.Home(t.Context(), persona(t, "university_rep"), authztest.ID("uni_a")); err != nil {
		t.Fatal(err)
	}
	if got := metrics(h); !strings.HasSuffix(got, "club_events=3 participants=50") { // 19 → 76
		t.Fatalf("metrics = %q, want participants=50 after 19 earlier ones", got)
	}
}

// TestHome_EachPartOnlyForTheRolesThatMayWorkIt (k40): every panel role of
// the org reads its home page, and each part is in it only when the
// owning module's list action admits the caller; a refused part is left
// out (not null) and its system read is not made. career_staff (k-cs: no
// offering approvals nor claims) and platform_admin (no break-glass reason
// for the member list, no order list of a company, no offering decision of
// a university) see less than the panel's own roles.
func TestHome_EachPartOnlyForTheRolesThatMayWorkIt(t *testing.T) {
	t.Parallel()
	career := authz.Actor{Kind: authz.KindUser, UserID: authztest.ID("career_staff_a"),
		Memberships: []authz.Membership{{OrgID: authztest.ID("uni_a"), OrgKind: authz.OrgUniversity, Role: authz.MemberCareerStaff}}}
	for _, tc := range []struct {
		name  string
		actor authz.Actor
		org   string
		want  string // the todo keys, then "|next" and "|metrics" when present
	}{
		{"club_admin", persona(t, "club_admin"), "club_a",
			"membership_requests event_suggestions orders_to_deliver payout_account_missing|next|metrics"},
		{"platform_admin", persona(t, "platform_admin"), "club_a", "event_suggestions orders_to_deliver payout_account_missing|next|metrics"},
		{"club_admin_sensitive", persona(t, "club_admin_sensitive"), "club_sensitive",
			"membership_requests event_suggestions orders_to_deliver payout_account_missing|next|metrics"},
		{"company_admin", persona(t, "company_admin"), "company_a", "orders_awaiting_payment deliveries_to_confirm pipeline_due|metrics"},
		{"company_member", persona(t, "company_member"), "company_a", "orders_awaiting_payment deliveries_to_confirm pipeline_due|metrics"},
		{"platform_admin", persona(t, "platform_admin"), "company_a", "|metrics"}, // orders.order.list and pipeline.item.list are the members'

		{"university_rep", persona(t, "university_rep"), "uni_a", "offering_approvals club_claims|metrics"},
		{"career_staff", career, "uni_a", "|metrics"}, // k-cs: neither approvals nor claims
		{"platform_admin", persona(t, "platform_admin"), "uni_a", "club_claims|metrics"},
	} {
		f, svc := world(t)
		clubFixture(f)
		h, err := svc.Home(t.Context(), tc.actor, authztest.ID(tc.org))
		if err != nil {
			t.Fatalf("%s on %s: %v", tc.name, tc.org, err)
		}
		var keys []string
		for _, td := range h.Todos {
			keys = append(keys, td.Key)
		}
		got := strings.Join(keys, " ")
		if h.NextEvent != nil {
			got += "|next"
		}
		if h.Metrics != nil {
			got += "|metrics"
		}
		if got != tc.want {
			t.Errorf("%s on %s: parts %q, want %q", tc.name, tc.org, got, tc.want)
		}
		if tc.org == "uni_a" && !strings.Contains(got, "offering_approvals") && f.offerAsk != nil {
			t.Errorf("%s on %s: offering decisions read for a refused caller", tc.name, tc.org)
		}
	}
}

// TestHome_RefusesOutsidersAndOtherKinds (k40): a member without a panel
// role 403, an outsider 404, the other platform roles 403, an unknown org
// 404; a sensitive club's home is its members' only (platform_admin 404);
// an org that is neither a club, a company nor a university is 404 for
// whoever may read it.
func TestHome_RefusesOutsidersAndOtherKinds(t *testing.T) {
	t.Parallel()
	_, svc := world(t)
	for _, tc := range []struct {
		persona, org string
		status       int
	}{
		{"club_member", "club_a", http.StatusForbidden},
		{"student", "club_a", http.StatusNotFound},
		{"other_club_admin", "club_a", http.StatusNotFound},
		{"moderator", "club_a", http.StatusForbidden},
		{"company_admin", "club_a", http.StatusNotFound},
		{"club_admin", "company_a", http.StatusNotFound},
		{"platform_admin", "club_sensitive", http.StatusNotFound},
		{"club_member", "club_sensitive", http.StatusForbidden},
		{"platform_admin", "platform_org", http.StatusNotFound},
		{"club_admin", "unknown_org", http.StatusNotFound},
	} {
		_, err := svc.Home(t.Context(), persona(t, tc.persona), authztest.ID(tc.org))
		wantStatus(t, err, tc.status)
	}
}

// TestHome_ModuleFailureFailsThePage: a module's failure that is not a
// refusal fails the page instead of answering it without that part.
func TestHome_ModuleFailureFailsThePage(t *testing.T) {
	t.Parallel()
	f, svc := world(t)
	boom := errors.New("ingest down")
	f.suggestionsErr = boom
	if _, err := svc.Home(t.Context(), persona(t, "club_admin"), authztest.ID("club_a")); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the module's failure", err)
	}
}
