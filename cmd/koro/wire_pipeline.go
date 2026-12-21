package main

import (
	"errors"

	"github.com/danielgtaylor/huma/v2"

	"koro/internal/pipeline"
	"koro/internal/platform/db"
)

// pipelineWiring wires the pipeline module (L11, next to ledger and
// billing: it reads events, directory, orgs and identity, and stats may
// read it later; BE-286, design sirket-takvim-takip-2026-12-21 §4). Only
// tickets of the pipeline module edit this file (BE-001 R4).
//
// Seams (nil in production):
//
//	store  nil → pipeline.NewGormStore over the app_rw pool; tests preset the in-memory store
//	tx     nil → the app_rw pool's TxManager; tests preset db.NopTx
//
// Consumed (built in lower layers): c.events.svc (the caller's own event
// read and the summaries of a list), c.orgs.svc (the company's status, the
// counterparts' cards and logos, the assignee's membership),
// c.directory.svc (a club counterpart's university and claim),
// c.identity.svc (the members' names), c.audit.svc,
// c.infra.idempotency and, for the calendar's marks (BE-287), the
// Statistics reads of c.orders.svc (SponsoredEvents) and c.catalog.svc
// (EventsWithOpenOfferings), asserted on their services like stats does.
//
// Provided, set in build: svc (pipeline.Service), the KVKK provider
// (pipeline_items, pipeline_notes, pipeline_activities) and the retention
// sweeper of pipeline_item_closed and pipeline_item_stale; in tasks the
// subscriptions to Koro's own events and the morning reminder (BE-288:
// c.orders.svc's ForBilling, ListOrgOrders and GetOrder, notify through
// notifySender; BE-289: c.messaging.svc's InquiryFacts and, on the records
// themselves, CurrentInquiries (BE-292), which know no inquiry while
// MESSAGING_CLUB_INQUIRIES_ENABLED is false).
type pipelineWiring struct {
	store pipeline.Store
	tx    db.TxManager

	svc  pipeline.Service // set by build
	mod  pipeline.Module  // set by build: the subscriptions and the morning job (BE-288)
	late *container       // the container, for the matrix fixtures
}

func (w *pipelineWiring) build(c *container) error {
	store, tx := w.store, w.tx
	if c.infra.db != nil {
		if store == nil {
			store = pipeline.NewGormStore(c.infra.db.ORM)
		}
		if tx == nil {
			tx = c.infra.db.Tx
		}
	}
	if store == nil || tx == nil {
		return errors.New("pipeline: no store (database not opened)")
	}
	if c.events.svc == nil || c.orgs.svc == nil || c.directory.svc == nil || c.identity.svc == nil || c.audit.svc == nil {
		return errors.New("pipeline: events, orgs, directory, identity or audit is not built")
	}
	purchases, ok := c.orders.svc.(pipeline.Purchases)
	if !ok {
		return errors.New("pipeline: orders is not built or without SponsoredEvents")
	}
	offerings, ok := c.catalog.svc.(pipeline.Offerings)
	if !ok {
		return errors.New("pipeline: catalog is not built or without EventsWithOpenOfferings")
	}
	ordersRead, ok := c.orders.svc.(pipeline.Orders)
	if !ok {
		return errors.New("pipeline: orders is not built or without ForBilling")
	}
	if c.messaging.svc == nil {
		return errors.New("pipeline: messaging is not built")
	}
	mod, err := pipeline.New(pipeline.Deps{
		Store: store, Tx: tx, Audit: c.audit.svc, Idempotency: c.infra.idempotency, Clock: c.infra.clock,
		Log: c.infra.log.With("module", "pipeline"), Events: c.events.svc, Orgs: c.orgs.svc, Clubs: c.directory.svc,
		Users: c.identity.svc, Purchases: purchases, Offerings: offerings, Orders: ordersRead, Sender: notifySender{c: c},
		Inquiries: c.messaging.svc,
	})
	if err != nil {
		return err
	}
	w.svc, w.mod, w.late = mod.Service, mod, c
	c.privacy = append(c.privacy, mod.Privacy)
	c.sweepers = append(c.sweepers, mod.Sweeper)
	return nil
}

// tasks: the subscriptions to Koro's own events (order.placed, .cancelled,
// .expired; event.cancelled, .schedule_changed, .updated;
// membership.ended; club_inquiry.created, .answered, BE-289) and the
// morning reminder (pipeline.due_step_reminders; BE-288, design §4.4,
// §3.2-6).
func (w *pipelineWiring) tasks(c *container) {
	w.mod.Subscribe(c.infra.subs)
	for _, j := range w.mod.Jobs() {
		c.infra.jobs.Schedule(j)
	}
}

// routes: the eight operations of slice 1 and the calendar and the CSV
// export of slice 2 (design §5.1; BE-287); w.svc is nil under
// `koro openapi`, which Register tolerates.
func (w *pipelineWiring) routes(_ *container, api huma.API) { pipeline.Register(api, w.svc) }
