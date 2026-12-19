package ingest

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"slices"
	"time"
	"unicode/utf8"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/orgs"
	"koro/internal/platform/page"
	"koro/internal/platform/problem"
	"koro/internal/platform/textx"
)

// catalog is the resource of the public operations.
var catalog = authz.Resource{Type: authz.TypeIngestCatalog}

// adminSurface is the resource of the admin operations.
var adminSurface = authz.Resource{Type: authz.TypeAdminSurface}

// resourceImportedEvent is the audit resource type of an imported event.
const resourceImportedEvent = "imported_event"

// EventQuery narrows the public list and the club's suggestions.
type EventQuery struct {
	UniversityID *uuid.UUID
	ClubOrgID    *uuid.UUID
	From, To     *time.Time
	Limit        int
	After        *EventAfter
	// Category and Q narrow the public list (BE-230, Q-83): one category;
	// words of the title (2–100 characters; a title search, never a
	// person's name: the titles carry none).
	Category Category
	Q        string
}

// ClubRef names the club of an imported event.
type ClubRef struct {
	ID   uuid.UUID
	Name string
	Slug string
}

// EventView is an imported event as the operations show it.
type EventView struct {
	Event      ImportedEvent
	Club       *ClubRef
	SourceHost string
	// EvidenceGaps are the fields the evidence quote does not show (the
	// admin surface only: adminViews; BE-233).
	EvidenceGaps []string
	// ImageURL is the copied poster's public media URL ("" none yet).
	ImageURL string
	// Ended: the event is over (ImportedEvent.Ended; BE-242).
	Ended bool
}

// EventPage is a page of imported events.
type EventPage struct {
	Items []EventView
	Next  *EventAfter
}

// RemovalReason is the reason of an anonymous removal request.
type RemovalReason string

// Removal reasons.
const (
	RemovalPersonalData RemovalReason = "personal_data"
	RemovalIncorrect    RemovalReason = "incorrect"
	RemovalCopyright    RemovalReason = "copyright"
	RemovalCancelled    RemovalReason = "cancelled"
	RemovalOther        RemovalReason = "other"
)

// RemovalReasons lists the accepted reasons (OpenAPI enum).
func RemovalReasons() []RemovalReason {
	return []RemovalReason{RemovalPersonalData, RemovalIncorrect, RemovalCopyright, RemovalCancelled, RemovalOther}
}

// ListImportedEvents implements Service: the upcoming imported events
// (status imported, not ended), by start.
func (s *service) ListImportedEvents(ctx context.Context, a authz.Actor, q EventQuery) (EventPage, error) {
	if err := authz.Can(ctx, a, authz.IngestImportedEventList, catalog); err != nil {
		return EventPage{}, err
	}
	f := publicEvents(q.UniversityID)
	f.ClubOrgID, f.From, f.To = q.ClubOrgID, q.From, q.To
	if q.Category != "" {
		if !q.Category.Valid() {
			return EventPage{}, problem.Field("query.category", "unknown category")
		}
		f.Category = &q.Category
	}
	text, err := cleanTitleQuery("query.q", q.Q)
	if err != nil {
		return EventPage{}, err
	}
	f.TitleQuery = text
	return s.listEvents(ctx, f, q, true, false)
}

// publicEvents is the filter of what the public surface shows
// (listImportedEvents and CountUpcomingEvents, BE-232): the statuses
// anyone may see, of universityID when it is non-nil.
func publicEvents(universityID *uuid.UUID) EventFilter {
	return EventFilter{Statuses: []Status{StatusImported}, UniversityID: universityID}
}

// cleanTitleQuery normalises a title search (04 §1.7: 2–100 characters,
// no control or bidi character); "" is no search.
func cleanTitleQuery(loc, q string) (string, error) {
	if q == "" {
		return "", nil
	}
	n, err := textx.NormalizeText(q)
	if err != nil {
		return "", problem.Field(loc, "contains control or bidi characters")
	}
	if c := utf8.RuneCountInString(n); c < 2 || c > 100 {
		return "", problem.Field(loc, "must be 2-100 characters")
	}
	return n, nil
}

// listEvents reads one page of f (upcoming only when upcoming; admin: the
// admin surface's posters, views).
func (s *service) listEvents(ctx context.Context, f EventFilter, q EventQuery, upcoming, admin bool) (EventPage, error) {
	if q.From != nil && q.To != nil && !q.To.After(*q.From) {
		return EventPage{}, problem.Field("query.to", "must be after from")
	}
	if upcoming {
		now := s.now()
		f.EndsAfter = &now
	}
	limit := page.ClampLimit(q.Limit)
	rows, err := s.d.Store.ListEvents(ctx, f, q.After, limit+1)
	if err != nil {
		return EventPage{}, err
	}
	rows, more := page.Cut(rows, limit)
	views, err := s.views(ctx, rows, admin)
	if err != nil {
		return EventPage{}, err
	}
	out := EventPage{Items: views}
	if more {
		last := rows[len(rows)-1]
		out.Next = &EventAfter{StartsAt: last.StartsAt, ID: last.ID}
	}
	return out, nil
}

// views adds the club names (one read) and the source hosts; the admin
// surface (admin) reads a poster without a public copy through a signed
// URL (BE-239).
func (s *service) views(ctx context.Context, rows []ImportedEvent, admin bool) ([]EventView, error) {
	clubs := make([]*uuid.UUID, len(rows))
	for i, r := range rows {
		clubs[i] = r.ClubOrgID
	}
	names, err := s.clubsOf(ctx, clubs)
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := make([]EventView, len(rows))
	for i, r := range rows {
		out[i] = EventView{Event: r, SourceHost: hostOf(r.SourceURL), Ended: r.Ended(now)}
		if admin {
			out[i].ImageURL = s.adminImage(ctx, r)
		} else {
			out[i].ImageURL = s.imageURL(ctx, r)
		}
		if r.ClubOrgID != nil {
			if o, ok := names[*r.ClubOrgID]; ok {
				out[i].Club = &ClubRef{ID: o.ID, Name: o.Name, Slug: o.Slug}
			}
		}
	}
	return out, nil
}

// clubsOf returns the orgs of the clubs, each once and in one read (nil: a row
// of no club).
func (s *service) clubsOf(ctx context.Context, clubs []*uuid.UUID) (map[uuid.UUID]orgs.OrgSummary, error) {
	var ids []uuid.UUID
	for _, id := range clubs {
		if id != nil && !slices.Contains(ids, *id) {
			ids = append(ids, *id)
		}
	}
	if len(ids) == 0 {
		return map[uuid.UUID]orgs.OrgSummary{}, nil
	}
	return s.d.Orgs.GetMany(ctx, ids)
}

// imageURL is the public media URL of r's copied poster: "" without one,
// before its public copy exists, without Media, and for a file files may
// not show (unscanned, rejected, gone): the card then shows its fallback
// cover. One files read per poster (a page holds at most page.MaxLimit).
func (s *service) imageURL(ctx context.Context, r ImportedEvent) string {
	if r.ImageFileID == nil || s.d.Media == nil {
		return ""
	}
	u, err := s.d.Media.PublicURL(ctx, *r.ImageFileID)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			s.d.Log.LogAttrs(ctx, slog.LevelDebug, "imported event poster not shown",
				slog.String("imported_event_id", r.ID.String()), slog.String("err", err.Error()))
		}
		return ""
	}
	return u
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// retainedEvent checks expiry. An event that is over stays readable ("Sona erdi",
// EventView.Ended; BE-242) until expires_at, when ingest.purge_expired
// deletes it: a row the job has not reached yet is already 404, so the read
// never lengthens the retention. The caller checks visibility.
func (s *service) retainedEvent(ctx context.Context, id uuid.UUID) (ImportedEvent, error) {
	e, err := s.d.Store.GetEvent(ctx, id)
	switch {
	case errors.Is(err, errNotFound):
		return ImportedEvent{}, ErrNotFound
	case err != nil:
		return ImportedEvent{}, err
	}
	if !e.ExpiresAt.After(s.now()) {
		return ImportedEvent{}, ErrNotFound
	}
	return e, nil
}

// GetImportedEvent implements Service.
func (s *service) GetImportedEvent(ctx context.Context, a authz.Actor, id uuid.UUID) (EventView, error) {
	if err := authz.Can(ctx, a, authz.IngestImportedEventRead, catalog); err != nil {
		return EventView{}, err
	}
	e, err := s.retainedEvent(ctx, id)
	if err != nil {
		return EventView{}, err
	}
	if sourceCancelled(e) {
		return EventView{}, ErrSourceCancelled
	}
	if e.Status != StatusImported {
		return EventView{}, ErrNotFound
	}
	v, err := s.views(ctx, []ImportedEvent{e}, false)
	if err != nil {
		return EventView{}, err
	}
	return v[0], nil
}

// RequestRemoval implements Service: anyone (an account is not needed:
// the person a page names may have none) asks that a public imported
// event be removed. It is hidden at once (removal_request) and waits in
// the admins' list (adminListImportedEvents?status=hidden): the data is
// unverified, so the request wins until an admin restores it. The reason
// is audited, never a name or an address (the body has no free text).
func (s *service) RequestRemoval(ctx context.Context, a authz.Actor, id uuid.UUID, reason RemovalReason) error {
	if err := authz.Can(ctx, a, authz.IngestImportedEventRequestRemoval, catalog); err != nil {
		return err
	}
	if !slices.Contains(RemovalReasons(), reason) {
		return problem.Field("body.reason", "unknown reason")
	}
	current, err := s.retainedEvent(ctx, id)
	if err != nil {
		return err
	}
	if current.Status != StatusImported {
		return ErrNotFound
	}
	err = s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		e, err := s.d.Store.LockEvent(ctx, id)
		if errors.Is(err, errNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		// A removal that raced a cancellation also removes the public notice.
		if e.Status != StatusImported && !sourceCancelled(e) {
			return nil // hidden meanwhile: the request is already met
		}
		hr := HiddenByRequest
		if err := s.d.Store.SetEventStatus(ctx, id, StatusHidden, &hr, nil); err != nil {
			return err
		}
		// BE-238: the copied poster goes with the request (the data is
		// unverified, the request wins; a restored event has none).
		if err := s.dropPoster(ctx, posterActor(a, removalJob), e); err != nil {
			return err
		}
		return s.d.Audit.Log(ctx, audit.Event{
			Action: string(authz.IngestImportedEventRequestRemoval), Outcome: audit.Success, ResourceType: resourceImportedEvent,
			ResourceID: &id, OrgID: e.ClubOrgID, Metadata: map[string]any{"reason": string(reason)},
		}.By(a))
	})
	if err != nil {
		return err
	}
	s.m.removalReq.Add(1)
	s.d.Log.LogAttrs(ctx, slog.LevelInfo, "imported event hidden on a removal request",
		slog.String("imported_event_id", id.String()), slog.String("reason", string(reason)))
	return nil
}
