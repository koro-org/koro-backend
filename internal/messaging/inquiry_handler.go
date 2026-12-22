package messaging

import (
	"context"
	"net/http"
	"uuid"

	"github.com/danielgtaylor/huma/v2"

	"koro/internal/authz"
	"koro/internal/platform/httpx"
	"koro/internal/platform/httpx/op"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/page"
)

// closedInquiries ends the description of every inquiry operation behind
// the gate (BE-289).
const closedInquiries = " Closed (404 for every signed-in user) while MESSAGING_CLUB_INQUIRIES_ENABLED is false " +
	"(getClubInquiryStatus)."

// registerInquiries adds the 13 inquiry operations: six of the company, five
// of the host (a club or university), and the feature's status and the
// counts, which serve the panels of both (BE-289; the ends and the counts
// BE-292).
func registerInquiries(api huma.API, h handler) {
	op.Register(api, "messaging", huma.Operation{
		OperationID: "getClubInquiryStatus", Method: http.MethodGet, Path: "/orgs/{org_id}/club-inquiry-status",
		Summary: "Get whether companies may write to clubs and universities",
		Description: "Answered whether the feature is open or closed, so that a panel shows no entry point to a closed one: " +
			"a company's recruiters and admins, a club's admins, a university's representatives and career staff. " +
			"A role that needs multi-factor authentication is answered without it (mfa_required) and learns nothing else.",
	}, op.Meta{Action: string(authz.MessagingClubInquiryStatusRead), Surface: op.SurfaceOrg}, h.inquiryStatus)

	op.Register(api, "messaging", huma.Operation{
		OperationID: "getClubInquiryCounts", Method: http.MethodGet, Path: "/orgs/{org_id}/club-inquiry-counts",
		Summary: "Count the inquiries that ask for a look",
		Description: "For a panel's menu: the company's own view of what it sent, a club's or university's of what it received " +
			"(the roles of getClubInquiryStatus). Per organization, not per person." + closedInquiries,
	}, op.Meta{Action: string(authz.MessagingClubInquiryCount), Surface: op.SurfaceOrg}, h.inquiryCounts)

	op.Register(api, "messaging", huma.Operation{
		OperationID: "createClubInquiry", Method: http.MethodPost, Path: "/orgs/{org_id}/club-inquiries",
		DefaultStatus: http.StatusCreated,
		Summary:       "Send an inquiry to a club or university",
		Description: "Give exactly one of event_id (a public event that is published or over: its organiser is the host) and " +
			"host_org_id. The company must be active (403 orgs.org_suspended, orgs.org_not_verified). A host nobody " +
			"answers for on Koro (an unclaimed club, no active administrator) is 422 messaging.inquiry_host_unmanaged; " +
			"another event 422 messaging.inquiry_event_not_open. One open inquiry per event, and one per host without an event " +
			"(409 messaging.inquiry_open: find it with listSentClubInquiries). A host that is not taking the inquiry now is " +
			"409 messaging.inquiry_not_taken: among others for 90 days after it declined an inquiry without an event, for the " +
			"next one without an event; the answer never says why. At most 20 inquiries per company and day (Europe/Istanbul; " +
			"429 messaging.inquiry_daily_limit with Retry-After). The host answers within 30 days or the " +
			"inquiry expires. The host sees the company's name, never the person who wrote." + closedInquiries,
	}, op.Meta{
		Action: string(authz.MessagingClubInquiryCreate), Surface: op.SurfaceOrg, Idempotency: op.IdempotencyRequired,
	}, h.createInquiry)

	op.Register(api, "messaging", huma.Operation{
		OperationID: "listSentClubInquiries", Method: http.MethodGet, Path: "/orgs/{org_id}/club-inquiries",
		Summary: "List the company's inquiries to clubs and universities", Description: "Last activity first." + closedInquiries,
	}, op.Meta{Action: string(authz.MessagingClubInquiryListSent), Surface: op.SurfaceOrg}, h.listSentInquiries)

	op.Register(api, "messaging", huma.Operation{
		OperationID: "getSentClubInquiry", Method: http.MethodGet, Path: "/orgs/{org_id}/club-inquiries/{inquiry_id}",
		Summary:     "Get an inquiry of the company with its messages",
		Description: "Messages newest first; next_cursor pages back. Reading marks the host's messages read for the company." + closedInquiries,
	}, op.Meta{Action: string(authz.MessagingClubInquiryRead), Surface: op.SurfaceOrg}, h.getSentInquiry)

	op.Register(api, "messaging", huma.Operation{
		OperationID: "sendClubInquiryMessage", Method: http.MethodPost, Path: "/orgs/{org_id}/club-inquiries/{inquiry_id}/messages",
		DefaultStatus: http.StatusCreated,
		Summary:       "Write in an inquiry of the company",
		Description: "Text only, 1–2000 characters (line breaks kept; control and bidi characters refused). At most 3 messages, the " +
			"first one included, until the host answers or writes (409 messaging.inquiry_awaiting_reply). A closed inquiry, " +
			"or one whose host cannot answer now, is 409 messaging.conversation_closed. The host is notified once per unread " +
			"run, never with the text." + closedInquiries,
	}, op.Meta{
		Action: string(authz.MessagingClubInquiryMessageSend), Surface: op.SurfaceOrg, RateLimit: op.RateMessageSend,
		Idempotency: op.IdempotencyOptional,
	}, h.sendSentInquiry)

	op.Register(api, "messaging", huma.Operation{
		OperationID: "withdrawClubInquiry", Method: http.MethodPost, Path: "/orgs/{org_id}/club-inquiries/{inquiry_id}/withdraw",
		Summary: "Withdraw an unanswered inquiry",
		Description: "Only an unanswered inquiry (409 messaging.invalid_state otherwise); it still counts in the company's day. " +
			"Withdrawing a withdrawn inquiry changes nothing." + closedInquiries,
	}, op.Meta{
		Action: string(authz.MessagingClubInquiryWithdraw), Surface: op.SurfaceOrg, Idempotency: op.IdempotencyOptional,
	}, h.withdrawInquiry)

	end := op.Meta{Action: string(authz.MessagingClubInquiryEnd), Surface: op.SurfaceOrg, Idempotency: op.IdempotencyOptional}
	op.Register(api, "messaging", huma.Operation{
		OperationID: "endClubInquiry", Method: http.MethodPost, Path: "/orgs/{org_id}/club-inquiries/{inquiry_id}/end",
		Summary: "End the correspondence of an accepted inquiry", Description: endDescription + closedInquiries,
	}, end, h.endSentInquiry)

	op.Register(api, "messaging", huma.Operation{
		OperationID: "listReceivedClubInquiries", Method: http.MethodGet, Path: "/orgs/{org_id}/received-inquiries",
		Summary: "List the inquiries companies sent to the club or university", Description: "Last activity first." + closedInquiries,
	}, op.Meta{Action: string(authz.MessagingClubInquiryListReceived), Surface: op.SurfaceOrg}, h.listReceivedInquiries)

	op.Register(api, "messaging", huma.Operation{
		OperationID: "getReceivedClubInquiry", Method: http.MethodGet, Path: "/orgs/{org_id}/received-inquiries/{inquiry_id}",
		Summary: "Get a received inquiry with its messages",
		Description: "Messages newest first; next_cursor pages back. The first look turns the inquiry's status from sent to seen " +
			"(the company sees it); reading marks the company's messages read for the organization." + closedInquiries,
	}, op.Meta{Action: string(authz.MessagingClubInquiryRead), Surface: op.SurfaceOrg}, h.getReceivedInquiry)

	op.Register(api, "messaging", huma.Operation{
		OperationID: "respondClubInquiry", Method: http.MethodPost, Path: "/orgs/{org_id}/received-inquiries/{inquiry_id}/respond",
		Summary: "Accept or decline a received inquiry",
		Description: "accepted opens the correspondence of the two organizations; declined closes the inquiry. message is optional " +
			"and goes to the company with the answer. An answered, withdrawn or expired inquiry is 409 messaging.invalid_state; " +
			"the same decision again changes nothing. The company sees the organization's name, never the person who " +
			"answered." + closedInquiries,
	}, op.Meta{
		Action: string(authz.MessagingClubInquiryRespond), Surface: op.SurfaceOrg, Idempotency: op.IdempotencyOptional,
	}, h.respondInquiry)

	op.Register(api, "messaging", huma.Operation{
		OperationID: "sendReceivedClubInquiryMessage", Method: http.MethodPost,
		Path: "/orgs/{org_id}/received-inquiries/{inquiry_id}/messages", DefaultStatus: http.StatusCreated,
		Summary: "Write in a received inquiry",
		Description: "Only once the inquiry is accepted (409 messaging.invalid_state before the answer; respondClubInquiry carries a " +
			"message). Text only, 1–2000 characters. A closed inquiry, or one whose company cannot answer now, is 409 " +
			"messaging.conversation_closed. The company is notified once per unread run, never with the text." + closedInquiries,
	}, op.Meta{
		Action: string(authz.MessagingClubInquiryMessageSend), Surface: op.SurfaceOrg, RateLimit: op.RateMessageSend,
		Idempotency: op.IdempotencyOptional,
	}, h.sendReceivedInquiry)

	op.Register(api, "messaging", huma.Operation{
		OperationID: "endReceivedClubInquiry", Method: http.MethodPost, Path: "/orgs/{org_id}/received-inquiries/{inquiry_id}/end",
		Summary: "End the correspondence of a received inquiry", Description: endDescription + closedInquiries,
	}, end, h.endReceivedInquiry)
}

// endDescription describes the two ends.
const endDescription = "Only an accepted inquiry (409 messaging.invalid_state otherwise: a waiting one is withdrawn or answered). " +
	"Ended for good: nobody writes in it, both sides still read it, and the company may send a new one. Its status stays " +
	"accepted; ended_at and ended_by tell. The other side is not notified. Ending an ended one changes nothing."

// ---- paths

// InquiryPath is the org_id and inquiry_id path parameters.
type InquiryPath struct {
	OrgID     string `path:"org_id" doc:"The organization's ID (an unknown or malformed ID is 404)"`
	InquiryID string `path:"inquiry_id" doc:"Inquiry ID (an unknown, malformed or other organization's ID is 404)"`
}

func (p InquiryPath) org() uuid.UUID     { return httpx.ParseID(p.OrgID) }
func (p InquiryPath) inquiry() uuid.UUID { return httpx.ParseID(p.InquiryID) }

// InquiryOrgPath is the org_id path parameter of either side.
type InquiryOrgPath struct {
	OrgID string `path:"org_id" doc:"The organization's ID (an unknown or malformed ID is 404)"`
}

type inquiryOutput struct{ Body ClubInquiryDTO }

func inquiryOut(v InquiryView, err error) (*inquiryOutput, error) {
	if err != nil {
		return nil, err
	}
	return &inquiryOutput{Body: ToClubInquiryDTO(v)}, nil
}

// ---- getClubInquiryStatus

type inquiryStatusInput struct{ InquiryOrgPath }

type inquiryStatusOutput struct{ Body ClubInquiryStatusDTO }

func (h handler) inquiryStatus(ctx context.Context, in *inquiryStatusInput) (*inquiryStatusOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	st, err := h.svc.InquiriesEnabled(ctx, a, httpx.ParseID(in.OrgID))
	if err != nil {
		return nil, err
	}
	return &inquiryStatusOutput{Body: ClubInquiryStatusDTO(st)}, nil
}

// ---- getClubInquiryCounts

type inquiryCountsOutput struct{ Body ClubInquiryCountsDTO }

func (h handler) inquiryCounts(ctx context.Context, in *inquiryStatusInput) (*inquiryCountsOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	c, err := h.svc.CountInquiries(ctx, a, httpx.ParseID(in.OrgID))
	if err != nil {
		return nil, err
	}
	return &inquiryCountsOutput{Body: ClubInquiryCountsDTO{UnreadCount: c.Unread, WaitingCount: c.Waiting, AttentionCount: c.Attention}}, nil
}

// ---- createClubInquiry

// CreateClubInquiryBody is the request of createClubInquiry.
type CreateClubInquiryBody struct {
	EventID   string `json:"event_id,omitempty" format:"uuid" doc:"The event it is about; its organiser is the host"`
	HostOrgID string `json:"host_org_id,omitempty" format:"uuid" doc:"Without an event: the club or university"`
	Topic     string `json:"topic" enum:"sponsorship,booth,speaker,collaboration,other"`
	Subject   string `json:"subject" minLength:"3" maxLength:"120"`
	Message   string `json:"message" minLength:"10" maxLength:"2000" doc:"The first message; shown to the two organizations only, never in a notification"`
}

type createInquiryInput struct {
	idempotency.RequiredHeader
	InquiryOrgPath
	Body CreateClubInquiryBody
}

func (h handler) createInquiry(ctx context.Context, in *createInquiryInput) (*inquiryOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	b := in.Body
	event, err := httpx.OptID("body.event_id", b.EventID)
	if err != nil {
		return nil, err
	}
	host, err := httpx.OptID("body.host_org_id", b.HostOrgID)
	if err != nil {
		return nil, err
	}
	return inquiryOut(h.svc.CreateInquiry(ctx, a, httpx.ParseID(in.OrgID), InquiryInput{EventID: event, HostOrgID: host,
		Topic: InquiryTopic(b.Topic), Subject: b.Subject, Message: b.Message}))
}

// ---- listSentClubInquiries, listReceivedClubInquiries

type inquiryListOutput struct{ Body ClubInquiryList }

type listSentInquiriesInput struct {
	InquiryOrgPath
	Status string `query:"status" enum:"sent,seen,accepted,declined,withdrawn,expired"`
	InquiryGroupParam
	EventID   string `query:"event_id" format:"uuid" doc:"Only the inquiries about this event"`
	HostOrgID string `query:"host_org_id" format:"uuid" doc:"Only the inquiries to this club or university"`
	page.Params
}

type listReceivedInquiriesInput struct {
	InquiryOrgPath
	Status string `query:"status" enum:"sent,seen,accepted,declined,withdrawn,expired"`
	InquiryGroupParam
	page.Params
}

// InquiryGroupParam is the status_group filter of the inquiry lists (BE-292).
type InquiryGroupParam struct {
	Group string `query:"status_group" enum:"open,waiting,closed" doc:"open: waiting for the answer, or accepted and not ended; waiting: sent and seen; closed: declined, withdrawn, expired and ended. With status: both apply"`
}

// fingerprint binds a list's cursors to parts and to the group. Without a
// group it is what it was before the filter existed: a cursor given then
// stays good.
func (p InquiryGroupParam) fingerprint(parts ...string) string {
	if p.Group != "" {
		parts = append(parts, "group="+p.Group)
	}
	return page.Fingerprint(parts...)
}

func (h handler) listSentInquiries(ctx context.Context, in *listSentInquiriesInput) (*inquiryListOutput, error) {
	event, err := httpx.OptID("query.event_id", in.EventID)
	if err != nil {
		return nil, err
	}
	host, err := httpx.OptID("query.host_org_id", in.HostOrgID)
	if err != nil {
		return nil, err
	}
	return h.listInquiries(ctx, InquiryFrom(httpx.ParseID(in.OrgID)), InquiryListQuery{Status: InquiryStatus(in.Status),
		Group: InquiryGroup(in.Group), EventID: event, HostOrgID: host},
		in.fingerprint("listSentClubInquiries", in.OrgID, in.Status, in.EventID, in.HostOrgID), in.Params)
}

func (h handler) listReceivedInquiries(ctx context.Context, in *listReceivedInquiriesInput) (*inquiryListOutput, error) {
	return h.listInquiries(ctx, InquiryTo(httpx.ParseID(in.OrgID)), InquiryListQuery{Status: InquiryStatus(in.Status),
		Group: InquiryGroup(in.Group)}, in.fingerprint("listReceivedClubInquiries", in.OrgID, in.Status), in.Params)
}

// listInquiries pages by last_activity_at DESC, id DESC (the conversations'
// sort key).
func (h handler) listInquiries(ctx context.Context, p InquiryParty, q InquiryListQuery, fp string, pp page.Params) (*inquiryListOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	c, err := page.Decode(pp.Cursor, sortConversationNewest, fp, 2)
	if err != nil {
		return nil, err
	}
	if c != nil {
		at, err := c.Time(0)
		if err != nil {
			return nil, err
		}
		id, err := c.UUID(1)
		if err != nil {
			return nil, err
		}
		q.After = &InquiryKey{At: at, ID: id}
	}
	q.Limit = pp.Limit
	res, err := h.svc.ListInquiries(ctx, a, p, q)
	if err != nil {
		return nil, err
	}
	out := &inquiryListOutput{Body: ClubInquiryList{Items: make([]ClubInquiryDTO, len(res.Items))}}
	for i, v := range res.Items {
		out.Body.Items[i] = ToClubInquiryDTO(v)
	}
	if res.Next != nil {
		out.Body.NextCursor = page.Next(sortConversationNewest, fp, page.TimeVal(res.Next.At), page.UUIDVal(res.Next.ID))
	}
	return out, nil
}

// ---- getSentClubInquiry, getReceivedClubInquiry

type inquiryThreadOutput struct{ Body ClubInquiryThreadDTO }

type getInquiryInput struct {
	InquiryPath
	page.Params
}

func (h handler) getSentInquiry(ctx context.Context, in *getInquiryInput) (*inquiryThreadOutput, error) {
	return h.getInquiry(ctx, InquiryFrom(in.org()), in)
}

func (h handler) getReceivedInquiry(ctx context.Context, in *getInquiryInput) (*inquiryThreadOutput, error) {
	return h.getInquiry(ctx, InquiryTo(in.org()), in)
}

func (h handler) getInquiry(ctx context.Context, p InquiryParty, in *getInquiryInput) (*inquiryThreadOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	fp := page.Fingerprint("getClubInquiry", in.InquiryID)
	before, err := afterID(in.Cursor, fp)
	if err != nil {
		return nil, err
	}
	t, err := h.svc.GetInquiry(ctx, a, p, in.inquiry(), before, in.Limit)
	if err != nil {
		return nil, err
	}
	out := &inquiryThreadOutput{Body: ClubInquiryThreadDTO{Inquiry: ToClubInquiryDTO(t.InquiryView),
		Messages: make([]ClubInquiryMessageDTO, len(t.Messages))}}
	for i, m := range t.Messages {
		out.Body.Messages[i] = ToClubInquiryMessageDTO(m)
	}
	if t.Next != nil {
		out.Body.NextCursor = page.Next(sortNewest, fp, page.UUIDVal(*t.Next))
	}
	return out, nil
}

// ---- withdrawClubInquiry, respondClubInquiry

type withdrawInquiryInput struct {
	idempotency.OptionalHeader
	InquiryPath
}

func (h handler) withdrawInquiry(ctx context.Context, in *withdrawInquiryInput) (*inquiryOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	return inquiryOut(h.svc.WithdrawInquiry(ctx, a, in.org(), in.inquiry()))
}

// ---- endClubInquiry, endReceivedClubInquiry

func (h handler) endSentInquiry(ctx context.Context, in *withdrawInquiryInput) (*inquiryOutput, error) {
	return h.endInquiry(ctx, InquiryFrom(in.org()), in)
}

func (h handler) endReceivedInquiry(ctx context.Context, in *withdrawInquiryInput) (*inquiryOutput, error) {
	return h.endInquiry(ctx, InquiryTo(in.org()), in)
}

func (h handler) endInquiry(ctx context.Context, p InquiryParty, in *withdrawInquiryInput) (*inquiryOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	return inquiryOut(h.svc.EndInquiry(ctx, a, p, in.inquiry()))
}

// RespondClubInquiryBody is the request of respondClubInquiry.
type RespondClubInquiryBody struct {
	Decision string  `json:"decision" enum:"accepted,declined"`
	Message  *string `json:"message,omitempty" minLength:"1" maxLength:"2000" doc:"Optional: a message to the company with the answer (a reason, a question); never in a notification"`
}

type respondInquiryInput struct {
	idempotency.OptionalHeader
	InquiryPath
	Body RespondClubInquiryBody
}

func (h handler) respondInquiry(ctx context.Context, in *respondInquiryInput) (*inquiryOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	return inquiryOut(h.svc.RespondInquiry(ctx, a, in.org(), in.inquiry(),
		InquiryAnswer{Decision: Decision(in.Body.Decision), Message: in.Body.Message}))
}

// ---- sendClubInquiryMessage, sendReceivedClubInquiryMessage

// ClubInquiryMessageBody is the request of send{,Received}ClubInquiryMessage.
type ClubInquiryMessageBody struct {
	Text string `json:"text" minLength:"1" maxLength:"2000" doc:"Shown to the two organizations only, never in a notification"`
}

type sendInquiryInput struct {
	idempotency.OptionalHeader
	InquiryPath
	Body ClubInquiryMessageBody
}

type inquiryMessageOutput struct{ Body ClubInquiryMessageDTO }

func (h handler) sendSentInquiry(ctx context.Context, in *sendInquiryInput) (*inquiryMessageOutput, error) {
	return h.sendInquiry(ctx, InquiryFrom(in.org()), in)
}

func (h handler) sendReceivedInquiry(ctx context.Context, in *sendInquiryInput) (*inquiryMessageOutput, error) {
	return h.sendInquiry(ctx, InquiryTo(in.org()), in)
}

func (h handler) sendInquiry(ctx context.Context, p InquiryParty, in *sendInquiryInput) (*inquiryMessageOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	m, err := h.svc.SendInquiryMessage(ctx, a, p, in.inquiry(), in.Body.Text)
	if err != nil {
		return nil, err
	}
	return &inquiryMessageOutput{Body: ToClubInquiryMessageDTO(m)}, nil
}
