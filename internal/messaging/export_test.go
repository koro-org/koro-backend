package messaging

import (
	"context"

	"koro/internal/platform/domainevent"
)

// HandleCreated runs the contact_request.created subscription (tests).
func (m Module) HandleCreated(ctx context.Context, e domainevent.Envelope) error {
	return m.svc.handleCreated(ctx, e)
}

// HandleClosed runs the contact_request.closed subscription (tests).
func (m Module) HandleClosed(ctx context.Context, e domainevent.Envelope) error {
	return m.svc.handleClosed(ctx, e)
}

// ExpireDue runs messaging.expire_requests (tests).
func (m Module) ExpireDue(ctx context.Context) error { return m.svc.ExpireDue(ctx) }

// HandleMessageSent runs the conversation.message_sent subscription (tests).
func (m Module) HandleMessageSent(ctx context.Context, e domainevent.Envelope) error {
	return m.svc.handleMessageSent(ctx, e)
}

// ExpireInquiries runs messaging.expire_club_inquiries (tests).
func (m Module) ExpireInquiries(ctx context.Context) error { return m.svc.ExpireInquiries(ctx) }
