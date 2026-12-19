package audit_test

import (
	"slices"
	"testing"
	"time"

	"koro/internal/audit"
	"koro/internal/authz/authztest"
	"koro/internal/platform/civil"
	"koro/internal/platform/privacy"
)

// TestSweeper_AuditEvents (audit_events, 10 years; BE-057, BE-278): nothing
// is due before the period; after it, unapproved, the sweep counts the
// chained rows of the days past the period; approved, it deletes them day
// by day up to their roots and the chain stays verifiable from the newest
// purged root, which audit_roots (10 years as well) keeps; unchained and
// young rows stay.
func TestSweeper_AuditEvents(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	ctx := t.Context()
	if got := e.m.Sweeper.PolicyCodes(); !slices.Equal(got, []string{audit.PolicyEvents, audit.PolicyRoots}) {
		t.Fatalf("PolicyCodes() = %v", got)
	}
	e.logN(t, ctx, 3, "identity.session.create", authztest.ID("student"), nil)
	e.chain(t)
	e.clk.Set(t0.Add(24 * time.Hour))
	if err := audit.DailyRoots(ctx, e.m); err != nil {
		t.Fatal(err)
	}
	e.logN(t, ctx, 2, "identity.session.create", authztest.ID("student"), nil) // after the root
	e.chain(t)

	years := func(code string, now time.Time) privacy.RetentionPolicy {
		return privacy.RetentionPolicy{Code: code, Retention: now.Sub(now.AddDate(-10, 0, 0))}
	}
	early := t0.AddDate(9, 11, 0) // inside the 10 years: approved, the sweep still deletes nothing
	p := years(audit.PolicyEvents, early)
	p.LegalApproved = true
	if res, err := e.m.Sweeper.Sweep(ctx, p, early); err != nil || res.Count != 0 {
		t.Fatalf("sweep inside the period = %+v, %v", res, err)
	}

	later := t0.AddDate(10, 0, 3) // the day0 root is past the 10-year period
	p = years(audit.PolicyEvents, later)
	res, err := e.m.Sweeper.Sweep(ctx, p, later)
	if err != nil || res.Count != 3 || res.Table != "audit_events" {
		t.Fatalf("dry run = %+v, %v; want the 3 rows of day0", res, err)
	}
	if n := len(e.chained(t)); n != 5 {
		t.Fatalf("a dry run deleted: %d chained rows", n)
	}
	p.LegalApproved = true
	if res, err = e.m.Sweeper.Sweep(ctx, p, later); err != nil || res.Count != 3 {
		t.Fatalf("sweep = %+v, %v", res, err)
	}
	if rows := e.chained(t); len(rows) != 2 || *rows[0].ChainSeq != 4 {
		t.Fatalf("chained rows after the purge = %d", len(rows))
	}
	// The day0 root is past its own 10 years too, but the verification
	// starts there: it stays.
	roots := years(audit.PolicyRoots, later)
	roots.LegalApproved = true
	if res, err := e.m.Sweeper.Sweep(ctx, roots, later); err != nil || res.Count != 0 {
		t.Fatalf("sweep of the starting root = %+v, %v", res, err)
	}
	// The chain goes on from the root: a new row links and verifies.
	e.clk.Set(later)
	e.logN(t, ctx, 1, "identity.session.create", authztest.ID("student"), nil)
	e.chain(t)
	if res, err := audit.VerifyRange(ctx, e.m, day0.AddDays(1), civil.Today(later)); err != nil || !res.OK || res.CheckedRows != 3 {
		t.Fatalf("VerifyRange() after the purge = %+v, %v", res, err)
	}
	// Idempotent; one day earlier nothing would have gone.
	if res, err := e.m.Sweeper.Sweep(ctx, p, later); err != nil || res.Count != 0 {
		t.Fatalf("rerun = %+v, %v", res, err)
	}
}
