package stats

import (
	"context"
	"uuid"

	"koro/internal/authz"
	"koro/internal/events"
)

// ClubTrend implements Service (getClubRegistrationTrend; BE-293): the
// places of the club's next event day by day, next to its previous event
// (events.RegistrationTrend). The club sees each of these registrations
// one by one, so the counts are exact, as in getClubStats. Platform staff
// never reach the registrations of an event of a sensitive category (03
// Y2): for a caller who is no member of the club such events are passed
// over (a sensitive club's trend is 404 for them already).
func (s *service) ClubTrend(ctx context.Context, a authz.Actor, orgID uuid.UUID) (ClubTrend, error) {
	o, err := s.clubOf(ctx, a, orgID)
	if err != nil {
		return ClubTrend{}, err
	}
	t, err := s.d.Events.RegistrationTrend(ctx, o.ID, a.MemberOf(o.ID))
	if err != nil {
		return ClubTrend{}, err
	}
	return ClubTrend{Next: eventTrend(t.Next), Previous: eventTrend(t.Previous)}, nil
}

func eventTrend(t *events.EventTrend) *EventTrendDTO {
	if t == nil {
		return nil
	}
	out := &EventTrendDTO{EventID: t.EventID.String(), Title: t.Title, StartsAt: t.StartsAt, Days: make([]TrendDayDTO, len(t.Points))}
	for i, p := range t.Points {
		out.Days[i] = TrendDayDTO{Date: p.Day.String(), DaysLeft: p.DaysLeft, Registered: p.Registered}
	}
	return out
}
