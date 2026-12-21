package events

import (
	"cmp"
	"context"
	"slices"
	"time"
	"uuid"

	"koro/internal/platform/civil"
)

// NextTrendEvent implements TrendStore.
func (s *MemStore) NextTrendEvent(_ context.Context, orgID uuid.UUID, f TrendFilter) (TrendEvent, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	evs := s.trendEvents(orgID, f, func(e Event) bool { return e.Status == StatusPublished })
	if len(evs) == 0 {
		return TrendEvent{}, false, nil
	}
	return evs[0], true, nil
}

// LastTrendEvent implements TrendStore.
func (s *MemStore) LastTrendEvent(_ context.Context, orgID uuid.UUID, f TrendFilter, endedBy time.Time, minPlaces int) (TrendEvent, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	places := map[uuid.UUID]int{}
	for _, r := range s.regs {
		if r.OrgID == orgID && heldPlace(r.Status) {
			places[r.EventID]++
		}
	}
	evs := s.trendEvents(orgID, f, func(e Event) bool {
		return (e.Status == StatusPublished || e.Status == StatusCompleted) && !e.EndsAt.After(endedBy) && places[e.ID] >= minPlaces
	})
	if len(evs) == 0 {
		return TrendEvent{}, false, nil
	}
	return evs[len(evs)-1], true, nil
}

// trendEvents are the events of f that pass keep, by start (s.mu held).
func (s *MemStore) trendEvents(orgID uuid.UUID, f TrendFilter, keep func(Event) bool) []TrendEvent {
	var out []TrendEvent
	for _, e := range s.events {
		if e.OrgID == orgID && !e.StartsAt.Before(f.From) && e.StartsAt.Before(f.To) && e.RequiresRegistration &&
			(f.Sensitive || !e.IsSensitiveCategory) && keep(e) {
			out = append(out, TrendEvent{EventID: e.ID, Title: e.Title, StartsAt: e.StartsAt})
		}
	}
	slices.SortFunc(out, func(a, b TrendEvent) int {
		return cmp.Or(a.StartsAt.Compare(b.StartsAt), a.EventID.Compare(b.EventID))
	})
	return out
}

// RegistrationChanges implements TrendStore.
func (s *MemStore) RegistrationChanges(_ context.Context, orgID, eventID uuid.UUID, until time.Time) ([]DayChange, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	byDay := map[civil.Date]int{}
	for _, r := range s.regs {
		if r.EventID != eventID || r.OrgID != orgID || r.ConfirmedAt == nil || r.ConfirmedAt.After(until) {
			continue
		}
		byDay[civil.Today(*r.ConfirmedAt)]++
		if r.CancelledAt != nil && !r.CancelledAt.After(until) {
			byDay[civil.Today(*r.CancelledAt)]--
		}
	}
	out := make([]DayChange, 0, len(byDay))
	for d, n := range byDay {
		out = append(out, DayChange{Day: d, Change: n})
	}
	slices.SortFunc(out, func(a, b DayChange) int { return a.Day.Compare(b.Day) })
	return out, nil
}
