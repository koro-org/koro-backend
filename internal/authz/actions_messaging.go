// Action constants transcribed from docs/design/03-yetki-matrisi.md by BE-004 (BE-001 R5).
// Module tickets never edit this file: a new action is added to 03 first (orchestrator),
// then here. TestActions_CountMatchesDesign and TestActions_MatchDesignDoc pin the content.

package authz

// HTTP actions of the messaging module (03 §5.9), in table order.
const (
	MessagingContactRequestCreate       Action = "messaging.contact_request.create"
	MessagingContactRequestListSent     Action = "messaging.contact_request.list_sent"
	MessagingContactRequestRead         Action = "messaging.contact_request.read"
	MessagingContactRequestWithdraw     Action = "messaging.contact_request.withdraw"
	MessagingContactRequestListReceived Action = "messaging.contact_request.list_received"
	MessagingContactRequestRespond      Action = "messaging.contact_request.respond"
	MessagingBlockManage                Action = "messaging.block.manage"
	MessagingBlockListOwn               Action = "messaging.block.list_own"
	// Conversations of an accepted contact request (BE-162, Q-40; 03 §5.9 doc patch).
	MessagingConversationListOrg  Action = "messaging.conversation.list_org"
	MessagingConversationListOwn  Action = "messaging.conversation.list_own"
	MessagingConversationRead     Action = "messaging.conversation.read"
	MessagingConversationMarkRead Action = "messaging.conversation.mark_read"
	MessagingConversationClose    Action = "messaging.conversation.close"
	MessagingConversationMute     Action = "messaging.conversation.mute"
	MessagingMessageSend          Action = "messaging.message.send"
	// Message reports (BE-162b, Q-43; 03 §5.9 doc patch).
	MessagingMessageReport     Action = "messaging.message.report"
	MessagingMessageReportRead Action = "messaging.message_report.read"
	// Inquiries of companies to clubs and universities (BE-289; 03 §5.9 doc patch).
	MessagingClubInquiryStatusRead   Action = "messaging.club_inquiry_status.read"
	MessagingClubInquiryCreate       Action = "messaging.club_inquiry.create"
	MessagingClubInquiryListSent     Action = "messaging.club_inquiry.list_sent"
	MessagingClubInquiryListReceived Action = "messaging.club_inquiry.list_received"
	MessagingClubInquiryRead         Action = "messaging.club_inquiry.read"
	MessagingClubInquiryWithdraw     Action = "messaging.club_inquiry.withdraw"
	MessagingClubInquiryRespond      Action = "messaging.club_inquiry.respond"
	MessagingClubInquiryMessageSend  Action = "messaging.club_inquiry_message.send"
	// Reports, the end of a correspondence, the counts and a host's blocks (BE-292; 03 §5.9 doc patch).
	MessagingClubInquiryCount         Action = "messaging.club_inquiry.count"
	MessagingClubInquiryEnd           Action = "messaging.club_inquiry.end"
	MessagingClubInquiryMessageReport Action = "messaging.club_inquiry_message.report"
	MessagingClubInquiryBlockManage   Action = "messaging.club_inquiry_block.manage"
	MessagingClubInquiryBlockList     Action = "messaging.club_inquiry_block.list"
)

// System-only actions of the messaging module (03 §3.7): only SystemActor may perform them.
const (
	MessagingContactRequestExpire Action = "messaging.contact_request.expire"
	MessagingClubInquiryExpire    Action = "messaging.club_inquiry.expire" // BE-289
)

// messagingActions lists the HTTP actions of messaging in 03 §5.9 order.
var messagingActions = []Action{
	MessagingContactRequestCreate,
	MessagingContactRequestListSent,
	MessagingContactRequestRead,
	MessagingContactRequestWithdraw,
	MessagingContactRequestListReceived,
	MessagingContactRequestRespond,
	MessagingBlockManage,
	MessagingBlockListOwn,
	MessagingConversationListOrg,
	MessagingConversationListOwn,
	MessagingConversationRead,
	MessagingConversationMarkRead,
	MessagingConversationClose,
	MessagingConversationMute,
	MessagingMessageSend,
	MessagingMessageReport,
	MessagingMessageReportRead,
	MessagingClubInquiryStatusRead,
	MessagingClubInquiryCreate,
	MessagingClubInquiryListSent,
	MessagingClubInquiryListReceived,
	MessagingClubInquiryRead,
	MessagingClubInquiryWithdraw,
	MessagingClubInquiryRespond,
	MessagingClubInquiryMessageSend,
	MessagingClubInquiryCount,
	MessagingClubInquiryEnd,
	MessagingClubInquiryMessageReport,
	MessagingClubInquiryBlockManage,
	MessagingClubInquiryBlockList,
}
