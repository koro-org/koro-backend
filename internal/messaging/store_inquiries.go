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
	// LockOpenInquiry is the open inquiry of t (sent, seen, accepted), held;
	// ErrNotFound without one.
	LockOpenInquiry(ctx context.Context, t InquiryTarget) (Inquiry, error)
	// SaveInquiry writes the changing columns of a locked inquiry: the
	// status, the answer, the closing, the counts and the last activity.
	SaveInquiry(ctx context.Context, q Inquiry) (Inquiry, error)
	// ListInquiries returns a page of q, last activity first.
	ListInquiries(ctx context.Context, q InquiryQuery) ([]Inquiry, error)
	// DueInquiries row-locks up to limit unanswered inquiries whose
	// expires_at is at or before now, skipping rows another worker holds,
	// oldest expiry first.
	DueInquiries(ctx context.Context, now time.Time, limit int) ([]Inquiry, error)

	// InsertInquiryMessage writes a message.
	InsertInquiryMessage(ctx context.Context, m InquiryMessage) (InquiryMessage, error)
	// InquiryMessageIn returns the message id of the inquiry or ErrNotFound.
	InquiryMessageIn(ctx context.Context, inquiryID, id uuid.UUID) (InquiryMessage, error)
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
