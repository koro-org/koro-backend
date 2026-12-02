package ingest

import (
	"context"
	"fmt"
	"uuid"
)

// CountUpcomingEvents counts what listImportedEvents shows over every page
// without a date range: the public events that have not ended by now, of
// universityID when it is non-nil (BE-232: the public summary). It is a
// system read without authorisation: the caller authorises its own read
// (stats.public_summary.read); the events are public (P) anyway.
func (s *service) CountUpcomingEvents(ctx context.Context, universityID *uuid.UUID) (int, error) {
	f := publicEvents(universityID)
	now := s.now()
	f.EndsAfter = &now
	n, err := s.d.Store.CountEvents(ctx, f)
	if err != nil {
		return 0, fmt.Errorf("ingest: count upcoming events: %w", err)
	}
	return n, nil
}
