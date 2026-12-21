package domainevent

import "uuid"

// Topics of the messaging module (01 §6.2). Owner: messaging tickets.
const (
	TopicContactRequestCreated = "contact_request.created"
	TopicContactRequestClosed  = "contact_request.closed"
	// TopicConversationMessageSent: a message in the conversation of an
	// accepted contact request (BE-162).
	TopicConversationMessageSent = "conversation.message_sent"
	// A company's inquiry to a club or university (BE-289; written only
	// while MESSAGING_CLUB_INQUIRIES_ENABLED is true).
	TopicClubInquiryCreated     = "club_inquiry.created"
	TopicClubInquiryAnswered    = "club_inquiry.answered"
	TopicClubInquiryMessageSent = "club_inquiry.message_sent"
)

var _ = register(
	spec("messaging", Outbox, ContactRequestCreated{}),
	spec("messaging", Outbox, ContactRequestClosed{}),
	spec("messaging", Outbox, ConversationMessageSent{}),
	spec("messaging", Outbox, ClubInquiryCreated{}),
	spec("messaging", Outbox, ClubInquiryAnswered{}),
	spec("messaging", Outbox, ClubInquiryMessageSent{}),
)

// ContactRequestCreated: the student is notified (the message body never
// enters the notification or the event).
type ContactRequestCreated struct {
	ContactRequestID uuid.UUID `json:"contact_request_id"`
	OrgID            uuid.UUID `json:"org_id"`
	StudentUserID    uuid.UUID `json:"student_user_id"`
}

// Topic implements Payload.
func (ContactRequestCreated) Topic() string { return TopicContactRequestCreated }

// ContactRequestClosed: Outcome is accepted | declined | expired (a status of
// contact_requests; a decline carries no reason; a withdrawal emits nothing).
type ContactRequestClosed struct {
	ContactRequestID uuid.UUID `json:"contact_request_id"`
	OrgID            uuid.UUID `json:"org_id"`
	Outcome          string    `json:"outcome"`
}

// Topic implements Payload.
func (ContactRequestClosed) Topic() string { return TopicContactRequestClosed }

// ConversationMessageSent: the other side of the conversation is notified
// (BE-162). SenderSide is student | company; the message text never enters
// the event or the notification.
type ConversationMessageSent struct {
	ConversationID uuid.UUID `json:"conversation_id"`
	MessageID      uuid.UUID `json:"message_id"`
	OrgID          uuid.UUID `json:"org_id"`
	SenderSide     string    `json:"sender_side"`
}

// Topic implements Payload.
func (ConversationMessageSent) Topic() string { return TopicConversationMessageSent }

// ClubInquiryCreated: a company wrote to a club or university (BE-289); the
// host's members are notified and the company's follow-up record moves on
// (pipeline). The subject and the text never enter the event.
type ClubInquiryCreated struct {
	ClubInquiryID uuid.UUID `json:"club_inquiry_id"`
	OrgID         uuid.UUID `json:"org_id"`
	HostOrgID     uuid.UUID `json:"host_org_id"`
}

// Topic implements Payload.
func (ClubInquiryCreated) Topic() string { return TopicClubInquiryCreated }

// ClubInquiryAnswered: Outcome is accepted | declined (BE-289). Who
// answered never enters the event.
type ClubInquiryAnswered struct {
	ClubInquiryID uuid.UUID `json:"club_inquiry_id"`
	OrgID         uuid.UUID `json:"org_id"`
	HostOrgID     uuid.UUID `json:"host_org_id"`
	Outcome       string    `json:"outcome"`
}

// Topic implements Payload.
func (ClubInquiryAnswered) Topic() string { return TopicClubInquiryAnswered }

// ClubInquiryMessageSent: a later message of an inquiry (BE-289).
// SenderSide is company | host; FirstUnread tells that the other side had
// read everything before it, so an unread run is notified once.
type ClubInquiryMessageSent struct {
	ClubInquiryID uuid.UUID `json:"club_inquiry_id"`
	MessageID     uuid.UUID `json:"message_id"`
	OrgID         uuid.UUID `json:"org_id"`
	HostOrgID     uuid.UUID `json:"host_org_id"`
	SenderSide    string    `json:"sender_side"`
	FirstUnread   bool      `json:"first_unread"`
}

// Topic implements Payload.
func (ClubInquiryMessageSent) Topic() string { return TopicClubInquiryMessageSent }
