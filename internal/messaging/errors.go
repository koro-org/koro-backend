package messaging

import "koro/internal/platform/problem"

// Errors of the messaging module (05 §4.2; 04 §1.10, §2.9). The org status
// rules of 03 §2.3 reuse the orgs codes (orgs.ErrOrgSuspended,
// orgs.ErrOrgNotVerified), the quota entitlements.ErrNoEntitlement and the
// acceptance of a student without an active verification
// students.ErrVerificationRequired: a code is registered once (06 H-52).
var (
	// ErrNotFound: everything a company may not tell apart (03 k19: a
	// pseudonym that resolves to nobody, a student who is not discoverable,
	// a minor, a student who blocked the company or declined it within 90
	// days) and another org's or another student's request (IDOR).
	ErrNotFound = problem.ErrNotFound
	// ErrInvalidState: the request is no longer pending (answered,
	// withdrawn or past its 14 days) and the change needs a pending one.
	ErrInvalidState = problem.New(problem.Conflict, "messaging.invalid_state",
		"The current status does not allow this change")
	// ErrRequestPending: the company already has a pending request to the
	// student (contact_requests_pending_uq); it waits for the answer, is
	// withdrawn or expires first.
	ErrRequestPending = problem.New(problem.Conflict, "messaging.request_pending",
		"A pending contact request to this student exists")
	// ErrConversationClosed: the conversation is closed (by either side,
	// or because the student blocked the company) or its company is gone;
	// it takes no message (BE-162).
	ErrConversationClosed = problem.New(problem.Conflict, "messaging.conversation_closed",
		"The conversation is closed")
	// ErrAwaitingReply: the company sent MaxCompanyUnanswered messages
	// since the student's last one and waits for the reply (BE-162).
	ErrAwaitingReply = problem.New(problem.Conflict, "messaging.awaiting_reply",
		"Wait for the student's reply before sending more messages")

	// The inquiries of companies to clubs and universities (BE-289). An
	// inquiry whose status does not allow the change is ErrInvalidState, a
	// message in a closed one ErrConversationClosed.

	// ErrInquiryOpen: the company already has an open inquiry (sent, seen,
	// or accepted and not ended) about the event, or to the host without an
	// event; it goes on in that one.
	ErrInquiryOpen = problem.New(problem.Conflict, "messaging.inquiry_open",
		"An open inquiry to this organization about the same subject exists")
	// ErrInquiryNotTaken: the host takes no such inquiry from the company now:
	// it declined one without an event within InquiryDeclineCooldown, or it
	// blocked the company (BE-292). One answer for both, without a date or a
	// reason, as the contact requests' 404: the answer never names a block,
	// which is not a promise that the company cannot infer one.
	ErrInquiryNotTaken = problem.New(problem.Conflict, "messaging.inquiry_not_taken",
		"The organization is not taking this inquiry now")
	// ErrInquiryDailyLimit: the company wrote MaxInquiriesPerDay inquiries
	// today (Europe/Istanbul).
	ErrInquiryDailyLimit = problem.New(problem.RateLimited, "messaging.inquiry_daily_limit",
		"The company has reached its daily number of inquiries")
	// ErrInquiryHostUnmanaged: nobody can answer for the host on Koro: a
	// club that is not claimed, a club or university without an active
	// administrator or that is not active, an org of another kind.
	ErrInquiryHostUnmanaged = problem.New(problem.Invalid, "messaging.inquiry_host_unmanaged",
		"The organization is not managed on Koro yet")
	// ErrInquiryEvent: the event is not public and published (or over), or
	// its organiser is no club or university.
	ErrInquiryEvent = problem.New(problem.Invalid, "messaging.inquiry_event_not_open",
		"An inquiry cannot be sent about this event")
	// ErrInquiryAwaitingReply: the company sent MaxInquiryUnanswered
	// messages since the host's last answer or message.
	ErrInquiryAwaitingReply = problem.New(problem.Conflict, "messaging.inquiry_awaiting_reply",
		"Wait for the organization's answer before sending more messages")
)
