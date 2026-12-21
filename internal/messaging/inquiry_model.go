package messaging

import (
	"time"
	"uuid"

	"koro/internal/orgs"
)

// InquiryStatus is club_inquiries.status (BE-289; 02 §14 doc patch).
type InquiryStatus string

// Inquiry statuses. sent and seen wait for the host's answer; an accepted
// inquiry is the correspondence of the two organizations; the others are
// closed for good.
const (
	InquirySent      InquiryStatus = "sent"
	InquirySeen      InquiryStatus = "seen" // the host opened it
	InquiryAccepted  InquiryStatus = "accepted"
	InquiryDeclined  InquiryStatus = "declined"
	InquiryWithdrawn InquiryStatus = "withdrawn"
	InquiryExpired   InquiryStatus = "expired"
)

// Valid reports whether s is a status of the CHECK.
func (s InquiryStatus) Valid() bool {
	switch s {
	case InquirySent, InquirySeen, InquiryAccepted, InquiryDeclined, InquiryWithdrawn, InquiryExpired:
		return true
	}
	return false
}

// Waiting reports whether the host has not answered yet.
func (s InquiryStatus) Waiting() bool { return s == InquirySent || s == InquirySeen }

// Open reports the statuses of the uniqueness (one open inquiry per
// company, host and event).
func (s InquiryStatus) Open() bool { return s.Waiting() || s == InquiryAccepted }

// InquiryTopic is club_inquiries.topic: what the company writes about.
type InquiryTopic string

// Topics (design §5.3).
const (
	TopicSponsorship   InquiryTopic = "sponsorship"
	TopicBooth         InquiryTopic = "booth"
	TopicSpeaker       InquiryTopic = "speaker"
	TopicCollaboration InquiryTopic = "collaboration"
	TopicOther         InquiryTopic = "other"
)

// Valid reports whether t is a topic of the CHECK.
func (t InquiryTopic) Valid() bool {
	switch t {
	case TopicSponsorship, TopicBooth, TopicSpeaker, TopicCollaboration, TopicOther:
		return true
	}
	return false
}

// InquirySide is a party of an inquiry: the company that wrote or the host
// (a club or a university), each acting through its panel members and
// always shown under the organization's name.
type InquirySide string

// Sides (club_inquiry_messages.sender_side).
const (
	InquiryCompany InquirySide = "company"
	InquiryHost    InquirySide = "host"
)

// other is the counterpart of s.
func (s InquirySide) other() InquirySide {
	if s == InquiryCompany {
		return InquiryHost
	}
	return InquiryCompany
}

// Inquiry is a club_inquiries row. OrgID is the company of the path; the
// host comes from the event's row when there is an event (06 H-38), whose
// title stays as a snapshot. SenderUserID and RespondedByUserID are nil
// once their account is erased and never leave the module but for the
// audit, the notices and the KVKK provider. created_at and updated_at come
// from the column defaults and the touch trigger.
type Inquiry struct {
	ID                 uuid.UUID     `gorm:"type:uuid;column:id;primaryKey"`
	OrgID              uuid.UUID     `gorm:"type:uuid;column:org_id"`
	HostOrgID          uuid.UUID     `gorm:"type:uuid;column:host_org_id"`
	HostOrgKind        orgs.Kind     `gorm:"column:host_org_kind"`
	EventID            *uuid.UUID    `gorm:"type:uuid;column:event_id"`
	EventTitleSnapshot *string       `gorm:"column:event_title_snapshot"`
	Topic              InquiryTopic  `gorm:"column:topic"`
	Subject            string        `gorm:"column:subject"`
	Status             InquiryStatus `gorm:"column:status"`
	SenderUserID       *uuid.UUID    `gorm:"type:uuid;column:sender_user_id"`
	RespondedByUserID  *uuid.UUID    `gorm:"type:uuid;column:responded_by_user_id"`
	RespondedAt        *time.Time    `gorm:"column:responded_at"`
	ClosedAt           *time.Time    `gorm:"column:closed_at"`
	ExpiresAt          time.Time     `gorm:"column:expires_at"`
	CompanyUnanswered  int           `gorm:"column:company_unanswered"`
	CompanyUnread      int           `gorm:"column:company_unread"`
	HostUnread         int           `gorm:"column:host_unread"`
	LastActivityAt     time.Time     `gorm:"column:last_activity_at"`
	CreatedAt          time.Time     `gorm:"column:created_at;->"`
	UpdatedAt          time.Time     `gorm:"column:updated_at;->"`
}

// TableName implements gorm's Tabler.
func (Inquiry) TableName() string { return "club_inquiries" }

// Effective is the status as of now: an unanswered inquiry past its 30 days
// is expired even before messaging.expire_club_inquiries closes it.
func (q Inquiry) Effective(now time.Time) InquiryStatus {
	if q.Status.Waiting() && !now.Before(q.ExpiresAt) {
		return InquiryExpired
	}
	return q.Status
}

// CompanyRemaining is how many more messages the company may send before the
// host answers or writes (never below zero). The one place of the rule:
// the send and the company's remaining_unanswered both read it.
func (q Inquiry) CompanyRemaining() int {
	return max(MaxInquiryUnanswered-q.CompanyUnanswered, 0)
}

// Unread is how many messages of the other side s has not opened.
func (q Inquiry) Unread(s InquirySide) int {
	if s == InquiryCompany {
		return q.CompanyUnread
	}
	return q.HostUnread
}

// org is the organization of side s.
func (q Inquiry) org(s InquirySide) uuid.UUID {
	if s == InquiryCompany {
		return q.OrgID
	}
	return q.HostOrgID
}

// withMessage is q after a message of side s at at: the activity, the other
// side's unread count and the company's unanswered run (ended by the host's
// message).
func (q Inquiry) withMessage(s InquirySide, at time.Time) Inquiry {
	q.LastActivityAt = at
	if s == InquiryCompany {
		q.CompanyUnanswered++
		q.HostUnread++
		return q
	}
	q.CompanyUnanswered = 0
	q.CompanyUnread++
	return q
}

// opened is q after side s read it: nothing is unread, and the host's first
// look turns sent into seen.
func (q Inquiry) opened(s InquirySide) Inquiry {
	if s == InquiryCompany {
		q.CompanyUnread = 0
		return q
	}
	q.HostUnread = 0
	if q.Status == InquirySent {
		q.Status = InquirySeen
	}
	return q
}

// answered is q after the host's answer by user at at: the company's
// unanswered run ends; a decline closes the inquiry.
func (q Inquiry) answered(d Decision, by uuid.UUID, at time.Time) Inquiry {
	q.Status, q.RespondedByUserID, q.RespondedAt = InquiryAccepted, &by, &at
	q.LastActivityAt, q.CompanyUnanswered = at, 0
	if d == DecisionDeclined {
		q.Status, q.ClosedAt = InquiryDeclined, &at
	}
	return q
}

// ended is q withdrawn or expired at at.
func (q Inquiry) ended(st InquiryStatus, at time.Time) Inquiry {
	q.Status, q.ClosedAt, q.LastActivityAt = st, &at, at
	return q
}

// InquiryMessage is a club_inquiry_messages row: immutable once written.
// SenderUserID is nil once the writer's account is erased (the company's
// side only: a host member's messages go with the account).
type InquiryMessage struct {
	ID           uuid.UUID   `gorm:"type:uuid;column:id;primaryKey"`
	InquiryID    uuid.UUID   `gorm:"type:uuid;column:inquiry_id"`
	SenderSide   InquirySide `gorm:"column:sender_side"`
	SenderUserID *uuid.UUID  `gorm:"type:uuid;column:sender_user_id"`
	Body         string      `gorm:"column:body"`
	CreatedAt    time.Time   `gorm:"column:created_at"`
}

// TableName implements gorm's Tabler.
func (InquiryMessage) TableName() string { return "club_inquiry_messages" }

// isUser reports whether an optional user reference is user.
func isUser(id *uuid.UUID, user uuid.UUID) bool { return id != nil && *id == user }

// InquiryKey is the keyset position of an inquiry list: last_activity_at
// DESC, id DESC.
type InquiryKey struct {
	At time.Time
	ID uuid.UUID
}

// InquiryQuery selects the inquiries of OrgID on side Side. Status filters
// by the effective status at Now ("" = any); EventID and HostOrgID narrow a
// company's list; After and Limit page it.
type InquiryQuery struct {
	Side      InquirySide
	OrgID     uuid.UUID
	Status    InquiryStatus
	Now       time.Time
	EventID   *uuid.UUID
	HostOrgID *uuid.UUID
	After     *InquiryKey
	Limit     int
}

// InquiryTarget is who and what an open inquiry is about (the uniqueness).
type InquiryTarget struct {
	OrgID     uuid.UUID
	HostOrgID uuid.UUID
	EventID   *uuid.UUID
}
