package ingest

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/platform/textx"
)

// What becomes of a listed event when its source changes it (BE-250; user
// rule: accuracy before cost before speed).
//
//   - Only the source's own record of the event (identity.go) changes it. A
//     change is a difference between what that record said last and what it says
//     now, so an admin's decision is not undone by the next run and a source
//     that always said something else than another is not a change.
//   - A change read for sure (a calendar, JSON-LD, a known list or page) is
//     applied at once: another day, time, place or title updates the event, a
//     cancellation hides it (404, a distinct problem only if it was
//     published and the cancellation explicit). The source may bring it back.
//   - Doubt about the facts (a tentative date, a time the language model read
//     but the text does not settle, a text that speaks of a cancellation)
//     takes the event off the public list into the review queue
//     (source_changed), with the new facts: the source no longer says what
//     Koro shows, and a wrong date sends people to an empty room, while a
//     waiting one costs a look.
//   - Doubt about the witness (a page that reads like spam or changed hands)
//     changes nothing: what Koro shows was read while the page was sound.
//   - An event missing from its source is not cancelled. It leaves only when
//     the source says so: a cancellation, a series whose rule no longer falls on
//     its day, a date outside the window. Missing while a new event of the same
//     title appears on another day may be a move: the old one waits for review.
//   - What an admin hid or rejected, a removal request hid, or the club
//     rejected or made its own event is never touched, and its source's changes
//     never bring it back as a new event.
//   - The copied poster shows the old day, time or place: it goes with them.
//   - An event may also move to another club: the one whose account the post
//     behind it belongs to, once that account is a source (shared_club.go). Its
//     facts and poster stay.

// listed reports whether the source may change an event in this state.
func listed(e ImportedEvent) bool {
	return e.Status == StatusImported || e.Status == StatusPendingReview
}

// withdrawn reports whether the source took the event off the public list.
func withdrawn(e ImportedEvent) bool {
	return e.Status == StatusHidden && e.HiddenReason != nil &&
		(*e.HiddenReason == HiddenBySource || *e.HiddenReason == HiddenBySourceCancellation)
}

func sourceCancelled(e ImportedEvent) bool {
	return e.Status == StatusHidden && e.HiddenReason != nil && *e.HiddenReason == HiddenBySourceCancellation
}

// sameOccasion reports whether a record that names an event still speaks of
// it: on the same day, or with a title like the last one while the event is
// not over. An address or an ID used again for something else, or for next
// year's, is another event.
func (s *service) sameOccasion(prev EventRecord, old, seen ImportedEvent) bool {
	return sameDay(prev.StartsAt, seen.StartsAt, s.loc) ||
		!old.Ended(s.now()) && titleSimilarity(prev.Title, seen.Title) >= dupMerge
}

// change is what happened to an event (the audit's decision, the counters).
type change string

const (
	changeNone      change = ""
	changeUpdated   change = "source_changed"   // new facts, its status kept
	changeHeld      change = "source_doubtful"  // off the public list, for review
	changeWithdrawn change = "source_withdrawn" // hidden
	changeRestored  change = "source_restored"  // the source lists it again
)

// restate applies a new statement seen of a source to its event old (locked);
// prev is what the source said of it last. It returns the statement to record
// (recorded false: it does not count) and what changed.
func (s *service) restate(ctx context.Context, src Source, old ImportedEvent, prev EventRecord, seen ImportedEvent,
	ref recordRef, b *recordBook) (rec EventRecord, recorded bool, done change, err error) {
	changed, doubt := prev.says().differs(seen.says()), false
	rec = b.recordOf(ref, seen, old.ID)
	if ref.model {
		changed, doubt = s.confirm(prev, seen, ref.text)
		if ref.other && !ref.off {
			if changed &= factStart; prev.AllDay || seen.AllDay {
				changed = 0
			}
			doubt = changed != 0
		}
		rec = keepUnconfirmed(rec, prev, changed)
	}
	back := prev.Withdrawn && !ref.off
	if back && !ref.model {
		changed = old.says().differs(seen.says()) // listed anew, with all its facts
	}
	switch {
	case !listed(old) && !withdrawn(old):
		return rec, true, changeNone, s.touch(ctx, old, seen)
	case slices.Contains(seen.ReviewReasons, string(ReviewSiteSuspect)) && (changed != 0 || back):
		return rec, false, changeNone, s.touch(ctx, old, seen)
	case withdrawn(old):
		if !back || ref.model {
			return rec, true, changeNone, s.touch(ctx, old, seen)
		}
		next := applied(old, prev, seen, allFacts)
		next.Status, next.HiddenReason = StatusImported, nil
		reasons := append([]string(old.ReviewReasons), seen.ReviewReasons...)
		if next.ReviewReasons = nil; len(reasons) > 0 {
			hold(&next, reasons)
		}
		done, err = s.rewrite(ctx, src, old, next, &rec, b, changeRestored)
		return rec, true, done, err
	case ref.off && !prev.Withdrawn:
		doubt = true
	case changed == 0:
		return rec, true, changeNone, s.complete(ctx, old, seen)
	}
	next := applied(old, prev, seen, changed)
	open := openReasons(old, seen, changed)
	done = changeUpdated
	switch {
	case doubt, old.Status == StatusImported && len(open) > 0:
		if old.Status == StatusPendingReview {
			open = append([]string(old.ReviewReasons), open...)
		}
		hold(&next, open)
		done = changeHeld
	case old.Status == StatusPendingReview:
		next.ReviewReasons = sortedReasons(append([]string(old.ReviewReasons), seen.ReviewReasons...))
	}
	if next.says().differs(old.says()) == 0 && next.Status == old.Status {
		return rec, true, changeNone, s.complete(ctx, old, seen) // another source said so first
	}
	done, err = s.rewrite(ctx, src, old, next, &rec, b, done)
	return rec, true, done, err
}

// touch keeps the sighting of an event whose facts stay.
func (s *service) touch(ctx context.Context, old, seen ImportedEvent) error {
	old.LastSeenAt = seen.LastSeenAt
	return s.d.Store.RefreshEvent(ctx, old)
}

// complete adds what a later sighting of an unchanged event gives (refreshed);
// a sighting of another day than the event's gives nothing.
func (s *service) complete(ctx context.Context, old, seen ImportedEvent) error {
	if !sameDay(old.StartsAt, seen.StartsAt, s.loc) {
		return s.touch(ctx, old, seen)
	}
	next := refreshed(old, seen)
	if next.EndsAt != nil && next.EndsAt.Before(next.StartsAt) {
		next.EndsAt = old.EndsAt
	}
	return s.d.Store.RefreshEvent(ctx, next)
}

// hold sends e to the review queue for reasons and source_changed.
func hold(e *ImportedEvent, reasons []string) {
	e.Status, e.HiddenReason = StatusPendingReview, nil
	e.ReviewReasons = sortedReasons(append(slices.Clone(reasons), string(ReviewSourceChanged)))
}

// sortedReasons returns the reasons in ReviewReasons order, each once.
func sortedReasons(reasons []string) []string {
	out := []string{}
	for _, r := range ReviewReasons() {
		if slices.Contains(reasons, string(r)) {
			out = append(out, string(r))
		}
	}
	return out
}

// standingReasons are the reasons about the club or the title, not about the
// facts a change brings: an admin who approved the event despite one has
// decided on it.
var standingReasons = []ReviewReason{ReviewSensitiveClub, ReviewClubUnreviewed, ReviewUnverifiedClub, ReviewPersonInTitle}

// openReasons are the reasons that hold back the new facts of an event.
func openReasons(old, seen ImportedEvent, changed facts) []string {
	var out []string
	for _, r := range seen.ReviewReasons {
		decided := old.Status == StatusImported && slices.Contains(old.ReviewReasons, r) &&
			slices.Contains(standingReasons, ReviewReason(r)) &&
			(r != string(ReviewPersonInTitle) || changed&factTitle == 0)
		if !decided {
			out = append(out, r)
		}
	}
	return out
}

// applied returns old with the changed facts of seen, and with seen as its
// source when that is another one: the link, the quote and the account shown
// are the ones that say what the event shows.
func applied(old ImportedEvent, prev EventRecord, seen ImportedEvent, changed facts) ImportedEvent {
	next := old
	if changed&factTitle != 0 {
		next.Title = seen.Title
	}
	switch {
	case changed&factStart != 0:
		next.StartsAt, next.AllDay, next.EndsAt = seen.StartsAt, seen.AllDay, seen.EndsAt
	case changed&factEnd != 0:
		next.EndsAt = seen.EndsAt
	}
	// A place the source took back goes only if it was the one shown.
	if changed&factPlace != 0 && (seen.LocationText != nil || samePlace(old.LocationText, prev.LocationText)) {
		next.LocationText = seen.LocationText
	}
	if next.EndsAt != nil && next.EndsAt.Before(next.StartsAt) {
		next.EndsAt = nil
	}
	if next.Category == CategoryOther {
		next.Category = seen.Category
	}
	if seen.RegistrationURL != nil {
		next.RegistrationURL = seen.RegistrationURL
	}
	next.SourceID, next.SourceURL, next.SourceKind = seen.SourceID, seen.SourceURL, seen.SourceKind
	next.SourceHandle, next.SourcePublishedAt, next.OwnerKey = seen.SourceHandle, seen.SourcePublishedAt, seen.OwnerKey
	next.Evidence, next.Confidence, next.LastSeenAt = seen.Evidence, seen.Confidence, seen.LastSeenAt
	next.ExpiresAt = next.End().Add(seen.ExpiresAt.Sub(seen.End())) // the retention
	return next
}

// rewrite stores next over old (a change of its source, in the caller's
// transaction). When the source moved the event onto one Koro lists already,
// that one stays and old goes; rec then names the one that stays.
func (s *service) rewrite(ctx context.Context, src Source, old, next ImportedEvent, rec *EventRecord, b *recordBook,
	as change) (change, error) {
	next.Fingerprint = fingerprint(next.UniversityID, next.ClubOrgID, next.StartsAt.In(s.loc), next.Title)
	if !slices.Equal(next.Fingerprint, old.Fingerprint) {
		twin, maybe, err := s.twin(ctx, old, next)
		if err != nil {
			return changeNone, err
		}
		if twin != nil {
			rec.ImportedEventID = twin.ID
			if twin.SourceID == nil || *twin.SourceID != src.ID {
				if err := s.sighting(ctx, twin.ID, next); err != nil {
					return changeNone, err
				}
			}
			if withdrawn(*twin) {
				if err := s.revive(ctx, src, *twin, next); err != nil {
					return changeNone, err
				}
			}
			if withdrawn(old) && !sourceCancelled(old) {
				return changeNone, nil // gone already: its source lists the other one
			}
			return changeWithdrawn, s.hideWithdrawn(ctx, src, old, HiddenBySource, "moved_onto_known")
		}
		if maybe && next.Status == StatusImported {
			hold(&next, []string{string(ReviewPossibleDuplicate)})
			as = changeHeld
		}
	}
	a := authz.SystemActor(jobOf(src))
	changed := old.says().differs(next.says())
	switch {
	case changed&(factStart|factPlace) != 0:
		if err := s.dropPoster(ctx, a, old); err != nil {
			return changeNone, err
		}
	case old.Status == StatusImported && next.Status != StatusImported:
		if err := s.unpublishPoster(ctx, a, old); err != nil {
			return changeNone, err
		}
	}
	if err := s.d.Store.UpdateEvent(ctx, next); err != nil {
		return changeNone, err
	}
	if next.Status == StatusImported && old.Status != StatusImported && changed&(factStart|factPlace) == 0 {
		s.publishPoster(ctx, old)
	}
	if !sameDay(old.StartsAt, next.StartsAt, s.loc) {
		if err := s.d.Store.UpsertRecord(ctx, EventRecord{Key: old.Fingerprint, Kind: RecordFormer, SourceID: b.scope,
			ImportedEventID: old.ID, Title: old.Title, StartsAt: old.StartsAt, EndsAt: old.EndsAt, AllDay: old.AllDay,
			LocationText: old.LocationText, SeenAt: next.LastSeenAt}); err != nil {
			return changeNone, err
		}
	}
	if old.SourceID != nil && *old.SourceID != src.ID {
		if err := s.sighting(ctx, old.ID, old); err != nil {
			return changeNone, err
		}
	}
	meta := map[string]any{"changed": changed.names(),
		"starts_at_from": old.StartsAt.Format(time.RFC3339), "starts_at_to": next.StartsAt.Format(time.RFC3339)}
	if otherClub(old, next) {
		meta["club_org_id_to"] = next.ClubOrgID.String()
	}
	return as, s.logChange(ctx, src, old, next.Status, as, meta)
}

// revive lists an event a source withdrew again, with the facts and the status
// of the one that moved onto it.
func (s *service) revive(ctx context.Context, src Source, twin, next ImportedEvent) error {
	if err := s.dropPoster(ctx, authz.SystemActor(jobOf(src)), twin); err != nil {
		return err
	}
	next.ID, next.Fingerprint = twin.ID, twin.Fingerprint
	if err := s.d.Store.UpdateEvent(ctx, next); err != nil {
		return err
	}
	return s.logChange(ctx, src, twin, next.Status, changeRestored, map[string]any{"changed": twin.says().differs(next.says()).names()})
}

// otherClub reports whether two events are of two clubs.
func otherClub(a, b ImportedEvent) bool {
	return a.ClubOrgID != nil && b.ClubOrgID != nil && *a.ClubOrgID != *b.ClubOrgID
}

// twin finds the event Koro lists already where old moves to, another day or
// another club: the one of the new fingerprint, or a club's near one of that day (dupMerge). maybe: one is
// near without being surely the same.
func (s *service) twin(ctx context.Context, old, next ImportedEvent) (twin *ImportedEvent, maybe bool, err error) {
	if moved := otherClub(old, next); next.ClubOrgID != nil && (moved || !sameDay(old.StartsAt, next.StartsAt, s.loc)) {
		except := next.SourceID
		if moved {
			except = nil // another post of its new source may have given it already
		}
		known, sim, err := s.knownEvent(ctx, next, next.StartsAt.In(s.loc), except)
		if err != nil || known == nil || known.ID == old.ID || sim < dupMaybe {
			return nil, false, err
		}
		if sim < dupMerge {
			return nil, true, nil
		}
		return known, false, nil
	}
	known, err := s.d.Store.EventByFingerprint(ctx, next.Fingerprint)
	switch {
	case errors.Is(err, errNotFound), err == nil && known.ID == old.ID:
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	return &known, false, nil
}

// hideWithdrawn takes an event its source withdrew off the public list and
// out of the review queue.
func (s *service) hideWithdrawn(ctx context.Context, src Source, e ImportedEvent, reason HiddenReason, why string) error {
	if err := s.d.Store.SetEventStatus(ctx, e.ID, StatusHidden, &reason, nil); err != nil {
		return err
	}
	if err := s.unpublishPoster(ctx, authz.SystemActor(jobOf(src)), e); err != nil {
		return err
	}
	return s.logChange(ctx, src, e, StatusHidden, changeWithdrawn, map[string]any{"why": why})
}

// jobOf is the job that reads a source.
func jobOf(src Source) string {
	if src.Kind == KindSocial {
		return SocialPollJobName
	}
	return fetchJob
}

// logChange writes the audit record and the log line of a source's change (no
// title, no place).
func (s *service) logChange(ctx context.Context, src Source, e ImportedEvent, to Status, as change, meta map[string]any) error {
	meta["decision"], meta["from"], meta["status"], meta["source_id"] = string(as), string(e.Status), string(to), src.ID.String()
	s.d.Log.LogAttrs(ctx, slog.LevelInfo, "ingest event changed by its source", slog.String("imported_event_id", e.ID.String()),
		slog.String("source_id", src.ID.String()), slog.String("decision", string(as)), slog.String("from", string(e.Status)),
		slog.String("status", string(to)))
	id := e.ID
	return s.d.Audit.Log(ctx, audit.Event{
		Action: string(authz.IngestImportedEventModerate), Outcome: audit.Success, ResourceType: resourceImportedEvent,
		ResourceID: &id, OrgID: e.ClubOrgID, Metadata: meta,
	}.By(authz.SystemActor(jobOf(src))))
}

// count adds a change to the metrics, once it is committed.
func (s *service) count(c change) {
	switch c {
	case changeUpdated, changeRestored:
		s.m.changed.Add(1)
	case changeHeld:
		s.m.held.Add(1)
	case changeWithdrawn:
		s.m.withdrawn.Add(1)
	case changeNone:
	}
}

// ---- the language model's readings

// confirm returns the facts a reading of the language model really changed:
// the model may word a place otherwise or miss a time, so a change counts only
// when the text no longer writes the old value. doubt: the start changed, but
// the text does not settle it (it still writes the old day; the quote does not
// write the new time, or writes the old one too). A title is never changed by
// a reading, an end only together with the start.
func (s *service) confirm(prev EventRecord, seen ImportedEvent, text string) (changed facts, doubt bool) {
	changed = prev.says().differs(seen.says()) &^ (factTitle | factEnd)
	if changed == 0 {
		return 0, false
	}
	page, quote := factTokens(text), factTokens(seen.Evidence)
	was, is := prev.StartsAt.In(s.loc), seen.StartsAt.In(s.loc)
	if changed&factStart != 0 {
		switch {
		case !sameDay(was, is, s.loc):
			doubt = dayShown(was, page)
		case seen.AllDay:
			if clockShown(was, page) {
				changed &^= factStart // the model missed the time
			}
		default:
			doubt = !clockShown(is, quote) || !prev.AllDay && clockShown(was, quote)
		}
	}
	if seen.LocationText == nil || prev.LocationText != nil && placeShown(*prev.LocationText, page) {
		changed &^= factPlace
	}
	return changed, doubt
}

// keepUnconfirmed returns rec with the facts of prev that did not change.
func keepUnconfirmed(rec, prev EventRecord, changed facts) EventRecord {
	if changed&factStart == 0 {
		rec.StartsAt, rec.AllDay, rec.EndsAt = prev.StartsAt, prev.AllDay, prev.EndsAt
	}
	if changed&factPlace == 0 {
		rec.LocationText = prev.LocationText
	}
	rec.Title = prev.Title
	return rec
}

// ---- after the statements

// sweep withdraws the known events of a source that it says are gone: named
// as such (gone), or an occurrence its series, read whole, no longer has.
// An event any record of this run still states stays.
func (s *service) sweep(ctx context.Context, src Source, b *recordBook, gone map[string]withdrawal, series map[string]dateSpan) error {
	if len(gone)+len(series) == 0 {
		return nil
	}
	byKey := make(map[string]withdrawal, len(gone))
	for id, w := range gone {
		byKey[string(b.recordKey(id))] = w
	}
	type seriesState struct {
		span   dateSpan
		master withdrawal
		opaque bool
	}
	spans := make(map[string]seriesState, len(series))
	for id, span := range series {
		w, off := gone[id]
		if !w.start.IsZero() {
			// An out-of-window start belongs to its record, not the series.
			w, off = withdrawal{}, false
		}
		w.day = "" // a recurring master gives the first date only
		spans[string(b.seriesKey(id))] = seriesState{span, w, off && !w.cancelled}
	}
	for key, rec := range b.known {
		if b.stated[rec.ImportedEventID] {
			continue
		}
		w, named := byKey[key]
		group, whole := spans[string(rec.GroupKey)]
		switch {
		case named && group.opaque:
			// A private series also hides any explicitly cancelled occurrence.
			w = withdrawal{}
		case !named:
			if !whole || rec.GroupKey == nil || !group.span.holds(rec.StartsAt) {
				continue
			}
			// EXDATE or a shortened rule is not an explicit cancellation.
			w = group.master
		}
		if !w.start.IsZero() {
			if w.start.Equal(rec.StartsAt) && !rec.Withdrawn {
				continue // the same day as ever: it is only over
			}
			rec.StartsAt, rec.EndsAt = w.start, nil
		}
		cancelled := w.confirms(rec, s.loc)
		if rec.Withdrawn && cancelled {
			continue // no new evidence that it was ever public
		}
		if err := s.withdrawRecord(ctx, src, rec, cancelled); err != nil {
			return err
		}
	}
	return nil
}

func (s *service) withdrawRecord(ctx context.Context, src Source, rec EventRecord, cancelled bool) error {
	done := changeNone
	err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		e, err := s.d.Store.LockEvent(ctx, rec.ImportedEventID)
		if errors.Is(err, errNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !rec.Withdrawn {
			rec.Withdrawn, rec.SeenAt = true, s.now()
			if err := s.d.Store.UpsertRecord(ctx, rec); err != nil {
				return err
			}
		} else if !sourceCancelled(e) {
			return nil // preserve a moderator's decision on an unchanged record
		}
		if sourceCancelled(e) && !cancelled {
			// A later private mark, postponement or move supersedes the notice.
			done = changeWithdrawn
			return s.hideWithdrawn(ctx, src, e, HiddenBySource, "withdrawn_by_source")
		}
		if !listed(e) || e.Ended(s.now()) {
			return nil
		}
		done = changeWithdrawn
		if cancelled && e.Status == StatusImported && sameDay(e.StartsAt, rec.StartsAt, s.loc) {
			return s.hideWithdrawn(ctx, src, e, HiddenBySourceCancellation, "cancelled_by_source")
		}
		return s.hideWithdrawn(ctx, src, e, HiddenBySource, "withdrawn_by_source")
	})
	if err == nil {
		s.count(done)
	}
	return err
}

// queueMoved sends to the review queue an event that may have moved without a
// record saying so: the source no longer states it, and states for the first
// time one event of the same title on another day. A title the source states
// on several days is a recurring one, and says nothing. shown reports whether
// the page still writes the old day.
func (s *service) queueMoved(ctx context.Context, src Source, b *recordBook, shown func(time.Time) bool) error {
	if len(b.fresh) == 0 {
		return nil
	}
	fresh, isFresh := map[string]int{}, map[uuid.UUID]bool{}
	for _, r := range b.fresh {
		fresh[textx.Slug(r.Title, 0)]++
		isFresh[r.ImportedEventID] = true
	}
	missing := map[string]map[uuid.UUID]EventRecord{}
	for _, r := range b.known {
		slug := textx.Slug(r.Title, 0)
		if fresh[slug] == 0 || isFresh[r.ImportedEventID] {
			continue
		}
		if b.stated[r.ImportedEventID] {
			fresh[slug]++ // a recurring title
			continue
		}
		if r.Withdrawn || !r.StartsAt.After(s.now()) {
			continue
		}
		if missing[slug] == nil {
			missing[slug] = map[uuid.UUID]EventRecord{}
		}
		missing[slug][r.ImportedEventID] = r
	}
	for slug, recs := range missing {
		if fresh[slug] != 1 || len(recs) != 1 {
			continue
		}
		for id, r := range recs {
			if shown(r.StartsAt.In(s.loc)) {
				continue
			}
			if err := s.holdListed(ctx, src, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// holdListed takes a public event off the public list into the review queue
// with its facts as they are.
func (s *service) holdListed(ctx context.Context, src Source, id uuid.UUID) error {
	held := false
	err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		e, err := s.d.Store.LockEvent(ctx, id)
		if errors.Is(err, errNotFound) {
			return nil
		}
		if err != nil || e.Status != StatusImported || e.Ended(s.now()) {
			return err
		}
		next := e
		hold(&next, nil)
		if err := s.unpublishPoster(ctx, authz.SystemActor(jobOf(src)), e); err != nil {
			return err
		}
		if err := s.d.Store.UpdateEvent(ctx, next); err != nil {
			return err
		}
		held = true
		return s.logChange(ctx, src, e, next.Status, changeHeld, map[string]any{"changed": []string{}})
	})
	if err == nil && held {
		s.count(changeHeld)
	}
	return err
}
