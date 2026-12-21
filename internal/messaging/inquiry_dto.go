package messaging

import (
	"time"

	"koro/internal/platform/httpx"
)

// ClubInquiryStatusDTO tells a panel whether the inquiries are open
// (BE-289).
type ClubInquiryStatusDTO struct {
	Enabled bool `json:"enabled" doc:"false: the feature is closed; every other club inquiry operation answers 404 and no entry point is shown"`
}

// ClubInquiryOrgDTO is a party of an inquiry: the organization's public
// card. The people who write for it are never named to the other side.
type ClubInquiryOrgDTO struct {
	OrgID         string `json:"org_id" format:"uuid"`
	Kind          string `json:"kind" enum:"company,club,university"`
	Name          string `json:"name"`
	Slug          string `json:"slug"`
	LogoPublicURL string `json:"logo_public_url,omitempty" doc:"Absent without a public logo (a sensitive club never has one)"`
}

// ClubInquiryEventDTO is the event an inquiry is about.
type ClubInquiryEventDTO struct {
	EventID string `json:"event_id,omitempty" format:"uuid" doc:"Absent once the event is deleted"`
	Title   string `json:"title" doc:"The event's title when the inquiry was sent"`
}

// ClubInquiryDTO is an inquiry as the organization of the path sees it.
type ClubInquiryDTO struct {
	ClubInquiryID       string               `json:"club_inquiry_id" format:"uuid"`
	Company             ClubInquiryOrgDTO    `json:"company"`
	Host                ClubInquiryOrgDTO    `json:"host" doc:"The club or university it was sent to"`
	Event               *ClubInquiryEventDTO `json:"event,omitempty" doc:"Absent on an inquiry sent without an event"`
	Topic               string               `json:"topic" enum:"sponsorship,booth,speaker,collaboration,other"`
	Subject             string               `json:"subject"`
	Status              string               `json:"status" enum:"sent,seen,accepted,declined,withdrawn,expired" doc:"seen: the host opened it. An unanswered inquiry past expires_at reads as expired"`
	ExpiresAt           time.Time            `json:"expires_at" doc:"The host answers until then (30 days)"`
	RespondedAt         *time.Time           `json:"responded_at,omitempty" doc:"When the host accepted or declined"`
	CanSend             bool                 `json:"can_send" doc:"The organization of the path may write now"`
	RemainingUnanswered *int                 `json:"remaining_unanswered,omitempty" minimum:"0" doc:"The company's view only: how many more messages it may send before the host answers or writes"`
	UnreadCount         int                  `json:"unread_count" doc:"The other side's messages the organization of the path has not opened (per organization, not per person)"`
	LastActivityAt      time.Time            `json:"last_activity_at" doc:"The last message, answer or closing"`
	CreatedAt           time.Time            `json:"created_at"`
}

// ClubInquiryList is a page of an inquiry list, last activity first.
type ClubInquiryList struct {
	Items      []ClubInquiryDTO `json:"items"`
	NextCursor string           `json:"next_cursor,omitempty"`
}

// ClubInquiryMessageDTO is a message of an inquiry. It names the side only:
// neither side learns who wrote for the other.
type ClubInquiryMessageDTO struct {
	MessageID  string    `json:"message_id" format:"uuid"`
	SenderSide string    `json:"sender_side" enum:"company,host"`
	Text       string    `json:"text"`
	CreatedAt  time.Time `json:"created_at"`
}

// ClubInquiryThreadDTO is an inquiry with a page of its messages.
type ClubInquiryThreadDTO struct {
	Inquiry    ClubInquiryDTO          `json:"inquiry"`
	Messages   []ClubInquiryMessageDTO `json:"messages" doc:"Newest first; the oldest one is the company's first message"`
	NextCursor string                  `json:"next_cursor,omitempty" doc:"Older messages"`
}

func inquiryOrgDTO(o InquiryOrg) ClubInquiryOrgDTO {
	return ClubInquiryOrgDTO{OrgID: o.ID.String(), Kind: string(o.Kind), Name: o.Name, Slug: o.Slug, LogoPublicURL: o.LogoURL}
}

// ToClubInquiryDTO is the view v of an inquiry.
func ToClubInquiryDTO(v InquiryView) ClubInquiryDTO {
	q := v.Inquiry
	d := ClubInquiryDTO{
		ClubInquiryID: q.ID.String(), Company: inquiryOrgDTO(v.Company), Host: inquiryOrgDTO(v.Host), Topic: string(q.Topic),
		Subject: q.Subject, Status: string(v.Status), ExpiresAt: q.ExpiresAt.UTC(), RespondedAt: utc(q.RespondedAt),
		CanSend: v.CanSend, UnreadCount: q.Unread(v.Side), LastActivityAt: q.LastActivityAt.UTC(), CreatedAt: q.CreatedAt.UTC(),
	}
	if q.EventTitleSnapshot != nil {
		d.Event = &ClubInquiryEventDTO{EventID: httpx.IDStr(q.EventID), Title: *q.EventTitleSnapshot}
	}
	if v.Side == InquiryCompany {
		left := q.CompanyRemaining()
		d.RemainingUnanswered = &left
	}
	return d
}

// ToClubInquiryMessageDTO is the view of m, the same for both sides.
func ToClubInquiryMessageDTO(m InquiryMessage) ClubInquiryMessageDTO {
	return ClubInquiryMessageDTO{MessageID: m.ID.String(), SenderSide: string(m.SenderSide), Text: m.Body, CreatedAt: m.CreatedAt.UTC()}
}
