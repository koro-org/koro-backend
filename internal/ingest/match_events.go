package ingest

import (
	"context"
	"errors"
	"slices"
	"uuid"

	"koro/internal/authz"
	"koro/internal/directory"
)

// The events a club source's match decides (BE-270; BE-223 the match queue,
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
// Only the events the source read for itself: not one a shared post of
// another account gave (owner_key: its owner decides, shared_club.go), nor one
// under another club. The source is locked by the caller; events are locked
// after it, as lockToPublish does. A run that was under way when the match
// moved stored its events by the match it had read: its finish judges them by
// the one that holds now (settleMatch). How many moved goes to the caller's
// audit record of the source.

// postersAtOnce is how many posters of released events get their public copy
// right after the commit (an object copy each, while the admin waits); the
// others get it from files.publish_public, within ten minutes.
const postersAtOnce = 20

// matchMoves counts what re-judging a match did.
type matchMoves struct {
	Published, Held int
}

// meta is the audit metadata of the moves (none: nil).
func (m matchMoves) meta() map[string]any {
	if m == (matchMoves{}) {
		return nil
	}
	return map[string]any{"events_published": m.Published, "events_held": m.Held}
}

// rejudgeMatch re-judges the events of a source whose match moved from
// before to after (after is written in the same transaction). a unpublishes
// the posters of the events held back.
func (s *service) rejudgeMatch(ctx context.Context, a authz.Actor, before, after Source) (matchMoves, error) {
	switch {
	case after.ClubOrgID == nil:
		return matchMoves{}, nil
	case after.ClubVerified && !before.ClubVerified:
		n, err := s.releaseMatched(ctx, after)
		return matchMoves{Published: n}, err
	case before.ClubVerified && !after.ClubVerified:
		n, err := s.holdUnmatched(ctx, a, after)
		return matchMoves{Held: n}, err
	}
	return matchMoves{}, nil
}

// settleMatch judges the events of a run that had read the source as read,
// when its match moved meanwhile: cur is the source now, locked by the run's
// finish.
func (s *service) settleMatch(ctx context.Context, read, cur Source) error {
	if read.ClubVerified == cur.ClubVerified {
		return nil
	}
	a := authz.SystemActor(jobOf(cur))
	moves, err := s.rejudgeMatch(ctx, a, read, cur)
	if err != nil || moves == (matchMoves{}) {
		return err
	}
	meta := moves.meta()
	meta["club_verified_before"], meta["club_verified"] = read.ClubVerified, cur.ClubVerified
	return s.auditSource(ctx, a, authz.IngestSourceUpdate, cur, meta)
}

// releaseMatched publishes the events of src that waited for its match
// alone; it returns how many.
func (s *service) releaseMatched(ctx context.Context, src Source) (int, error) {
	if why := deref(src.PausedReason); why == PausedOptOut || why == PausedContentMismatch {
		return 0, nil
	}
	if out, err := s.sourceOptedOut(ctx, src); err != nil || out {
		return 0, err
	}
	if claimed, err := s.claimedClub(ctx, *src.ClubOrgID); err != nil || claimed {
		return 0, err
	}
	club, err := s.clubReasons(ctx, *src.ClubOrgID, true)
	if err != nil {
		return 0, err
	}
	n, posters := 0, 0
	err = s.eachMatchEvent(ctx, src, StatusPendingReview, func(e ImportedEvent) error {
		if !slices.Contains(e.ReviewReasons, string(ReviewUnverifiedClub)) {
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

// claimedClub reports whether the club's own people run its profile.
func (s *service) claimedClub(ctx context.Context, id uuid.UUID) (bool, error) {
	c, err := s.d.Directory.GetClub(ctx, id)
	return c.ClaimStatus == directory.ClaimClaimed, err
}

// holdUnmatched sends the public events of src back to the review queue
// (its match was withdrawn); it returns how many.
func (s *service) holdUnmatched(ctx context.Context, a authz.Actor, src Source) (int, error) {
	club, err := s.clubReasons(ctx, *src.ClubOrgID, false)
	if err != nil {
		return 0, err
	}
	n := 0
	err = s.eachMatchEvent(ctx, src, StatusImported, func(e ImportedEvent) error {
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

// eachMatchEvent calls fn with each event of src's own of its club in status
// st, locked and read again (a run may have changed it since the list).
func (s *service) eachMatchEvent(ctx context.Context, src Source, st Status, fn func(ImportedEvent) error) error {
	f := EventFilter{Statuses: []Status{st}, SourceID: &src.ID, ClubOrgID: src.ClubOrgID}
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
			if e.Status != st || e.OwnerKey != nil || e.SourceID == nil || *e.SourceID != src.ID ||
				e.ClubOrgID == nil || *e.ClubOrgID != *src.ClubOrgID {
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
