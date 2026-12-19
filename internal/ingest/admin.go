package ingest

import (
	"context"
	"errors"
	"maps"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/platform/page"
	"koro/internal/platform/problem"
)

// The platform admin's operations (admin surface): the sources (list,
// read with the latest runs, create, the built-in pilot set, enable /
// disable / interval, run now), the imported events (list, hide / restore,
// delete) and the imported clubs waiting for a category review.

// resourceSource is the audit resource type of a source.
const resourceSource = "ingest_source"

// maxRuns is how many runs adminGetIngestSource shows.
const maxRuns = 20

// SourceQuery narrows adminListIngestSources.
type SourceQuery struct {
	Filter SourceFilter
	Limit  int
	After  *uuid.UUID
}

// SourcePage is a page of sources with their stats (BE-231) and the names of
// their clubs, by the club's org ID (BE-273).
type SourcePage struct {
	Items     []Source
	Stats     map[uuid.UUID]SourceStats
	ClubNames map[uuid.UUID]string
	Next      *uuid.UUID
}

// SourceView is a source with its latest runs (newest first), its stats
// (BE-231) and its club's name ("" for a source of no club; BE-273).
type SourceView struct {
	Source   Source
	Runs     []Run
	Stats    SourceStats
	ClubName string
}

// SourceInput is the body of adminCreateIngestSource.
type SourceInput struct {
	Kind         Kind
	Adapter      AdapterName
	URL          string
	Label        string
	UniversityID uuid.UUID
	ClubOrgID    *uuid.UUID
	Interval     time.Duration // 0: the kind's default
	Enabled      *bool         // nil: the environment's default
	// ClubVerified: the match to ClubOrgID is verified (Source.ClubVerified):
	// set by the way the source was found, never by a request body.
	ClubVerified bool
}

// SourcePatch is the body of adminUpdateIngestSource; nil leaves a field.
type SourcePatch struct {
	Enabled  *bool
	Interval *time.Duration
	// ClubVerified confirms (true) or withdraws (false) the source's match
	// to its club (BE-223, the match queue): confirming starts a source that
	// waited for it (match_review) unless Enabled says otherwise.
	ClubVerified *bool
}

// Interval bounds (ingest_sources_interval_chk).
const (
	minInterval = time.Hour
	maxInterval = 30 * 24 * time.Hour
)

// AdminListSources implements Service.
func (s *service) AdminListSources(ctx context.Context, a authz.Actor, q SourceQuery) (SourcePage, error) {
	if err := authz.Can(ctx, a, authz.IngestSourceList, adminSurface); err != nil {
		return SourcePage{}, err
	}
	if q.Filter.Kind != "" && !q.Filter.Kind.Valid() {
		return SourcePage{}, problem.Field("query.kind", "unknown kind")
	}
	if q.Filter.Health != "" && !q.Filter.Health.Valid() {
		return SourcePage{}, problem.Field("query.health", "unknown health")
	}
	q.Filter.SilentAfter = s.d.Config.ZeroYieldAlarm
	limit := page.ClampLimit(q.Limit)
	rows, err := s.d.Store.ListSources(ctx, q.Filter, q.After, limit+1)
	if err != nil {
		return SourcePage{}, err
	}
	rows, more := page.Cut(rows, limit)
	stats, err := s.sourceStats(ctx, rows)
	if err != nil {
		return SourcePage{}, err
	}
	names, err := s.sourceClubNames(ctx, rows)
	if err != nil {
		return SourcePage{}, err
	}
	out := SourcePage{Items: rows, Stats: stats, ClubNames: names}
	if more {
		id := rows[len(rows)-1].ID
		out.Next = &id
	}
	return out, nil
}

// AdminGetSource implements Service.
func (s *service) AdminGetSource(ctx context.Context, a authz.Actor, id uuid.UUID) (SourceView, error) {
	if err := authz.Can(ctx, a, authz.IngestSourceRead, adminSurface); err != nil {
		return SourceView{}, err
	}
	return s.sourceView(ctx, id)
}

func (s *service) sourceView(ctx context.Context, id uuid.UUID) (SourceView, error) {
	src, err := s.d.Store.GetSource(ctx, id)
	switch {
	case errors.Is(err, errNotFound):
		return SourceView{}, ErrNotFound
	case err != nil:
		return SourceView{}, err
	}
	runs, err := s.d.Store.ListRuns(ctx, id, maxRuns)
	if err != nil {
		return SourceView{}, err
	}
	stats, err := s.sourceStats(ctx, []Source{src})
	if err != nil {
		return SourceView{}, err
	}
	names, err := s.sourceClubNames(ctx, []Source{src})
	if err != nil {
		return SourceView{}, err
	}
	return SourceView{Source: src, Runs: runs, Stats: stats[src.ID], ClubName: names[deref(src.ClubOrgID)]}, nil
}

// sourceClubNames returns the names of the clubs of srcs (one read).
func (s *service) sourceClubNames(ctx context.Context, srcs []Source) (map[uuid.UUID]string, error) {
	clubs := make([]*uuid.UUID, len(srcs))
	for i, src := range srcs {
		clubs[i] = src.ClubOrgID
	}
	found, err := s.clubsOf(ctx, clubs)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]string, len(found))
	for id, o := range found {
		out[id] = o.Name
	}
	return out, nil
}

// AdminCreateSource implements Service: the URL must be one the guard
// fetches (422 ingest.url_not_allowed; of YouTube, a channel's feed, page or
// handle: videos_admin.go), the adapter must yield the kind,
// the university must exist and a club must be of that university.
func (s *service) AdminCreateSource(ctx context.Context, a authz.Actor, in SourceInput) (SourceView, error) {
	if err := authz.Can(ctx, a, authz.IngestSourceCreate, adminSurface); err != nil {
		return SourceView{}, err
	}
	in.ClubVerified = true // the platform admin names the club (R-006 §4.4)
	if in.Adapter == AdapterRSS {
		// A YouTube channel's handle: its channel's feed (BE-270).
		var err error
		if in.URL, err = s.channelFeedURL(ctx, in.URL); err != nil {
			return SourceView{}, err
		}
	}
	src, err := s.checkSource(ctx, in)
	if err != nil {
		return SourceView{}, err
	}
	var id uuid.UUID
	err = s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		row, created, err := s.d.Store.InsertSource(ctx, src)
		if err != nil {
			return err
		}
		if !created {
			return ErrSourceExists
		}
		id = row.ID
		return s.auditSource(ctx, a, authz.IngestSourceCreate, row, nil)
	})
	if err != nil {
		return SourceView{}, err
	}
	return s.sourceView(ctx, id)
}

// checkSource validates an input and builds its row.
func (s *service) checkSource(ctx context.Context, in SourceInput) (Source, error) {
	var u, host, handle string
	var err error
	if in.Adapter == AdapterInstagramGraph {
		return Source{}, ErrNotFetchable // the club's consent alone opens one (BE-226)
	}
	if in.Kind == KindSocial && platformOf(in.Adapter) != "" {
		// A social account: its canonical profile URL and handle (BE-221);
		// never fetched, so the guard's refusal of social hosts is moot.
		if u, host, handle, err = s.checkSocialSource(ctx, in); err != nil {
			return Source{}, err
		}
	} else {
		if in.Adapter == AdapterRSS {
			if in.URL, err = feedSourceURL(in.URL); err != nil {
				return Source{}, errFeedURL(err)
			}
		}
		if u, host, err = ParseSourceURL(in.URL); err != nil {
			return Source{}, errFeedURL(err)
		}
		out, err := s.feedOptedOut(ctx, u)
		switch {
		case err != nil:
			return Source{}, err
		case out:
			return Source{}, ErrAccountOptedOut
		}
	}
	label := clip(trimLine(in.Label), 120)
	switch {
	case !in.Kind.Valid():
		return Source{}, problem.Field("body.kind", "unknown kind")
	case !in.Adapter.Valid():
		return Source{}, problem.Field("body.adapter", "unknown adapter")
	case label == "":
		return Source{}, problem.Field("body.label", "is required")
	case in.Interval != 0 && (in.Interval < minInterval || in.Interval > maxInterval):
		return Source{}, problem.Field("body.interval_hours", "must be between 1 and 720 hours")
	}
	adapter := s.d.Adapters[in.Adapter]
	if adapter == nil || adapter.Kind() != in.Kind || in.Kind == KindClubList && in.ClubOrgID != nil ||
		// A Linktree page is read by its adapter alone, for a club (BE-223).
		isLinktreeURL(u) != (in.Adapter == AdapterLinktree) || (in.Adapter == AdapterLinktree && in.ClubOrgID == nil) {
		return Source{}, ErrAdapterMismatch
	}
	if !runnable(adapter) && in.Enabled != nil && *in.Enabled {
		return Source{}, ErrNotFetchable
	}
	if _, err := s.d.Directory.GetUniversity(ctx, in.UniversityID); err != nil {
		if errors.Is(err, directory.ErrNotFound) {
			return Source{}, problem.Field("body.university_id", "unknown university")
		}
		return Source{}, err
	}
	if in.ClubOrgID != nil {
		c, err := s.d.Directory.GetClub(ctx, *in.ClubOrgID)
		switch {
		case errors.Is(err, directory.ErrNotFound):
			return Source{}, problem.Field("body.club_id", "unknown club")
		case err != nil:
			return Source{}, err
		case c.UniversityID != in.UniversityID:
			return Source{}, ErrAdapterMismatch
		}
	}
	in.URL, in.Label = u, label
	src := s.newSource(in, host)
	if in.Adapter == AdapterLinktree {
		src.IntervalSeconds = 0 // read once (BE-223)
		if src.Enabled && !s.d.Config.LinktreeEnabled {
			// Linktree's robots.txt is obeyed (BE-273): kept, not read.
			src.Enabled, src.PausedReason, src.NextRunAt = false, ptr(PausedRobots), nil
		}
	}
	if handle != "" {
		src.Handle = &handle
	}
	// The account is read through its club's connection, or was withdrawn from one
	// (BE-226): the source is kept, not read.
	elsewhere, err := s.readElsewhere(ctx, src)
	if err != nil {
		return Source{}, err
	}
	if elsewhere != "" {
		src.Enabled, src.PausedReason, src.NextRunAt = false, &elsewhere, nil
	}
	if !runnable(adapter) {
		src.Enabled, src.NextRunAt = false, nil
	}
	return src, nil
}

// AdminUpdateSource implements Service: enabling clears the pause and
// makes the source due now; disabling records paused_reason admin.
func (s *service) AdminUpdateSource(ctx context.Context, a authz.Actor, id uuid.UUID, p SourcePatch) (SourceView, error) {
	if err := authz.Can(ctx, a, authz.IngestSourceUpdate, adminSurface); err != nil {
		return SourceView{}, err
	}
	if p.Enabled == nil && p.Interval == nil && p.ClubVerified == nil {
		return SourceView{}, problem.Field("body", "nothing to update")
	}
	if p.Interval != nil && (*p.Interval < minInterval || *p.Interval > maxInterval) {
		return SourceView{}, problem.Field("body.interval_hours", "must be between 1 and 720 hours")
	}
	err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		src, err := s.d.Store.LockSource(ctx, id)
		if errors.Is(err, errNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		before := src
		if p.Interval != nil && src.IntervalSeconds != 0 { // a one-off page keeps 0
			src.IntervalSeconds = int(*p.Interval / time.Second)
		}
		if p.Enabled != nil && (*p.Enabled != src.Enabled || !*p.Enabled && liftable(src)) {
			if *p.Enabled {
				if !runnable(s.d.Adapters[src.Adapter]) {
					return ErrNotFetchable
				}
				// The list decides, not paused_reason alone: a run under way
				// may have paused the source for another reason since.
				out, err := s.sourceOptedOut(ctx, src)
				if err != nil {
					return err
				}
				if out || src.PausedReason != nil && *src.PausedReason == PausedOptOut {
					return ErrAccountOptedOut
				}
				elsewhere, err := s.readElsewhere(ctx, src)
				switch {
				case err != nil:
					return err
				case elsewhere == PausedConnected:
					return ErrAccountConnected
				case elsewhere == PausedDisconnected && src.Adapter == AdapterInstagramGraph:
					return ErrInstagramNotConnected
				case elsewhere == PausedDisconnected:
					// The admin decides that the public page is read again.
					if err := s.liftWithdrawal(ctx, deref(src.Handle)); err != nil {
						return err
					}
				}
				if src.PausedReason != nil && *src.PausedReason == PausedFailures && src.Adapter != AdapterInstagramGraph {
					// The admin looked at the account that could not be read: its
					// name is looked up anew (BE-224), it may be a new account's.
					src.PlatformAccountID = nil
				}
				now := s.now()
				src.Enabled, src.PausedReason, src.FailCount, src.NextRunAt = true, nil, 0, &now
			} else {
				reason := PausedAdmin
				src.Enabled, src.PausedReason = false, &reason
			}
		}
		if p.ClubVerified != nil {
			if err := s.setClubMatch(ctx, &src, *p.ClubVerified, p.Enabled == nil); err != nil {
				return err
			}
		}
		if err := s.d.Store.UpdateSource(ctx, src); err != nil {
			return err
		}
		// The sources and the events the match decides (match_events.go).
		var moves matchMoves
		if p.ClubVerified != nil {
			if moves, err = s.moveMatch(ctx, a, before, src); err != nil {
				return err
			}
		}
		meta := map[string]any{
			"enabled_before": before.Enabled, "interval_seconds_before": before.IntervalSeconds,
			"club_verified_before": before.ClubVerified, "club_verified": src.ClubVerified,
		}
		maps.Copy(meta, moves.meta())
		return s.auditSource(ctx, a, authz.IngestSourceUpdate, src, meta)
	})
	if err != nil {
		return SourceView{}, err
	}
	return s.sourceView(ctx, id)
}

// liftable reports whether src is paused for a reason the module itself lifts
// (its match was confirmed, startMatched; a YouTube key came, resumeChannels):
// an admin who disables it keeps it off all the same.
func liftable(src Source) bool {
	return src.PausedReason != nil && (*src.PausedReason == PausedMatchReview || *src.PausedReason == PausedRobots)
}

// setClubMatch confirms or withdraws a club source's match (BE-223): a
// confirmed source that waited for it (match_review) starts when start
// (adminUpdateIngestSource without enabled), or pauses as claimed for a club
// that speaks for itself. Withdrawing keeps the source's state: what it
// finds waits for review again (unverified_club), and what it made public
// goes back to the queue (BE-270, match_events.go); the official list does not
// verify the match again (ClubMatchRefused). The sources it named go by it
// (moveMatch), and it no longer by the one that named it (ClubMatchDecided).
func (s *service) setClubMatch(ctx context.Context, src *Source, verified, start bool) error {
	if src.ClubOrgID == nil {
		return problem.Field("body.club_verified", "only a club's source has a match")
	}
	src.ClubVerified, src.ClubMatchRefused, src.ClubMatchDecided = verified, !verified, true
	if !verified || !start {
		return nil
	}
	club, err := s.d.Directory.GetClub(ctx, *src.ClubOrgID)
	if err != nil {
		return err
	}
	if out, err := s.sourceOptedOut(ctx, *src); err != nil || out {
		return err // an account that opted out never starts
	}
	s.startMatched(src, club)
	return nil
}

// AdminRunSource implements Service: an enabled source becomes due now
// (the next fetch_due tick runs it, under the host gap and robots.txt).
func (s *service) AdminRunSource(ctx context.Context, a authz.Actor, id uuid.UUID) (SourceView, error) {
	if err := authz.Can(ctx, a, authz.IngestSourceRun, adminSurface); err != nil {
		return SourceView{}, err
	}
	err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		src, err := s.d.Store.LockSource(ctx, id)
		if errors.Is(err, errNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if !src.Enabled {
			return ErrInvalidState.WithFields(problem.FieldError{Location: "source", Message: "is disabled"})
		}
		now := s.now()
		src.NextRunAt = &now
		if err := s.d.Store.UpdateSource(ctx, src); err != nil {
			return err
		}
		return s.auditSource(ctx, a, authz.IngestSourceRun, src, nil)
	})
	if err != nil {
		return SourceView{}, err
	}
	return s.sourceView(ctx, id)
}

// auditSource writes the audit record of an admin write on a source (IDs,
// adapter and host only).
func (s *service) auditSource(ctx context.Context, a authz.Actor, act authz.Action, src Source, extra map[string]any) error {
	meta := map[string]any{"adapter": string(src.Adapter), "host": src.Host, "enabled": src.Enabled,
		"university_id": src.UniversityID.String()}
	for k, v := range extra {
		meta[k] = v
	}
	id := src.ID
	return s.d.Audit.Log(ctx, audit.Event{
		Action: string(act), Outcome: audit.Success, ResourceType: resourceSource, ResourceID: &id, OrgID: src.ClubOrgID,
		Metadata: meta,
	}.By(a))
}

// AdminEventQuery narrows adminListImportedEvents.
type AdminEventQuery struct {
	Filter EventFilter
	Limit  int
	After  *EventAfter
}

// AdminListImportedEvents implements Service: every status (filter), past
// ones included, by start; pending_review alone is the review queue
// (review_admin.go: upcoming only, oldest first).
func (s *service) AdminListImportedEvents(ctx context.Context, a authz.Actor, q AdminEventQuery) (EventPage, error) {
	if err := authz.Can(ctx, a, authz.IngestImportedEventListAdmin, adminSurface); err != nil {
		return EventPage{}, err
	}
	for _, st := range q.Filter.Statuses {
		if !st.Valid() {
			return EventPage{}, problem.Field("query.status", "unknown status")
		}
	}
	if isReviewQueue(q.Filter) {
		return s.reviewQueue(ctx, q)
	}
	p, err := s.listEvents(ctx, q.Filter, EventQuery{From: q.Filter.From, To: q.Filter.To, Limit: q.Limit, After: q.After}, false, true)
	if err != nil {
		return EventPage{}, err
	}
	s.withGaps(p.Items)
	return p, nil
}

// AdminSetEventStatus implements Service: hidden (admin) or imported
// (restores a hidden event, a removal request's included, or approves one
// pending review: the queue of Q-82, BE-216). A promoted or rejected event
// is the club's decision: 409. An event of an account that opted out is never
// public again: 422 (BE-253, optouts.go).
func (s *service) AdminSetEventStatus(ctx context.Context, a authz.Actor, id uuid.UUID, st Status) (EventView, error) {
	if err := authz.Can(ctx, a, authz.IngestImportedEventModerate, adminSurface); err != nil {
		return EventView{}, err
	}
	if st != StatusHidden && st != StatusImported {
		return EventView{}, problem.Field("body.status", "must be hidden or imported")
	}
	var out ImportedEvent
	err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		e, optedOut, err := s.lockToPublish(ctx, id)
		if errors.Is(err, errNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if e.Status != StatusImported && e.Status != StatusHidden && e.Status != StatusPendingReview {
			return ErrInvalidState
		}
		if st == StatusImported && optedOut {
			return ErrAccountOptedOut
		}
		var reason *HiddenReason
		if st == StatusHidden {
			reason = ptr(HiddenByAdmin)
			if e.HiddenReason != nil && !withdrawn(e) {
				// Keep the reason of the first hide, but for the source's: its
				// source never undoes an admin's (BE-250).
				reason = e.HiddenReason
			}
		}
		if err := s.d.Store.SetEventStatus(ctx, id, st, reason, nil); err != nil {
			return err
		}
		// BE-239: the poster is public only while the event is.
		if st == StatusImported {
			s.publishPoster(ctx, e)
		} else if err := s.unpublishPoster(ctx, a, e); err != nil {
			return err
		}
		from := e.Status
		e.Status, e.HiddenReason = st, reason
		out = e
		return s.d.Audit.Log(ctx, audit.Event{
			Action: string(authz.IngestImportedEventModerate), Outcome: audit.Success, ResourceType: resourceImportedEvent,
			ResourceID: &id, OrgID: e.ClubOrgID, Metadata: map[string]any{"status": string(st), "from": string(from)},
		}.By(a))
	})
	if err != nil {
		return EventView{}, err
	}
	return s.adminView(ctx, out)
}

// AdminDeleteImportedEvent implements Service (hard delete; audited).
func (s *service) AdminDeleteImportedEvent(ctx context.Context, a authz.Actor, id uuid.UUID) error {
	if err := authz.Can(ctx, a, authz.IngestImportedEventDelete, adminSurface); err != nil {
		return err
	}
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		e, err := s.d.Store.LockEvent(ctx, id)
		if errors.Is(err, errNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := s.dropPoster(ctx, a, e); err != nil { // BE-238
			return err
		}
		if err := s.d.Store.DeleteEvent(ctx, id); err != nil {
			return err
		}
		return s.d.Audit.Log(ctx, audit.Event{
			Action: string(authz.IngestImportedEventDelete), Outcome: audit.Success, ResourceType: resourceImportedEvent,
			ResourceID: &id, OrgID: e.ClubOrgID, Metadata: map[string]any{"status": string(e.Status)},
		}.By(a))
	})
}

// ClubQuery narrows adminListImportedClubs.
type ClubQuery struct {
	Filter ImportedClubFilter
	Limit  int
	After  *uuid.UUID
}

// ClubPage is a page of imported clubs with their names.
type ClubPage struct {
	Items []ClubItem
	Next  *uuid.UUID
}

// ClubItem is an imported club with its org's name and slug.
type ClubItem struct {
	Club ImportedClub
	Name string
	Slug string
}

// AdminListImportedClubs implements Service.
func (s *service) AdminListImportedClubs(ctx context.Context, a authz.Actor, q ClubQuery) (ClubPage, error) {
	if err := authz.Can(ctx, a, authz.IngestImportedClubList, adminSurface); err != nil {
		return ClubPage{}, err
	}
	limit := page.ClampLimit(q.Limit)
	rows, err := s.d.Store.ListImportedClubs(ctx, q.Filter, q.After, limit+1)
	if err != nil {
		return ClubPage{}, err
	}
	rows, more := page.Cut(rows, limit)
	ids := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		ids[i] = r.ClubOrgID
	}
	names, err := s.d.Orgs.GetMany(ctx, ids)
	if err != nil {
		return ClubPage{}, err
	}
	out := ClubPage{Items: make([]ClubItem, len(rows))}
	for i, r := range rows {
		out.Items[i] = ClubItem{Club: r, Name: names[r.ClubOrgID].Name, Slug: names[r.ClubOrgID].Slug}
	}
	if more {
		id := rows[len(rows)-1].ClubOrgID
		out.Next = &id
	}
	return out, nil
}

// AdminMarkClubReviewed implements Service: the platform admin checked
// the club's category and sensitivity (directory's own operations).
func (s *service) AdminMarkClubReviewed(ctx context.Context, a authz.Actor, clubOrgID uuid.UUID) error {
	if err := authz.Can(ctx, a, authz.IngestImportedClubReview, adminSurface); err != nil {
		return err
	}
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		if err := s.d.Store.MarkClubReviewed(ctx, clubOrgID); err != nil {
			if errors.Is(err, errNotFound) {
				return ErrNotFound
			}
			return err
		}
		id := clubOrgID
		return s.d.Audit.Log(ctx, audit.Event{
			Action: string(authz.IngestImportedClubReview), Outcome: audit.Success, ResourceType: authz.TypeClub,
			ResourceID: &id, OrgID: &id,
		}.By(a))
	})
}

// trimLine collapses the spaces of a one-line text.
func trimLine(s string) string {
	out := []rune{}
	space := false
	for _, r := range s {
		if r == '\n' || r == '\r' || r == '\t' || r == ' ' {
			space = len(out) > 0
			continue
		}
		if space {
			out = append(out, ' ')
			space = false
		}
		out = append(out, r)
	}
	return string(out)
}
