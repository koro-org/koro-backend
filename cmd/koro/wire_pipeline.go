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
// c.identity.svc (the members' names), c.audit.svc and
// c.infra.idempotency.
//
// Provided, set in build: svc (pipeline.Service), the KVKK provider
// (pipeline_items, pipeline_notes, pipeline_activities) and the retention
// sweeper of pipeline_item_closed and pipeline_item_stale. No task yet:
// BE-288 adds the subscriptions (orders, events, memberships) and the
// morning reminder.
type pipelineWiring struct {
	store pipeline.Store
	tx    db.TxManager

	svc  pipeline.Service // set by build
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
	mod, err := pipeline.New(pipeline.Deps{
		Store: store, Tx: tx, Audit: c.audit.svc, Idempotency: c.infra.idempotency, Clock: c.infra.clock,
		Log: c.infra.log.With("module", "pipeline"), Events: c.events.svc, Orgs: c.orgs.svc, Clubs: c.directory.svc,
		Users: c.identity.svc,
	})
	if err != nil {
		return err
	}
	w.svc, w.late = mod.Service, c
	c.privacy = append(c.privacy, mod.Privacy)
	c.sweepers = append(c.sweepers, mod.Sweeper)
	return nil
}

// tasks: none in slice 1 (BE-288 subscribes to Koro's own events).
func (w *pipelineWiring) tasks(*container) {}

// routes: the eight operations of slice 1 (design §5.1); w.svc is nil
// under `koro openapi`, which Register tolerates.
func (w *pipelineWiring) routes(_ *container, api huma.API) { pipeline.Register(api, w.svc) }
