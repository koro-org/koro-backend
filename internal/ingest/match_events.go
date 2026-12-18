package ingest

import (
	"context"
	"errors"
	"slices"
	"uuid"

	"koro/internal/authz"
	"koro/internal/directory"
)

// The events and the sources a club source's match decides (BE-270; BE-223 the match queue,
// BE-233 the review queue). What a club source finds is its club's; while
// nobody vouches for that match (Source.ClubVerified false) its events wait
// for review with unverified_club. When the match is vouched for, those that
// waited are judged again, and when it is withdrawn, those that are public go
// back to the queue:
//
//   - vouched for: an admin confirms it (adminUpdateIngestSource
//     club_verified) or the official list names the account (verifyFound).
//     Each of the source's events of its club waiting for review with
//     unverified_club loses it, its club's reasons are read again
//     (sensitive_club, club_unreviewed: what the club is now), and the event
//     is public when no reason is left; one with another reason (its facts,
//     its title, its evidence) stays in the queue with the rest. Nothing is
//     published of an account that opted out, of a club that claimed its
//     profile (it speaks for itself) or of a site that no longer reads as the
//     club's (content_mismatch). Enabling a source is no such decision: what a
//     shared post gave while its owner's source was off stays in the queue
//     (BE-261).
//   - withdrawn (club_verified true → false: an admin's "wrong match"): each
//     of the source's public events of its club goes back to the queue, its
//     reasons only the club's (unverified_club and what the club is now): its
//     facts were public already, the club it is shown under is in doubt. Its
//     poster is unpublished. A decision on the event itself stands: the
//     club's own (promoted, rejected), an admin's (hidden, rejected, and
//     approved although the match was not verified: a public event that still
//     names unverified_club).
//
// The admin's "wrong match" stands too: the official list, read again every
// week with the same mistake, does not verify it anew (Source.ClubMatchRefused,
// insertFound); only an admin does.
//
// A source that this one named (parent_id: a sitemap's pages, the calendar of
// a club's page; and the ones those named) has the match of its parent and no
// other evidence, so it goes by it (BE-273, moveMatch): a decision on the
// source, confirmed, verified or withdrawn, is theirs too, with their events.
// Not one whose own match an admin decided on (Source.ClubMatchDecided), nor
// what that one named: it keeps its own. Whether it is read (enabled, its
// pause) is its own matter: only the match is the parent's.
//
// Only the events the source read for itself: not one a shared post of
// another account gave (owner_key: its owner decides, shared_club.go), nor one
// under another club. The source is locked by the caller, the ones it named
// after it, by ID (a source is older than those it named), and the events after
// all of them, by ID too, as lockToPublish and the opt-out do. A run that was
// under way when the match moved stored its events, and named its sources, by
// the match it had read: its finish judges them by the one that holds now
// (settleMatch). How many moved goes to the caller's audit record of the source.

// postersAtOnce is how many posters of released events get their public copy
// right after the commit (an object copy each, while the admin waits); the
// others get it from files.publish_public, within ten minutes.
const postersAtOnce = 20

// matchMoves counts what a decision on a match moved: the events made public,
// the ones sent back to the queue, and the sources that go by it.
type matchMoves struct {
	Published, Held, Sources int
}

// meta is the audit metadata of the moves (none: nil).
func (m matchMoves) meta() map[string]any {
	if m == (matchMoves{}) {
		return nil
	}
	return map[string]any{"events_published": m.Published, "events_held": m.Held, "child_sources": m.Sources}
}

// moveMatch gives the match of a source, which was before's and is after's
// (after is written in the same transaction), to the sources that go by it, and
// re-judges the events of those whose match moved. a unpublishes the posters of
// the events held back.
func (s *service) moveMatch(ctx context.Context, a authz.Actor, before, after Source) (matchMoves, error) {
	var moves matchMoves
	if after.ClubOrgID == nil {
		return moves, nil
	}
	line, err := s.d.Store.LockDescendants(ctx, after.ID)
	if err != nil {
		return moves, err
	}
	family := matchFamily(after, line)
	var changed, moved []uuid.UUID
	if before.ClubVerified != after.ClubVerified {
		moved = append(moved, after.ID)
	}
	for _, src := range family {
		if src.ID == after.ID || src.ClubVerified == after.ClubVerified && src.ClubMatchRefused == after.ClubMatchRefused {
			continue
		}
		changed = append(changed, src.ID)
		if src.ClubVerified != after.ClubVerified {
			moved = append(moved, src.ID)
		}
	}
	moves.Sources = len(changed)
	if err := s.d.Store.SetClubMatch(ctx, changed, after.ClubVerified, after.ClubMatchRefused); err != nil {
		return moves, err
	}
	switch {
	case len(moved) == 0:
	case after.ClubVerified:
		moves.Published, err = s.releaseMatched(ctx, *after.ClubOrgID, family, moved)
	default:
		moves.Held, err = s.holdUnmatched(ctx, a, *after.ClubOrgID, moved)
	}
	return moves, err
}

// matchFamily is src with the sources of line (its descendants) that go by its
// match: down to one whose own match an admin decided on, which is left out
// with the ones it named.
func matchFamily(src Source, line []Source) map[uuid.UUID]Source {
	named := map[uuid.UUID][]Source{}
	for _, c := range line {
		if c.ParentID != nil && !c.ClubMatchDecided && deref(c.ClubOrgID) == deref(src.ClubOrgID) {
			named[*c.ParentID] = append(named[*c.ParentID], c)
		}
	}
	family := map[uuid.UUID]Source{src.ID: src}
	for next := []uuid.UUID{src.ID}; len(next) > 0; next = next[1:] {
		for _, c := range named[next[0]] {
			family[c.ID] = c
			next = append(next, c.ID)
		}
	}
	return family
}

// settleMatch judges what a run left that had read the source as read, when
// its match moved meanwhile: the events it stored and the sources it named.
// cur is the source now, locked by the run's finish.
func (s *service) settleMatch(ctx context.Context, read, cur Source) error {
	if read.ClubVerified == cur.ClubVerified && read.ClubMatchRefused == cur.ClubMatchRefused {
		return nil
	}
	a := authz.SystemActor(jobOf(cur))
	moves, err := s.moveMatch(ctx, a, read, cur)
	if err != nil || moves == (matchMoves{}) {
		return err
	}
	meta := moves.meta()
	meta["club_verified_before"], meta["club_verified"] = read.ClubVerified, cur.ClubVerified
	return s.auditSource(ctx, a, authz.IngestSourceUpdate, cur, meta)
}

// releaseMatched publishes the events of the sources ids of a club that waited
// for their match alone; it returns how many. family holds the sources with the
// ones that named them.
func (s *service) releaseMatched(ctx context.Context, clubID uuid.UUID, family map[uuid.UUID]Source, ids []uuid.UUID) (int, error) {
	if claimed, err := s.claimedClub(ctx, clubID); err != nil || claimed {
		return 0, err
	}
	club, err := s.clubReasons(ctx, clubID, true)
	if err != nil {
		return 0, err
	}
	// Asked only of a source with events that wait.
	silent := map[uuid.UUID]bool{}
	n, posters := 0, 0
	err = s.eachMatchEvent(ctx, clubID, ids, StatusPendingReview, func(e ImportedEvent) error {
		if !slices.Contains(e.ReviewReasons, string(ReviewUnverifiedClub)) {
			return nil
		}
		quiet, known := silent[*e.SourceID]
		if !known {
			var err error
			if quiet, err = s.publishesNothing(ctx, family, *e.SourceID); err != nil {
				return err
			}
			silent[*e.SourceID] = quiet
		}
		if quiet {
			return nil
		}
		e.ReviewReasons = withClubReasons(e.ReviewReasons, club)
		if len(e.ReviewReasons) == 0 {
			e.Status, e.HiddenReason = StatusImported, nil
			if n++; e.ImageFileID != nil && posters < postersAtOnce {
				posters++
				s.publishPoster(ctx, e)
			}
		}
		return s.d.Store.UpdateEvent(ctx, e)
	})
	return n, err
}

// publishesNothing reports whether a confirmed match makes nothing public of a
// source: its account opted out, or its site no longer reads as the club's, or
// that is so of a source of family that named it.
func (s *service) publishesNothing(ctx context.Context, family map[uuid.UUID]Source, id uuid.UUID) (bool, error) {
	for src, ok := family[id]; ok; src, ok = family[deref(src.ParentID)] {
		if why := deref(src.PausedReason); why == PausedOptOut || why == PausedContentMismatch {
			return true, nil
		}
	}
	return s.sourceOptedOut(ctx, family[id])
}

// claimedClub reports whether the club's own people run its profile.
func (s *service) claimedClub(ctx context.Context, id uuid.UUID) (bool, error) {
	c, err := s.d.Directory.GetClub(ctx, id)
	return c.ClaimStatus == directory.ClaimClaimed, err
}

// holdUnmatched sends the public events of the sources ids of a club back to
// the review queue (their match was withdrawn); it returns how many.
func (s *service) holdUnmatched(ctx context.Context, a authz.Actor, clubID uuid.UUID, ids []uuid.UUID) (int, error) {
	club, err := s.clubReasons(ctx, clubID, false)
	if err != nil {
		return 0, err
	}
	n := 0
	err = s.eachMatchEvent(ctx, clubID, ids, StatusImported, func(e ImportedEvent) error {
		if slices.Contains(e.ReviewReasons, string(ReviewUnverifiedClub)) {
			return nil // an admin approved it knowing that nobody vouched for the match
		}
		e.Status, e.HiddenReason, e.ReviewReasons = StatusPendingReview, nil, withClubReasons(nil, club)
		if err := s.d.Store.UpdateEvent(ctx, e); err != nil {
			return err
		}
		n++
		return s.unpublishPoster(ctx, a, e)
	})
	return n, err
}

// withClubReasons returns reasons without the club's, with club (the club's
// reasons now), in ReviewReasons order.
func withClubReasons(reasons []string, club []ReviewReason) []string {
	out := slices.DeleteFunc(slices.Clone(reasons), func(r string) bool {
		return slices.Contains(clubReasons, ReviewReason(r))
	})
	for _, r := range club {
		out = append(out, string(r))
	}
	return sortedReasons(out)
}

// eachMatchEvent calls fn with each event in status st that the sources ids
// read for themselves for their club, by ID, locked and read again (a run may
// have changed it since the list).
func (s *service) eachMatchEvent(ctx context.Context, clubID uuid.UUID, ids []uuid.UUID, st Status, fn func(ImportedEvent) error) error {
	f := EventFilter{Statuses: []Status{st}, SourceIDs: ids, ClubOrgID: &clubID}
	var after *uuid.UUID
	for {
		rows, err := s.d.Store.ListEventsByID(ctx, f, after, purgeBatch)
		if err != nil {
			return err
		}
		for _, row := range rows {
			e, err := s.d.Store.LockEvent(ctx, row.ID)
			if errors.Is(err, errNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if e.Status != st || e.OwnerKey != nil || e.SourceID == nil || !slices.Contains(ids, *e.SourceID) ||
				e.ClubOrgID == nil || *e.ClubOrgID != clubID {
				continue
			}
			if err := fn(e); err != nil {
				return err
			}
		}
		if len(rows) < purgeBatch {
			return nil
		}
		after = &rows[len(rows)-1].ID
	}
}
