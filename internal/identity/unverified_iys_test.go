package identity_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/identity"
)

// iysHoldsRec is consent's side of the cleanup (IYSHolds): it records the
// accounts handed over and whether a transaction carried the call.
type iysHoldsRec struct {
	mu    sync.Mutex
	calls [][]uuid.UUID
	inTx  []bool
	err   error
}

func (r *iysHoldsRec) CancelHeldIYS(ctx context.Context, ids []uuid.UUID) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, slices.Clone(ids))
	r.inTx = append(r.inTx, ctx.Value(txKey{}) != nil)
	if r.err != nil {
		return 0, r.err
	}
	return len(ids), nil
}

// TestUnverifiedCleanup_CancelsWaitingIYSWithTheTombstone (BE-267, T-465):
// each batch of the unverified account cleanup hands exactly the accounts
// it erased to consent in its own transaction, so their waiting İYS
// submissions are cancelled with the tombstone; when consent fails, the
// batch fails before its destruction record (in the database the
// tombstones roll back with it).
func TestUnverifiedCleanup_CancelsWaitingIYSWithTheTombstone(t *testing.T) {
	t.Parallel()
	holds, rec := &iysHoldsRec{}, &destructionRec{}
	e := newEnv(t, func(d *identity.Deps) { d.Destructions, d.IYSHolds = rec, holds })
	ctx := t.Context()
	if err := e.svc.Register(ctx, authz.Anonymous(), e.registration("bot@example.com")); err != nil {
		t.Fatal(err)
	}
	bot, _, err := e.svc.FindByEmail(ctx, "bot@example.com")
	if err != nil {
		t.Fatal(err)
	}
	e.activeUser(t, "kept@example.com")
	job := e.mod.UnverifiedAccountJobs(nil)[0]
	e.clk.Advance(identity.UnverifiedAccountRetention + time.Hour)
	if err := job.Handle(ctx); err != nil {
		t.Fatal(err)
	}
	holds.mu.Lock()
	calls, inTx := slices.Clone(holds.calls), slices.Clone(holds.inTx)
	holds.mu.Unlock()
	if len(calls) != 1 || !slices.Equal(calls[0], []uuid.UUID{bot}) || !inTx[0] {
		t.Fatalf("consent got %v (in a transaction: %v), want the erased account once, in the batch's transaction", calls, inTx)
	}
	if rows := rec.all(); len(rows) != 1 || rows[0].Count != 1 {
		t.Fatalf("destruction rows = %+v", rows)
	}
	if err := job.Handle(ctx); err != nil {
		t.Fatal(err)
	}
	holds.mu.Lock()
	again := len(holds.calls)
	holds.mu.Unlock()
	if again != 1 {
		t.Errorf("a run that erased nothing called consent (%d calls)", again)
	}

	down := errors.New("consent: connection reset")
	holds.mu.Lock()
	holds.err = down
	holds.mu.Unlock()
	if err := e.svc.Register(ctx, authz.Anonymous(), e.registration("bot2@example.com")); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(identity.UnverifiedAccountRetention + time.Hour)
	if err := job.Handle(ctx); !errors.Is(err, down) {
		t.Fatalf("cleanup while consent fails = %v, want its error", err)
	}
	if rows := rec.all(); len(rows) != 1 {
		t.Fatalf("a failed batch wrote its destruction record: %+v", rows)
	}
}
