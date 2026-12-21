package main

import (
	"context"
	"errors"
	"uuid"

	"github.com/danielgtaylor/huma/v2"

	"koro/internal/messaging"
	"koro/internal/notify"
	"koro/internal/platform/db"
)

// messagingWiring wires the messaging module (L10; 01 §4.15). First owner: BE-056.
// Only tickets of the messaging module edit this file (BE-001 R4).
//
// Seams (nil in production):
//
//	store  nil → messaging.NewGormStore over the app_rw pool; tests preset the in-memory store
//	tx     nil → the app_rw pool's TxManager; tests preset db.NopTx
//
// Consumed (built in lower layers): hooks.anonResolver (discovery, BE-051:
// the company's pseudonym → a discoverable student; read at call time, nil
// → every pseudonym is 404), c.discovery.svc (AnonID: the company sees a
// request under its pseudonym), c.students.svc (Discoverable,
// AccessGrants.Grant and, with share_contact, ContactSharing in the
// acceptance's transaction: BE-089), c.entitlements.svc
// (the contact_request unit, same transaction), c.orgs.svc (the company's
// status and name, notice recipients), c.feed.svc (an opportunity call),
// c.audit.svc, c.infra.outbox, c.infra.idempotency, c.notify.svc (the
// notices: in-app, push, e-mail; read at call time), c.identity.svc (the
// e-mail address; BE-089) and IDENTITY_LINK_BASE_URL (the e-mail's link);
// BE-162b: c.feed.svc (MessageReports: a message report in the moderation
// queue, same transaction; BE-292: on an inquiry too), c.students.svc
// (LevelThreeNames: the company's conversation list) and c.events.hub (the
// realtime hub BE-054 built: the conversations' signal and their two
// WebSockets; one hub per process);
// BE-289: c.events.svc (the caller's read of the event an inquiry is
// about), c.directory.svc (a club's claim), c.orgs.svc (who answers for a
// host, the parties' logos) and MESSAGING_CLUB_INQUIRIES_ENABLED (the
// feature's gate, off by default).
//
// Provided, set in build: svc (messaging.Service), the KVKK provider
// (contact_requests, contact_blocks and, BE-162, conversations,
// conversation_messages, conversation_user_states; BE-162b:
// message_reports, message_report_messages, retained and never exported,
// gone with their content report; BE-289: club_inquiries,
// club_inquiry_messages; BE-292: club_inquiry_reports,
// club_inquiry_report_messages, as message_reports) and the retention
// sweeper of contact_request_closed, conversation_closed and
// club_inquiry_closed.
// tasks: messaging.expire_requests (01 §7, :40 hourly),
// messaging.expire_club_inquiries (:45 hourly, BE-289) and the notice
// subscriptions (contact_request.created, contact_request.closed,
// conversation.message_sent; club_inquiry.created, .answered,
// .message_sent). Neither the provider, the sweeper nor the jobs depend on
// the gate.
type messagingWiring struct {
	store messaging.Store
	tx    db.TxManager

	mod  messaging.Module
	svc  messaging.Service // set by build
	late *container        // the container, for the matrix fixtures
}

func (w *messagingWiring) build(c *container) error {
	store, tx := w.store, w.tx
	if c.infra.db != nil {
		if store == nil {
			store = messaging.NewGormStore(c.infra.db.ORM)
		}
		if tx == nil {
			tx = c.infra.db.Tx
		}
	}
	if store == nil || tx == nil {
		return errors.New("messaging: no store (database not opened)")
	}
	if c.students.svc == nil || c.entitlements.svc == nil || c.orgs.svc == nil || c.audit.svc == nil ||
		c.discovery.svc == nil {
		return errors.New("messaging: students, entitlements, orgs, audit or discovery is not built")
	}
	d := messaging.Deps{
		Store: store, Tx: tx, Audit: c.audit.svc, Idempotency: c.infra.idempotency, Clock: c.infra.clock,
		Log: c.infra.log.With("module", "messaging"), Entitlements: c.entitlements.svc, Grants: c.students.svc,
		Contacts: c.students.svc, Students: c.students.svc, Orgs: c.orgs.svc, Pseudonyms: c.discovery.svc,
		Resolve: func(ctx context.Context, companyOrgID uuid.UUID, anonID string) (uuid.UUID, bool, error) {
			if h := c.hooks.anonResolver; h != nil {
				return h(ctx, companyOrgID, anonID)
			}
			return uuid.Nil(), false, nil
		},
		Sender: messagingSender{c: c}, ClubInquiries: c.infra.cfg.Messaging.ClubInquiriesEnabled,
	}
	if c.infra.outbox != nil {
		d.Outbox = c.infra.outbox
	}
	if svc := c.feed.svc; svc != nil {
		d.Posts, d.Reports = svc, svc
	}
	d.Names = c.students.svc
	if svc := c.events.svc; svc != nil {
		d.Events = svc
	}
	if svc := c.directory.svc; svc != nil {
		d.Clubs = svc
	}
	if hub := c.events.hub; hub != nil {
		d.Live = hub
	}
	// The e-mail of the notices needs the address (identity) and the link
	// origin; config makes IDENTITY_LINK_BASE_URL an absolute URL, test
	// containers may leave it empty (in-app and push only).
	if svc, base := c.identity.svc, c.infra.cfg.Identity.LinkBaseURL; svc != nil && base != "" {
		d.Users, d.LinkBaseURL = svc, base
	}
	mod, err := messaging.New(d)
	if err != nil {
		return err
	}
	w.mod, w.svc, w.late = mod, mod.Service, c
	c.privacy = append(c.privacy, mod.Privacy)
	c.sweepers = append(c.sweepers, mod.Sweeper)
	return nil
}

// messagingSender adapts notify (L3) to messaging.Sender, read at call
// time; a missing sender fails the task (retried), it never drops a notice.
type messagingSender struct{ c *container }

func (s messagingSender) Send(ctx context.Context, m notify.Message) (uuid.UUID, error) {
	if s.c.notify.svc == nil {
		return uuid.Nil(), errors.New("messaging: notify is not wired")
	}
	return s.c.notify.svc.Send(ctx, m)
}

// tasks schedules messaging.expire_requests (01 §7: every hour at :40,
// default) and messaging.expire_club_inquiries (:45, BE-289) and subscribes
// the notices of the contact requests, the conversations and the inquiries.
func (w *messagingWiring) tasks(c *container) {
	w.mod.Subscribe(c.infra.subs)
	for _, j := range w.mod.Jobs() {
		c.infra.jobs.Schedule(j)
	}
}

// routes: the 48 operations of 04 §2.9 (10 contact request, 16
// conversation operations, BE-162; 3 message report operations, BE-162b;
// 19 club inquiry operations, BE-289 and BE-292)
// and the conversations' two WebSockets (gin routes, not operations;
// BE-162b); w.svc and c.events.hub are nil under `koro openapi`, which
// both tolerate.
func (w *messagingWiring) routes(c *container, api huma.API) {
	messaging.Register(api, w.svc)
	messaging.RegisterLive(api, w.svc, c.events.hub, c.actors)
}
