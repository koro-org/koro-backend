package messaging

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"koro/internal/authz"
	"koro/internal/feed"
	"koro/internal/platform/httpx"
	"koro/internal/platform/httpx/op"
	"koro/internal/platform/idempotency"
)

// registerInquiryReports adds the 3 operations of the reports on an inquiry
// (BE-292): the report on each path and the moderators' read.
func registerInquiryReports(api huma.API, h handler) {
	const description = "A message of the other side (422 for your own side's); without message_id its newest one, the inquiry as " +
		"it stands (422 while the other side has written nothing). The report joins the platform's moderation queue " +
		"(adminListReports, target_type club_inquiry_message); the subject, the message and at most 5 before it are kept with it, " +
		"and a moderator reads only those, each time with a recorded justification. The other side is never told. A user has one " +
		"open report per message: reporting it again returns that report (200) and its first copy. A closed inquiry can be " +
		"reported too."
	report := op.Meta{Action: string(authz.MessagingClubInquiryMessageReport), Surface: op.SurfaceOrg,
		Idempotency: op.IdempotencyOptional, Responses: []op.Response{feed.ReportRepeatedResponse}}
	op.Register(api, "messaging", huma.Operation{
		OperationID: "reportClubInquiry", Method: http.MethodPost, Path: "/orgs/{org_id}/club-inquiries/{inquiry_id}/report",
		DefaultStatus: http.StatusCreated, Summary: "Report a club's or university's message in an inquiry of the company",
		Description: description + closedInquiries,
	}, report, h.reportSentInquiry)
	op.Register(api, "messaging", huma.Operation{
		OperationID: "reportReceivedClubInquiry", Method: http.MethodPost, Path: "/orgs/{org_id}/received-inquiries/{inquiry_id}/report",
		DefaultStatus: http.StatusCreated, Summary: "Report a received inquiry or one of the company's messages in it",
		Description: description + closedInquiries,
	}, report, h.reportReceivedInquiry)

	op.Register(api, "messaging", huma.Operation{
		OperationID: "adminGetReportedInquiry", Method: http.MethodGet, Path: "/admin/reports/{report_id}/club-inquiry",
		Summary: "Read what a report on an inquiry kept",
		Description: "The moderators' only view of an inquiry: its subject, the reported message and at most 5 before it, as they " +
			"stood when the report was filed (oldest first). It names the two organizations and the side of each message, never a " +
			"person. Every read needs X-Koro-Access-Reason and is recorded with it (audit, messaging.message_report.read); nobody " +
			"is notified. A report on something else (adminGetReportedMessages for a conversation), or gone, is 404. No member of " +
			"either organization, nor the message's writer or the reporter, reads it (403, also for platform admins); once the " +
			"report is resolved only a platform admin does (a moderator: 403)." + closedInquiries,
	}, op.Meta{Action: string(authz.MessagingMessageReportRead), Surface: op.SurfaceAdmin, RateLimit: op.RateBreakGlass, AccessReasonRequired: true},
		h.reportedInquiry)
}

// ReportClubInquiryBody is the request of report{,Received}ClubInquiry.
type ReportClubInquiryBody struct {
	MessageID string `json:"message_id,omitempty" format:"uuid" doc:"The reported message; without it the other side's newest one"`
	feed.ReportReasonBody
}

type reportInquiryInput struct {
	idempotency.OptionalHeader
	InquiryPath
	Body ReportClubInquiryBody
}

func (h handler) reportSentInquiry(ctx context.Context, in *reportInquiryInput) (*reportOutput, error) {
	return h.reportInquiry(ctx, InquiryFrom(in.org()), in)
}

func (h handler) reportReceivedInquiry(ctx context.Context, in *reportInquiryInput) (*reportOutput, error) {
	return h.reportInquiry(ctx, InquiryTo(in.org()), in)
}

func (h handler) reportInquiry(ctx context.Context, p InquiryParty, in *reportInquiryInput) (*reportOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	message, err := httpx.OptID("body.message_id", in.Body.MessageID)
	if err != nil {
		return nil, err
	}
	return reportOut(h.svc.ReportInquiry(ctx, a, p, in.inquiry(), InquiryReportInput{MessageID: message,
		Reason: feed.ReportReason(in.Body.Reason), Details: in.Body.Details}))
}

// ---- adminGetReportedInquiry

type reportedInquiryOutput struct{ Body ReportedInquiryDTO }

func (h handler) reportedInquiry(ctx context.Context, in *reportedMessagesInput) (*reportedInquiryOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	v, err := h.svc.ReportedInquiry(ctx, a, httpx.ParseID(in.ReportID), in.AccessReason.String())
	if err != nil {
		return nil, err
	}
	return &reportedInquiryOutput{Body: ToReportedInquiryDTO(v)}, nil
}
