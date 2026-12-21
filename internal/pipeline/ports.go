package pipeline

import (
	"context"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/events"
	"koro/internal/identity"
	"koro/internal/messaging"
	"koro/internal/notify"
	"koro/internal/orders"
	"koro/internal/orgs"
)

// The ports of pipeline (05 §1.3: consumer side, narrow). Each is a read
// of the module that owns the rows; pipeline never joins another module's
// table (01 §0-2). cmd/koro/wire_pipeline.go passes the modules' services.

// AuditLogger is what pipeline needs from audit (L1): every write in the
// business transaction, codes and IDs only (never a note's or a next
// step's text; design §7).
type AuditLogger interface {
	// Log appends an audit event in the transaction carried by ctx.
	//
	// sync-write: audit.Logger.Log
	Log(ctx context.Context, e audit.Event) error
}

// Events reads the event a record follows (events, L8).
type Events interface {
	// GetEvent is the caller's own read of an event (events.event.read):
	// an event the caller may not read is the events module's 404. Used
	// where one record is shown or opened (kP1).
	GetEvent(ctx context.Context, a authz.Actor, id uuid.UUID) (events.EventView, error)
	// Get is the system summary of an event (any status) or
	// events.ErrNotFound: the cards of a list, shown live only while the
	// event is public and published or over (otherwise the snapshot).
	Get(ctx context.Context, eventID uuid.UUID) (events.EventSummary, error)
	// ListEvents is a page of listEvents (events.event.list): the calendar
	// reads it as the anonymous visitor, so only public events come
	// (design §3.3), at most a few pages (BE-287).
	ListEvents(ctx context.Context, a authz.Actor, q events.ListQuery) (events.EventPage, error)
}

// Purchases reads whether the company bought something at an event
// (orders, L10; BE-287): the calendar's "sponsored" mark.
type Purchases interface {
	// SponsoredEvents reports, among eventIDs, the events where buyerOrgID
	// holds a line of an order that was not cancelled, did not expire and
	// was not refunded (a line dropped or cancelled left out).
	SponsoredEvents(ctx context.Context, buyerOrgID uuid.UUID, eventIDs []uuid.UUID) (map[uuid.UUID]bool, error)
}

// Orders reads the company's orders (orders, L10; BE-288): the order of a
// Koro event the records follow, and the orders linked to a record on its
// card.
type Orders interface {
	// ForBilling is the system read of an order and every line (the
	// subscriptions of order.placed, .cancelled and .expired: the buyer,
	// the placer, the lines' events and sellers) or orders.ErrNotFound.
	ForBilling(ctx context.Context, orderID uuid.UUID) (orders.Order, []orders.Line, error)
	// ListOrgOrders is listOrgOrders (orders.order.list): a record's
	// event's orders on its card (event_id; BE-199).
	ListOrgOrders(ctx context.Context, a authz.Actor, orgID uuid.UUID, q orders.ListQuery) (orders.OrderPage, error)
	// GetOrder is getOrder (orders.order.read): a club-level record's
	// orders, named by its order_placed history rows.
	GetOrder(ctx context.Context, a authz.Actor, id uuid.UUID) (orders.OrderView, error)
}

// Inquiries reads a company's inquiry to a club or university (messaging,
// L10): what the subscriptions of club_inquiry.created and .answered follow
// (BE-289) and the inquiry a record shows (BE-292).
type Inquiries interface {
	// InquiryFacts is the system read of an inquiry's parties, event,
	// sender and status (never its text) or messaging.ErrNotFound; every
	// inquiry is unknown while the feature is closed.
	InquiryFacts(ctx context.Context, id uuid.UUID) (messaging.InquiryFacts, error)
	// CurrentInquiries is the system read of the company orgID's inquiry
	// about each of eventIDs and, without an event, to each of hostIDs: the
	// open one, otherwise the latest (its state, never its text); none
	// while the feature is closed.
	CurrentInquiries(ctx context.Context, orgID uuid.UUID, eventIDs, hostIDs []uuid.UUID) ([]messaging.InquiryLink, error)
}

// Sender is notify's Sender (L3): the in-app notices of the records'
// events and the morning reminder (IDs only; design §3.2-6).
type Sender interface {
	Send(ctx context.Context, m notify.Message) (uuid.UUID, error)
}

// Offerings reads whether an event has packages on sale (catalog, L9;
// BE-287): the calendar's "has offerings" mark.
type Offerings interface {
	// EventsWithOpenOfferings reports, among eventIDs, the events with an
	// offering the marketplace lists now (browseOfferings: active, its
	// sale not ended).
	EventsWithOpenOfferings(ctx context.Context, eventIDs []uuid.UUID) (map[uuid.UUID]bool, error)
}

// Orgs reads the company of the path, the counterparts and the company's
// members (orgs, L5).
type Orgs interface {
	// Get returns an org (any status) or orgs.ErrNotFound.
	Get(ctx context.Context, orgID uuid.UUID) (orgs.OrgSummary, error)
	// GetMany returns the orgs of ids that exist.
	GetMany(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]orgs.OrgSummary, error)
	// HasRole reports whether userID actively holds one of roles in orgID
	// (an assignee is a panel member of the company).
	HasRole(ctx context.Context, orgID, userID uuid.UUID, roles ...authz.MemberRole) (bool, error)
	// ActiveMemberIDs returns the org's active members (the company's
	// admins hear of a followed event without an assignee; BE-288).
	ActiveMemberIDs(ctx context.Context, orgID uuid.UUID) ([]uuid.UUID, error)
	// PublicLogoURLs returns the permanent public logo of each of ids that
	// shows one (never a sensitive club's).
	PublicLogoURLs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error)
}

// Clubs reads the catalog facts of a club counterpart (directory, L6).
type Clubs interface {
	// GetClub returns a club's catalog row (its claim status) or
	// directory.ErrNotFound.
	GetClub(ctx context.Context, orgID uuid.UUID) (directory.Club, error)
	// ClubUniversities returns the university of each club among orgIDs.
	ClubUniversities(ctx context.Context, orgIDs []uuid.UUID) (map[uuid.UUID]directory.University, error)
}

// Users names the company's members on a record (identity, L4): the
// assignee, the creator, the authors and actors of the timeline. Only the
// first name and the initial of the last name leave (design §5.1: shown
// to the same company's members only).
type Users interface {
	// GetMany returns the users of ids that exist (tombstones included:
	// an erased account has no name).
	GetMany(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]identity.UserSummary, error)
}
