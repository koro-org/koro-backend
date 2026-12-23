package messaging

import (
	"context"
	"fmt"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/orgs"
	"koro/internal/platform/privacy"
)

// privacyRetainedReason explains the requests a user sent for a company
// and the messages a company member wrote: they are the company's record
// (02 §14.1, §14.4: org scope), kept until their own retention
// (contact_request_closed, conversation_closed); sender_user_id points at
// the account identity anonymises last, so they no longer name their sender.
const privacyRetainedReason = "contact_requests sent and conversation_messages written for a company are the company's " +
	"record (02 §14.1, §14.4); sender_user_id references the anonymised account; deleted with their retention " +
	"(contact_request_closed: 12 months after closing; conversation_closed: 12 months after the conversation closed or went quiet). " +
	"Messages kept with a content report (message_report_messages, BE-162b; club_inquiry_report_messages, BE-292) are the moderation evidence of that report " +
	"(Q-43; KVKK m.5/2-e): they go with the report (content_report: 12 months after its resolution), or with the " +
	"reporter's own erasure. club_inquiries and the messages a company member wrote in them are the record of the two " +
	"organizations (BE-289): their user references are cleared, the messages written for a club or university are deleted; " +
	"the rest goes with club_inquiry_closed (12 months after the last activity)"

// privacyProvider is the KVKK provider of messaging (01 §3.3): the requests
// a user received (02 §14.1: hard delete with the account), the requests a
// user sent for a company (exported, kept), the user's blocks (02 §14.2:
// hard delete), the student's conversations with every message (hard
// delete), the messages a company member wrote (exported, kept) and the
// user's read/mute states (hard delete; BE-162).
//
// Message reports (BE-162b, Q-43): message_reports and
// message_report_messages are the evidence of a content report; they go
// with it (the feed's provider erases the reporter's reports, CASCADE; the
// content_report retention) and are kept otherwise (counted as retained:
// the messages the user wrote). They are not exported: to the reporter they
// are copies of messages the conversation's export already holds while it
// lasts; to the reported party they would reveal the report and, in a
// conversation of two, its reporter (03 Y7: the reported side never learns
// who reported; the feed keeps a reported post's copy out of every export
// for the same reason, BE-160). The reports on an inquiry
// (club_inquiry_reports, club_inquiry_report_messages; BE-292) follow the
// same rules: the live messages of a club's admin go with the account, a
// kept copy stays until its report goes.
//
// What a user did for an organization is exported as they did it. How it
// stands now (a sent request's or an inquiry's status, its answer and its
// end) is the organization's: it is exported only while the user acts for
// it (BE-325).
//
// Inquiries (BE-289): the export holds the inquiries the user sent or
// answered and the messages the user wrote (never the other side's, nor
// another person's ID). The erasure deletes the messages the user wrote for
// a club or university (its admins are students), clears the user from
// every inquiry and message, and keeps the rest: the correspondence of the
// two organizations, without its writers. None of it depends on the feature
// being open (Deps.ClubInquiries).
type privacyProvider struct{ s *service }

var _ privacy.Provider = privacyProvider{}

// Name implements privacy.Provider.
func (privacyProvider) Name() string { return "messaging" }

// Export implements privacy.Provider. A sent request leaves out the student
// (the sender's export never names who was asked).
func (p privacyProvider) Export(ctx context.Context, userID uuid.UUID) (privacy.ExportSection, error) {
	st := p.s.d.Store
	out := privacy.ExportSection{Module: "messaging", Items: []map[string]any{}}
	received, err := st.ReceivedBy(ctx, userID)
	if err != nil {
		return privacy.ExportSection{}, err
	}
	now := p.s.now()
	for _, r := range received {
		item := exportRequest("contact_request_received", r, now)
		item["company_org_id"] = r.OrgID.String()
		out.Items = append(out.Items, item)
	}
	sent, err := st.SentBy(ctx, userID)
	if err != nil {
		return privacy.ExportSection{}, err
	}
	acts := p.actsFor(userID)
	for _, r := range sent {
		member, err := acts(ctx, r.OrgID, orgs.KindCompany)
		if err != nil {
			return privacy.ExportSection{}, err
		}
		item := exportRequest("contact_request_sent", r, now)
		item["org_id"] = r.OrgID.String()
		if !member {
			delete(item, "status")
			delete(item, "responded_at")
		}
		out.Items = append(out.Items, item)
	}
	for after := (*BlockKey)(nil); ; {
		blocks, err := st.Blocks(ctx, userID, after, exportBatch)
		if err != nil {
			return privacy.ExportSection{}, err
		}
		for _, b := range blocks {
			out.Items = append(out.Items, map[string]any{
				"record": "company_block", "company_org_id": b.CompanyOrgID.String(),
				"created_at": b.CreatedAt.UTC().Format(time.RFC3339),
			})
		}
		if len(blocks) < exportBatch {
			break
		}
		last := blocks[len(blocks)-1]
		after = &BlockKey{CreatedAt: last.CreatedAt, OrgID: last.CompanyOrgID}
	}
	items, err := p.exportConversations(ctx, userID)
	if err != nil {
		return privacy.ExportSection{}, err
	}
	out.Items = append(out.Items, items...)
	if items, err = p.exportInquiries(ctx, userID, now, acts); err != nil {
		return privacy.ExportSection{}, err
	}
	out.Items = append(out.Items, items...)
	return out, nil
}

// actsForFunc reports whether the data subject acts for an org of kind now.
type actsForFunc func(ctx context.Context, orgID uuid.UUID, kind orgs.Kind) (bool, error)

// actsFor is the actsForFunc of userID: a company's panel member, a club's
// or university's member who answers its inquiries (hostRoles). Each org is
// read once.
func (p privacyProvider) actsFor(userID uuid.UUID) actsForFunc {
	known := map[uuid.UUID]bool{}
	return func(ctx context.Context, orgID uuid.UUID, kind orgs.Kind) (bool, error) {
		if member, ok := known[orgID]; ok {
			return member, nil
		}
		roles := hostRoles(kind)
		if kind == orgs.KindCompany {
			roles = []authz.MemberRole{authz.MemberRecruiter, authz.MemberCompanyAdmin, authz.MemberCompanyOwner}
		}
		member, err := p.s.d.Orgs.HasRole(ctx, orgID, userID, roles...)
		if err != nil {
			return false, fmt.Errorf("messaging: export member role: %w", err)
		}
		known[orgID] = member
		return member, nil
	}
}

// exportInquiries is the inquiry part of the export (BE-289): how an
// inquiry stands only while the user acts for the side they sent or
// answered it for; when they answered it is theirs.
func (p privacyProvider) exportInquiries(ctx context.Context, userID uuid.UUID, now time.Time, acts actsForFunc) ([]map[string]any, error) {
	st := p.s.d.Store
	var out []map[string]any
	rows, err := st.InquiriesOfUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	for _, q := range rows {
		sent, answered := isUser(q.SenderUserID, userID), isUser(q.RespondedByUserID, userID)
		member := false
		if sent {
			if member, err = acts(ctx, q.OrgID, orgs.KindCompany); err != nil {
				return nil, err
			}
		}
		if answered && !member {
			if member, err = acts(ctx, q.HostOrgID, q.HostOrgKind); err != nil {
				return nil, err
			}
		}
		item := map[string]any{
			"record": "club_inquiry", "club_inquiry_id": q.ID.String(), "company_org_id": q.OrgID.String(),
			"host_org_id": q.HostOrgID.String(), "topic": string(q.Topic), "subject": q.Subject,
			"sent_by_me": sent, "answered_by_me": answered, "created_at": q.CreatedAt.UTC().Format(time.RFC3339),
		}
		if member {
			item["status"] = string(q.Effective(now))
		}
		if q.EventID != nil {
			item["event_id"] = q.EventID.String()
		}
		if q.RespondedAt != nil && (member || answered) {
			item["responded_at"] = q.RespondedAt.UTC().Format(time.RFC3339)
		}
		if at := q.EndedAt(); at != nil && member {
			item["ended_at"] = at.UTC().Format(time.RFC3339)
		}
		out = append(out, item)
	}
	msgs, err := st.InquiryMessagesBy(ctx, userID)
	if err != nil {
		return nil, err
	}
	for _, m := range msgs {
		out = append(out, map[string]any{
			"record": "club_inquiry_message", "club_inquiry_id": m.InquiryID.String(), "message_id": m.ID.String(),
			"sender_side": string(m.SenderSide), "text": m.Body, "created_at": m.CreatedAt.UTC().Format(time.RFC3339),
		})
	}
	return out, nil
}

// exportConversations is the conversation part of the export (BE-162): the
// student's conversations with every message (a company message without the
// member who wrote it), the messages the user wrote in a company's
// conversations (without the student) and the user's read/mute states.
func (p privacyProvider) exportConversations(ctx context.Context, userID uuid.UUID) ([]map[string]any, error) {
	st := p.s.d.Store
	var out []map[string]any
	convs, err := st.StudentConversations(ctx, userID)
	if err != nil {
		return nil, err
	}
	for _, c := range convs {
		item := map[string]any{
			"record": "conversation", "conversation_id": c.ID.String(), "company_org_id": c.OrgID.String(),
			"status": string(c.Status), "created_at": c.CreatedAt.UTC().Format(time.RFC3339),
			"last_activity_at": c.LastActivityAt.UTC().Format(time.RFC3339),
		}
		if c.ClosedAt != nil && c.ClosedBy != nil {
			item["closed_at"], item["closed_by"] = c.ClosedAt.UTC().Format(time.RFC3339), string(*c.ClosedBy)
		}
		out = append(out, item)
		msgs, err := st.AllMessages(ctx, c.ID)
		if err != nil {
			return nil, err
		}
		for _, m := range msgs {
			out = append(out, exportMessage("conversation_message", m, m.SenderUserID == userID))
		}
	}
	sent, err := st.MessagesSentBy(ctx, userID)
	if err != nil {
		return nil, err
	}
	for _, m := range sent {
		if m.SenderSide == SideCompany {
			out = append(out, exportMessage("conversation_message_sent", m, true))
		}
	}
	states, err := st.UserStates(ctx, userID)
	if err != nil {
		return nil, err
	}
	for _, s := range states {
		item := map[string]any{"record": "conversation_state", "conversation_id": s.ConversationID.String(), "muted": s.MutedAt != nil}
		if s.ReadAt != nil {
			item["read_at"] = s.ReadAt.UTC().Format(time.RFC3339)
		}
		out = append(out, item)
	}
	return out, nil
}

// exportMessage is one message of the export: the text, the side and
// whether the data subject wrote it (never another person's user ID).
func exportMessage(record string, m Message, mine bool) map[string]any {
	return map[string]any{
		"record": record, "conversation_id": m.ConversationID.String(), "message_id": m.ID.String(),
		"sender_side": string(m.SenderSide), "mine": mine, "text": m.Body, "created_at": m.CreatedAt.UTC().Format(time.RFC3339),
	}
}

// exportBatch is how many blocks one export read takes.
const exportBatch = 500

func exportRequest(record string, r ContactRequest, now time.Time) map[string]any {
	item := map[string]any{
		"record": record, "contact_request_id": r.ID.String(), "via": string(r.Via), "subject": r.Subject,
		"message": r.Message, "status": string(r.Effective(now)), "expires_at": r.ExpiresAt.UTC().Format(time.RFC3339),
		"created_at": r.CreatedAt.UTC().Format(time.RFC3339),
	}
	if r.OpportunityPostID != nil {
		item["opportunity_post_id"] = r.OpportunityPostID.String()
	}
	if r.RespondedAt != nil {
		item["responded_at"] = r.RespondedAt.UTC().Format(time.RFC3339)
	}
	return item
}

// Erase implements privacy.Provider: the student's conversations (their
// messages and states with them), the received requests, the blocks and
// the user's read/mute states go in one transaction (idempotent: a second
// run finds nothing); the sent requests and a company member's messages
// stay (the company's record, see privacyRetainedReason). Of the inquiries
// (BE-289) the messages the user wrote for a club or university go; the
// rest stays without the user's ID. The company's level 3 grant of an
// accepted request is students' (its provider erases it).
func (p privacyProvider) Erase(ctx context.Context, userID uuid.UUID) (privacy.EraseResult, error) {
	res := privacy.EraseResult{Module: "messaging"}
	st := p.s.d.Store
	err := p.s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		c, err := st.DeleteStudentConversations(ctx, userID)
		if err != nil {
			return fmt.Errorf("messaging: erase conversations: %w", err)
		}
		n, err := st.DeleteReceived(ctx, userID)
		if err != nil {
			return fmt.Errorf("messaging: erase requests: %w", err)
		}
		b, err := st.DeleteBlocks(ctx, userID)
		if err != nil {
			return fmt.Errorf("messaging: erase blocks: %w", err)
		}
		u, err := st.DeleteUserStates(ctx, userID)
		if err != nil {
			return fmt.Errorf("messaging: erase conversation states: %w", err)
		}
		h, err := st.DeleteHostMessagesBy(ctx, userID)
		if err != nil {
			return fmt.Errorf("messaging: erase inquiry messages: %w", err)
		}
		inquiries, err := st.InquiriesOfUser(ctx, userID)
		if err != nil {
			return err
		}
		inquiryMsgs, err := st.InquiryMessagesBy(ctx, userID)
		if err != nil {
			return err
		}
		cleared, err := st.ClearInquiryUser(ctx, userID)
		if err != nil {
			return fmt.Errorf("messaging: erase inquiry references: %w", err)
		}
		sent, err := st.SentBy(ctx, userID)
		if err != nil {
			return err
		}
		written, err := st.MessagesSentBy(ctx, userID)
		if err != nil {
			return err
		}
		kept, err := st.CountReportedMessagesBy(ctx, userID)
		if err != nil {
			return err
		}
		keptInquiry, err := st.CountReportedInquiryMessagesBy(ctx, userID)
		if err != nil {
			return err
		}
		res.Deleted, res.Anonymized = c+n+b+u+h, cleared
		res.Retained = len(sent) + len(written) + kept + keptInquiry + len(inquiries) + len(inquiryMsgs)
		return nil
	})
	if err != nil {
		return privacy.EraseResult{}, err
	}
	if res.Retained > 0 {
		res.RetainedReason = privacyRetainedReason
	}
	return res, nil
}
