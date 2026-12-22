package events

import (
	"cmp"
	"context"
	"slices"
	"time"
	"uuid"
)

// Organisers implements StatsStore.
func (s *MemStore) Organisers(_ context.Context, from, to time.Time) ([]uuid.UUID, error) {
	return s.orgsOf(func(e Event) bool {
		return e.Status != StatusDraft && !e.StartsAt.Before(from) && e.StartsAt.Before(to)
	}), nil
}

// orgsOf returns the organisers of the events that match, by ID.
func (s *MemStore) orgsOf(match func(Event) bool) []uuid.UUID {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []uuid.UUID{}
	for _, e := range s.events {
		if match(e) && !slices.Contains(out, e.OrgID) {
			out = append(out, e.OrgID)
		}
	}
	slices.SortFunc(out, uuid.UUID.Compare)
	return out
}

// EventStats implements StatsStore.
func (s *MemStore) EventStats(_ context.Context, orgIDs []uuid.UUID, from, to, now time.Time) (EventStats, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var st EventStats
	held := map[uuid.UUID]bool{} // held event → uses check-in
	for _, e := range s.events {
		inRange := !e.StartsAt.Before(from) && e.StartsAt.Before(to)
		switch {
		case e.Status == StatusPublished && e.StartsAt.After(now):
			st.Upcoming++
		}
		switch {
		case e.IsSensitiveCategory, !slices.Contains(orgIDs, e.OrgID): // in none of the figures of the range
		case inRange && heldBy(e.Status, e.StartsAt, now):
			st.Held++
			held[e.ID] = e.CheckinEnabled
		case e.Status == StatusCancelled && inRange:
			st.Cancelled++
		}
	}
	for _, r := range s.regs {
		checkin, ok := held[r.EventID]
		if !ok {
			continue
		}
		var part Attendance
		if heldPlace(r.Status) {
			part.Registered++
		}
		if r.Status == RegCheckedIn {
			part.CheckedIn++
		}
		st.Registered += part.Registered
		st.CheckedIn += part.CheckedIn
		if checkin {
			st.Attendance = st.Attendance.Add(part)
		}
	}
	return st, nil
}

// OrgEventFigures implements StatsStore.
func (s *MemStore) OrgEventFigures(_ context.Context, orgIDs []uuid.UUID, from, to time.Time, sensitive bool, limit int) ([]EventFigures, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []EventFigures{}
	byID := map[uuid.UUID]int{}
	for _, e := range s.events {
		if !slices.Contains(orgIDs, e.OrgID) || e.Status == StatusDraft || e.StartsAt.Before(from) || !e.StartsAt.Before(to) ||
			(e.IsSensitiveCategory && !sensitive) {
			continue
		}
		byID[e.ID] = len(out)
		out = append(out, EventFigures{EventID: e.ID, OrgID: e.OrgID, Title: e.Title, Status: e.Status, StartsAt: e.StartsAt,
			EndsAt: e.EndsAt, Sensitive: e.IsSensitiveCategory, CheckinEnabled: e.CheckinEnabled})
	}
	for _, r := range s.regs {
		i, ok := byID[r.EventID]
		if !ok || r.OrgID != out[i].OrgID {
			continue
		}
		if heldPlace(r.Status) {
			out[i].Registered++
		}
		switch r.Status {
		case RegCheckedIn:
			out[i].CheckedIn++
		case RegNoShow:
			out[i].NoShow++
		}
	}
	slices.SortFunc(out, func(a, b EventFigures) int {
		return cmp.Or(b.StartsAt.Compare(a.StartsAt), cmp.Compare(b.EventID.String(), a.EventID.String()))
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// OrgEventTotals implements StatsStore.
func (s *MemStore) OrgEventTotals(_ context.Context, orgIDs []uuid.UUID, from, to, now time.Time) (map[uuid.UUID]EventTotals, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[uuid.UUID]EventTotals{}
	counted := map[uuid.UUID]bool{} // events that started: their places count
	for _, e := range s.events {
		if !slices.Contains(orgIDs, e.OrgID) || (e.Status != StatusPublished && e.Status != StatusCompleted) ||
			e.IsSensitiveCategory || e.StartsAt.Before(from) || !e.StartsAt.Before(to) {
			continue
		}
		t := out[e.OrgID]
		t.Events++
		out[e.OrgID] = t
		if !e.StartsAt.After(now) {
			counted[e.ID] = true
		}
	}
	for _, r := range s.regs {
		if counted[r.EventID] && heldPlace(r.Status) && s.events[r.EventID].OrgID == r.OrgID {
			t := out[r.OrgID]
			t.Registered++
			out[r.OrgID] = t
		}
	}
	return out, nil
}

// ActiveOrgs implements StatsStore.
func (s *MemStore) ActiveOrgs(_ context.Context, from, to, now time.Time) ([]uuid.UUID, error) {
	return s.orgsOf(func(e Event) bool {
		return heldBy(e.Status, e.StartsAt, now) && !e.IsSensitiveCategory && !e.StartsAt.Before(from) && e.StartsAt.Before(to)
	}), nil
}
