package identity_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/problem/problemtest"
	"koro/internal/platform/queue"
	"koro/internal/platform/ratelimit"
)

// BE-268: a registration that spent its address's limit runs to its end,
// and one that opens no account leaves no form's password on an unverified
// account of the address.

// raceStore runs the armed function between a lookup by address and the
// use of its answer: the concurrent request that changes the address
// meanwhile.
type raceStore struct {
	identity.Store
	mu   sync.Mutex
	next func()
}

func (s *raceStore) arm(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next = f
}

func (s *raceStore) UserByEmail(ctx context.Context, normalized string) (identity.User, bool, error) {
	u, found, err := s.Store.UserByEmail(ctx, normalized)
	s.mu.Lock()
	f := s.next
	s.next = nil
	s.mu.Unlock()
	if f != nil {
		f()
	}
	return u, found, err
}

func raceEnv(t *testing.T) (*env, *raceStore) {
	t.Helper()
	rs := &raceStore{}
	return newEnv(t, func(d *identity.Deps) { rs.Store = d.Store; d.Store = rs }), rs
}

// hookHasher calls before ahead of every Hash; its error is the hasher's.
type hookHasher struct {
	identity.PasswordHasher
	before func() error
}

func (h *hookHasher) Hash(ctx context.Context, pw string) (string, error) {
	if h.before != nil {
		if err := h.before(); err != nil {
			return "", err
		}
	}
	return h.PasswordHasher.Hash(ctx, pw)
}

func hasherEnv(t *testing.T) (*env, *hookHasher) {
	t.Helper()
	h := &hookHasher{}
	return newEnv(t, func(d *identity.Deps) { h.PasswordHasher = d.Hasher; d.Hasher = h }), h
}

// mustRegister registers r and fails the test on an error.
func (e *env) mustRegister(t *testing.T, r identity.Registration) {
	t.Helper()
	if err := e.svc.Register(t.Context(), authz.Anonymous(), r); err != nil {
		t.Fatalf("Register = %v, want nil (202)", err)
	}
}

// wantVoided checks that the account of address is unverified and has no
// password.
func (e *env) wantVoided(t *testing.T, what, address string) identity.User {
	t.Helper()
	u := e.accountOf(t, address)
	if u.Status != identity.StatusPendingEmail || u.PasswordHash != "" {
		t.Fatalf("%s: account %s, has a password: %v; want unverified and without one", what, u.Status, u.PasswordHash != "")
	}
	return u
}

// TestRegister_ChangedSinceTheLookup: a registration whose address changed
// between its lookup and its write starts over and treats the address as
// it is now.
func TestRegister_ChangedSinceTheLookup(t *testing.T) {
	t.Parallel()
	const address = "owner@example.com"

	// Two first registrations of one address: the one that comes second
	// replaces the other, whichever wrote first.
	t.Run("registered", func(t *testing.T) {
		t.Parallel()
		e, rs := raceEnv(t)
		rs.arm(func() { e.mustRegister(t, e.otherRegistration(address)) })
		e.mustRegister(t, e.registration(address))
		if u := e.wantVoided(t, "two first registrations", address); u.FirstName != "Ada" {
			t.Fatalf("account of %s, want the registration that came second", u.FirstName)
		}
		if n := counter(e.mod.SignupCounters(), string(identity.PersonaStudent), identity.SignupCreated); n != 2 {
			t.Fatalf("koro_signups_total created = %d, want 2", n)
		}
		e.deliver(t)
		if v, p := e.sentOf("identity.verify_email"), e.sentOf("identity.signup_password"); v != 0 || p != 1 {
			t.Fatalf("%d verification and %d password links sent, want the password link alone", v, p)
		}
	})
	// Changed again while it starts over: it ends without an account, and
	// the account the others left has no password either.
	t.Run("registered twice", func(t *testing.T) {
		t.Parallel()
		e, rs := raceEnv(t)
		rs.arm(func() {
			e.mustRegister(t, e.otherRegistration(address))
			first := e.accountOf(t, address)
			rs.arm(func() {
				if _, err := e.store.EraseUser(t.Context(), first.ID, e.clk.Now()); err != nil {
					t.Error(err)
				}
				e.mustRegister(t, e.otherRegistration(address))
			})
		})
		e.mustRegister(t, e.registration(address))
		u := e.wantVoided(t, "a registration that lost its address twice", address)
		if u.FirstName != "Deniz" || e.registerAudit(t, u.ID).Metadata["result"] != "password_voided" {
			t.Fatalf("account of %s, record %+v", u.FirstName, e.registerAudit(t, u.ID))
		}
	})
	t.Run("verified", func(t *testing.T) {
		t.Parallel()
		e, rs := raceEnv(t)
		e.mustRegister(t, e.registration(address))
		pending, link := e.accountOf(t, address), e.lastToken(t, "identity.verify_email")
		rs.arm(func() {
			if err := e.svc.ConfirmEmail(t.Context(), authz.Anonymous(), link); err != nil {
				t.Error(err)
			}
		})
		e.mustRegister(t, e.otherRegistration(address))
		cur := e.accountOf(t, address)
		if cur.ID != pending.ID || cur.Status != identity.StatusActive || cur.PasswordHash != pending.PasswordHash {
			t.Fatalf("account %s (%s); want the verified one unchanged", cur.ID, cur.Status)
		}
		if got := e.registerAudit(t, pending.ID).Metadata["result"]; got != "email_taken" {
			t.Fatalf("register record result %v, want email_taken", got)
		}
		e.runNotices(t)
		if last := e.mail.sent()[len(e.mail.sent())-1]; last.Data["kind"] != identity.NoticeSignupAttempt {
			t.Fatalf("last e-mail %s %v; want the sign-up attempt notice", last.Template, last.Data["kind"])
		}
	})
	t.Run("superseded", func(t *testing.T) {
		t.Parallel()
		e, rs := raceEnv(t)
		e.mustRegister(t, e.registration(address))
		rs.arm(func() { e.mustRegister(t, e.registration(address)) })
		e.mustRegister(t, e.otherRegistration(address))
		if u := e.wantVoided(t, "superseded meanwhile", address); u.FirstName != "Deniz" {
			t.Fatalf("account of %s, want the registration's that came last", u.FirstName)
		}
		if err := e.svc.ConfirmPasswordReset(t.Context(), authz.Anonymous(), e.lastToken(t, "identity.signup_password"), goodPassword); err != nil {
			t.Fatal(err)
		}
	})
	// The cleanup of unverified accounts ended the account: the address is
	// free, and this registration is its first.
	t.Run("cleaned up", func(t *testing.T) {
		t.Parallel()
		e, rs := raceEnv(t)
		e.mustRegister(t, e.otherRegistration(address))
		old := e.accountOf(t, address)
		rs.arm(func() {
			if _, err := e.store.EraseUser(t.Context(), old.ID, e.clk.Now()); err != nil {
				t.Error(err)
			}
		})
		e.mustRegister(t, e.registration(address))
		if u := e.accountOf(t, address); u.ID == old.ID || u.FirstName != "Ada" {
			t.Fatalf("account %s of %s, want the new registration's", u.ID, u.FirstName)
		}
		if err := e.svc.ConfirmEmail(t.Context(), authz.Anonymous(), e.lastToken(t, "identity.verify_email")); err != nil {
			t.Fatal(err)
		}
		if err := e.signIn(t, address, goodPassword); err != nil {
			t.Fatalf("the password of the only registration: %v", err)
		}
	})
}

// TestRegister_OutlivesTheRequest: once a registration spent one of its
// address's few, it is carried through although the client goes away; one
// whose client is gone before that spends nothing.
func TestRegister_OutlivesTheRequest(t *testing.T) {
	t.Parallel()
	const address = "owner@example.com"
	e, h := hasherEnv(t)
	e.mustRegister(t, e.otherRegistration(address))
	first := e.accountOf(t, address)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h.before = func() error { cancel(); return nil }
	if err := e.svc.Register(ctx, authz.Anonymous(), e.registration(address)); err != nil {
		t.Fatalf("Register = %v although the address's limit was spent", err)
	}
	if u := e.wantVoided(t, "a request that ended early", address); u.ID == first.ID || u.FirstName != "Ada" {
		t.Fatalf("account %s of %s, want the new registration's", u.ID, u.FirstName)
	}
	if err := e.svc.ConfirmPasswordReset(t.Context(), authz.Anonymous(), e.lastToken(t, "identity.signup_password"), goodPassword); err != nil {
		t.Fatal(err)
	}

	counts := len(e.lim.Calls())
	if err := e.svc.Register(ctx, authz.Anonymous(), e.registration("late@example.com")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Register of an ended request = %v, want its context error", err)
	}
	if n := len(e.lim.Calls()) - counts; n != 0 {
		t.Fatalf("an ended request spent %d limits", n)
	}
}

// TestRegister_FailedOrRefusedVoidsThePassword: a registration that opens
// no account (the server is out of capacity, the address's limit is spent)
// still takes the form's password off the unverified account of the
// address; the links in the mailbox stay alive, and the answer is the same
// whatever the address.
func TestRegister_FailedOrRefusedVoidsThePassword(t *testing.T) {
	t.Parallel()
	const address = "owner@example.com"

	t.Run("failed", func(t *testing.T) {
		t.Parallel()
		e, h := hasherEnv(t)
		ctx, anon := t.Context(), authz.Anonymous()
		e.mustRegister(t, e.otherRegistration(address))
		link := e.lastToken(t, "identity.verify_email")
		h.before = func() error { return context.DeadlineExceeded }
		if err := e.svc.Register(ctx, anon, e.registration(address)); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Register without capacity = %v, want the hasher's error", err)
		}
		h.before = nil
		u := e.wantVoided(t, "failed", address)
		if ev := e.registerAudit(t, u.ID); ev.Metadata["result"] != "password_voided" {
			t.Fatalf("record %+v", ev)
		}
		problemtest.WantErr(t, e.signIn(t, address, otherPassword), identity.ErrInvalidCredentials)
		// The link sent before still proves the address; the password
		// comes from the e-mail that follows (BE-269).
		if err := e.svc.ConfirmEmail(ctx, anon, link); err != nil {
			t.Fatal(err)
		}
		problemtest.WantErr(t, e.signIn(t, address, otherPassword), identity.ErrInvalidCredentials)
		if err := e.svc.ConfirmPasswordReset(ctx, anon, e.lastToken(t, "identity.signup_password"), goodPassword); err != nil {
			t.Fatal(err)
		}
		if err := e.signIn(t, address, goodPassword); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("refused", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		ctx, anon := t.Context(), authz.Anonymous()
		const verified, unknown = "verified@example.com", "unknown@example.com"
		owner := e.activeUser(t, verified)
		for range 5 { // spends the limit of each address
			e.mustRegister(t, e.registration(address))
			if err := e.svc.Register(ctx, anon, e.registration(verified)); err != nil {
				wantStatus(t, err, http.StatusTooManyRequests) // activeUser was the first
			}
			if err := e.svc.Register(ctx, anon, e.registration(unknown)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := e.store.EraseUser(ctx, e.accountOf(t, unknown).ID, e.clk.Now()); err != nil {
			t.Fatal(err)
		}
		link := e.lastToken(t, "identity.signup_password")
		// The account of the address has the password of a form again.
		u := e.accountOf(t, address)
		u.PasswordHash = owner.PasswordHash
		if err := e.store.UpdateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		answers := map[string]string{}
		for _, a := range []string{address, verified, unknown} {
			err := e.svc.Register(ctx, anon, e.otherRegistration(a))
			wantStatus(t, err, http.StatusTooManyRequests)
			answers[err.Error()] = a
		}
		if len(answers) != 1 {
			t.Fatalf("refusals differ by address: %v", answers)
		}
		e.wantVoided(t, "refused", address)
		if cur := e.accountOf(t, verified); cur.Status != identity.StatusActive || cur.PasswordHash != owner.PasswordHash {
			t.Fatal("a refused registration changed a verified account")
		}
		if err := e.svc.ConfirmPasswordReset(ctx, anon, link, goodPassword); err != nil {
			t.Fatalf("the link in the mailbox: %v", err)
		}
	})
}

// TestRegister_PendingAddress_ReplacedEveryTime (BE-269): an account that
// waits for the link that sets its password gives way to a further
// registration too, so the details typed before never outlive the newest
// registration's: a new account, a new link, no password from a form.
func TestRegister_PendingAddress_ReplacedEveryTime(t *testing.T) {
	t.Parallel()
	const address = "owner@example.com"
	e := newEnv(t)
	for range 2 {
		e.mustRegister(t, e.otherRegistration(address))
	}
	u, link := e.accountOf(t, address), e.lastToken(t, "identity.signup_password")
	e.mustRegister(t, e.registration(address))
	cur := e.wantVoided(t, "a third registration", address)
	if cur.ID == u.ID || cur.FirstName != "Ada" || *cur.BirthDate != *e.registration(address).BirthDate {
		t.Fatalf("account %s of %s, want a new one with the third registration's details", cur.ID, cur.FirstName)
	}
	if old, err := e.store.User(t.Context(), u.ID); err != nil || old.Status != identity.StatusErased {
		t.Fatalf("the second registration's account is %s, %v; want a tombstone", old.Status, err)
	}
	fresh := e.lastToken(t, "identity.signup_password")
	problemtest.WantErr(t, e.svc.ConfirmPasswordReset(t.Context(), authz.Anonymous(), link, goodPassword), identity.ErrInvalidToken)
	if err := e.svc.ConfirmPasswordReset(t.Context(), authz.Anonymous(), fresh, goodPassword); err != nil {
		t.Fatal(err)
	}
}

// TestSignupEmailBudget_SpentShareKeepsTheLink: a request from a source
// that spent its share of the sign-up e-mails (BE-265) sends no link, so
// it ends none: the one in the mailbox stays alive. A password reset
// request is not held to the share: the owner of an address behind such a
// source gets a link.
func TestSignupEmailBudget_SpentShareKeepsTheLink(t *testing.T) {
	t.Parallel()
	const address, spent, home = "owner@example.com", "203.0.113.5", "198.51.100.7"
	for _, first := range []int{1, 2} { // registrations before: a verification link, a link that sets the password
		t.Run(fmt.Sprintf("after %d registrations", first), func(t *testing.T) {
			t.Parallel()
			e, _ := signupEnv(t, identity.Budget{PerHour: 4, PerDay: 8}) // a source: 2
			anon := authz.Anonymous()
			for i := range 2 {
				if err := e.svc.Register(from(t, spent), anon, e.registration(fmt.Sprintf("n%d@example.com", i))); err != nil {
					t.Fatal(err)
				}
			}
			for range first {
				if err := e.svc.Register(from(t, home), anon, e.registration(address)); err != nil {
					t.Fatal(err)
				}
			}
			u := e.accountOf(t, address)
			e.deliver(t)
			events := len(e.out.Events())
			if err := e.svc.Register(from(t, spent), anon, e.otherRegistration(address)); err != nil {
				t.Fatal(err)
			}
			if err := e.svc.ResendVerification(from(t, spent), anon, address); err != nil {
				t.Fatal(err)
			}
			if n := len(e.out.Events()) - events; n != 0 {
				t.Fatalf("%d links caused past the source's share", n)
			}
			if cur := e.wantVoided(t, "past the source's share", address); cur.ID != u.ID {
				t.Fatal("the account was replaced although no link went out for the new one")
			}
			if n := counter(e.mod.SignupEmailCounters(), identity.SignupEmailVerify, identity.SignupEmailDropped); n != 2 {
				t.Fatalf("koro_signup_emails_total dropped = %d, want 2", n)
			}
			if first == 1 {
				if err := e.svc.ConfirmEmail(t.Context(), anon, e.lastToken(t, "identity.verify_email")); err != nil {
					t.Fatalf("the verification link in the mailbox: %v", err)
				}
				return
			}
			if err := e.svc.ConfirmPasswordReset(t.Context(), anon, e.lastToken(t, "identity.signup_password"), goodPassword); err != nil {
				t.Fatalf("the password link in the mailbox: %v", err)
			}
		})
	}
	t.Run("reset request", func(t *testing.T) {
		t.Parallel()
		e, _ := signupEnv(t, identity.Budget{PerHour: 4, PerDay: 8})
		anon := authz.Anonymous()
		for _, a := range []string{address, address, "n1@example.com", address} { // the last one sends nothing
			if err := e.svc.Register(from(t, spent), anon, e.registration(a)); err != nil {
				t.Fatal(err)
			}
		}
		e.deliver(t)
		events := len(e.out.Events())
		if err := e.svc.RequestPasswordReset(from(t, spent), anon, address); err != nil {
			t.Fatal(err)
		}
		if n := len(e.out.Events()) - events; n != 1 {
			t.Fatalf("%d links for a reset request past the source's share, want 1", n)
		}
		if err := e.svc.ConfirmPasswordReset(t.Context(), anon, e.lastToken(t, "identity.signup_password"), goodPassword); err != nil {
			t.Fatal(err)
		}
	})
}

// TestSignup_PasswordLinksNoPerIPLimit: a stand's students whose address
// was registered twice finish behind one campus IP like the others
// (TestSignup_NoPerIPLimit): confirmPasswordReset counts no IP of its own,
// and a wrong token costs no argon2id.
func TestSignup_PasswordLinksNoPerIPLimit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	h := newSignupApp(t, e)
	const n = 8
	for range 2 {
		for i := range n {
			if rec := signupPost(t, h, "/auth/register", campusIP, registerBody(e, fmt.Sprintf("student%02d@example.com", i))); rec.Code != http.StatusAccepted {
				t.Fatalf("registration of student %d = %d %s", i, rec.Code, rec.Body)
			}
		}
	}
	e.deliver(t)
	confirm := func(tok string) (int, string) {
		rec := signupPost(t, h, "/auth/password-resets/confirm", campusIP, map[string]string{"token": tok, "new_password": goodPassword})
		return rec.Code, rec.Body.String()
	}
	hashes := e.hasher.hash.Load()
	for i := range n {
		if code, body := confirm(strings.Repeat("A", 52)); code != http.StatusUnprocessableEntity || !strings.Contains(body, `"code":"identity.invalid_token"`) {
			t.Fatalf("wrong token %d = %d %s, want 422 identity.invalid_token", i+1, code, body)
		}
	}
	if got := e.hasher.hash.Load() - hashes; got != 0 {
		t.Fatalf("%d hashes for wrong tokens", got)
	}
	done := 0
	for _, m := range e.mail.sent() {
		if m.Template != "identity.signup_password" {
			continue
		}
		tok, ok := m.Data["token"].(string)
		if !ok {
			t.Fatal("no token in the e-mail")
		}
		if code, body := confirm(tok); code != http.StatusNoContent {
			t.Fatalf("password of student %d = %d %s", done, code, body)
		}
		done++
	}
	if done != n {
		t.Fatalf("%d password links, want %d", done, n)
	}
	for _, c := range e.lim.Calls() {
		if strings.HasPrefix(c, "auth_password_reset|") {
			t.Fatalf("confirmPasswordReset counted %q", c)
		}
	}
	// Like confirmEmail, it needs no limiter.
	e.lim.Fail(ratelimit.ErrUnavailable)
	if code, body := confirm(strings.Repeat("A", 52)); code != http.StatusUnprocessableEntity {
		t.Fatalf("wrong token without the limiter = %d %s, want 422", code, body)
	}
}

// TestSignupEmailBudget_PasswordLinkOutlivesTheWait: the link that sets
// the password lives as long as a verification link, so one that the spent
// budget holds back in the queue still goes, and its e-mail says what is
// left; a password reset link keeps its 30 minutes.
func TestSignupEmailBudget_PasswordLinkOutlivesTheWait(t *testing.T) {
	t.Parallel()
	const address, other = "owner@example.com", "other@example.com"
	e, _ := signupEnv(t, identity.Budget{PerHour: 1, PerDay: 100}) // a source: 1
	anon := authz.Anonymous()
	if err := e.svc.Register(from(t, "198.51.100.1"), anon, e.registration(address)); err != nil {
		t.Fatal(err)
	}
	e.deliver(t)
	events := len(e.out.Events())
	if err := e.svc.Register(from(t, "198.51.100.2"), anon, e.registration(address)); err != nil {
		t.Fatal(err)
	}
	errs := e.sendTokens(t, events)
	if len(errs) != 1 {
		t.Fatalf("send answers %v", errs)
	}
	wait, ok := queue.DeferredFor(errs[0])
	if !ok || wait <= 30*time.Minute {
		t.Fatalf("password link = %v (wait %s), want a wait longer than a reset link's lifetime", errs[0], wait)
	}
	e.clk.Advance(wait.Truncate(time.Minute) + time.Minute)
	if errs := e.sendTokens(t, events); len(errs) != 1 || errs[0] != nil {
		t.Fatalf("password link after the wait = %v, want sent", errs)
	}
	msgs := e.mail.sent()
	last := msgs[len(msgs)-1]
	left := 24*60 - int(wait.Truncate(time.Minute).Minutes()) - 1
	if last.Template != "identity.signup_password" || last.Data["valid_minutes"] != strconv.Itoa(left) {
		t.Fatalf("e-mail %s says %v minutes, want the password link with %d", last.Template, last.Data["valid_minutes"], left)
	}
	if err := e.svc.Register(from(t, "198.51.100.3"), anon, e.registration(other)); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.RequestPasswordReset(from(t, "198.51.100.3"), anon, other); err != nil {
		t.Fatal(err)
	}
	e.sendTokens(t, events+1) // the reset link of an account that has a password does not wait
	msgs = e.mail.sent()
	if last := msgs[len(msgs)-1]; last.Template != "identity.password_reset" || last.Data["valid_minutes"] != "30" {
		t.Fatalf("e-mail %s says %v minutes, want a reset link with 30", last.Template, last.Data["valid_minutes"])
	}
}
