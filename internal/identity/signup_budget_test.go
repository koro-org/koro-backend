package identity_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/httpx"
	"koro/internal/platform/privacy"
	"koro/internal/platform/queue"
)

// signupEnv is an env with the sign-up e-mail budget b and a destruction
// recorder.
func signupEnv(t *testing.T, b identity.Budget) (*env, *destructionRec) {
	t.Helper()
	rec := &destructionRec{}
	return newEnv(t, func(d *identity.Deps) { d.SignupEmailBudget, d.Destructions = b, rec }), rec
}

// destructionRec records the destruction rows of the cleanup (kvkk's
// recorder in production).
type destructionRec struct {
	mu   sync.Mutex
	rows []privacy.Destruction
}

func (r *destructionRec) Record(_ context.Context, d privacy.Destruction) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows = append(r.rows, d)
	return nil
}

func (r *destructionRec) all() []privacy.Destruction {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]privacy.Destruction(nil), r.rows...)
}

// sendTokens runs identity.send_email_token for the outbox events from
// index from on (the worker) and returns each handler's answer.
func (e *env) sendTokens(t *testing.T, from int) []error {
	t.Helper()
	var out []error
	for _, ev := range e.out.Events()[from:] {
		for _, s := range e.subs.For(ev.Topic) {
			b, err := json.Marshal(ev)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, s.HandleTask(workerCtx(t), b))
		}
	}
	return out
}

// runNotice runs the queued security notice tasks and returns their answers.
func (e *env) runNotice(t *testing.T) []error {
	t.Helper()
	var out []error
	for _, x := range e.q.Tasks() {
		if x.Type == identity.SendSecurityNoticeTaskName {
			out = append(out, e.mod.Tasks()[0].Handle(workerCtx(t), x.Payload))
		}
	}
	return out
}

// counter is one value of a two-label identity counter.
func counter(cs []identity.CounterSample, a, b string) uint64 {
	for _, c := range cs {
		if c.Labels == [2]string{a, b} {
			return c.Value
		}
	}
	return 0
}

// sentOf counts the e-mails of template.
func (e *env) sentOf(template string) int {
	n := 0
	for _, m := range e.mail.sent() {
		if m.Template == template {
			n++
		}
	}
	return n
}

// from is a request context of the client IP ip.
func from(t *testing.T, ip string) context.Context {
	t.Helper()
	return httpx.WithClientIP(t.Context(), ip)
}

// staleLookup answers UserByEmail with a stale view of one account, as a
// read that raced the account's erasure would (BE-265).
type staleLookup struct {
	identity.Store
	mu    sync.Mutex
	stale *identity.User
}

func (s *staleLookup) UserByEmail(ctx context.Context, normalized string) (identity.User, bool, error) {
	s.mu.Lock()
	u := s.stale
	s.mu.Unlock()
	if u != nil && u.EmailNormalized == normalized {
		return *u, true, nil
	}
	return s.Store.UserByEmail(ctx, normalized)
}

// TestSignupEmailBudget_DefersInTheQueue: verification links spend the
// sign-up e-mail budget in the worker; once it is spent the registration
// still answers 202 and the e-mail waits in the queue (a deferral: no
// failure, no retry spent) until the budget refills; a link that expires
// while it waits is not sent.
func TestSignupEmailBudget_DefersInTheQueue(t *testing.T) {
	t.Parallel()
	e, _ := signupEnv(t, identity.Budget{PerHour: 2, PerDay: 3})
	for i, addr := range []string{"a@example.com", "b@example.com", "c@example.com"} {
		if err := e.svc.Register(from(t, "198.51.100."+string(rune('1'+i))), authz.Anonymous(), e.registration(addr)); err != nil {
			t.Fatalf("register %s: %v", addr, err)
		}
	}
	errs := e.sendTokens(t, 0)
	if len(errs) != 3 || errs[0] != nil || errs[1] != nil {
		t.Fatalf("send answers = %v", errs)
	}
	wait, ok := queue.DeferredFor(errs[2])
	if !ok || queue.IsPermanent(errs[2]) || wait < time.Second || wait > time.Hour+30*time.Minute {
		t.Fatalf("third link = %v (wait %s), want a deferral until the hour refills, plus its spread", errs[2], wait)
	}
	if n := e.sentOf("identity.verify_email"); n != 2 {
		t.Fatalf("%d links sent before the refill, want 2", n)
	}
	cs := e.mod.SignupEmailCounters()
	if counter(cs, identity.SignupEmailVerify, identity.SignupEmailSent) != 2 || counter(cs, identity.SignupEmailVerify, identity.SignupEmailDeferred) != 1 {
		t.Fatalf("koro_signup_emails_total = %+v", cs)
	}
	if n := counter(e.mod.SignupCounters(), string(identity.PersonaStudent), identity.SignupCreated); n != 3 {
		t.Fatalf("koro_signups_total created = %d, want 3", n)
	}

	e.clk.Advance(wait)
	if errs := e.sendTokens(t, 2); len(errs) != 1 || errs[0] != nil {
		t.Fatalf("the deferred link after the wait = %v", errs)
	}
	if n := e.sentOf("identity.verify_email"); n != 3 {
		t.Fatalf("%d links sent after the refill, want 3", n)
	}

	// The day is spent now: the next link waits, and expires waiting.
	if err := e.svc.Register(from(t, "198.51.100.9"), authz.Anonymous(), e.registration("d@example.com")); err != nil {
		t.Fatal(err)
	}
	if errs := e.sendTokens(t, 3); len(errs) != 1 {
		t.Fatalf("fourth link = %v", errs)
	} else if _, ok := queue.DeferredFor(errs[0]); !ok {
		t.Fatalf("fourth link = %v, want a deferral", errs[0])
	}
	e.clk.Advance(25 * time.Hour)
	if errs := e.sendTokens(t, 3); len(errs) != 1 || errs[0] != nil {
		t.Fatalf("the expired link = %v, want done", errs)
	}
	if n := e.sentOf("identity.verify_email"); n != 3 {
		t.Fatalf("an expired link was sent (%d links)", n)
	}
}

// TestSignupEmailBudget_SourceShare: one source (a client IP, an IPv6 /64)
// causes at most half of the budget; past it the link and the sign-up
// attempt notice are dropped in the API (no task) while the registration
// answers as before, and other sources keep their share.
func TestSignupEmailBudget_SourceShare(t *testing.T) {
	t.Parallel()
	e, _ := signupEnv(t, identity.Budget{PerHour: 4, PerDay: 8}) // a source: 2 an hour
	e.activeUser(t, "owner@example.com")
	events := len(e.out.Events())
	for i, c := range []struct{ ip, addr string }{
		{"2001:db8:1:1::1", "n1@example.com"}, {"2001:db8:1:1::2", "n2@example.com"}, // one /64
		{"2001:db8:1:1:ffff::3", "n3@example.com"}, // the same /64: over its share
		{"2001:db8:1:2::1", "n4@example.com"},      // another /64
	} {
		if err := e.svc.Register(from(t, c.ip), authz.Anonymous(), e.registration(c.addr)); err != nil {
			t.Fatalf("register %d: %v", i, err)
		}
	}
	if n := len(e.out.Events()) - events; n != 3 {
		t.Fatalf("%d verification links caused, want 3 (one dropped)", n)
	}
	if _, found, _ := e.svc.FindByEmail(t.Context(), "n3@example.com"); !found {
		t.Fatal("the registration over the source's share created no account")
	}
	e.q.Reset()
	if err := e.svc.Register(from(t, "2001:db8:1:1::9"), authz.Anonymous(), e.registration("owner@example.com")); err != nil {
		t.Fatal(err)
	}
	if n := len(e.runNotice(t)); n != 0 {
		t.Fatalf("%d sign-up attempt notices queued over the source's share", n)
	}
	cs := e.mod.SignupEmailCounters()
	if counter(cs, identity.SignupEmailVerify, identity.SignupEmailDropped) != 1 || counter(cs, identity.SignupEmailAttempt, identity.SignupEmailDropped) != 1 {
		t.Fatalf("koro_signup_emails_total = %+v", cs)
	}
}

// TestSignupEmailBudget_WaitingRoomIsBounded: the waits of an hour are at
// most four times the hourly budget; past it a waiting link is dropped (the
// task ends), and every wait stays within the budget's refill plus the
// grown spread.
func TestSignupEmailBudget_WaitingRoomIsBounded(t *testing.T) {
	t.Parallel()
	e, _ := signupEnv(t, identity.Budget{PerHour: 1, PerDay: 1}) // waiting room: 4 an hour
	e.activeUser(t, "first@example.com")                         // spends the budget
	events := len(e.out.Events())
	for i := range 5 {
		if err := e.svc.Register(from(t, "203.0.113."+string(rune('1'+i))), authz.Anonymous(), e.registration("w"+string(rune('a'+i))+"@example.com")); err != nil {
			t.Fatal(err)
		}
	}
	errs := e.sendTokens(t, events)
	var deferred, dropped int
	for _, err := range errs {
		wait, ok := queue.DeferredFor(err)
		switch {
		case ok:
			deferred++
			if wait > 24*time.Hour+30*time.Minute {
				t.Fatalf("wait %s", wait)
			}
		case err == nil:
			dropped++
		default:
			t.Fatalf("send = %v", err)
		}
	}
	if deferred != 4 || dropped != 1 {
		t.Fatalf("%d deferred, %d dropped; want 4 and 1", deferred, dropped)
	}
	cs := e.mod.SignupEmailCounters()
	if counter(cs, identity.SignupEmailVerify, identity.SignupEmailDropped) != 1 || counter(cs, identity.SignupEmailVerify, identity.SignupEmailDeferred) != 4 {
		t.Fatalf("koro_signup_emails_total = %+v", cs)
	}
	if n := e.sentOf("identity.verify_email"); n != 1 {
		t.Fatalf("%d links sent, want only the first", n)
	}
}

// TestSignupEmailBudget_OnlyWhatASignupCauses: the sign-up attempt notice
// to an active account spends the budget too and is dropped after waiting
// a link's lifetime; a password reset link and the other security notices
// never spend it; an unavailable limiter retries the e-mail instead of
// deferring it.
func TestSignupEmailBudget_OnlyWhatASignupCauses(t *testing.T) {
	t.Parallel()
	e, _ := signupEnv(t, identity.Budget{PerHour: 1, PerDay: 1})
	ctx := t.Context()
	e.activeUser(t, "owner@example.com") // its link spends the whole budget
	if err := e.svc.RequestPasswordReset(ctx, authz.Anonymous(), "owner@example.com"); err != nil {
		t.Fatal(err)
	}
	e.deliver(t) // the reset link goes although the budget is spent
	if e.sentOf("identity.password_reset") != 1 {
		t.Fatal("the password reset link waited for the sign-up budget")
	}
	e.q.Reset()
	if err := e.svc.Register(from(t, "192.0.2.7"), authz.Anonymous(), e.registration("owner@example.com")); err != nil {
		t.Fatal(err)
	}
	errs := e.runNotice(t)
	if len(errs) != 1 {
		t.Fatalf("sign-up attempt notices = %v", errs)
	}
	if _, ok := queue.DeferredFor(errs[0]); !ok {
		t.Fatalf("sign-up attempt notice = %v, want a deferral", errs[0])
	}
	cs := e.mod.SignupEmailCounters()
	if counter(cs, identity.SignupEmailAttempt, identity.SignupEmailDeferred) != 1 || counter(cs, identity.SignupEmailVerify, identity.SignupEmailSent) != 1 {
		t.Fatalf("koro_signup_emails_total = %+v", cs)
	}
	sc := e.mod.SignupCounters()
	if counter(sc, string(identity.PersonaStudent), identity.SignupCreated) != 1 || counter(sc, string(identity.PersonaStudent), identity.SignupExisting) != 1 {
		t.Fatalf("koro_signups_total = %+v", sc)
	}

	e.lim.Fail(errors.New("redis down"))
	errs = e.runNotice(t)
	if len(errs) != 1 || errs[0] == nil {
		t.Fatalf("notice with the limiter down = %v", errs)
	}
	if _, ok := queue.DeferredFor(errs[0]); ok {
		t.Fatal("an unavailable limiter deferred instead of retrying")
	}
	e.lim.Fail(nil)

	e.clk.Advance(25 * time.Hour) // the budget refilled, but the notice is a day late
	if errs := e.runNotice(t); len(errs) != 1 || errs[0] != nil {
		t.Fatalf("the late notice = %v, want done", errs)
	}
	if n := e.sentOf("identity.security_notice"); n != 0 {
		t.Fatalf("a day-late sign-up attempt notice was sent (%d)", n)
	}
	if counter(e.mod.SignupEmailCounters(), identity.SignupEmailAttempt, identity.SignupEmailDropped) != 1 {
		t.Fatal("the late notice was not counted as dropped")
	}
}

// TestIssueToken_NoTokenForATombstone: a resend or a reset request whose
// read raced the account's erasure writes no token and causes no e-mail,
// and answers as before.
func TestIssueToken_NoTokenForATombstone(t *testing.T) {
	t.Parallel()
	st := &staleLookup{}
	e := newEnv(t, func(d *identity.Deps) { st.Store = d.Store; d.Store = st })
	ctx := t.Context()
	if err := e.svc.Register(ctx, authz.Anonymous(), e.registration("raced@example.com")); err != nil {
		t.Fatal(err)
	}
	id, _, err := e.svc.FindByEmail(ctx, "raced@example.com")
	if err != nil {
		t.Fatal(err)
	}
	pending, err := e.store.User(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.EraseUser(ctx, id, e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	st.stale = &pending
	st.mu.Unlock()
	events := len(e.out.Events())
	if err := e.svc.ResendVerification(ctx, authz.Anonymous(), "raced@example.com"); err != nil {
		t.Fatalf("resend = %v", err)
	}
	if err := e.svc.RequestPasswordReset(ctx, authz.Anonymous(), "raced@example.com"); err != nil {
		t.Fatalf("reset = %v", err)
	}
	if n := len(e.out.Events()) - events; n != 0 {
		t.Fatalf("%d e-mails caused for a tombstone", n)
	}
	if n, _ := e.store.DeleteUserEmailTokens(ctx, id); n != 1 {
		t.Fatalf("the tombstone holds %d tokens, want only its registration link", n)
	}
}

// TestUnverifiedCleanup_ErasesAfterTheRetention: an account never verified
// becomes a tombstone UnverifiedAccountRetention after its registration:
// its link dies, its address is free, one destruction row records the
// batch. An active account stays.
func TestUnverifiedCleanup_ErasesAfterTheRetention(t *testing.T) {
	t.Parallel()
	e, rec := signupEnv(t, identity.Budget{})
	ctx := t.Context()
	if err := e.svc.Register(ctx, authz.Anonymous(), e.registration("lost@example.com")); err != nil {
		t.Fatal(err)
	}
	link := e.lastToken(t, "identity.verify_email")
	lost, _, err := e.svc.FindByEmail(ctx, "lost@example.com")
	if err != nil {
		t.Fatal(err)
	}
	active := e.activeUser(t, "kept@example.com")
	job := e.mod.UnverifiedAccountJobs(nil)[0]
	if job.Name != identity.UnverifiedAccountsCleanupJobName || job.Queue != queue.Low {
		t.Fatalf("job %+v", job)
	}

	e.clk.Advance(identity.UnverifiedAccountRetention - time.Minute)
	if err := job.Handle(ctx); err != nil {
		t.Fatal(err)
	}
	if len(rec.all()) != 0 {
		t.Fatal("an account was erased before its retention")
	}
	e.clk.Advance(2 * time.Minute)
	if err := job.Handle(ctx); err != nil {
		t.Fatal(err)
	}
	u, err := e.store.User(ctx, lost)
	if err != nil || u.Status != identity.StatusErased || u.Email != "" || u.PasswordHash != "" || u.FirstName != "" || u.BirthDate != nil {
		t.Fatalf("unverified account = %+v, %v; want a tombstone", u, err)
	}
	if a, _ := e.store.User(ctx, active.ID); a.Status != identity.StatusActive {
		t.Fatalf("active account = %s", a.Status)
	}
	rows := rec.all()
	if len(rows) != 1 || rows[0].PolicyCode != identity.PolicyUnverifiedAccount || rows[0].Module != "identity" ||
		rows[0].Method != privacy.MethodAnonymize || rows[0].Count != 1 || rows[0].RunID == uuid.Nil() ||
		!rows[0].PeriodCutoff.Equal(e.clk.Now().UTC().Truncate(time.Microsecond).Add(-identity.UnverifiedAccountRetention)) {
		t.Fatalf("destruction rows = %+v", rows)
	}
	wantStatus(t, e.svc.ConfirmEmail(ctx, authz.Anonymous(), link), http.StatusUnprocessableEntity)
	if err := e.svc.Register(ctx, authz.Anonymous(), e.registration("lost@example.com")); err != nil {
		t.Fatal(err)
	}
	if again, found, _ := e.svc.FindByEmail(ctx, "lost@example.com"); !found || again == lost {
		t.Fatal("the erased account's address is not free for a new account")
	}
}

// TestUnverifiedCleanup_OnlyItsOwnLinkKeepsTheAccount: a verification link
// resent within the period starts it again; a password reset request and
// failed sign-ins (anyone may cause them) do not; a policy period below a
// link's lifetime counts as that lifetime; a disabled policy skips the run.
func TestUnverifiedCleanup_OnlyItsOwnLinkKeepsTheAccount(t *testing.T) {
	t.Parallel()
	e, _ := signupEnv(t, identity.Budget{})
	ctx := t.Context()
	ids := map[string]uuid.UUID{}
	for _, addr := range []string{"resend@example.com", "reset@example.com", "knocked@example.com"} {
		if err := e.svc.Register(ctx, authz.Anonymous(), e.registration(addr)); err != nil {
			t.Fatal(err)
		}
		id, found, err := e.svc.FindByEmail(ctx, addr)
		if err != nil || !found {
			t.Fatalf("%s: %v %v", addr, found, err)
		}
		ids[addr] = id
	}
	want := func(when string, statuses map[string]identity.Status) {
		t.Helper()
		for addr, st := range statuses {
			if u, err := e.store.User(ctx, ids[addr]); err != nil || u.Status != st {
				t.Fatalf("%s: %s = %s, %v; want %s", when, addr, u.Status, err, st)
			}
		}
	}
	pending := map[string]identity.Status{"resend@example.com": identity.StatusPendingEmail,
		"reset@example.com": identity.StatusPendingEmail, "knocked@example.com": identity.StatusPendingEmail}

	// A policy of one hour is a link's lifetime: accounts whose link still
	// works stay.
	short := e.mod.UnverifiedAccountJobs(func(context.Context) (time.Duration, error) { return time.Hour, nil })[0]
	e.clk.Advance(2 * time.Hour)
	if err := short.Handle(ctx); err != nil {
		t.Fatal(err)
	}
	want("after 2 hours, policy 1 hour", pending)

	e.clk.Advance(6 * 24 * time.Hour)
	if err := e.svc.ResendVerification(ctx, authz.Anonymous(), "resend@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.RequestPasswordReset(ctx, authz.Anonymous(), "reset@example.com"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		_, err := e.svc.CreateSession(ctx, authz.Anonymous(), identity.Login{Email: "knocked@example.com", Password: "wrong password 123", Client: identity.ClientWeb})
		wantStatus(t, err, http.StatusUnauthorized)
	}
	e.clk.Advance(2 * 24 * time.Hour)
	off := e.mod.UnverifiedAccountJobs(func(context.Context) (time.Duration, error) { return 0, identity.ErrRetentionOff })[0]
	if err := off.Handle(ctx); err != nil {
		t.Fatalf("a run of a disabled policy = %v, want skipped", err)
	}
	want("policy off", pending)
	job := e.mod.UnverifiedAccountJobs(nil)[0]
	if err := job.Handle(ctx); err != nil {
		t.Fatal(err)
	}
	want("8 days after the registration", map[string]identity.Status{"resend@example.com": identity.StatusPendingEmail,
		"reset@example.com": identity.StatusErased, "knocked@example.com": identity.StatusErased})
	e.clk.Advance(6 * 24 * time.Hour)
	if err := job.Handle(ctx); err != nil {
		t.Fatal(err)
	}
	want("8 days after the resent link", map[string]identity.Status{"resend@example.com": identity.StatusErased})
}

// TestUnverifiedCleanup_NeedsTheDestructionRecord: without kvkk's recorder
// the cleanup erases nothing and fails (the job is retried, then
// dead-lettered).
func TestUnverifiedCleanup_NeedsTheDestructionRecord(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	if err := e.svc.Register(ctx, authz.Anonymous(), e.registration("norecord@example.com")); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(identity.UnverifiedAccountRetention + time.Hour)
	if err := e.mod.UnverifiedAccountJobs(nil)[0].Handle(ctx); err == nil {
		t.Fatal("the cleanup ran without the destruction record")
	}
	if _, found, _ := e.svc.FindByEmail(ctx, "norecord@example.com"); !found {
		t.Fatal("an account was erased without its destruction record")
	}
}
