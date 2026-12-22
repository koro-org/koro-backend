package messaging

import (
	"time"

	"koro/internal/platform/httpx"
)

// ClubInquiryStatusDTO tells a panel whether the inquiries are open
// (BE-289) and whether the session lacks the MFA they need (BE-304).
type ClubInquiryStatusDTO struct {
	Enabled     bool `json:"enabled" doc:"false: the feature is closed; every other club inquiry operation answers 404 and no entry point is shown"`
	MFARequired bool `json:"mfa_required,omitempty" doc:"true: the feature is open, but this session has not passed the multi-factor authentication the caller's role needs; every other club inquiry operation answers 403 authz.mfa_required until it does. Absent otherwise, also while the feature is closed"`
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
	Status              string               `json:"status" enum:"sent,seen,accepted,declined,withdrawn,expired" doc:"seen: the host opened it. An unanswered inquiry past expires_at reads as expired. An accepted one stays accepted once its correspondence ended (ended_at)"`
	ExpiresAt           time.Time            `json:"expires_at" doc:"The host answers until then (30 days)"`
	RespondedAt         *time.Time           `json:"responded_at,omitempty" doc:"When the host accepted or declined"`
	EndedAt             *time.Time           `json:"ended_at,omitempty" doc:"An accepted inquiry whose correspondence a side ended (BE-292): nobody writes in it any more"`
	EndedBy             string               `json:"ended_by,omitempty" enum:"company,host" doc:"With ended_at: the side that ended it"`
	CompanyBlocked      *bool                `json:"company_blocked,omitempty" doc:"The host's view only: it takes no inquiry from this company (blockClubInquiryCompany). The company is never told"`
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

// ClubInquiryCountsDTO are the numbers of a panel's menu (BE-292).
type ClubInquiryCountsDTO struct {
	UnreadCount    int `json:"unread_count" doc:"Inquiries with messages of the other side the organization has not opened"`
	WaitingCount   int `json:"waiting_count" doc:"Inquiries the host has not answered: a club or university has them to answer, a company waits for them"`
	AttentionCount int `json:"attention_count" doc:"The badge: inquiries the organization has something to do in. A club or university: unread or waiting (the two overlap: do not add them up); a company: unread"`
}

// ClubInquiryBlockDTO is a company the club or university takes no inquiry
// from (BE-292).
type ClubInquiryBlockDTO struct {
	Company   ClubInquiryOrgDTO `json:"company"`
	CreatedAt time.Time         `json:"created_at"`
}

// ClubInquiryBlockList is a page of listClubInquiryBlocks, newest first.
type ClubInquiryBlockList struct {
	Items      []ClubInquiryBlockDTO `json:"items"`
	NextCursor string                `json:"next_cursor,omitempty"`
}

// ReportedInquiryMessageDTO is one kept message of a report on an inquiry:
// the side, never who wrote it.
type ReportedInquiryMessageDTO struct {
	MessageID  string    `json:"message_id" format:"uuid"`
	SenderSide string    `json:"sender_side" enum:"company,host"`
	Reported   bool      `json:"reported" doc:"The reported message"`
	Text       string    `json:"text"`
	SentAt     time.Time `json:"sent_at"`
}

// ReportedInquiryDTO is a report on an inquiry as a moderator reads it
// (adminGetReportedInquiry; BE-292). It names no person.
type ReportedInquiryDTO struct {
	ReportID      string                      `json:"report_id" format:"uuid"`
	ClubInquiryID string                      `json:"club_inquiry_id" format:"uuid" doc:"The inquiry (it may be gone: it is kept 12 months after its last activity); the same on every report about it"`
	ReportedSide  string                      `json:"reported_side" enum:"company,host" doc:"Who wrote the reported message"`
	Company       ClubInquiryOrgDTO           `json:"company"`
	CompanyStatus string                      `json:"company_status,omitempty" enum:"pending_review,active,suspended,closed"`
	Host          ClubInquiryOrgDTO           `json:"host" doc:"The club or university"`
	HostStatus    string                      `json:"host_status,omitempty" enum:"pending_review,active,suspended,closed"`
	Subject       string                      `json:"subject" doc:"The inquiry's subject, written by the company"`
	TakenAt       time.Time                   `json:"taken_at" doc:"When the report was filed (the messages as they stood then)"`
	Messages      []ReportedInquiryMessageDTO `json:"messages" doc:"The reported message and at most 5 before it, oldest first"`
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
	if q.EndedBySide != nil {
		d.EndedAt, d.EndedBy = utc(q.EndedAt()), string(*q.EndedBySide)
	}
	if v.Side == InquiryCompany {
		d.RemainingUnanswered = new(q.CompanyRemaining())
	} else {
		d.CompanyBlocked = new(v.CompanyBlocked)
	}
	return d
}

// ToClubInquiryMessageDTO is the view of m, the same for both sides.
func ToClubInquiryMessageDTO(m InquiryMessage) ClubInquiryMessageDTO {
	return ClubInquiryMessageDTO{MessageID: m.ID.String(), SenderSide: string(m.SenderSide), Text: m.Body, CreatedAt: m.CreatedAt.UTC()}
}

// ToClubInquiryBlockDTO is the view of b.
func ToClubInquiryBlockDTO(b InquiryBlockView) ClubInquiryBlockDTO {
	return ClubInquiryBlockDTO{Company: inquiryOrgDTO(b.Company), CreatedAt: b.CreatedAt.UTC()}
}

// ToReportedInquiryDTO is the moderators' view of v.
func ToReportedInquiryDTO(v ReportedInquiryView) ReportedInquiryDTO {
	r := v.Report
	d := ReportedInquiryDTO{
		ReportID: r.ReportID.String(), ClubInquiryID: r.InquiryID.String(), ReportedSide: string(r.ReportedSide),
		Company: inquiryOrgDTO(v.Company), CompanyStatus: string(v.CompanyStatus), Host: inquiryOrgDTO(v.Host),
		HostStatus: string(v.HostStatus), Subject: r.Subject, TakenAt: r.TakenAt.UTC(),
		Messages: make([]ReportedInquiryMessageDTO, len(v.Messages)),
	}
	for i, m := range v.Messages {
		d.Messages[i] = ReportedInquiryMessageDTO{MessageID: m.MessageID.String(), SenderSide: string(m.SenderSide),
			Reported: m.MessageID == r.MessageID, Text: m.Body, SentAt: m.SentAt.UTC()}
	}
	return d
}
