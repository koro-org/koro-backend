package messaging

import (
	"context"
	"time"
	"uuid"
)

// inquiryStore is the club_inquiries part of Store (BE-289; 02 §14 doc
// patch): a company's inquiries to clubs and universities and their
// messages. The rules live in the service (Inquiry's own methods); the
// store keeps one open inquiry per target and the company's daily limit,
// which only it can keep under concurrent requests.
type inquiryStore interface {
	// InsertInquiry writes a new inquiry unless the company already wrote
	// limit inquiries since since (ErrInquiryDailyLimit; the withdrawn and
	// declined ones count). Inserts of one company are serialised until
	// the caller's transaction ends, so concurrent requests cannot pass
	// the limit together. A second open inquiry of the target is
	// ErrInquiryOpen (club_inquiries_open_event_uq, _open_host_uq).
	InsertInquiry(ctx context.Context, q Inquiry, since time.Time, limit int) (Inquiry, error)
	// InquiryOfOrg returns the inquiry id of the organization orgID on side
	// side or ErrNotFound.
	InquiryOfOrg(ctx context.Context, side InquirySide, orgID, id uuid.UUID) (Inquiry, error)
	// InquiryByID returns the inquiry id (the module's own tasks and the
	// pipeline's link; never a request's path) or ErrNotFound.
	InquiryByID(ctx context.Context, id uuid.UUID) (Inquiry, error)
	// LockInquiry reads and row-locks the inquiry id (a change follows).
	LockInquiry(ctx context.Context, id uuid.UUID) (Inquiry, error)
	// LockOpenInquiry is the inquiry of t nobody closed (waiting, or
	// accepted and not ended), held; ErrNotFound without one.
	LockOpenInquiry(ctx context.Context, t InquiryTarget) (Inquiry, error)
	// LockOpenInquiries are the inquiries of the company to the host nobody
	// closed, whatever they are about, held (a block closes them).
	LockOpenInquiries(ctx context.Context, orgID, hostOrgID uuid.UUID) ([]Inquiry, error)
	// DeclinedInquirySince reports whether the host declined an inquiry of
	// the company without an event, answered after since.
	DeclinedInquirySince(ctx context.Context, orgID, hostOrgID uuid.UUID, since time.Time) (bool, error)
	// SaveInquiry writes the changing columns of a locked inquiry: the
	// status, the answer, the closing, the counts and the last activity.
	SaveInquiry(ctx context.Context, q Inquiry) (Inquiry, error)
	// ListInquiries returns a page of q, last activity first.
	ListInquiries(ctx context.Context, q InquiryQuery) ([]Inquiry, error)
	// CountInquiries counts the inquiries of orgID on side side that ask for
	// a look at now.
	CountInquiries(ctx context.Context, side InquirySide, orgID uuid.UUID, now time.Time) (InquiryCounts, error)
	// CurrentInquiries returns the company's inquiry about each of eventIDs
	// and, without an event, to each of hostIDs: the one nobody closed,
	// otherwise the latest activity. A target without one is absent; an
	// inquiry whose event was deleted is nobody's.
	CurrentInquiries(ctx context.Context, orgID uuid.UUID, eventIDs, hostIDs []uuid.UUID) ([]Inquiry, error)
	// DueInquiries row-locks up to limit unanswered inquiries whose
	// expires_at is at or before now, skipping rows another worker holds,
	// oldest expiry first.
	DueInquiries(ctx context.Context, now time.Time, limit int) ([]Inquiry, error)

	// InsertInquiryMessage writes a message.
	InsertInquiryMessage(ctx context.Context, m InquiryMessage) (InquiryMessage, error)
	// InquiryMessageIn returns the message id of the inquiry or ErrNotFound.
	InquiryMessageIn(ctx context.Context, inquiryID, id uuid.UUID) (InquiryMessage, error)
	// LatestInquiryMessage returns the newest message side wrote in the
	// inquiry or ErrNotFound.
	LatestInquiryMessage(ctx context.Context, inquiryID uuid.UUID, side InquirySide) (InquiryMessage, error)
	// InquiryMessages returns a page of the inquiry's messages, newest
	// first, older than before when set.
	InquiryMessages(ctx context.Context, inquiryID uuid.UUID, before *uuid.UUID, limit int) ([]InquiryMessage, error)

	// InquiriesOfUser returns the inquiries the user sent or answered (KVKK
	// export).
	InquiriesOfUser(ctx context.Context, userID uuid.UUID) ([]Inquiry, error)
	// InquiryMessagesBy returns the messages the user wrote, oldest first
	// (KVKK export).
	InquiryMessagesBy(ctx context.Context, userID uuid.UUID) ([]InquiryMessage, error)
	// DeleteHostMessagesBy hard deletes the messages the user wrote for a
	// club or university (account erasure).
	DeleteHostMessagesBy(ctx context.Context, userID uuid.UUID) (int, error)
	// ClearInquiryUser removes the user from every inquiry and message
	// (sender, answerer) and returns how many rows changed (account
	// erasure).
	ClearInquiryUser(ctx context.Context, userID uuid.UUID) (int, error)

	// CountInquiriesInactiveBefore counts the inquiries whose last activity
	// is before cutoff (club_inquiry_closed, dry run).
	CountInquiriesInactiveBefore(ctx context.Context, cutoff time.Time) (int, error)
	// PurgeInquiriesInactive hard deletes up to limit of them with their
	// messages, oldest first.
	PurgeInquiriesInactive(ctx context.Context, cutoff time.Time, limit int) (int, error)
}

// inquiryBlockStore is the club_inquiry_blocks part of Store (BE-292).
type inquiryBlockStore interface {
	// LockInquiryParties serialises the new inquiries of the company to the
	// host with the host's block of it, until the caller's transaction ends:
	// neither sees the other half done.
	LockInquiryParties(ctx context.Context, orgID, hostOrgID uuid.UUID) error
	// InsertInquiryBlock records the block; ok=false when it was there.
	InsertInquiryBlock(ctx context.Context, b InquiryBlock) (ok bool, err error)
	// DeleteInquiryBlock removes it; ok=false when there was none.
	DeleteInquiryBlock(ctx context.Context, hostOrgID, companyOrgID uuid.UUID) (ok bool, err error)
	// InquiryBlocksOf returns the host's blocks among companyOrgIDs.
	InquiryBlocksOf(ctx context.Context, hostOrgID uuid.UUID, companyOrgIDs []uuid.UUID) ([]InquiryBlock, error)
	// InquiryBlocks returns a page of the host's blocks, newest first.
	InquiryBlocks(ctx context.Context, hostOrgID uuid.UUID, after *BlockKey, limit int) ([]InquiryBlock, error)
}

// inquiryReportStore is the report part of the inquiries (BE-292;
// club_inquiry_reports, club_inquiry_report_messages): what a report keeps
// for the moderators. Written once with the report and never updated
// (app_rw has no UPDATE); it goes with the feed's report row (CASCADE).
type inquiryReportStore interface {
	// InsertInquiryReport writes the report's context and its messages (the
	// reported one among them, at most MessageReportContext+1) in the
	// transaction carried by ctx.
	InsertInquiryReport(ctx context.Context, r InquiryReport, msgs []ReportedInquiryMessage) error
	// InquiryReport returns the context of report reportID and its messages,
	// oldest first, or ErrNotFound (no report on an inquiry, or gone).
	InquiryReport(ctx context.Context, reportID uuid.UUID) (InquiryReport, []ReportedInquiryMessage, error)
	// InquiryReportParties returns who has a stake in the reports among ids;
	// a report on something else is absent.
	InquiryReportParties(ctx context.Context, ids []uuid.UUID) ([]InquiryReportParty, error)
	// CountReportedInquiryMessagesBy counts the kept messages the user wrote
	// (KVKK erasure: retained with their report).
	CountReportedInquiryMessagesBy(ctx context.Context, userID uuid.UUID) (int, error)
}
