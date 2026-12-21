package stats

import (
	"context"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/catalog"
	"koro/internal/directory"
	"koro/internal/entitlements"
	"koro/internal/events"
	"koro/internal/feed"
	"koro/internal/identity"
	"koro/internal/messaging"
	"koro/internal/orders"
	"koro/internal/orgs"
	"koro/internal/outreach"
	"koro/internal/parties"
	"koro/internal/students"
)

// The ports of stats (05 §1.3: consumer side, narrow). Each is a system
// read of the module that owns the rows (its Statistics read, BE-163, or
// its directory read); stats authorises its own caller first. The
// composition root (cmd/koro/wire_stats.go) passes the modules' services.

// Orgs reads the org of the path (orgs.OrgDirectory).
type Orgs interface {
	Get(ctx context.Context, orgID uuid.UUID) (orgs.OrgSummary, error)
	GetMany(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]orgs.OrgSummary, error)
}

// Clubs reads a club's catalog row: its sensitivity (directory.Catalog).
type Clubs interface {
	GetClub(ctx context.Context, orgID uuid.UUID) (directory.Club, error)
}

// Users is the account counts (identity.UserStatistics).
type Users interface {
	UserStats(ctx context.Context, from, to time.Time) (identity.UserStats, error)
}

// OrgCounts is the org and membership counts (orgs.Statistics).
type OrgCounts interface {
	OrgStats(ctx context.Context, from, to time.Time) (orgs.OrgStats, error)
	MemberStats(ctx context.Context, orgID uuid.UUID, from, to time.Time) (orgs.MemberStats, error)
}

// Content is the post and report counts (feed.Statistics).
type Content interface {
	ContentStats(ctx context.Context, from, to time.Time) (feed.ContentStats, error)
	OrgPostStats(ctx context.Context, orgID uuid.UUID, from, to time.Time) (feed.OrgPostStats, error)
}

// ReportQueue is the oldest content report the caller may work
// (feed.ReportQueue: feed.report.list, the reports the caller has a stake
// in passed over; BE-293).
type ReportQueue interface {
	OldestReport(ctx context.Context, a authz.Actor) (*time.Time, error)
}

// Events is the event figures (events.Statistics).
type Events interface {
	ActiveOrgs(ctx context.Context, from, to time.Time) ([]uuid.UUID, error)
	RegistrationTrend(ctx context.Context, orgID uuid.UUID, sensitive bool) (events.RegistrationTrend, error)
	EventStats(ctx context.Context, from, to time.Time) (events.EventStats, error)
	OrgEventFigures(ctx context.Context, orgIDs []uuid.UUID, from, to time.Time, sensitive bool) ([]events.EventFigures, error)
	OrgEventTotals(ctx context.Context, orgIDs []uuid.UUID, from, to time.Time) (map[uuid.UUID]events.EventTotals, error)
}

// Sales is a seller's order counts (orders.Statistics).
type Sales interface {
	SalesStats(ctx context.Context, sellerOrgID uuid.UUID, from, to time.Time) (orders.SalesStats, error)
}

// Purchases is a buyer's order counts and the events its lines are bound
// to (orders.Statistics; BE-189).
type Purchases interface {
	PurchaseStats(ctx context.Context, buyerOrgID uuid.UUID, from, to time.Time) (orders.PurchaseStats, error)
}

// EventInfo reads an event's summary: title, start, status, sensitivity
// (events.Events; BE-189).
type EventInfo interface {
	Get(ctx context.Context, eventID uuid.UUID) (events.EventSummary, error)
}

// Outreach is an org's audiences and dispatch reach as estimates, narrowed
// by the audience dimensions of the panel (outreach.Statistics).
type Outreach interface {
	OrgOutreachStats(ctx context.Context, orgID uuid.UUID, from, to time.Time, f outreach.StatsFilter) (outreach.OutreachStats, error)
}

// Contacts is a company's contact request counts (messaging.Statistics).
type Contacts interface {
	ContactRequestStats(ctx context.Context, orgID uuid.UUID, from, to time.Time) (messaging.ContactRequestStats, error)
}

// Packages is a company's package usage (entitlements.Statistics).
type Packages interface {
	Usage(ctx context.Context, orgID uuid.UUID) ([]entitlements.FeatureUsage, error)
}

// Students is a university's student figures, groups below 10 suppressed
// (students.Statistics).
type Students interface {
	UniversityStudentStats(ctx context.Context, q students.StudentStatsQuery) (students.UniversityStudents, error)
}

// Universities is a university's clubs and claim queue, the platform's
// claim queue and a university's faculties and departments
// (directory.Statistics; BE-190: the faculty breakdown and the filters).
type Universities interface {
	UniversityClubStats(ctx context.Context, universityOrgID uuid.UUID) (directory.UniversityClubs, error)
	PendingClaims(ctx context.Context) (n int, oldest *time.Time, err error)
	CountOpenClubs(ctx context.Context, orgIDs []uuid.UUID) (int, error)
	UniversityStructure(ctx context.Context, universityID uuid.UUID) (directory.UniversityStructure, error)
}

// Offerings is the university decision queue of a university's clubs
// (catalog.Statistics).
type Offerings interface {
	PendingUniversityDecisions(ctx context.Context, sellerOrgIDs []uuid.UUID) (int, error)
}

// The two queue counters below are gated by the queue's own list action,
// not by stats.platform.read (BE-192, SR §8): a caller sees a queue's size
// only if it may work that queue, and gets the module's 403 otherwise
// (stats then publishes null).

// DataRequests is the size and age of the caller's data subject request queue
// (kvkk.QueueStatistics: kvkk.dsr.list; 03 k32 for platform_admin).
type DataRequests interface {
	PendingRequests(ctx context.Context, a authz.Actor) (n int, oldest *time.Time, err error)
}

// StudentDocuments is the size and age of the student document queue
// (identity.EduQueueStatistics: identity.edu_verification.list).
type StudentDocuments interface {
	PendingEduDocuments(ctx context.Context, a authz.Actor) (n int, oldest *time.Time, err error)
}

// The ports of the org panels' home page (BE-234; home.go) that are the
// modules' own gated reads: the module authorises the caller with its list
// action and stats leaves the figure out when it refuses (403/404).

// Suggestions counts a club's event suggestions the caller may list
// (ingest's listClubImportedEvents read, ingest.suggestion.list): up to
// limit of them, more when there are others. ingest is stats' layer (L13),
// so the composition root adapts its service to plain types, read at call
// time (cmd/koro/wire_stats.go).
type Suggestions interface {
	PendingSuggestions(ctx context.Context, a authz.Actor, clubOrgID uuid.UUID, limit int) (count int, more bool, err error)
}

// Payees lists the org's payees with their approved bank account
// (parties.payee.list): the home page only asks whether one can be paid.
type Payees interface {
	ListOrgPayees(ctx context.Context, a authz.Actor, orgID uuid.UUID) ([]parties.PayeeView, error)
}

// OrgOfferings lists the org's offerings, drafts included
// (catalog.offering.list_org): the home page only asks whether it has one.
type OrgOfferings interface {
	ListOrgOfferings(ctx context.Context, a authz.Actor, orgID uuid.UUID, q catalog.OrgQuery) (catalog.OfferingPage, error)
}

// Pipeline counts the company's follow-up steps due today or before that
// are the caller's or nobody's (pipeline.Reminders, BE-287): pipeline's own
// gated read (pipeline.item.list), left out when it refuses.
type Pipeline interface {
	DueSteps(ctx context.Context, a authz.Actor, orgID uuid.UUID) (int, error)
}
