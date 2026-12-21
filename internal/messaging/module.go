// Package messaging is the contact request of companies (01 §4.15, 02 §14,
// 03 §5.9, 04 §2.9; BE-056): a company that found a student in discovery
// (under its pseudonym, anon_id) asks to get in touch; the student accepts
// (the company gets level 3 access in the same transaction) or declines
// without a reason; an unanswered request expires after 14 days; the
// student may block a company. An accepted request opens a conversation of
// the student and the company (BE-162, Q-40).
//
// Rules the package enforces:
//
//   - Who (03 §5.9): the recruiter (cmm) and the company_admin/owner (cma,
//     MFA) of the company send, list, read and withdraw on the company's
//     surface; the student answers, reads and blocks on /me (O). Members of
//     the org without one of these roles and every platform role see the
//     company surface (403), everyone else 404 (03 §7.6).
//   - k19 (03 §5.9): the company must be active (403 orgs.org_suspended,
//     orgs.org_not_verified); the target must be discoverable now (level 2
//     on with its consent, an active verification, an adult, an active
//     account: students.Discoverable), must not have blocked the company
//     and must not have declined it within 90 days. A target that does not
//     qualify is the same 404 as an unknown pseudonym: the student's
//     existence and choices never leak. One contact_request unit is
//     consumed in the request's transaction (403 entitlements.not_entitled
//     without one) and never given back (withdrawal, decline, expiry).
//   - Idempotency-Key is required on creation (04 §1.8): the key, the unit,
//     the row, the outbox event and the audit record share one transaction
//     (06 H-5); a replay consumes nothing.
//   - The company sees the student only under its pseudonym until the
//     student accepts (04 §2.9: then student_user_id, the level 3 link).
//     The acceptance gives level 3 access through students.AccessGrants in
//     the same transaction (01 §6.3) and needs an active student
//     verification (403 students.verification_required, BE-077); a decline
//     never does and carries no reason.
//   - A block declines the company's pending requests (the company sees an
//     ordinary decline and never learns of the block) and hides the student
//     from its new requests (404).
//   - share_contact (T-335, T-345; BE-089): an acceptance may share the
//     student's e-mail with the request's company alone, in the same
//     transaction (students.ContactSharing: contact_shared_at of the
//     company's grant, the contact_info_share consent with the text shown).
//     No other company starts seeing it; the student takes it back for that
//     company (unshareMyAccessGrantContact), ends the company's access
//     (revokeMyAccessGrant) or stops every share (updateMyPrivacy
//     show_contact_on_grant: false). A sharing that cannot be written rolls
//     the acceptance back.
//   - Notices (01 §6.2): contact_request.created → the student;
//     contact_request.closed → the sender (accepted, declined or expired;
//     never a reason). Each goes in-app, by push and by e-mail (T-336;
//     BE-089); notify skips a channel the recipient switched off
//     (contact_requests, 02 §6.5). In-app and push texts are fixed, their
//     data the request's ID; the e-mail adds the company's name (to the
//     student) and a link to the request. The subject and the message (the
//     company's free text) never enter an event or a notification: a
//     transactional e-mail carries no promotional content (Law 6563).
//   - messaging.expire_requests (01 §7, hourly at :40) closes the pending
//     requests past their 14 days; until it runs they already read as
//     expired and cannot be answered. Closed requests are hard deleted 12
//     months after they closed (contact_request_closed; updated_at of a
//     closed row is the moment it closed).
//   - Conversations (BE-162): the acceptance opens the conversation in its
//     transaction (the company, the student and the requester copied from
//     the request, 06 H-38). The student (/me/conversations…) and the
//     company's recruiters and admins (/orgs/{org_id}/conversations…) read
//     it, write 1–2000 characters of text (rate class message_send), mark
//     it read (per person, never shown to the other side), mute it (per
//     person) and close it for good (closed_by). A block closes the open
//     conversations with the company in the block's transaction (the
//     company sees closed_by student, never the block). The company may
//     send MaxCompanyUnanswered messages in a row before the student
//     answers (409 messaging.awaiting_reply); a suspended company writes
//     nothing and receives nothing (403 orgs.org_suspended); a closed
//     conversation or company is 409 messaging.conversation_closed. Each
//     message emits conversation.message_sent (O): the other side gets an
//     in-app and push notice (fixed text, the conversation's ID only;
//     contact_requests preference), at most one per unread run, none while
//     muted. A conversation goes 12 months after it closed or, while open,
//     after its last message (conversation_closed).
//   - Suspended company (BE-245, Q-107): it reads nothing that answers
//     about a student either — its contact requests, its conversations and
//     their live signal are 403 orgs.org_suspended (orgs.StudentDataAccess).
//     Nothing is deleted or closed; everything opens again with the
//     company. The student's side does not change, and a member's own read
//     marker and mute still work (they answer nothing).
//   - Inquiries (BE-289, design sirket-takvim-takip-2026-12-21 §5.3): a
//     company writes to a club or university (/orgs/{org_id}/club-inquiries…),
//     whose admins, representatives and career staff read and answer it
//     (/orgs/{org_id}/received-inquiries…); once accepted the two
//     organizations go on writing. Closed by default
//     (MESSAGING_CLUB_INQUIRIES_ENABLED, Deps.ClubInquiries): every use case
//     is then 404 for everyone, no event, notice or pipeline link comes out
//     of it, and only getClubInquiryStatus answers. The KVKK provider, the
//     retention (club_inquiry_closed) and the expiry job
//     (messaging.expire_club_inquiries, silent) run either way. Each side
//     sees the other under the organization's name only: no answer, notice
//     or e-mail carries a person's name or ID (a club's admins are
//     students), and each organization's audit trail holds its own acts
//     alone. MaxInquiriesPerDay per company and day (429
//     messaging.inquiry_daily_limit), one open inquiry per event or host
//     (409 messaging.inquiry_open), MaxInquiryUnanswered company messages
//     until the host answers or writes (409
//     messaging.inquiry_awaiting_reply), InquiryTTL to answer. Events carry
//     IDs and codes; the subject and the messages never leave the module.
//   - What closes an inquiry besides the answer (BE-292): either side ends an
//     accepted correspondence for good (its status stays accepted; ended_at
//     and ended_by). A host blocks a company: its open inquiries are
//     declined or ended and a new one is refused, as is one without an event
//     within InquiryDeclineCooldown of a decline of such an inquiry. The
//     refusal is one neutral 409 messaging.inquiry_not_taken: the company is
//     never told of a block. New inquiries and blocks of the same two
//     organizations are serialised (LockInquiryParties).
//   - Reports on an inquiry (BE-292; inquiry_report.go): a member of either
//     side reports a message of the other one into the feed's moderation
//     queue; the subject, the message and at most 5 before it are kept with
//     the report. A moderator reads them with a justification and sees
//     organizations only; nobody of either organization, nor the writer,
//     works the report. The reported side is never told.
//   - Personal data: logs carry IDs only; the KVKK provider exports the
//     requests a user received or sent, the blocks, the student's
//     conversations (the company's messages without their senders), the
//     messages a company member sent (without the student) and the user's
//     read/mute states, and erases the received requests, the blocks, the
//     student's conversations and the user's states (sent requests and a
//     company member's messages are the company's record and point at the
//     anonymised account).
package messaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/consent"
	"koro/internal/orgs"
	"koro/internal/platform/clock"
	"koro/internal/platform/db"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/outbox"
	"koro/internal/platform/privacy"
	"koro/internal/platform/queue"
	"koro/internal/students"
)

const (
	// RequestTTL is how long a request waits for the answer (02 §14.1).
	RequestTTL = 14 * 24 * time.Hour
	// DeclineCooldown is how long a company may not ask a student who
	// declined it again (03 k19).
	DeclineCooldown = 90 * 24 * time.Hour
)

// CreateInput is createContactRequest (04 §2.9).
type CreateInput struct {
	AnonID            string
	Subject           string
	Message           string
	OpportunityPostID *uuid.UUID
}

// CompanyView is a request as its company sees it (ContactRequestCompanyDTO):
// the student under the company's pseudonym, the effective status.
type CompanyView struct {
	Request ContactRequest
	AnonID  string
	Status  Status
	// ConversationID is the conversation the acceptance opened (BE-162b);
	// nil for a request that was not accepted.
	ConversationID *uuid.UUID
}

// CompanyPage is a page of listSentContactRequests.
type CompanyPage struct {
	Items []CompanyView
	Next  *uuid.UUID
}

// PostRef is the opportunity call a request refers to; Title is set while
// the post is published.
type PostRef struct {
	ID    uuid.UUID
	Title string
}

// StudentView is a request as its student sees it (ContactRequestStudentDTO).
type StudentView struct {
	Request        ContactRequest
	Company        orgs.OrgSummary // zero when the org is gone
	Post           *PostRef
	Status         Status
	ConversationID *uuid.UUID // the conversation the acceptance opened (BE-162b)
}

// StudentPage is a page of listMyContactRequests.
type StudentPage struct {
	Items []StudentView
	Next  *uuid.UUID
}

// RespondInput is respondMyContactRequest (04 §2.9).
type RespondInput struct {
	Decision Decision
	// ShareContact shares the student's e-mail with the request's company
	// alone, with the acceptance (T-335/T-345): the company's grant and the
	// contact_info_share consent in the acceptance's transaction. Only with
	// DecisionAccepted.
	ShareContact bool
	// ContactConsent is the contact_info_share text the student was shown;
	// required with ShareContact.
	ContactConsent *students.ConsentProof
	// Channel is the consent channel (web | mobile; X-Koro-Client).
	Channel consent.Channel
}

// BlockView is one of the student's blocks with the company's card.
type BlockView struct {
	Block   Block
	Company orgs.OrgSummary
}

// BlockPage is a page of listMyCompanyBlocks.
type BlockPage struct {
	Items []BlockView
	Next  *BlockKey
}

// Service is the messaging service: the 10 HTTP use cases of 04 §2.9 and
// the conversation use cases (BE-162). Every method calls authz.Can first
// (05 §5.3).
type Service interface {
	// Create is createContactRequest (messaging.contact_request.create).
	Create(ctx context.Context, a authz.Actor, orgID uuid.UUID, in CreateInput) (CompanyView, error)
	// ListSent is listSentContactRequests (messaging.contact_request.list_sent).
	ListSent(ctx context.Context, a authz.Actor, orgID uuid.UUID, q ListQuery) (CompanyPage, error)
	// GetSent is getSentContactRequest (messaging.contact_request.read).
	GetSent(ctx context.Context, a authz.Actor, orgID, id uuid.UUID) (CompanyView, error)
	// Withdraw is withdrawContactRequest (messaging.contact_request.withdraw):
	// a pending request only; the unit stays used.
	Withdraw(ctx context.Context, a authz.Actor, orgID, id uuid.UUID) (CompanyView, error)

	// ListMine is listMyContactRequests (messaging.contact_request.list_received).
	ListMine(ctx context.Context, a authz.Actor, q ListQuery) (StudentPage, error)
	// GetMine is getMyContactRequest (messaging.contact_request.read).
	GetMine(ctx context.Context, a authz.Actor, id uuid.UUID) (StudentView, error)
	// Respond is respondMyContactRequest (messaging.contact_request.respond).
	Respond(ctx context.Context, a authz.Actor, id uuid.UUID, in RespondInput) (StudentView, error)

	// Block is blockCompany (messaging.block.manage): idempotent; the
	// company's pending requests are declined.
	Block(ctx context.Context, a authz.Actor, orgID uuid.UUID) error
	// Unblock is unblockCompany (messaging.block.manage): idempotent.
	Unblock(ctx context.Context, a authz.Actor, orgID uuid.UUID) error
	// ListBlocks is listMyCompanyBlocks (messaging.block.list_own).
	ListBlocks(ctx context.Context, a authz.Actor, after *BlockKey, limit int) (BlockPage, error)

	// Conversations are the conversations of accepted requests (BE-162).
	Conversations
	// MessageReporting is the report of a conversation message and the
	// moderators' read of it (BE-162b, Q-43).
	MessageReporting
	// ClubInquiries are the inquiries of companies to clubs and
	// universities (BE-289), InquiryBlocking a host's blocks of companies
	// and InquiryReporting the reports on their messages (BE-292).
	ClubInquiries
	InquiryBlocking
	InquiryReporting
}

// Deps are the dependencies of the messaging module. Resolve, Posts,
// Sender, Users, LinkBaseURL, Reports, Names and Live are optional (see
// their fields); the others are required.
type Deps struct {
	Store       Store
	Tx          db.TxManager
	Outbox      outbox.Writer       // contact_request.created, contact_request.closed, conversation.message_sent (O)
	Audit       AuditLogger         // every write, same transaction
	Idempotency *idempotency.Keeper // Idempotency-Key of createContactRequest (required) and the others (optional)
	Clock       clock.Clock
	Log         *slog.Logger

	Entitlements Entitlements   // the contact_request unit (same transaction)
	Grants       AccessGrants   // level 3 access on acceptance (same transaction)
	Contacts     ContactSharing // share_contact on acceptance (same transaction)
	Students     Discoverable   // the target qualifies now (k19)
	Orgs         Orgs           // the company's status, names, notice recipients
	Pseudonyms   Pseudonyms     // the company's anon_id of a student (discovery)

	// Resolve maps the company's pseudonym to the student (hooks.anonResolver,
	// discovery). nil → no pseudonym resolves: every request is 404.
	Resolve AnonResolver
	// Posts reads the opportunity call of a request (feed). nil → a
	// request naming a post is refused (422) and the student's view shows
	// the post without its title.
	Posts Posts
	// Sender delivers the notices (notify). nil → a notice task fails and
	// is retried; nothing is dropped.
	Sender Sender
	// Users reads the address of a notice's e-mail (identity). nil → the
	// notices go in-app and by push only.
	Users Users
	// LinkBaseURL is the web origin of the e-mail's link to the request
	// (IDENTITY_LINK_BASE_URL); required with Users.
	LinkBaseURL string
	// Reports is the feed's moderation queue (BE-162b, BE-292). nil → a
	// message report is 503.
	Reports Reports
	// Names are students' level 3 names (BE-162b). nil → the company's
	// conversation list names no student.
	Names StudentNames
	// Live publishes the conversations' realtime signal (the WebSocket hub;
	// BE-162b). nil → no signal (clients reload on their own).
	Live LivePublisher

	// ClubInquiries opens the inquiries of companies to clubs and
	// universities (MESSAGING_CLUB_INQUIRIES_ENABLED; BE-289). false →
	// their use cases answer 404 and their events are dropped.
	ClubInquiries bool
	// Events reads the event an inquiry is about (events); required with
	// ClubInquiries.
	Events Events
	// Clubs reads whether a club is claimed (directory); required with
	// ClubInquiries.
	Clubs Clubs
}

func (d Deps) validate() error {
	var errs []error
	for _, c := range []struct {
		name string
		ok   bool
	}{
		{"Store", d.Store != nil}, {"Tx", d.Tx != nil}, {"Outbox", d.Outbox != nil}, {"Audit", d.Audit != nil},
		{"Idempotency", d.Idempotency != nil}, {"Clock", d.Clock != nil}, {"Log", d.Log != nil},
		{"Entitlements", d.Entitlements != nil}, {"Grants", d.Grants != nil}, {"Contacts", d.Contacts != nil},
		{"Students", d.Students != nil}, {"LinkBaseURL", d.Users == nil || d.LinkBaseURL != ""},
		{"Orgs", d.Orgs != nil}, {"Pseudonyms", d.Pseudonyms != nil},
		{"Events", !d.ClubInquiries || d.Events != nil}, {"Clubs", !d.ClubInquiries || d.Clubs != nil},
	} {
		if !c.ok {
			errs = append(errs, fmt.Errorf("messaging.Deps.%s is missing", c.name))
		}
	}
	return errors.Join(errs...)
}

// Module is what messaging hands to the composition root.
type Module struct {
	Service Service
	// Privacy is the KVKK provider (contact_requests, contact_blocks,
	// conversations, conversation_messages, conversation_user_states,
	// club_inquiries, club_inquiry_messages; the kept messages of the
	// reports are retained with them).
	Privacy privacy.Provider
	// Sweeper deletes closed requests, inactive conversations and inactive
	// inquiries after their retention (contact_request_closed,
	// conversation_closed, club_inquiry_closed; kvkk.retention_sweep runs
	// it).
	Sweeper privacy.RetentionSweeper

	svc *service
}

// New builds the messaging module; a missing dependency is a wiring bug
// that stops the process at start.
func New(d Deps) (Module, error) {
	if err := d.validate(); err != nil {
		return Module{}, err
	}
	s := &service{d: d}
	return Module{Service: s, Privacy: privacyProvider{s: s}, Sweeper: sweeper{s: s}, svc: s}, nil
}

type service struct{ d Deps }

var _ Service = (*service)(nil)

// now is the service clock in the database's precision (microseconds).
func (s *service) now() time.Time { return s.d.Clock.Now().UTC().Truncate(time.Microsecond) }

// emit writes an outbox event in the transaction carried by ctx.
func (s *service) emit(ctx context.Context, p domainevent.Payload, id uuid.UUID) error {
	return outbox.Emit(ctx, s.d.Outbox, p, "contact_request", id)
}

// Subscribe registers the outbox subscriptions of messaging (01 §6.2):
// contact_request.created → the student's notice, contact_request.closed →
// the company's notice, conversation.message_sent → the other side's
// notice (BE-162); club_inquiry.created, .answered and .message_sent → the
// other organization's notice (BE-289; nothing while the feature is closed).
func (m Module) Subscribe(r *outbox.Registry) {
	q := outbox.Queue(queue.Default)
	r.Subscribe(domainevent.TopicContactRequestCreated, NotifyReceivedTaskName, m.svc.handleCreated, q)
	r.Subscribe(domainevent.TopicContactRequestClosed, NotifyClosedTaskName, m.svc.handleClosed, q)
	r.Subscribe(domainevent.TopicConversationMessageSent, NotifyMessageTaskName, m.svc.handleMessageSent, q)
	r.Subscribe(domainevent.TopicClubInquiryCreated, NotifyInquiryReceivedTaskName, m.svc.handleInquiryCreated, q)
	r.Subscribe(domainevent.TopicClubInquiryAnswered, NotifyInquiryAnsweredTaskName, m.svc.handleInquiryAnswered, q)
	r.Subscribe(domainevent.TopicClubInquiryMessageSent, NotifyInquiryMessageTaskName, m.svc.handleInquiryMessage, q)
}

// Jobs returns the scheduled jobs of messaging (01 §7): expire_requests and
// expire_club_inquiries (BE-289).
func (m Module) Jobs() []queue.Job {
	return []queue.Job{m.svc.expireJob(), m.svc.expireInquiriesJob()}
}
