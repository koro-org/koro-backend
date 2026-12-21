package pipeline

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/events"
	"koro/internal/identity"
	"koro/internal/messaging"
	"koro/internal/orgs"
	"koro/internal/platform/httpx"
	"koro/internal/platform/problem"
)

// Person is a member of the company as a record shows it: the first name
// and the initial of the last name (none for an erased or unknown account).
type Person struct {
	UserID      uuid.UUID
	DisplayName string
}

// EventCard is the event of a record. Live: read now (public, and
// published, cancelled or over); otherwise the snapshot taken when the
// record was opened (title and start), Deleted when the event is gone.
type EventCard struct {
	ID       *uuid.UUID
	Live     bool
	Deleted  bool
	Slug     string
	Title    string
	Status   string
	StartsAt *time.Time
	EndsAt   *time.Time
	// The detail only (getPipelineItem): read with the caller's own
	// events.event.read.
	Category string
	Format   string
	City     string
	CoverURL string
}

// UniversityRef is the university of a club counterpart.
type UniversityRef struct {
	ID        uuid.UUID
	Name      string
	ShortName string
}

// HostCard is the counterpart of a record: its public card.
type HostCard struct {
	OrgID      uuid.UUID
	Kind       HostKind
	Name       string
	Slug       string
	Status     string
	LogoURL    string
	University *UniversityRef
	// Claimed is set on the detail of a club's record: the club is run on
	// Koro by its admins.
	Claimed *bool
}

// ItemView is a record as its company sees it.
type ItemView struct {
	Item      Item
	Event     *EventCard
	Host      HostCard
	Assignee  *Person
	CreatedBy *Person
	Overdue   bool
	ETag      string
	// Orders are the record's orders on its detail, for the company's
	// admins; nil otherwise (BE-288).
	Orders *[]OrderRef
	// Inquiry is the company's inquiry about the record's event or, on a
	// club-level record, to its counterpart (the list and the detail; nil
	// without one; BE-292).
	Inquiry *messaging.InquiryLink
}

// EntryView is a timeline entry with its author or actor and whether the
// caller may delete it (a note).
type EntryView struct {
	Entry
	Actor     *Person
	CanDelete bool
}

// TimelinePage is a page of listPipelineItemTimeline.
type TimelinePage struct {
	Items []EntryView
	Next  *EntryKey
}

// liveEvent reports whether an event's current facts may show on a
// company's record: the calendar's rule (design §3.3: public, never a
// draft).
func liveEvent(st events.Status, v events.Visibility) bool {
	return v == events.VisibilityPublic &&
		(st == events.StatusPublished || st == events.StatusCancelled || st == events.StatusCompleted)
}

// hidden reports a read the caller may not make (404/403 of the owner).
func hidden(err error) bool {
	return errors.Is(err, problem.ErrNotFound) || errors.Is(err, problem.ErrForbidden)
}

// snapshotCard is the card of a record whose event is not shown live.
func snapshotCard(it Item) *EventCard {
	if it.EventID == nil && it.EventTitleSnapshot == nil {
		return nil
	}
	c := &EventCard{ID: it.EventID, Deleted: it.EventID == nil}
	if it.EventTitleSnapshot != nil {
		c.Title = *it.EventTitleSnapshot
	}
	if it.EventStartsAtSnapshot != nil {
		t := it.EventStartsAtSnapshot.UTC()
		c.StartsAt = &t
	}
	return c
}

func timePtr(t time.Time) *time.Time {
	u := t.UTC()
	return &u
}

// views builds the views of rows: one read per kind of fact for the whole
// list (orgs, logos, universities, users) and one event read per event.
// detail reads the event with the caller's own read (category, format,
// city, cover) and a club's claim.
func (s *service) views(ctx context.Context, a authz.Actor, rows []Item, detail bool) ([]ItemView, error) {
	out := make([]ItemView, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	var hostIDs, userIDs []uuid.UUID
	for _, it := range rows {
		hostIDs = appendOnce(hostIDs, it.HostOrgID)
		for _, u := range []*uuid.UUID{it.AssigneeUserID, it.CreatedBy} {
			if u != nil {
				userIDs = appendOnce(userIDs, *u)
			}
		}
	}
	hosts, err := s.d.Orgs.GetMany(ctx, hostIDs)
	if err != nil {
		return nil, err
	}
	logos, err := s.d.Orgs.PublicLogoURLs(ctx, hostIDs)
	if err != nil {
		return nil, err
	}
	unis, err := s.d.Clubs.ClubUniversities(ctx, hostIDs)
	if err != nil {
		return nil, err
	}
	people, err := s.people(ctx, userIDs)
	if err != nil {
		return nil, err
	}
	cards := map[uuid.UUID]*EventCard{}
	today := s.today()
	for i, it := range rows {
		v := ItemView{Item: it, Overdue: it.Overdue(today), ETag: httpx.ETag(it.UpdatedAt)}
		v.Host = hostCard(it, hosts, logos, unis)
		if it.AssigneeUserID != nil {
			v.Assignee = people.of(*it.AssigneeUserID)
		}
		if it.CreatedBy != nil {
			v.CreatedBy = people.of(*it.CreatedBy)
		}
		if detail {
			if v.Event, err = s.detailCard(ctx, a, it); err != nil {
				return nil, err
			}
			if it.HostOrgKind == HostClub {
				if v.Host.Claimed, err = s.claimed(ctx, it.HostOrgID); err != nil {
					return nil, err
				}
			}
		} else if it.EventID != nil {
			c, ok := cards[*it.EventID]
			if !ok {
				if c, err = s.listCard(ctx, it); err != nil {
					return nil, err
				}
				cards[*it.EventID] = c
			}
			v.Event = c
		} else {
			v.Event = snapshotCard(it)
		}
		out[i] = v
	}
	return out, nil
}

// listCard is the event card of a list row: the event's summary (a system
// read), live under liveEvent, else the snapshot.
func (s *service) listCard(ctx context.Context, it Item) (*EventCard, error) {
	e, err := s.d.Events.Get(ctx, *it.EventID)
	switch {
	case hidden(err):
		return snapshotCard(it), nil
	case err != nil:
		return nil, err
	case !liveEvent(e.Status, e.Visibility):
		return snapshotCard(it), nil
	}
	id := e.ID
	return &EventCard{ID: &id, Live: true, Slug: e.Slug, Title: e.Title, Status: string(e.Status),
		StartsAt: timePtr(e.StartsAt), EndsAt: timePtr(e.EndsAt)}, nil
}

// detailCard is the event card of one record: the caller's own read of the
// event (events.event.read), live under liveEvent, else the snapshot.
func (s *service) detailCard(ctx context.Context, a authz.Actor, it Item) (*EventCard, error) {
	if it.EventID == nil {
		return snapshotCard(it), nil
	}
	v, err := s.d.Events.GetEvent(ctx, a, *it.EventID)
	switch {
	case hidden(err):
		return snapshotCard(it), nil
	case err != nil:
		return nil, err
	case !liveEvent(v.Event.Status, v.Event.Visibility):
		return snapshotCard(it), nil
	}
	e := v.Event
	id := e.ID
	c := &EventCard{ID: &id, Live: true, Slug: e.Slug, Title: e.Title, Status: string(e.Status),
		StartsAt: timePtr(e.StartsAt), EndsAt: timePtr(e.EndsAt), Category: string(e.Category), Format: string(e.Format),
		CoverURL: v.CoverPublicURL}
	if e.City != nil {
		c.City = *e.City
	}
	return c, nil
}

// claimed reads whether a club counterpart is run on Koro.
func (s *service) claimed(ctx context.Context, orgID uuid.UUID) (*bool, error) {
	c, err := s.d.Clubs.GetClub(ctx, orgID)
	switch {
	case errors.Is(err, directory.ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, err
	}
	b := c.ClaimStatus == directory.ClaimClaimed
	return &b, nil
}

// hostCard is the counterpart's card (the org row; an org gone shows its
// ID and kind only).
func hostCard(it Item, hosts map[uuid.UUID]orgs.OrgSummary, logos map[uuid.UUID]string,
	unis map[uuid.UUID]directory.University,
) HostCard {
	o, ok := hosts[it.HostOrgID]
	if !ok {
		o = orgs.OrgSummary{ID: it.HostOrgID}
	}
	return orgCard(o, it.HostOrgKind, logos, unis)
}

// orgCard is the public card of a counterpart org o of kind (its row's
// name, slug and status; its public logo; a club's university).
func orgCard(o orgs.OrgSummary, kind HostKind, logos map[uuid.UUID]string, unis map[uuid.UUID]directory.University) HostCard {
	c := HostCard{OrgID: o.ID, Kind: kind, Name: o.Name, Slug: o.Slug, Status: string(o.Status)}
	c.LogoURL = logos[o.ID]
	if u, ok := unis[o.ID]; ok {
		ref := &UniversityRef{ID: u.ID, Name: u.Name}
		if u.ShortName != nil {
			ref.ShortName = *u.ShortName
		}
		c.University = ref
	}
	return c
}

// people names users (first name and last initial).
type people map[uuid.UUID]identity.UserSummary

func (s *service) people(ctx context.Context, ids []uuid.UUID) (people, error) {
	if len(ids) == 0 {
		return people{}, nil
	}
	m, err := s.d.Users.GetMany(ctx, ids)
	return people(m), err
}

func (p people) of(id uuid.UUID) *Person {
	out := &Person{UserID: id}
	if u, ok := p[id]; ok && u.Status != identity.StatusErased {
		out.DisplayName = displayName(u.FirstName, u.LastName)
	}
	return out
}

// displayName is "Ayşe K.": the first name and the initial of the last
// name (data minimisation; the full names are the member list's).
func displayName(first, last string) string {
	first, last = strings.TrimSpace(first), strings.TrimSpace(last)
	if first == "" {
		return ""
	}
	if r, _ := utf8.DecodeRuneInString(last); last != "" && r != utf8.RuneError {
		return first + " " + string(r) + "."
	}
	return first
}

func appendOnce(ids []uuid.UUID, id uuid.UUID) []uuid.UUID {
	if slices.Contains(ids, id) {
		return ids
	}
	return append(ids, id)
}
