// Package stats is the panel summaries of SR §8 (BE-163; uyum denetimi
// #70, #72–#74): the platform admin's operational counts and the club,
// company and university panels' figures. It owns no table and writes
// nothing: every figure comes from the module that owns its rows through a
// small read port (ports.go) that the composition root fills with the
// modules' Statistics reads (orgs, identity, feed, events, orders,
// outreach, messaging, entitlements, students, directory, catalog) and
// the event summaries of events (a company's sponsored events, BE-189). The
// product KPIs of SR §6 are BE-164's (kvkk, analytics), not this module's.
//
// Rules the package enforces:
//
//   - Who (03 §5.23): the platform panel is platform_admin's (admin
//     surface: 403 for everyone else); an org panel is its own role's on
//     the org's surface (club_admin; recruiter and company_admin/owner;
//     university_rep and career_staff) plus platform_admin, members
//     without the role 403, everyone else 404. A sensitive club's panel is
//     its members' only (Y2: platform staff 404). The panel of another
//     org kind is 404 once the caller may read the org's panels at all.
//     The platform panel's KVKK request and student document queue
//     counters are gated again by the queue's own list action (BE-192):
//     a number is shown only to a role that may work the queue, null
//     otherwise; the KVKK one counts what kvkk.dsr.list would show the
//     caller (03 k32: platform_admin only the second approvals). The
//     queue sizes (getAdminQueues, BE-196; queues.go) are every platform
//     role's (03 k37, admin surface: 403 for everyone else) under the same
//     rule for each of the five queues: org reviews, club claims, content
//     reports, KVKK requests and student documents; the time the oldest
//     item of a queue started waiting comes with its size (BE-293).
//   - The org panels' home page (getOrgHomeSummary, BE-234; home.go) is
//     any panel role's on its org (k40) and holds only what the caller may
//     work: each to-do counter, the next event and the figures are gated
//     again by the list action of the module that owns them and left out
//     (not null) when it refuses. Counts and the next event's title and
//     time only; no person.
//   - Read only, scoped by the path: the org comes from the path and is
//     read from orgs (H-38), never from a body; every provider read is
//     keyed by it (or by the university the directory row of that org
//     names).
//   - Small groups (SR §8 "10 kişinin altındaki gruplar gösterilmez"; 06
//     H-61): a number about people the panel's org does not already see
//     one by one is published only as an estimate (outreach.PublicEstimate:
//     null below 10, rounded down to its bucket): a university's own
//     students (students suppresses the groups below 10 itself; one
//     breakdown at a time, never a cross-tabulation), the participants of
//     its clubs' events, a company's audiences and dispatch reach. A
//     sensitive club and an event of a sensitive category never appear in
//     a university's figures (special category data, KVKK md. 6), and the
//     participation of such an event is never in a company's figures. The
//     figures an org sees one by one already — a club's own members and
//     registrations, a company's own contact requests, posts, likes,
//     package and orders — are exact (the day-by-day places of its next
//     and previous event too, BE-293); the participation of the events a
//     company sponsors is an estimate (BE-189).
//   - Events of a sensitive category and platform staff (BE-295): the
//     club's own members read them, platform staff read every club panel
//     figure without them (seesSensitive, the one rule; clubEventFigures
//     and events.RegistrationTrend apply it in the query). The answer is
//     the one the club would give if it had no such event: totals, list,
//     next event and rates are over the same events in any range, and no
//     field says that one was left out. The platform panel's figures of a
//     range leave them out too, and with them the events of sensitive
//     clubs, whose own panel is 404 for staff (events.EventStats; BE-296).
//   - Range: whole days in Europe/Istanbul, from and to inclusive, at most
//     366 days; the default is the last 30 days (platform, company) or
//     the last 12 calendar months (club, university: monthly growth). A
//     malformed range is 422, after the authorisation (404/403 first).
//   - Filters (BE-190, T-406; filters.go): a club's event, a company's
//     audience dimensions (university, department, class year), a
//     university's faculty, department and club. A filter only selects
//     among figures published under the rules above, never a new number
//     about fewer than 10 people; one that is malformed or not the org's
//     own is 422 after the authorisation, like the range.
//   - The public summary (getPublicSummary, BE-232; public.go): anyone,
//     anonymous included, reads the counts of the public lists (upcoming
//     Koro and collected events, clubs, universities), optionally of one
//     university. Each count is what the owning module's public list
//     shows an anonymous caller; the answer does not depend on the caller,
//     so it is served with a shared Cache-Control.
//   - Personal data: none in an answer, a log line or an audit record;
//     the panels are counts. Nothing is audited (aggregate reads, 03 §6.5
//     lists none of them).
package stats

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"uuid"

	"koro/internal/authz"
	"koro/internal/platform/clock"
)

// Service is the stats service: the four panel reads, the queue sizes and
// the org panels' home page.
// Every method calls authz.Can first (05 §5.3).
type Service interface {
	// Platform is getAdminStats (stats.platform.read).
	Platform(ctx context.Context, a authz.Actor, q RangeQuery) (PlatformStats, error)
	// Queues is getAdminQueues (stats.queues.read; BE-196).
	Queues(ctx context.Context, a authz.Actor) (QueueStats, error)
	// Club is getClubStats (stats.club.read).
	Club(ctx context.Context, a authz.Actor, orgID uuid.UUID, q RangeQuery) (ClubStats, error)
	// ClubTrend is getClubRegistrationTrend (stats.club.read; BE-293).
	ClubTrend(ctx context.Context, a authz.Actor, orgID uuid.UUID) (ClubTrend, error)
	// Company is getCompanyStats (stats.company.read).
	Company(ctx context.Context, a authz.Actor, orgID uuid.UUID, q RangeQuery) (CompanyStats, error)
	// University is getUniversityStats (stats.university.read).
	University(ctx context.Context, a authz.Actor, orgID uuid.UUID, q RangeQuery) (UniversityStats, error)
	// Home is getOrgHomeSummary (stats.home.read; BE-234).
	Home(ctx context.Context, a authz.Actor, orgID uuid.UUID) (HomeSummary, error)
	// Public is getPublicSummary (stats.public_summary.read, P; BE-232).
	Public(ctx context.Context, a authz.Actor, universityID *uuid.UUID) (PublicSummary, error)
}

// Deps are the dependencies of the stats module; all are required.
type Deps struct {
	Orgs         Orgs
	Clubs        Clubs
	Users        Users
	OrgCounts    OrgCounts
	Content      Content
	Reports      ReportQueue
	Events       Events
	Sales        Sales
	Purchases    Purchases
	EventInfo    EventInfo
	Outreach     Outreach
	Contacts     Contacts
	Packages     Packages
	Students     Students
	Universities Universities
	Offerings    Offerings
	DataRequests DataRequests
	StudentDocs  StudentDocuments
	Suggestions  Suggestions
	Payees       Payees
	OrgOfferings OrgOfferings
	Pipeline     Pipeline // the company's due follow-up steps (BE-287)
	// The public summary (BE-232).
	PublicCatalog  PublicCatalog
	KoroEvents     KoroEvents
	ImportedEvents ImportedEvents
	Clock          clock.Clock
	Log            *slog.Logger
}

func (d Deps) validate() error {
	var errs []error
	for _, c := range []struct {
		name string
		ok   bool
	}{
		{"Orgs", d.Orgs != nil}, {"Clubs", d.Clubs != nil}, {"Users", d.Users != nil}, {"OrgCounts", d.OrgCounts != nil},
		{"Content", d.Content != nil}, {"Reports", d.Reports != nil}, {"Events", d.Events != nil}, {"Sales", d.Sales != nil},
		{"Purchases", d.Purchases != nil}, {"EventInfo", d.EventInfo != nil},
		{"Outreach", d.Outreach != nil}, {"Contacts", d.Contacts != nil}, {"Packages", d.Packages != nil},
		{"Students", d.Students != nil}, {"Universities", d.Universities != nil}, {"Offerings", d.Offerings != nil},
		{"DataRequests", d.DataRequests != nil}, {"StudentDocs", d.StudentDocs != nil},
		{"Suggestions", d.Suggestions != nil}, {"Payees", d.Payees != nil}, {"OrgOfferings", d.OrgOfferings != nil},
		{"Pipeline", d.Pipeline != nil},
		{"PublicCatalog", d.PublicCatalog != nil}, {"KoroEvents", d.KoroEvents != nil},
		{"ImportedEvents", d.ImportedEvents != nil},
		{"Clock", d.Clock != nil}, {"Log", d.Log != nil},
	} {
		if !c.ok {
			errs = append(errs, fmt.Errorf("stats.Deps.%s is missing", c.name))
		}
	}
	return errors.Join(errs...)
}

// Module is what stats hands to the composition root.
type Module struct {
	Service Service
}

// New builds the stats module; a missing dependency is a wiring bug that
// stops the process at start.
func New(d Deps) (Module, error) {
	if err := d.validate(); err != nil {
		return Module{}, err
	}
	return Module{Service: &service{d: d}}, nil
}

type service struct {
	d Deps
}
