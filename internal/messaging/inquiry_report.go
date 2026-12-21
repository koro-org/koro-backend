package messaging

import (
	"context"
	"errors"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/feed"
	"koro/internal/orgs"
	"koro/internal/platform/httpx"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/problem"
)

// Reports on the messages of an inquiry (BE-292), the rules of the message
// reports (BE-162b, Q-43; message_report.go) between two organizations: a
// member who acts for one side reports a message of the other. The report is
// a content report of the platform's moderation queue (feed, target_type
// club_inquiry_message); the subject, the reported message and at most
// MessageReportContext messages before it are copied here in the report's
// transaction, because the inquiry goes 12 months after its last activity
// while the report lives until 12 months after its resolution.
//
// A moderator reads that copy only, one report at a time, each read with a
// justification and an audit record. It names the two organizations and the
// side of each message, never a person: the parties wrote under their
// organization's name and the measure is the organization's (a warning, its
// suspension). Who wrote a message is in the audit records of the inquiry's
// own acts, which only the trail's readers open, a read of its own.
// Neither side learns of a report: no event, notice or record of the other
// organization speaks of it.

// InquiryReport is a club_inquiry_reports row (000224): the context of a
// content report on a message of an inquiry, copied from the inquiry when
// the report was filed (06 H-38) and never changed. ReportID is the feed's
// content_reports row; the copy goes with it and outlives the inquiry.
type InquiryReport struct {
	ReportID     uuid.UUID   `gorm:"type:uuid;column:report_id;primaryKey"`
	MessageID    uuid.UUID   `gorm:"type:uuid;column:message_id"`
	InquiryID    uuid.UUID   `gorm:"type:uuid;column:inquiry_id"`
	OrgID        uuid.UUID   `gorm:"type:uuid;column:org_id"` // the company
	HostOrgID    uuid.UUID   `gorm:"type:uuid;column:host_org_id"`
	ReportedSide InquirySide `gorm:"column:reported_side"`
	Subject      string      `gorm:"column:subject"`
	TakenAt      time.Time   `gorm:"column:taken_at"`
}

// TableName implements gorm's Tabler.
func (InquiryReport) TableName() string { return "club_inquiry_reports" }

// ReportedInquiryMessage is a club_inquiry_report_messages row: one message
// of a report's context as it was written. SenderUserID (nil: erased before
// the report) is never shown: it keeps the writer away from the report and
// lets the KVKK erasure count what stays.
type ReportedInquiryMessage struct {
	ReportID     uuid.UUID   `gorm:"type:uuid;column:report_id;primaryKey"`
	MessageID    uuid.UUID   `gorm:"type:uuid;column:message_id;primaryKey"`
	SenderSide   InquirySide `gorm:"column:sender_side"`
	SenderUserID *uuid.UUID  `gorm:"type:uuid;column:sender_user_id"`
	Body         string      `gorm:"column:body"`
	SentAt       time.Time   `gorm:"column:sent_at"`
}

// TableName implements gorm's Tabler.
func (ReportedInquiryMessage) TableName() string { return "club_inquiry_report_messages" }

// InquiryReportParty is who has a stake in a report on an inquiry besides
// its reporter: the two organizations and the writer of the reported message
// (nil: erased).
type InquiryReportParty struct {
	ReportID     uuid.UUID  `gorm:"type:uuid;column:report_id"`
	OrgID        uuid.UUID  `gorm:"type:uuid;column:org_id"`
	HostOrgID    uuid.UUID  `gorm:"type:uuid;column:host_org_id"`
	WriterUserID *uuid.UUID `gorm:"type:uuid;column:writer_user_id"`
}

// party is p as the feed decides on it (feed.MessageReportParties).
func (p InquiryReportParty) party() feed.MessageReportParty {
	out := feed.MessageReportParty{OrgID: p.OrgID, HostOrgID: p.HostOrgID}
	if p.WriterUserID != nil {
		out.WriterUserID = *p.WriterUserID
	}
	return out
}

// InquiryReportInput is report{,Received}ClubInquiry's body.
type InquiryReportInput struct {
	// MessageID is the reported message, of the other side; nil reports the
	// inquiry as it stands: the other side's newest message.
	MessageID *uuid.UUID
	Reason    feed.ReportReason
	Details   string
}

// ReportedInquiryView is a report on an inquiry as a moderator reads it: the
// kept context, the two organizations and their status now ("" when gone),
// the kept messages oldest first.
type ReportedInquiryView struct {
	Report        InquiryReport
	Company       InquiryOrg
	CompanyStatus orgs.Status
	Host          InquiryOrg
	HostStatus    orgs.Status
	Messages      []ReportedInquiryMessage
}

// InquiryReporting is the report part of the inquiries in Service (BE-292),
// behind the feature's gate like ClubInquiries, the moderators' read too.
type InquiryReporting interface {
	// ReportInquiry is reportClubInquiry / reportReceivedClubInquiry
	// (messaging.club_inquiry_message.report): Created is false when the
	// caller's open report on the message is returned (its first copy
	// stays).
	ReportInquiry(ctx context.Context, a authz.Actor, p InquiryParty, id uuid.UUID, in InquiryReportInput) (feed.ReportResult, error)
	// ReportedInquiry is adminGetReportedInquiry
	// (messaging.message_report.read): reason is the X-Koro-Access-Reason
	// justification (10–500 characters, 422 without it), audited with the
	// read.
	ReportedInquiry(ctx context.Context, a authz.Actor, reportID uuid.UUID, reason string) (ReportedInquiryView, error)
}

// ReportInquiry implements Service. Order: the inquiry on p's path in any
// state (a closed one is reported too, and a suspended organization's member
// may report: it is a person's right, no act of the organization) → the
// message, of the other side (422) → the copy (the message and the
// MessageReportContext before it) → in one transaction with the optional
// Idempotency-Key: the feed's report (or the caller's open one: nothing else
// is written) → the copy → the audit record in the own organization's trail
// (IDs and the reason's code only).
func (s *service) ReportInquiry(ctx context.Context, a authz.Actor, p InquiryParty, id uuid.UUID, in InquiryReportInput) (feed.ReportResult, error) {
	q, _, err := s.inquiryOf(ctx, a, authz.MessagingClubInquiryMessageReport, p, id)
	if err != nil {
		return feed.ReportResult{}, err
	}
	if s.d.Reports == nil {
		return feed.ReportResult{}, problem.ErrUnavailable
	}
	m, err := s.reportedMessage(ctx, q, p.Side.other(), in.MessageID)
	if err != nil {
		return feed.ReportResult{}, err
	}
	before, err := s.inquiries().InquiryMessages(ctx, q.ID, &m.ID, MessageReportContext)
	if err != nil {
		return feed.ReportResult{}, err
	}
	hash, err := idempotency.Hash(struct {
		Op   string
		ID   uuid.UUID
		Side InquirySide
		In   InquiryReportInput
	}{"report_club_inquiry", q.ID, p.Side, in})
	if err != nil {
		return feed.ReportResult{}, err
	}
	taken := s.now()
	res, _, err := idempotency.Do(ctx, s.d.Idempotency, hash, func(ctx context.Context) (feed.ReportResult, error) {
		res, err := s.d.Reports.FileMessageReport(ctx, a, feed.MessageReportInput{Target: feed.TargetInquiryMessage, MessageID: m.ID,
			Reason: in.Reason, Details: in.Details})
		if err != nil || !res.Created {
			return res, err
		}
		kept := make([]ReportedInquiryMessage, 0, len(before)+1)
		for _, k := range append(before, m) {
			kept = append(kept, ReportedInquiryMessage{ReportID: res.ID, MessageID: k.ID, SenderSide: k.SenderSide,
				SenderUserID: k.SenderUserID, Body: k.Body, SentAt: k.CreatedAt})
		}
		if err := s.inquiryReports().InsertInquiryReport(ctx, InquiryReport{ReportID: res.ID, MessageID: m.ID, InquiryID: q.ID,
			OrgID: q.OrgID, HostOrgID: q.HostOrgID, ReportedSide: m.SenderSide, Subject: q.Subject, TakenAt: taken}, kept); err != nil {
			return feed.ReportResult{}, err
		}
		return res, s.d.Audit.Log(ctx, inquiryEvent(authz.MessagingClubInquiryMessageReport, q, p.Side, map[string]any{
			"report_id": res.ID.String(), "message_id": m.ID.String(), "reason": string(in.Reason), "kept_messages": len(kept),
		}).By(a))
	})
	return res, err
}

// reportedMessage is the message id of side in q, or its newest one without
// an id (422 when there is none, or it is another's).
func (s *service) reportedMessage(ctx context.Context, q Inquiry, side InquirySide, id *uuid.UUID) (InquiryMessage, error) {
	if id == nil {
		m, err := s.inquiries().LatestInquiryMessage(ctx, q.ID, side)
		if errors.Is(err, ErrNotFound) {
			return InquiryMessage{}, problem.Field("body.message_id", "the other side has written no message to report")
		}
		return m, err
	}
	m, err := s.inquiries().InquiryMessageIn(ctx, q.ID, *id)
	switch {
	case errors.Is(err, ErrNotFound):
		return InquiryMessage{}, problem.Field("body.message_id", "must be a message of this inquiry")
	case err != nil:
		return InquiryMessage{}, err
	case m.SenderSide != side:
		return InquiryMessage{}, problem.Field("body.message_id", "must be a message of the other side of the inquiry")
	}
	return m, nil
}

// ReportedInquiry implements Service, in the order of ReportedMessages: the
// gate → authz on the admin surface → the justification (422) → the report's
// copy (404 for a report on something else, or gone) → the decision on the
// report itself (403 with a denied record: a member of either organization,
// the message's writer or the reporter; a resolved report is a platform
// admin's) → the audit record of the read, before anything is returned (no
// org scope: neither organization's trail shows it).
func (s *service) ReportedInquiry(ctx context.Context, a authz.Actor, reportID uuid.UUID, reason string) (ReportedInquiryView, error) {
	if err := s.inquiriesOpen(); err != nil {
		return ReportedInquiryView{}, err
	}
	if err := authz.Can(ctx, a, authz.MessagingMessageReportRead, authz.Resource{Type: authz.TypeAdminSurface}); err != nil {
		return ReportedInquiryView{}, err
	}
	reason, err := httpx.RequireAccessReason(reason)
	if err != nil {
		return ReportedInquiryView{}, err
	}
	if s.d.Reports == nil {
		return ReportedInquiryView{}, problem.ErrUnavailable
	}
	r, msgs, err := s.inquiryReports().InquiryReport(ctx, reportID)
	if err != nil {
		return ReportedInquiryView{}, err
	}
	facts, err := s.d.Reports.MessageReportFacts(ctx, reportID)
	if err != nil {
		return ReportedInquiryView{}, err
	}
	if err := s.canReadReported(ctx, a, inquiryReportResource(r, msgs, facts), reason); err != nil {
		return ReportedInquiryView{}, err
	}
	cards, err := s.inquiryOrgs(ctx, []uuid.UUID{r.OrgID, r.HostOrgID})
	if err != nil {
		return ReportedInquiryView{}, err
	}
	id := r.ReportID
	if err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		return s.d.Audit.Log(ctx, audit.Event{
			Action: string(authz.MessagingMessageReportRead), Outcome: audit.Success, ResourceType: authz.TypeContentReport,
			ResourceID: &id, Reason: reason, Metadata: map[string]any{
				"club_inquiry_id": r.InquiryID.String(), "message_id": r.MessageID.String(), "company_org_id": r.OrgID.String(),
				"host_org_id": r.HostOrgID.String(), "messages": len(msgs), "report_status": string(facts.Status),
			},
		}.By(a))
	}); err != nil {
		return ReportedInquiryView{}, err
	}
	host := cards.orgs[r.HostOrgID]
	return ReportedInquiryView{Report: r, Messages: msgs, Company: cards.card(r.OrgID, orgs.KindCompany),
		CompanyStatus: cards.orgs[r.OrgID].Status, Host: cards.card(r.HostOrgID, host.Kind), HostStatus: host.Status}, nil
}

// inquiryReportResource is the authz view of a report on an inquiry: its
// reporter, both organizations and the writer of the reported message, as
// the feed sees it in the queue (InquiryReportParty).
func inquiryReportResource(r InquiryReport, msgs []ReportedInquiryMessage, facts feed.MessageReportFacts) authz.Resource {
	var writer *uuid.UUID
	for _, m := range msgs {
		if m.MessageID == r.MessageID {
			writer = m.SenderUserID
		}
	}
	org := r.OrgID
	res := authz.ContentReportResource(r.ReportID, facts.ReporterUserID, string(facts.Status), &org, writer)
	res.Attrs[authz.AttrReportHostOrg] = r.HostOrgID.String()
	return res
}
