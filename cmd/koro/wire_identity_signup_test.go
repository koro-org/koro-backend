package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/identity"
	"koro/internal/kvkk"
	"koro/internal/platform/clock"
	"koro/internal/platform/config"
	"koro/internal/platform/obs"
	"koro/internal/platform/privacy"
	"koro/internal/platform/queue"
)

// TestWire_UnverifiedAccountsCleanup (BE-265): the policy
// unverified_account (000209) is the 7-day anonymisation of identity;
// identity.unverified_accounts_cleanup reads it from kvkk, turns the
// unverified account past it into a tombstone, keeps a recent one and an
// active one, and writes its batch's destruction_logs row through kvkk's
// recorder (hooks.destruction, read at call time). A disabled policy skips
// the run; without the hook the run fails.
func TestWire_UnverifiedAccountsCleanup(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestContainer(t)
	store := identity.NewMemStore(clock.Real().Now)
	c.identity.store = store
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	p, ok := seedPolicies(t)[identity.PolicyUnverifiedAccount]
	if !ok || p.Period != (kvkk.Period{Days: 7}) || p.Anchor != "last_seen_at" || p.Method != privacy.MethodAnonymize ||
		p.OwnerModule != "identity" || p.Target != "users" || !p.Enabled || p.LegalApproved {
		t.Fatalf("unverified_account = %+v, %v; want 7 days after last_seen_at, anonymize, identity, users, enabled", p, ok)
	}
	mem, ok := c.kvkk.records.(*kvkk.MemRecords)
	if !ok {
		t.Fatalf("kvkk records = %T, want the in-memory store", c.kvkk.records)
	}
	mem.PutPolicy(p)
	var job queue.Job
	for _, j := range c.infra.jobs.Jobs() {
		if j.Name == identity.UnverifiedAccountsCleanupJobName {
			job = j
		}
	}
	if job.Handle == nil || job.Timeout < 10*time.Minute {
		t.Fatalf("cleanup job %+v", job)
	}
	now := c.infra.clock.Now()
	seed := func(status identity.Status, age time.Duration) uuid.UUID {
		t.Helper()
		id := uuid.NewV7()
		addr := id.String() + "@unverified.koro.test"
		u := identity.User{ID: id, Status: status, Email: addr, EmailNormalized: addr, FirstName: "Ada", LastName: "Yılmaz",
			Persona: identity.PersonaCompany, Locale: identity.LocaleTR}
		if status == identity.StatusActive {
			at := now.Add(-age)
			u.EmailVerifiedAt = &at
		}
		if err := store.SeedAt(now.Add(-age), func() error { return store.InsertUser(ctx, u) }); err != nil {
			t.Fatal(err)
		}
		return id
	}
	statusOf := func(id uuid.UUID) identity.Status {
		t.Helper()
		u, err := store.User(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return u.Status
	}
	stale := seed(identity.StatusPendingEmail, 8*24*time.Hour)
	recent := seed(identity.StatusPendingEmail, 6*24*time.Hour)
	active := seed(identity.StatusActive, 30*24*time.Hour)
	if err := job.Handle(ctx); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if u, _ := store.User(ctx, stale); u.Status != identity.StatusErased || u.Email != "" || u.ErasedAt == nil {
		t.Fatalf("the stale unverified account = %+v, want a tombstone", u)
	}
	if statusOf(recent) != identity.StatusPendingEmail || statusOf(active) != identity.StatusActive {
		t.Fatal("the cleanup erased a recent unverified or an active account")
	}
	logs, err := mem.DestructionLogs(ctx, kvkk.DestructionFilter{PolicyCode: identity.PolicyUnverifiedAccount}, nil, 10)
	if err != nil || len(logs) != 1 || logs[0].RecordCount != 1 || logs[0].Method != privacy.MethodAnonymize ||
		logs[0].Module != "identity" || logs[0].Target != "users" {
		t.Fatalf("destruction rows = %+v, %v", logs, err)
	}

	// A disabled policy skips the run (no fallback to the default period).
	off := p
	off.Enabled = false
	mem.PutPolicy(off)
	waiting := seed(identity.StatusPendingEmail, 9*24*time.Hour)
	if err := job.Handle(ctx); err != nil {
		t.Fatalf("cleanup under a disabled policy: %v", err)
	}
	if statusOf(waiting) != identity.StatusPendingEmail {
		t.Fatal("the cleanup erased under a disabled policy")
	}
	mem.PutPolicy(p)

	// Without kvkk's recorder the batch fails (in the database its
	// transaction rolls back with the tombstones; the job is retried and
	// then dead-lettered).
	c.hooks.destruction = nil
	seed(identity.StatusPendingEmail, 9*24*time.Hour)
	if err := job.Handle(ctx); err == nil {
		t.Fatal("the cleanup ran without the destruction record")
	}
}

// TestWire_SignupEmailBudget (BE-265): the configuration's sign-up e-mail
// budget defaults to identity's, and the API and the worker register
// koro_signups_total and koro_signup_emails_total next to the SMS counter,
// and koro_signin_failed_total with all its series at 0 (BE-305).
func TestWire_SignupEmailBudget(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load[struct {
		config.Common
		Identity config.Identity
	}](map[string]string{"APP_ENV": "dev"})
	if err != nil {
		t.Fatal(err)
	}
	if got := (identity.Budget{PerHour: cfg.Identity.SignupEmailBudgetPerHour, PerDay: cfg.Identity.SignupEmailBudgetPerDay}); got != identity.DefaultSignupEmailBudget {
		t.Fatalf("configuration %+v, identity %+v", got, identity.DefaultSignupEmailBudget)
	}
	c := newTestContainer(t)
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	m := obs.NewMetrics()
	if err := c.identity.metrics(m); err != nil {
		t.Fatal(err)
	}
	if err := c.identity.metrics(m); err == nil {
		t.Fatal("the identity counters registered twice on one registry")
	}
	// BE-305: the series exist before the first failed sign-in.
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, obs.MetricsPath, nil))
	for _, want := range []string{
		`koro_signin_failed_total{reason="unknown_account",step="password"} 0`,
		`koro_signin_failed_total{reason="invalid_mfa_code",step="second_factor"} 0`,
	} {
		if !strings.Contains(rec.Body.String(), want+"\n") {
			t.Errorf("metrics lack %s", want)
		}
	}
}
