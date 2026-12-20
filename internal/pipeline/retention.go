package pipeline

import (
	"context"
	"fmt"
	"time"

	"koro/internal/platform/db"
	"koro/internal/platform/privacy"
)

// Retention (design §4.5, K8; 02 §24.2 doc patch): a closed record (won,
// lost) is hard deleted 24 months after its closing
// (pipeline_item_closed), an open one 24 months after its last activity
// (pipeline_item_stale; the policy's anchor last_seen_at is the record's
// last_activity_at). Notes and history go with the record (CASCADE). A
// company that closes keeps its records until the second rule. kvkk.
// retention_sweep calls the sweeper; an unapproved policy is a dry run
// (count only), an approved one deletes in batches of RetentionBatch, one
// transaction each, oldest first.

const (
	// PolicyItemClosed is the retention policy of the closed records.
	PolicyItemClosed = "pipeline_item_closed"
	// PolicyItemStale is the retention policy of the open records.
	PolicyItemStale = "pipeline_item_stale"
	// RetentionBatch is the most records one purge transaction deletes.
	RetentionBatch = 1000
)

// sweeper is pipeline's privacy.RetentionSweeper.
type sweeper struct{ s *service }

var _ privacy.RetentionSweeper = sweeper{}

// PolicyCodes implements privacy.RetentionSweeper.
func (sweeper) PolicyCodes() []string { return []string{PolicyItemClosed, PolicyItemStale} }

// Sweep implements privacy.RetentionSweeper.
func (w sweeper) Sweep(ctx context.Context, p privacy.RetentionPolicy, now time.Time) (privacy.SweepResult, error) {
	st := w.s.items()
	var (
		count func(ctx context.Context, cutoff time.Time) (int, error)
		purge func(ctx context.Context, cutoff time.Time, limit int) (int, error)
	)
	switch p.Code {
	case PolicyItemClosed:
		count, purge = st.CountClosedBefore, st.PurgeClosed
	case PolicyItemStale:
		count, purge = st.CountStaleBefore, st.PurgeStale
	default:
		return privacy.SweepResult{}, fmt.Errorf("pipeline: no retention sweep for policy %q", p.Code)
	}
	cutoff := now.Add(-p.Retention)
	res := privacy.SweepResult{PolicyCode: p.Code, Table: "pipeline_items", Method: privacy.MethodHardDelete}
	if !p.LegalApproved {
		n, err := count(ctx, cutoff)
		res.Count = n
		return res, err
	}
	n, err := db.Batches(ctx, w.s.d.Tx, RetentionBatch, func(ctx context.Context) (int, error) {
		return purge(ctx, cutoff, RetentionBatch)
	})
	res.Count = n
	return res, err
}
