package stats

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/catalog"
	"koro/internal/directory"
	"koro/internal/events"
	"koro/internal/messaging"
	"koro/internal/orders"
	"koro/internal/orgs"
	"koro/internal/outreach"
	"koro/internal/parties"
	"koro/internal/platform/civil"
	"koro/internal/platform/page"
	"koro/internal/platform/problem"
)

// The org panels' home page (getOrgHomeSummary; BE-234, k40; 07 §4.7 PA,
// research "kurum panelleri" §4.1): "what should I do today". One read for
// the three panels: the to-do counters of the org's kind, a club's next
// event and four figures of the last 30 days. The page holds only what the
// caller may work: each part is gated again by the list action of the
// module that owns it (the rule of BE-192), either here on the module's
// system read (authz.Can with the module's action and resource) or by the
// module itself on its own gated read (Suggestions, Payees, OrgOfferings);
// a refused part is left out of the answer, never null. Counts, and the
// next event's title and time: no person.
//
//	club        membership_requests     orgs.member.list           MemberStats.Pending
//	            event_suggestions       ingest.suggestion.list     (ingest's gated list, first page.MaxLimit)
//	            orders_to_deliver       orders.line.list_sales     SalesStats: paid + in_fulfilment orders
//	            payout_account_missing  catalog.offering.list_org  1 when the club has an offering and no
//	                                    + parties.payee.list       payee that can be paid now, else 0
//	            next_event              events.event.list_org      (and metrics: clubEventFigures, without the events
//	                                                               of a sensitive category for platform staff)
//	            metrics                 stats.club.read
//	company     orders_awaiting_payment orders.order.list          PurchaseStats.ByStatus[awaiting_payment]
//	            deliveries_to_confirm   orders.order.list          PurchaseStats.OpenDeliveries[marked]
//	            pipeline_due            pipeline.item.list         (pipeline's gated DueSteps: open records whose
//	                                                               next step is today or before, the caller's or
//	                                                               nobody's; BE-287)
//	            metrics                 stats.company.read
//	university  offering_approvals      catalog.offering.university_decide
//	            club_claims             directory.club_claim.list (the rep's scope)
//	            metrics                 stats.university.read
//
// The to-do counters are "now": the order reads span every order
// (orders.TodoSince); the metrics are the last 30 days, today included.

// Todo keys (HomeTodoDTO.Key), in the order of the page.
const (
	TodoMembershipRequests    = "membership_requests"
	TodoEventSuggestions      = "event_suggestions"
	TodoOrdersToDeliver       = "orders_to_deliver"
	TodoPayoutAccountMissing  = "payout_account_missing"
	TodoOrdersAwaitingPayment = "orders_awaiting_payment"
	TodoDeliveriesToConfirm   = "deliveries_to_confirm"
	TodoPipelineDue           = "pipeline_due"
	TodoOfferingApprovals     = "offering_approvals"
	TodoClubClaims            = "club_claims"
)

// Metric keys (HomeMetricDTO.Key) and formats (HomeMetricDTO.Format).
const (
	MetricMembers               = "members"
	MetricRegistrations         = "registrations"
	MetricAttendanceRate        = "attendance_rate"
	MetricSponsorshipOrders     = "sponsorship_orders"
	MetricPostsPublished        = "posts_published"
	MetricContactRequestsSent   = "contact_requests_sent"
	MetricContactAcceptanceRate = "contact_acceptance_rate"
	MetricOrdersPlaced          = "orders_placed"
	MetricClubs                 = "clubs"
	MetricActiveClubs           = "active_clubs"
	MetricClubEvents            = "club_events"
	MetricParticipants          = "participants"

	FormatCount    = "count"
	FormatRate     = "rate"
	FormatEstimate = "estimate"
)

// Windows of the next event: an event that started up to nextEventBack ago
// and has not ended is still the next one (the event day: "open the
// door"); one that starts more than a year ahead is not read.
const (
	nextEventBack  = 7 * 24 * time.Hour
	nextEventAhead = 366 * 24 * time.Hour
)

// Home implements Service. Order: the org (404) → its sensitivity (a club)
// → stats.home.read (404/403) → the org's kind (404 for any other than
// club, company, university) → the parts the caller may read.
func (s *service) Home(ctx context.Context, a authz.Actor, orgID uuid.UUID) (HomeSummary, error) {
	o, err := s.d.Orgs.Get(ctx, orgID)
	if err != nil {
		return HomeSummary{}, err
	}
	sensitive, err := s.sensitive(ctx, o)
	if err != nil {
		return HomeSummary{}, err
	}
	panel := authz.OrgResource(o.ID, string(o.Kind), string(o.Status))
	if o.Kind == orgs.KindClub {
		panel.Attrs[authz.AttrSensitive] = strconv.FormatBool(sensitive)
	}
	if err := authz.Can(ctx, a, authz.StatsHomeRead, panel); err != nil {
		return HomeSummary{}, err
	}
	now := s.d.Clock.Now()
	today := civil.Today(now)
	h := home{s: s, a: a, o: o, panel: panel, now: now, p: period{from: lastDays(today), to: today}}
	h.out = HomeSummary{OrgKind: string(o.Kind), Range: h.p.dto(), Todos: []HomeTodoDTO{}}
	switch o.Kind {
	case orgs.KindClub:
		err = h.club(ctx)
	case orgs.KindCompany:
		err = h.company(ctx)
	case orgs.KindUniversity:
		err = h.university(ctx)
	default:
		return HomeSummary{}, ErrNotFound
	}
	if err != nil {
		return HomeSummary{}, err
	}
	return h.out, nil
}

// home is one read of the home page.
type home struct {
	s     *service
	a     authz.Actor
	o     orgs.OrgSummary
	panel authz.Resource // the path org's resource (Attrs sensitive for a club)
	now   time.Time
	p     period // the metrics' period: the last 30 days
	out   HomeSummary
}

// may reports whether the caller may act on r: a refusal (403/404, an MFA
// refusal included) only leaves the part out.
func (h *home) may(ctx context.Context, act authz.Action, r authz.Resource) bool {
	return authz.Can(ctx, h.a, act, r) == nil
}

// org is the path org's resource without the club's sensitivity: what the
// orders, events and catalog gates take.
func (h *home) org() authz.Resource {
	return authz.OrgResource(h.o.ID, string(h.o.Kind), string(h.o.Status))
}

func (h *home) todo(key string, n int, more bool) {
	h.out.Todos = append(h.out.Todos, HomeTodoDTO{Key: key, Count: n, More: more})
}

func (h *home) metric(key, format string, v *float64) {
	h.out.Metrics = append(h.out.Metrics, HomeMetricDTO{Key: key, Format: format, Value: v})
}

func (h *home) count(key string, n int) { h.metric(key, FormatCount, new(float64(n))) }

// refused reports whether err is a module's refusal of the caller: 403 or
// 404 of its authorisation (or of a row it does not show the caller).
func refused(err error) bool {
	var pe *problem.Error
	return errors.As(err, &pe) && (pe.Kind() == problem.Forbidden || pe.Kind() == problem.NotFound)
}

// ---- club

func (h *home) club(ctx context.Context) error {
	from, to := h.p.bounds()
	var members *orgs.MemberStats
	memberStats := func() (orgs.MemberStats, error) {
		if members == nil {
			st, err := h.s.d.OrgCounts.MemberStats(ctx, h.o.ID, from, to)
			if err != nil {
				return orgs.MemberStats{}, err
			}
			members = &st
		}
		return *members, nil
	}
	if h.may(ctx, authz.OrgsMemberList, h.panel) { // the member list's gate takes the sensitivity too
		st, err := memberStats()
		if err != nil {
			return err
		}
		h.todo(TodoMembershipRequests, st.Pending, false)
	}
	switch n, more, err := h.s.d.Suggestions.PendingSuggestions(ctx, h.a, h.o.ID, page.MaxLimit); {
	case err == nil:
		h.todo(TodoEventSuggestions, n, more)
	case !refused(err):
		return err
	}
	if h.may(ctx, authz.OrdersLineListSales, h.org()) {
		st, err := h.s.d.Sales.SalesStats(ctx, h.o.ID, orders.TodoSince(), to)
		if err != nil {
			return err
		}
		h.todo(TodoOrdersToDeliver, st.ByStatus[orders.StatusPaid]+st.ByStatus[orders.StatusInFulfilment], false)
	}
	if err := h.payoutAccount(ctx); err != nil {
		return err
	}
	if err := h.nextEvent(ctx); err != nil {
		return err
	}
	if !h.may(ctx, authz.StatsClubRead, h.panel) {
		return nil
	}
	st, err := memberStats()
	if err != nil {
		return err
	}
	figures, err := h.s.clubEventFigures(ctx, h.a, h.o.ID, from, to)
	if err != nil {
		return err
	}
	held := sumHeld(figures, h.now)
	sales, err := h.s.d.Sales.SalesStats(ctx, h.o.ID, from, to)
	if err != nil {
		return err
	}
	h.count(MetricMembers, st.Active)
	h.count(MetricRegistrations, held.registered)
	h.metric(MetricAttendanceRate, FormatRate, attendanceRate(held.attendance))
	h.count(MetricSponsorshipOrders, sales.Orders)
	return nil
}

// payoutAccount is the club's set-up gap: it has an offering (drafts
// included) and no payee that can be paid now (active, in its validity,
// with an approved bank account). The item is there when the caller may
// list both; a club without an offering has nothing to set up (0).
func (h *home) payoutAccount(ctx context.Context) error {
	offers, err := h.s.d.OrgOfferings.ListOrgOfferings(ctx, h.a, h.o.ID, catalog.OrgQuery{Limit: 1})
	switch {
	case refused(err):
		return nil
	case err != nil:
		return err
	}
	payees, err := h.s.d.Payees.ListOrgPayees(ctx, h.a, h.o.ID)
	switch {
	case refused(err):
		return nil
	case err != nil:
		return err
	}
	missing := 0
	if len(offers.Items) > 0 && !slices.ContainsFunc(payees, func(p parties.PayeeView) bool {
		return p.Approved != nil && p.Payee.ActiveAt(h.now)
	}) {
		missing = 1
	}
	h.todo(TodoPayoutAccountMissing, missing, false)
	return nil
}

// nextEvent is the club's published event that has not ended and starts
// first (one under way included), among those clubEventFigures gives the caller.
func (h *home) nextEvent(ctx context.Context) error {
	if !h.may(ctx, authz.EventsEventListOrg, h.org()) {
		return nil
	}
	figures, err := h.s.clubEventFigures(ctx, h.a, h.o.ID, h.now.Add(-nextEventBack), h.now.Add(nextEventAhead))
	if err != nil {
		return err
	}
	var next *events.EventFigures
	for i, f := range figures {
		if f.Status != events.StatusPublished || !f.EndsAt.After(h.now) {
			continue
		}
		if next == nil || cmp.Or(f.StartsAt.Compare(next.StartsAt), cmp.Compare(f.EventID.String(), next.EventID.String())) < 0 {
			next = &figures[i]
		}
	}
	if next != nil {
		h.out.NextEvent = &HomeNextEventDTO{EventID: next.EventID.String(), Title: next.Title, StartsAt: next.StartsAt,
			EndsAt: next.EndsAt, Registered: next.Registered}
	}
	return nil
}

// ---- company

func (h *home) company(ctx context.Context) error {
	from, to := h.p.bounds()
	if h.may(ctx, authz.OrdersOrderList, h.org()) {
		st, err := h.s.d.Purchases.PurchaseStats(ctx, h.o.ID, orders.TodoSince(), to)
		if err != nil {
			return err
		}
		h.todo(TodoOrdersAwaitingPayment, st.ByStatus[orders.StatusAwaitingPayment], false)
		h.todo(TodoDeliveriesToConfirm, st.OpenDeliveries[orders.FulfillMarked], false)
	}
	switch n, err := h.s.d.Pipeline.DueSteps(ctx, h.a, h.o.ID); {
	case err == nil:
		h.todo(TodoPipelineDue, n, false)
	case !refused(err):
		return err
	}
	if !h.may(ctx, authz.StatsCompanyRead, h.panel) {
		return nil
	}
	posts, err := h.s.d.Content.OrgPostStats(ctx, h.o.ID, from, to)
	if err != nil {
		return err
	}
	contacts, err := h.s.d.Contacts.ContactRequestStats(ctx, h.o.ID, from, to)
	if err != nil {
		return err
	}
	purchases, err := h.s.d.Purchases.PurchaseStats(ctx, h.o.ID, from, to)
	if err != nil {
		return err
	}
	accepted := contacts.ByStatus[messaging.StatusAccepted]
	answered := accepted + contacts.ByStatus[messaging.StatusDeclined] + contacts.ByStatus[messaging.StatusExpired]
	h.count(MetricPostsPublished, posts.Published)
	h.count(MetricContactRequestsSent, contacts.Sent)
	h.metric(MetricContactAcceptanceRate, FormatRate, rate(accepted, answered))
	h.count(MetricOrdersPlaced, purchases.Orders)
	return nil
}

// ---- university

func (h *home) university(ctx context.Context) error {
	uc, err := h.s.d.Universities.UniversityClubStats(ctx, h.o.ID)
	switch {
	case errors.Is(err, directory.ErrNotFound): // a university org without its directory row: nothing to count
		uc = directory.UniversityClubs{}
	case err != nil:
		return err
	}
	if h.may(ctx, authz.CatalogOfferingUniversityDecide, h.org()) {
		ids := make([]uuid.UUID, 0, len(uc.Clubs))
		for _, c := range uc.Clubs {
			ids = append(ids, c.OrgID)
		}
		n, err := h.s.d.Offerings.PendingUniversityDecisions(ctx, ids)
		if err != nil {
			return err
		}
		h.todo(TodoOfferingApprovals, n, false)
	}
	if h.may(ctx, authz.DirectoryClubClaimList, repClaims(h.o.ID)) {
		h.todo(TodoClubClaims, uc.PendingClaims, false)
	}
	if !h.may(ctx, authz.StatsUniversityRead, h.panel) {
		return nil
	}
	open := make([]uuid.UUID, 0, len(uc.Clubs))
	for _, c := range uc.Clubs {
		if !c.Sensitive { // special category data (KVKK md. 6): never in a university's figures
			open = append(open, c.OrgID)
		}
	}
	from, to := h.p.bounds()
	totals, err := h.s.d.Events.OrgEventTotals(ctx, open, from, to)
	if err != nil {
		return err
	}
	evs, participants := 0, 0
	for _, t := range totals {
		evs += t.Events
		participants += t.Registered
	}
	h.count(MetricClubs, len(uc.Clubs))
	h.count(MetricActiveClubs, len(totals))
	h.count(MetricClubEvents, evs)
	var v *float64
	if e := outreach.PublicEstimate(participants); e.Count != nil {
		v = new(float64(*e.Count))
	}
	h.metric(MetricParticipants, FormatEstimate, v)
	return nil
}

// repClaims is the gate of a university_rep's claim queue on its
// university (directory's adminListClubClaims rep scope, 06 H-58): the
// claims of the university's non-sensitive clubs the rep decides.
func repClaims(universityOrgID uuid.UUID) authz.Resource {
	return authz.Resource{Type: authz.TypeClubClaim, OwnerUserID: new(uuid.Nil()), Attrs: map[string]string{
		authz.AttrStatus: "", authz.AttrClaimUniversityOrg: universityOrgID.String(), authz.AttrClaimApprover: authz.ClaimApproverRep,
	}}
}
