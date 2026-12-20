package catalog

import (
	"context"
	"fmt"
	"time"
	"uuid"
)

// Statistics is the approval queue read of a university's panel (stats,
// BE-163; SR §8 "bekleyen talepler"): a count only. It is a system read
// without authorisation: the caller authorises its own read
// (stats.university.read) and resolves the university's clubs itself.
type Statistics interface {
	// PendingUniversityDecisions counts the offerings of sellerOrgIDs that
	// wait for a university decision (T-21: pending_approval,
	// requires_university_approval, university_approval_status pending).
	PendingUniversityDecisions(ctx context.Context, sellerOrgIDs []uuid.UUID) (int, error)
	// EventsWithOpenOfferings reports, among eventIDs, the events with an
	// offering browseOfferings lists now (active, its sale not ended): the
	// company calendar's mark (pipeline, BE-287).
	EventsWithOpenOfferings(ctx context.Context, eventIDs []uuid.UUID) (map[uuid.UUID]bool, error)
}

// StatsStore is the persistence of Statistics, part of Store.
type StatsStore interface {
	// CountUniversityQueue counts UniversityQueue's offerings of sellerOrgIDs.
	CountUniversityQueue(ctx context.Context, sellerOrgIDs []uuid.UUID) (int, error)
	// OpenOfferingEvents returns, among eventIDs, the events with an
	// offering on sale at now (BrowseOfferings' rule).
	OpenOfferingEvents(ctx context.Context, eventIDs []uuid.UUID, now time.Time) ([]uuid.UUID, error)
}

var _ Statistics = (*service)(nil)

// PendingUniversityDecisions implements Statistics.
func (s *service) PendingUniversityDecisions(ctx context.Context, sellerOrgIDs []uuid.UUID) (int, error) {
	if len(sellerOrgIDs) == 0 {
		return 0, nil
	}
	n, err := s.d.Store.CountUniversityQueue(ctx, sellerOrgIDs)
	if err != nil {
		return 0, fmt.Errorf("catalog: pending university decisions: %w", err)
	}
	return n, nil
}

// EventsWithOpenOfferings implements Statistics.
func (s *service) EventsWithOpenOfferings(ctx context.Context, eventIDs []uuid.UUID) (map[uuid.UUID]bool, error) {
	out := map[uuid.UUID]bool{}
	if len(eventIDs) == 0 {
		return out, nil
	}
	ids, err := s.d.Store.OpenOfferingEvents(ctx, eventIDs, s.now())
	if err != nil {
		return nil, fmt.Errorf("catalog: events with open offerings: %w", err)
	}
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}
