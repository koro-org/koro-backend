package events

import (
	"context"
	"fmt"
	"slices"
	"time"
	"uuid"
)

// Statistics is the event read of the panels (stats, BE-163; SR §8):
// events and counts only, never a registrant. It is a system read without
// authorisation: the caller authorises its own read (stats.platform.read,
// stats.club.read, stats.university.read).
type Statistics interface {
	// EventStats returns the platform's event figures: what is upcoming
	// now and what took place or was cancelled among the events that
	// start in [from, to). Sensitive events, those of a sensitive category
	// and those of a sensitive club, are left out of the figures of the
	// range (their participation is special category data, KVKK md. 6).
	EventStats(ctx context.Context, from, to time.Time) (EventStats, error)
	// OrgEventFigures returns the events of orgIDs that start in
	// [from, to) and left the draft state, with their participation
	// figures, latest start first, at most MaxOrgEventFigures of them.
	// Events of a sensitive category are among them (and count towards the
	// bound) only with sensitive, as in RegistrationTrend.
	OrgEventFigures(ctx context.Context, orgIDs []uuid.UUID, from, to time.Time, sensitive bool) ([]EventFigures, error)
	// OrgEventTotals returns, per org of orgIDs with at least one, the
	// published or completed events that start in [from, to) and are not
	// of a sensitive category (their participation is special category
	// data, KVKK md. 6), and the places kept by those that started by now.
	OrgEventTotals(ctx context.Context, orgIDs []uuid.UUID, from, to time.Time) (map[uuid.UUID]EventTotals, error)
	// PublicUpcoming counts what an anonymous listEvents shows without a
	// date range: published public events that have not ended, of orgIDs
	// when it is non-nil (an empty, non-nil slice counts nothing; BE-232).
	PublicUpcoming(ctx context.Context, orgIDs []uuid.UUID) (int, error)
	// ActiveOrgs returns the orgs that held at least one event starting in
	// [from, to) (published or completed, started by now), events of a
	// sensitive category left out as in OrgEventTotals (BE-293).
	ActiveOrgs(ctx context.Context, from, to time.Time) ([]uuid.UUID, error)
	// RegistrationTrend returns how the places of orgID's next event that
	// takes registrations filled up, next to its previous one (trend.go;
	// BE-293): the latest event over by now, not cancelled, that took
	// registrations, started in the last 12 months and kept at least
	// TrendMinRegistered places. Events of a sensitive category count only
	// with sensitive (their participation is special category data, KVKK
	// md. 6: the org's own members only, 03 Y2).
	RegistrationTrend(ctx context.Context, orgID uuid.UUID, sensitive bool) (RegistrationTrend, error)
}

// EventTotals are one org's events of a range (OrgEventTotals).
type EventTotals struct {
	Events     int
	Registered int // places kept (confirmed, checked_in, no_show) in the events that started
}

// MaxOrgEventFigures bounds OrgEventFigures (a club's or a university's
// year of events fits many times over).
const MaxOrgEventFigures = 500

// EventStats are the event figures of the platform panel. Held counts the
// published or completed events that start in the range and have started
// by the time of the read; Registered (registrations that kept their
// place: confirmed, checked_in, no_show) and CheckedIn are theirs;
// Attendance covers those of them that use check-in. Sensitive events (of a
// sensitive category or club) count in Upcoming only: a number of events,
// not of people.
type EventStats struct {
	Upcoming   int // published events that start after now, sensitive or not
	Held       int
	Cancelled  int // cancelled events that were to start in the range
	Registered int
	CheckedIn  int
	Attendance Attendance
}

// Attendance is what an attendance rate is made of, CheckedIn over
// Registered: the places kept and the check-ins of the events held by now
// that use check-in (checkin_enabled). Nobody can be checked in at another
// event, so its registrations say nothing about who came and are left out
// (BE-291). kvkk's event_attendance_rate is the same rule in SQL
// (koro_metrics_period, migration 000225) over the same events as
// EventStats, sensitive ones left out, and also over one of its period that
// is still to start; TestStats_AttendanceIsTheProductMetric compares the two.
type Attendance struct {
	Registered int
	CheckedIn  int
}

// Add returns the sum of a and b.
func (a Attendance) Add(b Attendance) Attendance {
	return Attendance{Registered: a.Registered + b.Registered, CheckedIn: a.CheckedIn + b.CheckedIn}
}

// EventFigures are one event of an org panel. Registered counts the
// registrations that kept their place (confirmed, checked_in, no_show),
// CheckedIn and NoShow theirs.
type EventFigures struct {
	EventID        uuid.UUID
	OrgID          uuid.UUID
	Title          string
	Status         Status
	StartsAt       time.Time
	EndsAt         time.Time
	Sensitive      bool // is_sensitive_category (special category data, KVKK md. 6)
	CheckinEnabled bool
	Registered     int
	CheckedIn      int
	NoShow         int
}

// Held reports whether the event was held by now: published or completed,
// and started.
func (f EventFigures) Held(now time.Time) bool { return heldBy(f.Status, f.StartsAt, now) }

// Attendance returns the event's part of an attendance rate: none unless
// it was held by now and uses check-in.
func (f EventFigures) Attendance(now time.Time) Attendance {
	if !f.CheckinEnabled || !f.Held(now) {
		return Attendance{}
	}
	return Attendance{Registered: f.Registered, CheckedIn: f.CheckedIn}
}

// heldBy is the rule behind EventFigures.Held and EventStats.Held.
func heldBy(st Status, startsAt, now time.Time) bool {
	return (st == StatusPublished || st == StatusCompleted) && !startsAt.After(now)
}

// StatsStore is the persistence of Statistics, part of Store.
//
// cross-org (Organisers, EventStats, ActiveOrgs): platform-wide counts and org IDs; OrgEventFigures is keyed
// by the org IDs the caller resolved for its own panel. No registrant
// leaves.
type StatsStore interface {
	// Organisers returns the orgs with an event, drafts aside, that starts
	// in [from, to), by ID.
	Organisers(ctx context.Context, from, to time.Time) ([]uuid.UUID, error)
	// EventStats returns the event figures at now: upcoming of every org,
	// the figures of the range of the events of orgIDs that are not of a
	// sensitive category.
	EventStats(ctx context.Context, orgIDs []uuid.UUID, from, to, now time.Time) (EventStats, error)
	// OrgEventFigures returns up to limit events of orgIDs, latest start
	// first; those of a sensitive category only with sensitive.
	OrgEventFigures(ctx context.Context, orgIDs []uuid.UUID, from, to time.Time, sensitive bool, limit int) ([]EventFigures, error)
	// OrgEventTotals returns the totals of orgIDs at now.
	OrgEventTotals(ctx context.Context, orgIDs []uuid.UUID, from, to, now time.Time) (map[uuid.UUID]EventTotals, error)
	// ActiveOrgs returns the orgs with a held event at now, by ID.
	ActiveOrgs(ctx context.Context, from, to, now time.Time) ([]uuid.UUID, error)
}

var _ Statistics = (*service)(nil)

// EventStats implements Statistics. Only directory knows which organisers
// are sensitive clubs, so the store is given the others: an organiser that
// turns up meanwhile is not counted rather than counted unchecked.
func (s *service) EventStats(ctx context.Context, from, to time.Time) (EventStats, error) {
	orgIDs, err := s.d.Store.Organisers(ctx, from, to)
	if err != nil {
		return EventStats{}, fmt.Errorf("events: organisers: %w", err)
	}
	sensitive, err := s.sensitiveOrgs(ctx, orgIDs)
	if err != nil {
		return EventStats{}, fmt.Errorf("events: sensitive organisers: %w", err)
	}
	open := slices.DeleteFunc(orgIDs, func(id uuid.UUID) bool { return sensitive[id] })
	st, err := s.d.Store.EventStats(ctx, open, from, to, s.now())
	if err != nil {
		return EventStats{}, fmt.Errorf("events: event stats: %w", err)
	}
	return st, nil
}

// OrgEventFigures implements Statistics.
func (s *service) OrgEventFigures(ctx context.Context, orgIDs []uuid.UUID, from, to time.Time, sensitive bool) ([]EventFigures, error) {
	if len(orgIDs) == 0 {
		return []EventFigures{}, nil
	}
	out, err := s.d.Store.OrgEventFigures(ctx, orgIDs, from, to, sensitive, MaxOrgEventFigures)
	if err != nil {
		return nil, fmt.Errorf("events: org event figures: %w", err)
	}
	return out, nil
}

// OrgEventTotals implements Statistics.
func (s *service) OrgEventTotals(ctx context.Context, orgIDs []uuid.UUID, from, to time.Time) (map[uuid.UUID]EventTotals, error) {
	if len(orgIDs) == 0 {
		return map[uuid.UUID]EventTotals{}, nil
	}
	out, err := s.d.Store.OrgEventTotals(ctx, orgIDs, from, to, s.now())
	if err != nil {
		return nil, fmt.Errorf("events: org event totals: %w", err)
	}
	return out, nil
}

// ActiveOrgs implements Statistics.
func (s *service) ActiveOrgs(ctx context.Context, from, to time.Time) ([]uuid.UUID, error) {
	out, err := s.d.Store.ActiveOrgs(ctx, from, to, s.now())
	if err != nil {
		return nil, fmt.Errorf("events: active orgs: %w", err)
	}
	return out, nil
}

// PublicUpcoming implements Statistics: ListEvents' filter for an
// anonymous viewer (Viewer{}) and its default range (not ended by now).
func (s *service) PublicUpcoming(ctx context.Context, orgIDs []uuid.UUID) (int, error) {
	now := s.now()
	n, err := s.d.Store.CountEvents(ctx, ListFilter{OrgIDs: orgIDs, EndsAfter: &now})
	if err != nil {
		return 0, fmt.Errorf("events: public upcoming: %w", err)
	}
	return n, nil
}
