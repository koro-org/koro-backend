package ingest

import (
	"context"
	"errors"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/platform/page"
	"koro/internal/platform/problem"
)

// The platform admin's side of the review queue (Q-82, BE-233; WEB-101's
// Onay kuyruğu): the queue itself (adminListImportedEvents with status
// pending_review alone: the events that have not ended, oldest first), and
// the two decisions, each audited with the decision, the event's review
// reasons and the reject reason (ingest.imported_event.moderate, like the
// status operation: who, when and why are the audit record's).

// isReviewQueue reports whether f lists the review queue: the status
// pending_review alone.
func isReviewQueue(f EventFilter) bool {
	return len(f.Statuses) == 1 && f.Statuses[0] == StatusPendingReview
}

// reviewQueue reads one page of the review queue (q.After: the ID only).
func (s *service) reviewQueue(ctx context.Context, q AdminEventQuery) (EventPage, error) {
	f := q.Filter
	now := s.now()
	f.EndsAfter = &now
	var after *uuid.UUID
	if q.After != nil {
		after = &q.After.ID
	}
	limit := page.ClampLimit(q.Limit)
	rows, err := s.d.Store.ListEventsByID(ctx, f, after, limit+1)
	if err != nil {
		return EventPage{}, err
	}
	rows, more := page.Cut(rows, limit)
	views, err := s.views(ctx, rows, true)
	if err != nil {
		return EventPage{}, err
	}
	s.withGaps(views)
	out := EventPage{Items: views}
	if more {
		out.Next = &EventAfter{ID: rows[len(rows)-1].ID}
	}
	return out, nil
}

// withGaps adds the evidence gaps of the admin surface.
func (s *service) withGaps(views []EventView) {
	for i := range views {
		views[i].EvidenceGaps = evidenceGaps(views[i].Event, s.loc)
	}
}

// adminView is one event as the admin surface shows it.
func (s *service) adminView(ctx context.Context, e ImportedEvent) (EventView, error) {
	v, err := s.views(ctx, []ImportedEvent{e}, true)
	if err != nil {
		return EventView{}, err
	}
	s.withGaps(v)
	return v[0], nil
}

// AdminApproveImportedEvent implements Service: an event of the review
// queue, or one a platform admin rejected from it, becomes public
// (imported). Any other state is 409: an imported event is public already,
// a hidden one is restored with the status operation, a club's own
// decision (promoted, rejected without a reject reason) stands. An event of an
// account that opted out is 422 (BE-253, optouts.go).
func (s *service) AdminApproveImportedEvent(ctx context.Context, a authz.Actor, id uuid.UUID) (EventView, error) {
	return s.decide(ctx, a, id, StatusImported, nil)
}

// AdminRejectImportedEvent implements Service: an event of the review
// queue is rejected with a ready-made reason (422 for another): never
// public, and a later sighting keeps it rejected. Any other state is 409.
func (s *service) AdminRejectImportedEvent(ctx context.Context, a authz.Actor, id uuid.UUID, reason RejectReason) (EventView, error) {
	return s.decide(ctx, a, id, StatusRejected, &reason)
}

// decide writes a decision on an event of the queue.
func (s *service) decide(ctx context.Context, a authz.Actor, id uuid.UUID, to Status, reject *RejectReason) (EventView, error) {
	if err := authz.Can(ctx, a, authz.IngestImportedEventModerate, adminSurface); err != nil {
		return EventView{}, err
	}
	if reject != nil && !reject.Valid() {
		return EventView{}, problem.Field("body.reason", "unknown reason")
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
		if !decidable(e, to) {
			return ErrInvalidState
		}
		if to == StatusImported && optedOut {
			return ErrAccountOptedOut
		}
		if err := s.d.Store.SetReviewDecision(ctx, id, to, reject); err != nil {
			return err
		}
		// BE-239: the poster is public only while the event is.
		if to == StatusImported {
			s.publishPoster(ctx, e)
		} else if err := s.unpublishPoster(ctx, a, e); err != nil {
			return err
		}
		from := e.Status
		e.Status, e.RejectReason, e.HiddenReason, e.PromotedEventID = to, reject, nil, nil
		out = e
		decision := "approve"
		ev := audit.Event{
			Action: string(authz.IngestImportedEventModerate), Outcome: audit.Success, ResourceType: resourceImportedEvent,
			ResourceID: &id, OrgID: e.ClubOrgID,
		}
		if reject != nil {
			decision, ev.Reason = "reject", string(*reject)
		}
		ev.Metadata = map[string]any{"decision": decision, "from": string(from), "status": string(to),
			"review_reasons": []string(e.ReviewReasons)}
		return s.d.Audit.Log(ctx, ev.By(a))
	})
	if err != nil {
		return EventView{}, err
	}
	return s.adminView(ctx, out)
}

// decidable reports whether e may take the decision to: approval takes an
// event of the queue or one a platform admin rejected (a reject reason);
// rejection takes an event of the queue.
func decidable(e ImportedEvent, to Status) bool {
	switch to {
	case StatusImported:
		return e.Status == StatusPendingReview || e.Status == StatusRejected && e.RejectReason != nil
	case StatusRejected:
		return e.Status == StatusPendingReview
	}
	return false
}
