package pipeline

import (
	"context"
	"slices"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/events"
	"koro/internal/orgs"
	"koro/internal/platform/civil"
	"koro/internal/platform/clock"
	"koro/internal/platform/page"
	"koro/internal/platform/problem"
)

// The company calendar (listCompanyCalendar; BE-287, design §5.1, §6.2):
// the public club and university events of a window, each with the
// company's own marks. The events come from the events module's public
// list, read as the anonymous visitor (design §3.3: what a student sees,
// public only; never a draft, a members' or a university's event), page
// by page: at most calendarPages pages of page.MaxLimit, then truncated
// (no cursor: the window is the page).
const (
	// MaxCalendarDays bounds the window (from and to included).
	MaxCalendarDays = 62
	// DefaultCalendarDays is the window without to: six weeks, the month
	// grid of the web.
	DefaultCalendarDays = 42
	// calendarPages is how many pages of listEvents the calendar reads.
	calendarPages = 5
	// MaxCalendarEvents is the most events one answer holds.
	MaxCalendarEvents = calendarPages * page.MaxLimit
)

// CalendarQuery is listCompanyCalendar as received: the window's days
// (YYYY-MM-DD, Europe/Istanbul; "" = today, and from + 41 days) are
// checked by the service after the authorisation (422 naming the
// parameter); the other filters narrow the events (the events module's)
// or keep the company's own (Tracked, Stages).
type CalendarQuery struct {
	From          string
	To            string
	UniversityIDs []uuid.UUID
	HostOrgIDs    []uuid.UUID
	Category      string
	Format        string
	City          string
	// Tracked keeps the events the company follows; Stages those it
	// follows at one of these stages (Tracked implied).
	Tracked bool
	Stages  []Stage
}

// CalendarEvent is the public facts of an event of the calendar.
type CalendarEvent struct {
	ID       uuid.UUID
	Slug     string
	Title    string
	Status   string
	StartsAt time.Time
	EndsAt   time.Time
	Category string
	Format   string
	City     string
	CoverURL string
}

// Tracking is the company's record of a calendar event.
type Tracking struct {
	ItemID     uuid.UUID
	Stage      Stage
	Assignee   *Person
	NextStepOn *civil.Date
	Overdue    bool
}

// CalendarEntry is one event of the calendar with the company's marks.
// Sponsored and HasOfferings are set only for a caller who may buy for
// the company (orders.order.create: its admins; design §6.2 "Sponsorluk
// (yalnız yönetici)"), nil otherwise.
type CalendarEntry struct {
	Event        CalendarEvent
	Host         HostCard
	Tracking     *Tracking
	Sponsored    *bool
	HasOfferings *bool
}

// Calendar is the answer of listCompanyCalendar.
type Calendar struct {
	From      civil.Date
	To        civil.Date
	Items     []CalendarEntry
	Truncated bool
}

// Calendar implements Service.
func (s *service) Calendar(ctx context.Context, a authz.Actor, orgID uuid.UUID, q CalendarQuery) (Calendar, error) {
	if err := authz.Can(ctx, a, authz.PipelineCalendarRead, surface(orgID)); err != nil {
		return Calendar{}, err
	}
	company, err := s.companyOrg(ctx, orgID, false)
	if err != nil {
		return Calendar{}, err
	}
	from, to, err := s.window(q)
	if err != nil {
		return Calendar{}, err
	}
	for _, st := range q.Stages {
		if !st.Valid() {
			return Calendar{}, problem.Field("query.stage", "must be interested, contacted, negotiating, won or lost")
		}
	}
	views, truncated, err := s.calendarEvents(ctx, q, from, to)
	if err != nil {
		return Calendar{}, err
	}
	ids := make([]uuid.UUID, len(views))
	for i, v := range views {
		ids[i] = v.Event.ID
	}
	tracked, err := s.tracked(ctx, orgID, ids)
	if err != nil {
		return Calendar{}, err
	}
	var kept []events.EventView
	for _, v := range views {
		it, ok := tracked[v.Event.ID]
		if (q.Tracked || len(q.Stages) > 0) && !ok || len(q.Stages) > 0 && !slices.Contains(q.Stages, it.Stage) {
			continue
		}
		kept = append(kept, v)
	}
	out := Calendar{From: from, To: to, Items: make([]CalendarEntry, 0, len(kept)), Truncated: truncated}
	if len(kept) == 0 {
		return out, nil
	}
	return s.calendarEntries(ctx, a, company, kept, tracked, out)
}

// window resolves the days of q: from defaults to today, to to from + 41
// days; to before from or a window over MaxCalendarDays days is 422.
func (s *service) window(q CalendarQuery) (civil.Date, civil.Date, error) {
	from := s.today()
	if q.From != "" {
		d, err := civil.Parse(q.From)
		if err != nil {
			return civil.Date{}, civil.Date{}, problem.Field("query.from", "must be a date (YYYY-MM-DD)")
		}
		from = d
	}
	to := from.AddDays(DefaultCalendarDays - 1)
	if q.To != "" {
		d, err := civil.Parse(q.To)
		if err != nil {
			return civil.Date{}, civil.Date{}, problem.Field("query.to", "must be a date (YYYY-MM-DD)")
		}
		to = d
	}
	switch {
	case to.Before(from):
		return civil.Date{}, civil.Date{}, problem.Field("query.to", "must not be before from")
	case from.AddDays(MaxCalendarDays - 1).Before(to):
		return civil.Date{}, civil.Date{}, problem.Field("query.to", "the window is at most 62 days")
	}
	return from, to, nil
}

// calendarEvents reads the public events of the club and university
// organisers that start in [from, to] (Istanbul days), at most
// calendarPages pages; truncated when more remain.
func (s *service) calendarEvents(ctx context.Context, q CalendarQuery, from, to civil.Date) ([]events.EventView, bool, error) {
	loc := clock.Istanbul()
	start, end := from.In(loc), to.AddDays(1).In(loc)
	lq := events.ListQuery{
		OrgIDs: q.HostOrgIDs, UniversityIDs: q.UniversityIDs, Category: events.Category(q.Category),
		Format: events.Format(q.Format), City: q.City, StartsFrom: &start, StartsTo: &end, Sort: events.SortStartsAt,
		Limit: page.MaxLimit,
	}
	var out []events.EventView
	visitor := authz.Anonymous() // public events only (design §3.3), whatever the caller's own memberships
	for range calendarPages {
		p, err := s.d.Events.ListEvents(ctx, visitor, lq)
		if err != nil {
			return nil, false, err
		}
		for _, v := range p.Items {
			if v.Event.Visibility == events.VisibilityPublic && (v.Org.Kind == orgs.KindClub || v.Org.Kind == orgs.KindUniversity) {
				out = append(out, v)
			}
		}
		if p.Next == nil {
			return out, false, nil
		}
		lq.After = p.Next
	}
	return out, true, nil
}

// tracked returns the company's records of eventIDs by event (one per
// event: pipeline_items_event_uq).
func (s *service) tracked(ctx context.Context, orgID uuid.UUID, eventIDs []uuid.UUID) (map[uuid.UUID]Item, error) {
	out := map[uuid.UUID]Item{}
	if len(eventIDs) == 0 {
		return out, nil
	}
	rows, err := s.items().ListItems(ctx, orgID, ItemQuery{ItemFilter: ItemFilter{EventIDs: eventIDs}, Sort: SortLastActivity,
		Limit: len(eventIDs)})
	if err != nil {
		return nil, err
	}
	for _, it := range rows {
		if it.EventID != nil {
			out[*it.EventID] = it
		}
	}
	return out, nil
}

// calendarEntries builds the entries of views: one read per kind of fact
// (logos, universities, assignees, the commerce marks).
func (s *service) calendarEntries(ctx context.Context, a authz.Actor, company orgs.OrgSummary, views []events.EventView,
	tracked map[uuid.UUID]Item, out Calendar,
) (Calendar, error) {
	var hostIDs, eventIDs, userIDs []uuid.UUID
	for _, v := range views {
		hostIDs = appendOnce(hostIDs, v.Event.OrgID)
		eventIDs = append(eventIDs, v.Event.ID)
		if it, ok := tracked[v.Event.ID]; ok && it.AssigneeUserID != nil {
			userIDs = appendOnce(userIDs, *it.AssigneeUserID)
		}
	}
	logos, err := s.d.Orgs.PublicLogoURLs(ctx, hostIDs)
	if err != nil {
		return Calendar{}, err
	}
	unis, err := s.d.Clubs.ClubUniversities(ctx, hostIDs)
	if err != nil {
		return Calendar{}, err
	}
	names, err := s.people(ctx, userIDs)
	if err != nil {
		return Calendar{}, err
	}
	var sponsored, offered map[uuid.UUID]bool
	commerce := authz.Can(ctx, a, authz.OrdersOrderCreate, authz.OrgResource(company.ID, string(company.Kind), string(company.Status))) == nil
	if commerce {
		if sponsored, err = s.d.Purchases.SponsoredEvents(ctx, company.ID, eventIDs); err != nil {
			return Calendar{}, err
		}
		if offered, err = s.d.Offerings.EventsWithOpenOfferings(ctx, eventIDs); err != nil {
			return Calendar{}, err
		}
	}
	today := s.today()
	for _, v := range views {
		e := v.Event
		ce := CalendarEntry{
			Event: CalendarEvent{ID: e.ID, Slug: e.Slug, Title: e.Title, Status: string(e.Status), StartsAt: e.StartsAt.UTC(),
				EndsAt: e.EndsAt.UTC(), Category: string(e.Category), Format: string(e.Format), CoverURL: v.CoverPublicURL},
			Host: orgCard(v.Org, HostKind(v.Org.Kind), logos, unis),
		}
		if e.City != nil {
			ce.Event.City = *e.City
		}
		if it, ok := tracked[e.ID]; ok {
			tr := &Tracking{ItemID: it.ID, Stage: it.Stage, NextStepOn: it.NextStepOn, Overdue: it.Overdue(today)}
			if it.AssigneeUserID != nil {
				tr.Assignee = names.of(*it.AssigneeUserID)
			}
			ce.Tracking = tr
		}
		if commerce {
			sp, of := sponsored[e.ID], offered[e.ID]
			ce.Sponsored, ce.HasOfferings = &sp, &of
		}
		out.Items = append(out.Items, ce)
	}
	return out, nil
}
