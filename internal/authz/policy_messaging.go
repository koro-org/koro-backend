package authz

import "uuid"

// Resource types of the messaging module beyond 03 §3.5 (Policy.Types).
const (
	// TypeContactBlock is a student's block of a company (contact_blocks,
	// 02 §14.2): OwnerUserID = the student; the company never learns that
	// it exists (there is no org scope).
	TypeContactBlock = "contact_block"
	// TypeConversation is the conversation of an accepted contact request
	// (BE-162): OrgID = the company on its path (nil on /me), OwnerUserID =
	// the student; Attrs status (open | closed).
	TypeConversation = "conversation"
	// TypeClubInquiry is a company's inquiry to a club or university
	// (club_inquiries, BE-289): OrgID = the organization of the path (the
	// company's or the host's own, 06 H-38); Attrs status ("" on the
	// surface) and side. No owner: nobody acts on it as a person.
	TypeClubInquiry = "club_inquiry"

	// AttrInquirySide is the side the path of a club_inquiry belongs to:
	// company or host; "" on getClubInquiryStatus and getClubInquiryCounts,
	// which serve both.
	AttrInquirySide = "side"
)

// Values of AttrInquirySide.
const (
	inquirySideCompany = "company"
	inquirySideHost    = "host"
)

// messagingPolicy is the policy of the messaging module (03 §5.9). Only tickets of
// the messaging module edit this file (BE-001 R5). Written by BE-056:
//
//	messaging.contact_request.create         cmm S·k19, cma S·k19 (the company's surface)
//	messaging.contact_request.list_sent      cmm S, cma S
//	messaging.contact_request.withdraw       cmm S, cma S
//	messaging.contact_request.read           company path (/orgs/{org_id}/...): cmm S, cma S;
//	                                         student path (/me/...): O
//	messaging.contact_request.list_received  O for every signed-in user (/me)
//	messaging.contact_request.respond        O
//	messaging.block.manage                   O
//	messaging.block.list_own                 O
//	messaging.conversation.list_org          cmm S, cma S (BE-162)
//	messaging.conversation.list_own          O
//	messaging.conversation.read, .mark_read, company path: cmm S, cma S;
//	.close, .mute, messaging.message.send,   student path: O
//	messaging.message.report (BE-162b)
//	messaging.message_report.read            mod, pad on the admin surface (BE-162b, Q-43)
//	messaging.club_inquiry_status.read,      cla S, uni S, cmm S, cma S (BE-289, BE-292)
//	messaging.club_inquiry.count
//	messaging.club_inquiry.create,           cmm S, cma S (the company's surface)
//	.list_sent, .withdraw
//	messaging.club_inquiry.list_received,    cla S, uni S (the host's surface)
//	.respond,
//	messaging.club_inquiry_block.manage,
//	.list (BE-292)
//	messaging.club_inquiry.read, .end,       company path: cmm S, cma S;
//	messaging.club_inquiry_message.send,     host path: cla S, uni S
//	.report (BE-292)
//
// The company path is the org management surface (03 §3.6, §7.6): the
// recruiter (cmm) and the company_admin/owner (cma, k-mfa) of the company
// act; other members of the org and every platform role see the surface
// (403), everyone else gets 404. k19 (an active company, a target that is
// discoverable, adult, verified and has not blocked the company, the
// 90-day rule after a decline, the contact_request unit) is the service's
// (03 §3.3: I/O); a target that does not qualify is 404 there.
//
// The O cells (03 §5.9: usr…stf O, and through the usr column every
// account; 03 §5.0) are RoleSelf on the student's own resource: the /me
// paths pass contact_request without OrgID and OwnerUserID = the student
// (another student's request is not visible: 404, 03 §7.2); blocks pass
// contact_block with OwnerUserID = the student. Acceptance needs an active
// student verification (students.verification_required, the service:
// AccessGrants.Grant, BE-077); declining never does.
//
// Resource (03 §3.5; 06 H-27): contact_request with Attrs status; on the
// company path OrgID = the company of the path and OwnerUserID = the
// student (the O action read always carries it).
//
// Conversations (BE-162) follow the same two surfaces: the company path
// (/orgs/{org_id}/conversations…) is the recruiter's and the company
// admin's/owner's (cma k-mfa), the student path (/me/conversations…) the
// student's own (O: OwnerUserID = the student, no OrgID). The parties are
// exactly those of the accepted request; whether a message may go (an open
// conversation, an active company, the company's unanswered limit) is the
// service's.
//
// Message reports (BE-162b, Q-43): a party reports a message of the other
// side on its own path (messaging.message.report, the cells of
// messaging.message.send; which message may be reported is the
// service's); the moderators (mod, pad: the feed's report readers, k-mfa)
// read the reported messages on the admin surface, each read with a
// justification (the service's 422 and audit record, as the IBAN reveals).
//
// Inquiries (BE-289) live on two org surfaces: the company's
// (/orgs/{org_id}/club-inquiries…: recruiter, company admin/owner) and the
// host's (/orgs/{org_id}/received-inquiries…: the club's admins; the
// university's representatives and its career staff, whose job the
// companies are: no k-cs; the same members as an event's organiser,
// eventOrgGrants). A club's plain members and every platform role
// see the surface and get 403 (no cell, not even break-glass, as the
// pipeline's records: K11), everyone else 404. Whether the feature is open
// is the service's gate, before this policy: 404 for everyone while it is
// not (the k-flag pattern), but for the status read. The status read is also
// answered to a role that only lacks its MFA session (BE-304): Can still
// returns ErrMFARequired for it, and the service turns that one denial into
// the feature's state and nothing else. A report on a message
// of an inquiry is read by the moderators under
// messaging.message_report.read, like a conversation's (BE-292).
func messagingPolicy() Policy {
	return Policy{
		Types: map[string][]string{TypeContactBlock: nil, TypeConversation: {AttrStatus},
			TypeClubInquiry: {AttrStatus, AttrInquirySide}},
		Visible: func(a Actor, act Action, r Resource) bool {
			switch act {
			case MessagingContactRequestCreate, MessagingContactRequestListSent, MessagingContactRequestWithdraw:
				return r.Type == TypeContactRequest && r.OrgID != nil && OrgSurfaceVisible(a, r.OrgID)
			case MessagingContactRequestRead:
				if r.Type != TypeContactRequest {
					return false
				}
				if r.OrgID != nil {
					return OrgSurfaceVisible(a, r.OrgID)
				}
				return a.Owns(r)
			case MessagingContactRequestListReceived, MessagingContactRequestRespond:
				return r.Type == TypeContactRequest && r.OrgID == nil && a.Owns(r)
			case MessagingBlockManage, MessagingBlockListOwn:
				return r.Type == TypeContactBlock && r.OrgID == nil && a.Owns(r)
			case MessagingConversationListOrg:
				return r.Type == TypeConversation && r.OrgID != nil && OrgSurfaceVisible(a, r.OrgID)
			case MessagingConversationListOwn:
				return r.Type == TypeConversation && r.OrgID == nil && a.Owns(r)
			case MessagingConversationRead, MessagingConversationMarkRead, MessagingConversationClose,
				MessagingConversationMute, MessagingMessageSend, MessagingMessageReport:
				if r.Type != TypeConversation {
					return false
				}
				if r.OrgID != nil {
					return OrgSurfaceVisible(a, r.OrgID)
				}
				return a.Owns(r)
			case MessagingMessageReportRead:
				return (r.Type == TypeAdminSurface || r.Type == TypeContentReport) && AdminSurfaceVisible(a)
			case MessagingClubInquiryStatusRead, MessagingClubInquiryCreate, MessagingClubInquiryListSent,
				MessagingClubInquiryListReceived, MessagingClubInquiryRead, MessagingClubInquiryWithdraw,
				MessagingClubInquiryRespond, MessagingClubInquiryMessageSend, MessagingClubInquiryCount,
				MessagingClubInquiryEnd, MessagingClubInquiryMessageReport, MessagingClubInquiryBlockManage,
				MessagingClubInquiryBlockList:
				return r.Type == TypeClubInquiry && r.OrgID != nil && OrgSurfaceVisible(a, r.OrgID)
			}
			return false
		},
		Grants: func(a Actor, act Action, r Resource) []Grant {
			switch act {
			case MessagingContactRequestCreate, MessagingContactRequestListSent, MessagingContactRequestWithdraw:
				return messagingCompanyGrants(a, r.OrgID)
			case MessagingContactRequestRead:
				if r.OrgID != nil {
					return messagingCompanyGrants(a, r.OrgID)
				}
				return []Grant{{Role: RoleSelf}}
			case MessagingContactRequestListReceived, MessagingContactRequestRespond, MessagingBlockManage,
				MessagingBlockListOwn, MessagingConversationListOwn:
				return []Grant{{Role: RoleSelf}}
			case MessagingConversationListOrg:
				return messagingCompanyGrants(a, r.OrgID)
			case MessagingConversationRead, MessagingConversationMarkRead, MessagingConversationClose,
				MessagingConversationMute, MessagingMessageSend, MessagingMessageReport:
				if r.OrgID != nil {
					return messagingCompanyGrants(a, r.OrgID)
				}
				return []Grant{{Role: RoleSelf}}
			case MessagingMessageReportRead:
				return messageReportReadGrants(a, r)
			case MessagingClubInquiryStatusRead, MessagingClubInquiryCount:
				return append(messagingCompanyGrants(a, r.OrgID), eventOrgGrants(a, r.OrgID)...)
			case MessagingClubInquiryCreate, MessagingClubInquiryListSent, MessagingClubInquiryWithdraw:
				return messagingCompanyGrants(a, r.OrgID)
			case MessagingClubInquiryListReceived, MessagingClubInquiryRespond, MessagingClubInquiryBlockManage,
				MessagingClubInquiryBlockList:
				return eventOrgGrants(a, r.OrgID)
			case MessagingClubInquiryRead, MessagingClubInquiryMessageSend, MessagingClubInquiryEnd,
				MessagingClubInquiryMessageReport:
				switch r.Attr(AttrInquirySide) {
				case inquirySideCompany:
					return messagingCompanyGrants(a, r.OrgID)
				case inquirySideHost:
					return eventOrgGrants(a, r.OrgID)
				}
			}
			return nil
		},
	}
}

// messageReportReadGrants decides on a message report's kept messages: the
// admin surface is the moderators'; on the report itself (BE-183) nobody with
// a stake in it reads them, and only an open or in-review one is the
// moderators' work (Q-43: the copy serves the review). Any other status is a
// platform admin's, an unknown one included.
func messageReportReadGrants(a Actor, r Resource) []Grant {
	if r.Type != TypeContentReport {
		return moderators
	}
	if reportInterested(a, r) {
		return nil
	}
	switch r.Attr(AttrStatus) {
	case "open", "in_review":
		return moderators
	}
	return []Grant{{Role: RolePlatformAdmin}}
}

// messagingCompanyGrants returns the S grants of cmm (recruiter) and cma
// (company_admin, company_owner) the actor holds in orgID (03 §1.2; T-59:
// the recruiter spends the contact_request quota too).
func messagingCompanyGrants(a Actor, orgID *uuid.UUID) []Grant {
	if orgID == nil {
		return nil
	}
	var gs []Grant
	if a.HasOrgRole(*orgID, MemberRecruiter) {
		gs = append(gs, Grant{Role: RoleCompanyMember})
	}
	if a.HasOrgRole(*orgID, MemberCompanyAdmin, MemberCompanyOwner) {
		gs = append(gs, Grant{Role: RoleCompanyAdmin})
	}
	return gs
}
