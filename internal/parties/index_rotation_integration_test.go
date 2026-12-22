//go:build integration

package parties_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/parties"
	"koro/internal/platform/clock"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/outbox"
	"koro/internal/platform/queue"
	"koro/internal/platform/testutil"
)

// TestLegalParty_IndexKeySwitch_TwoReplicas (BE-313): while the switch rolls
// out one replica writes a national ID under the first key and another one
// under the second, at the same moment. The unique index cannot see that; one
// of them gets the party, the other 409.
func TestLegalParty_IndexKeySwitch_TwoReplicas(t *testing.T) {
	t.Parallel()
	d := testutil.NewDB(t)
	w := pgWorld(d)
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Microsecond))
	fin := authz.Actor{Kind: authz.KindUser, UserID: w.user(t), MFAVerified: true, PlatformRoles: []authz.PlatformRole{authz.PlatformFinanceAdmin}}
	replica := func(active string) parties.Service {
		t.Helper()
		idx := &rotatingIndexer{}
		idx.use(t, active, "", "x2")
		sealer, _ := testKeys(t)
		mod, err := parties.New(parties.Deps{
			Store: parties.NewGormStore(d.ORM), Tx: d.Tx, Orgs: newFakeOrgs(), Files: newFakeFiles(), Clock: clk, Log: discard(),
			Audit:  audit.New(audit.Deps{Store: audit.NewGormStore(d.ORM), Tx: d.Tx, Clock: clk, Log: discard()}).Service,
			Sealer: sealer, Indexer: idx, AllowNaturalPersonPayees: true, Outbox: outbox.NewMem(clk), Queue: queue.NewMem(),
			Idempotency: idempotency.New(idempotency.Deps{Tx: d.Tx, Store: idempotency.NewGormStore(d.ORM), Clock: clk, Log: discard()}),
		})
		if err != nil {
			t.Fatal(err)
		}
		return mod.Service
	}
	replicas := []parties.Service{replica(""), replica("x2")}
	ctx := ctxOf(t, fin)
	for _, tckn := range []string{tcknA, tcknB, "10000000214"} {
		errs := make([]error, 6)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Go(func() { _, errs[i] = replicas[i%2].AdminCreateParty(ctx, fin, individual(tckn)) })
		}
		wg.Wait()
		created := 0
		for _, err := range errs {
			switch {
			case err == nil:
				created++
			case !errors.Is(err, parties.ErrTaxIDTaken):
				t.Errorf("a refused writer got %v, want ErrTaxIDTaken", err)
			}
		}
		if created != 1 {
			t.Errorf("%d parties have the national ID, want 1", created)
		}
	}
}
