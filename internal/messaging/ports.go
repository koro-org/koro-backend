package messaging

import (
	"context"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/consent"
	"koro/internal/directory"
	"koro/internal/entitlements"
	"koro/internal/events"
	"koro/internal/feed"
	"koro/internal/identity"
	"koro/internal/notify"
	"koro/internal/orgs"
	"koro/internal/students"
)

// AuditLogger is what messaging needs from audit (L1): every write in the
// business transaction.
type AuditLogger interface {
	// Log appends an audit event in the transaction carried by ctx.
	//
	// sync-write: audit.Logger.Log
	Log(ctx context.Context, e audit.Event) error
}

// Entitlements is what messaging needs from entitlements (L2; 01 §4.4):
// the company's contact_request quota, consumed in the request's
// transaction (01 §6.3 "İletişim talebi"). A unit is never given back: a
// withdrawn, declined or expired request keeps it used (04 §2.9).
type Entitlements interface {
	// Consume uses one unit of the org's feature for ref (the request) in
	// the caller's transaction; no usable right is
	// entitlements.ErrNoEntitlement (403 entitlements.not_entitled).
	//
	// sync-write: entitlements.Entitlements.Consume
	Consume(ctx context.Context, orgID uuid.UUID, f entitlements.Feature, qty int, ref entitlements.Ref) (uuid.UUID, error)
}

// AccessGrants is the level 3 contract of students (L7; 01 §4.9, §6.3
// "İletişim talebi kabulü"): the student's acceptance gives the company
// level 3 access in the acceptance's transaction.
type AccessGrants interface {
	// Grant gives companyOrgID level 3 access to studentID for the request
	// srcID in the transaction carried by ctx; a minor is 422
	// students.minor_restricted (and, from BE-077 on, an account without an
	// active student verification 403 students.verification_required).
	//
	// sync-write: students.AccessGrants.Grant
	Grant(ctx context.Context, studentID, companyOrgID uuid.UUID, src students.GrantSource, srcID uuid.UUID) error
}

// ContactSharing is students' per-company contact sharing of an
// acceptance (L7; 01 §6.3 "İletişim talebi kabulü", T-335/T-345; BE-089):
// with share_contact the student's e-mail is shared with the request's
// company alone (contact_shared_at of its level 3 grant, the
// contact_info_share consent with the text shown) in the acceptance's
// transaction, so a sharing that cannot be written rolls the acceptance
// back.
type ContactSharing interface {
	// ShareContactWithCompany shares the student a's e-mail with
	// companyOrgID (whose grant Grant has just given) in the transaction
	// carried by ctx; no other company starts seeing it. A minor is 422
	// students.minor_restricted, a proof that is not the current text the
	// consent module's 422/409.
	//
	// sync-write: students.ContactSharing.ShareContactWithCompany
	ShareContactWithCompany(ctx context.Context, a authz.Actor, companyOrgID uuid.UUID, proof students.ConsentProof,
		channel consent.Channel, requestID uuid.UUID) error
	// ContactSharedSince returns since when each company among
	// companyOrgIDs sees studentID's e-mail; the others are absent (the
	// student's own conversations, BE-242).
	ContactSharedSince(ctx context.Context, studentID uuid.UUID, companyOrgIDs []uuid.UUID) (map[uuid.UUID]time.Time, error)
}

// Discoverable is students' level 2 contract (L7; 01 §4.9): whether a
// student may be found now (level 2 on with its consent, an active
// verification, an adult, an active account and profile). It does not
// authorise: messaging decides who sends.
type Discoverable interface {
	IsDiscoverable(ctx context.Context, userID uuid.UUID) (bool, error)
}

// AnonResolver maps a company-scoped pseudonym (anon_id) to the student it
// was derived for, when that student is discoverable now (hooks.anonResolver,
// filled by discovery: 01 §5.3 "messaging ↔ discovery"). found=false for
// another company's pseudonym, a malformed one or a student who left level 2.
type AnonResolver func(ctx context.Context, companyOrgID uuid.UUID, anonID string) (userID uuid.UUID, found bool, err error)

// Pseudonyms derives the company's pseudonym of a student (discovery.Service.AnonID,
// L9): a company sees a request it sent under the pseudonym until the
// student accepts (04 §2.9).
type Pseudonyms interface {
	AnonID(companyOrgID, userID uuid.UUID) (string, error)
}

// Posts is what messaging needs from the feed (L9; 01 §4.14 Posts.Get): an
// opportunity call a request refers to.
type Posts interface {
	// Get returns the summary of a post (any status) or feed.ErrNotFound.
	Get(ctx context.Context, postID uuid.UUID) (feed.PostSummary, error)
}

// Reports is the feed's moderation queue (L9; 01 §6.3 "Mesaj şikâyeti",
// BE-162b, Q-43): a report on a conversation message is a content report
// (target_type message) written in the transaction that keeps the reported
// messages, so a report never exists without its messages nor the messages
// without their report.
type Reports interface {
	// FileMessageReport writes a's report of the message in the transaction
	// carried by ctx, or returns a's open report on it (Created false).
	//
	// sync-write: feed.MessageReports.FileMessageReport
	FileMessageReport(ctx context.Context, a authz.Actor, in feed.MessageReportInput) (feed.ReportResult, error)
	// MessageReportFacts returns the reporter and the status of a message
	// report, or feed.ErrNotFound (BE-183).
	MessageReportFacts(ctx context.Context, reportID uuid.UUID) (feed.MessageReportFacts, error)
}

// StudentNames is students' level 3 name lookup (L7; BE-162b): the names a
// company sees of the students it holds an active level 3 grant on (an
// accepted contact request, not revoked or suspended, the student verified,
// adult and active), as getCompanyStudentProfile shows them.
type StudentNames interface {
	// LevelThreeNames returns the names of the students among studentIDs that
	// companyOrgID sees at level 3 now; the others are absent.
	LevelThreeNames(ctx context.Context, companyOrgID uuid.UUID, studentIDs []uuid.UUID) (map[uuid.UUID]students.GrantedName, error)
}

// LivePublisher sends a signal to every WebSocket viewer of a topic
// (platform/realtime Hub over Redis pub/sub; BE-162b).
type LivePublisher interface {
	Publish(ctx context.Context, topic string, msg []byte) error
}

// Orgs is orgs' org directory (L5; 01 §4.7 OrgDirectory): the company's
// kind and status (03 k19, §2.3), the company names of the student's views
// and the recipients of the company's notices.
type Orgs interface {
	// Get returns the summary of an org (any status) or orgs.ErrNotFound.
	Get(ctx context.Context, orgID uuid.UUID) (orgs.OrgSummary, error)
	// GetMany returns the summaries of the ids that exist.
	GetMany(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]orgs.OrgSummary, error)
	// ActiveMemberIDs returns the active members of an org.
	ActiveMemberIDs(ctx context.Context, orgID uuid.UUID) ([]uuid.UUID, error)
	// HasRole reports whether userID holds one of roles in orgID (active).
	HasRole(ctx context.Context, orgID, userID uuid.UUID, roles ...authz.MemberRole) (bool, error)
	// ActiveRoleHolders returns the users who actively hold role in each of
	// orgIDs (an org without one has no key): who answers a company's
	// inquiry for a club or university (BE-289).
	ActiveRoleHolders(ctx context.Context, orgIDs []uuid.UUID, role authz.MemberRole) (map[uuid.UUID][]uuid.UUID, error)
	// PublicLogoURLs returns the permanent public logo of each of ids that
	// shows one, never a sensitive club's (the parties of an inquiry,
	// BE-289).
	PublicLogoURLs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error)
}

// Events reads the event an inquiry is about (events, L8; BE-289).
type Events interface {
	// GetEvent is the caller's own read of an event (events.event.read): an
	// event the caller may not read is the events module's 404.
	GetEvent(ctx context.Context, a authz.Actor, id uuid.UUID) (events.EventView, error)
}

// Clubs reads the claim of the club an inquiry goes to (directory, L6;
// BE-289).
type Clubs interface {
	// GetClub returns a club's catalog row or directory.ErrNotFound.
	GetClub(ctx context.Context, orgID uuid.UUID) (directory.Club, error)
}

// Users is identity's address lookup (L4; 01 §4.6 Users.Contact): the
// address and language of a notice's e-mail (T-336; BE-089). Worker path
// only.
type Users interface {
	// Contact returns the address of a live user; identity.ErrNotFound for
	// an unknown or erased one.
	Contact(ctx context.Context, id uuid.UUID) (identity.UserContact, error)
}

// Sender is notify (L3; 01 §4.5): one notice per recipient and channel
// (in-app, push, e-mail), idempotent by its dedupe key; notify skips a
// channel the recipient switched off (contact_requests, 02 §6.5).
type Sender interface {
	Send(ctx context.Context, m notify.Message) (uuid.UUID, error)
}
