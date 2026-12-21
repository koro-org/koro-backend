package events

import (
	"context"
	"fmt"
	"time"
	"uuid"

	"koro/internal/platform/civil"
)

// The registration trend of a club's panel (BE-293): how the places of the
// club's next event filled up day by day, next to its previous event. It
// is part of Statistics: events and counts only, never a registrant.

// Bounds of the trend.
const (
	// TrendMaxDays bounds both the lookahead for the next event and the
	// days of a trend: the last TrendMaxDays days before the event.
	TrendMaxDays = 366
	// TrendMinRegistered is the fewest places kept that make a held event
	// worth comparing with.
	TrendMinRegistered = 10
)

// RegistrationTrend is the trend of an org's next event that takes
// registrations and of the event it is compared with.
type RegistrationTrend struct {
	Next     *EventTrend // nil: no upcoming event takes registrations
	Previous *EventTrend // nil: nothing to compare with, or no Next
}

// EventTrend is the places held at the end of each Istanbul day, from the
// day of the first registration (none was held before it) to today for an
// upcoming event (its last point is "by now") and to the start for a held
// one. No day is left out in between.
type EventTrend struct {
	TrendEvent
	Points []TrendPoint // oldest first, never empty
}

// TrendPoint is one day of a trend.
type TrendPoint struct {
	Day        civil.Date
	DaysLeft   int // Istanbul days from Day to the day the event starts
	Registered int
}

// TrendEvent is an event of a trend.
type TrendEvent struct {
	EventID  uuid.UUID
	Title    string
	StartsAt time.Time
}

// DayChange is the net change of an event's places held on one Istanbul day.
type DayChange struct {
	Day    civil.Date
	Change int
}

// TrendFilter picks an event of a trend: it starts in [From, To), takes
// registrations and, unless Sensitive, is not of a sensitive category.
type TrendFilter struct {
	From, To  time.Time
	Sensitive bool
}

// TrendStore is the persistence of the registration trend, part of Store.
// Every read is keyed by the org of the caller's path.
type TrendStore interface {
	// NextTrendEvent returns the published event of f that starts first.
	NextTrendEvent(ctx context.Context, orgID uuid.UUID, f TrendFilter) (TrendEvent, bool, error)
	// LastTrendEvent returns the event of f that starts last among those
	// published or completed, over by endedBy and with at least minPlaces
	// places kept (confirmed, checked_in, no_show).
	LastTrendEvent(ctx context.Context, orgID uuid.UUID, f TrendFilter, endedBy time.Time, minPlaces int) (TrendEvent, bool, error)
	// RegistrationChanges returns, by day, the changes of the places held
	// up to and including the instant until: a place is held from
	// confirmed_at until cancelled_at.
	RegistrationChanges(ctx context.Context, orgID, eventID uuid.UUID, until time.Time) ([]DayChange, error)
}

// RegistrationTrend implements Statistics.
func (s *service) RegistrationTrend(ctx context.Context, orgID uuid.UUID, sensitive bool) (RegistrationTrend, error) {
	now := s.now()
	next, ok, err := s.d.Store.NextTrendEvent(ctx, orgID, TrendFilter{From: now, To: now.AddDate(0, 0, TrendMaxDays), Sensitive: sensitive})
	if err != nil {
		return RegistrationTrend{}, fmt.Errorf("events: next trend event: %w", err)
	}
	if !ok {
		return RegistrationTrend{}, nil
	}
	var out RegistrationTrend
	if out.Next, err = s.eventTrend(ctx, orgID, next, now); err != nil {
		return RegistrationTrend{}, err
	}
	prev, ok, err := s.d.Store.LastTrendEvent(ctx, orgID, TrendFilter{From: now.AddDate(-1, 0, 0), To: now, Sensitive: sensitive},
		now, TrendMinRegistered)
	if err != nil {
		return RegistrationTrend{}, fmt.Errorf("events: previous trend event: %w", err)
	}
	if ok {
		if out.Previous, err = s.eventTrend(ctx, orgID, prev, prev.StartsAt); err != nil {
			return RegistrationTrend{}, err
		}
	}
	return out, nil
}

// eventTrend is the trend of e up to the instant until.
func (s *service) eventTrend(ctx context.Context, orgID uuid.UUID, e TrendEvent, until time.Time) (*EventTrend, error) {
	changes, err := s.d.Store.RegistrationChanges(ctx, orgID, e.EventID, until)
	if err != nil {
		return nil, fmt.Errorf("events: registration changes: %w", err)
	}
	return &EventTrend{TrendEvent: e, Points: trendPoints(changes, civil.Today(e.StartsAt), civil.Today(until))}, nil
}

// trendPoints adds the changes (oldest first) up into one point per day
// from the first change, at most TrendMaxDays before the event, to last.
// Earlier changes are in the first point; without a change last is the
// only point.
func trendPoints(changes []DayChange, eventDay, last civil.Date) []TrendPoint {
	first := last
	if len(changes) > 0 && changes[0].Day.Before(first) {
		first = changes[0].Day
	}
	if floor := eventDay.AddDays(-TrendMaxDays); first.Before(floor) && !last.Before(floor) {
		first = floor
	}
	var out []TrendPoint
	held, i := 0, 0
	for d := first; !d.After(last); d = d.AddDays(1) {
		for ; i < len(changes) && !changes[i].Day.After(d); i++ {
			held += changes[i].Change
		}
		out = append(out, TrendPoint{Day: d, DaysLeft: daysBetween(d, eventDay), Registered: held})
	}
	return out
}

// daysBetween is the number of calendar days from a to b.
func daysBetween(a, b civil.Date) int {
	return int(b.In(time.UTC).Sub(a.In(time.UTC)) / (24 * time.Hour))
}
