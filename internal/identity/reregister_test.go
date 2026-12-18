package identity_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/consent"
	"koro/internal/identity"
	"koro/internal/notify"
	"koro/internal/platform/civil"
	"koro/internal/platform/problem/problemtest"
	"koro/internal/platform/queue"
)

// otherPassword is the password on the form of otherRegistration in the
// BE-268 tests; goodPassword is the one the address's owner uses.
const otherPassword = "Diger-Kayit-Formu-7531"

// otherRegistration is a registration of address that differs from
// registration in every field: another password, other names, another
// birth date, the commercial e-mail consent given.
func (e *env) otherRegistration(address string) identity.Registration {
	r := e.registration(address)
	b, _ := civil.New(1999, time.January, 2)
	r.Password, r.FirstName, r.LastName, r.BirthDate = otherPassword, "Deniz", "Kara", &b
	r.Consents = []identity.ConsentGrant{{Purpose: consent.PurposeCommercialEmail, NoticeVersionID: e.notices.ccEmail.ID,
		TextSHA256: e.notices.ccEmail.BodySHA256}}
	return r
}

// signIn tries a sign-in with password.
func (e *env) signIn(t *testing.T, address, password string) error {
	t.Helper()
	_, err := e.svc.CreateSession(t.Context(), authz.Anonymous(),
		identity.Login{Email: address, Password: password, Client: identity.ClientWeb})
	return err
}

// accountOf is the account the address names now.
func (e *env) accountOf(t *testing.T, address string) identity.User {
	t.Helper()
	id, ok, err := e.svc.FindByEmail(t.Context(), address)
	if err != nil || !ok {
		t.Fatalf("FindByEmail(%s) = %v, %v", address, ok, err)
	}
	u, err := e.store.User(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// registerAudit is the identity.account.register record of the account id.
func (e *env) registerAudit(t *testing.T, id uuid.UUID) audit.Event {
	t.Helper()
	var out []audit.Event
	for _, ev := range e.audit.of(string(authz.IdentityAccountRegister)) {
		if ev.ResourceID != nil && *ev.ResourceID == id {
			out = append(out, ev)
		}
	}
	if len(out) == 0 {
		t.Fatalf("no register record of %s", id)
	}
	return out[len(out)-1]
}

// TestRegister_PendingAddress_NewRegistrationReplacesTheOld (BE-268): a
// new registration of an unverified address makes the waiting one void: its
// link and its password stop working, and the newest e-mail carries the
// link that sets the account's password and verifies the address.
func TestRegister_PendingAddress_NewRegistrationReplacesTheOld(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, anon := t.Context(), authz.Anonymous()
	const address = "owner@example.com"
	if err := e.svc.Register(ctx, anon, e.otherRegistration(address)); err != nil {
		t.Fatal(err)
	}
	firstLink := e.lastToken(t, "identity.verify_email")
	// An unverified account cannot sign in: it never had a session.
	problemtest.WantErr(t, e.signIn(t, address, otherPassword), identity.ErrInvalidCredentials)

	if err := e.svc.Register(ctx, anon, e.registration(address)); err != nil {
		t.Fatal(err)
	}
	problemtest.WantErr(t, e.svc.ConfirmEmail(ctx, anon, firstLink), identity.ErrInvalidToken)
	problemtest.WantErr(t, e.signIn(t, address, otherPassword), identity.ErrInvalidCredentials)
	problemtest.WantErr(t, e.signIn(t, address, goodPassword), identity.ErrInvalidCredentials) // no password until the link sets one

	// The newest e-mail is the link that sets the password; it goes to the
	// address, in the name of the newest registration.
	e.deliver(t)
	last := e.mail.sent()[len(e.mail.sent())-1]
	if last.Template != "identity.signup_password" || last.ToEmail != address || last.Data["name"] != "Ada" {
		t.Fatalf("newest e-mail %s to %s for %v", last.Template, last.ToEmail, last.Data["name"])
	}
	link, ok := last.Data["token"].(string)
	if !ok {
		t.Fatal("no token in the e-mail")
	}
	if err := e.svc.ConfirmPasswordReset(ctx, anon, link, goodPassword); err != nil {
		t.Fatal(err)
	}
	u := e.accountOf(t, address)
	if u.Status != identity.StatusActive || u.EmailVerifiedAt == nil {
		t.Fatalf("account %s, verified %v; want active and verified by the link", u.Status, u.EmailVerifiedAt)
	}
	problemtest.WantErr(t, e.signIn(t, address, otherPassword), identity.ErrInvalidCredentials)
	if err := e.signIn(t, address, goodPassword); err != nil {
		t.Fatalf("the password set by the link: %v", err)
	}
}

// TestRegister_PendingAddress_PasswordComesFromTheLink (BE-268): the
// password on the form of the newer registration is not used either, in
// whatever order the registrations came: only the e-mailed link sets the
// password. Its optional consents are not recorded, and a registration of
// the address once it is verified changes nothing.
func TestRegister_PendingAddress_PasswordComesFromTheLink(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, anon := t.Context(), authz.Anonymous()
	const address = "owner@example.com"
	if err := e.svc.Register(ctx, anon, e.registration(address)); err != nil {
		t.Fatal(err)
	}
	firstLink := e.lastToken(t, "identity.verify_email")
	if err := e.svc.Register(ctx, anon, e.otherRegistration(address)); err != nil {
		t.Fatal(err)
	}
	problemtest.WantErr(t, e.svc.ConfirmEmail(ctx, anon, firstLink), identity.ErrInvalidToken)
	problemtest.WantErr(t, e.signIn(t, address, otherPassword), identity.ErrInvalidCredentials)
	if err := e.svc.ConfirmPasswordReset(ctx, anon, e.lastToken(t, "identity.signup_password"), goodPassword); err != nil {
		t.Fatal(err)
	}
	problemtest.WantErr(t, e.signIn(t, address, otherPassword), identity.ErrInvalidCredentials)
	if err := e.signIn(t, address, goodPassword); err != nil {
		t.Fatalf("the password set by the link: %v", err)
	}
	u := e.accountOf(t, address)
	for _, c := range e.consent.calls {
		if c.UserID == u.ID {
			t.Fatalf("consent %s recorded for the newer registration", c.Purpose)
		}
	}
	// Once active, another registration only sends the notice.
	if err := e.svc.Register(ctx, anon, e.otherRegistration(address)); err != nil {
		t.Fatal(err)
	}
	if cur := e.accountOf(t, address); cur.ID != u.ID || cur.PasswordHash != u.PasswordHash || cur.Status != identity.StatusActive {
		t.Fatal("a registration changed the active account")
	}
}

// TestRegister_PendingAddress_OpensANewAccount (BE-268): the new
// registration gets a new account; the superseded one
// becomes a tombstone that keeps what other modules hold under its ID (its
// consent, its terms acceptance, its audit trail), and every link it was
// sent dies, a password reset link included. The new account has the new
// registration's names, birth date and terms acceptance, no password and
// none of its optional consents.
func TestRegister_PendingAddress_OpensANewAccount(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, anon := t.Context(), authz.Anonymous()
	const address = "owner@example.com"
	first := e.otherRegistration(address)
	first.Client = identity.ClientMobile
	if err := e.svc.Register(ctx, anon, first); err != nil {
		t.Fatal(err)
	}
	old := e.accountOf(t, address)
	firstLink := e.lastToken(t, "identity.verify_email")
	if err := e.svc.RequestPasswordReset(ctx, anon, address); err != nil {
		t.Fatal(err)
	}
	resetLink := e.lastToken(t, "identity.password_reset")
	if len(e.consent.calls) != 1 || e.consent.calls[0].UserID != old.ID {
		t.Fatalf("first registration consents: %+v", e.consent.calls)
	}

	second := e.registration(address)
	second.Consents = first.Consents
	if err := e.svc.Register(ctx, anon, second); err != nil {
		t.Fatal(err)
	}
	cur := e.accountOf(t, address)
	if cur.ID == old.ID {
		t.Fatal("the new registration was merged into the unverified account")
	}
	if cur.Status != identity.StatusPendingEmail || cur.PasswordHash != "" || cur.FirstName != "Ada" || cur.LastName != "Yılmaz" ||
		cur.BirthDate == nil || *cur.BirthDate != *second.BirthDate || cur.EmailVerifiedAt != nil {
		t.Fatalf("new account %+v", cur)
	}
	tomb, err := e.store.User(ctx, old.ID)
	if err != nil {
		t.Fatal(err)
	}
	if tomb.Status != identity.StatusErased || tomb.Email != "" || tomb.PasswordHash != "" || tomb.FirstName != "" ||
		tomb.LastName != "" || tomb.BirthDate != nil || tomb.ErasedAt == nil {
		t.Fatalf("superseded account %+v; want a tombstone", tomb)
	}
	problemtest.WantErr(t, e.svc.ConfirmEmail(ctx, anon, firstLink), identity.ErrInvalidToken)
	problemtest.WantErr(t, e.svc.ConfirmPasswordReset(ctx, anon, resetLink, otherPassword), identity.ErrInvalidToken)

	// Consents and terms acceptances stay with the account that gave them.
	if len(e.consent.calls) != 1 || e.consent.calls[0].UserID != old.ID {
		t.Fatalf("consents after the second registration: %+v", e.consent.calls)
	}
	terms := map[uuid.UUID]int{}
	for _, c := range e.terms.calls {
		terms[c.UserID]++
	}
	if len(terms) != 2 || terms[old.ID] != 1 || terms[cur.ID] != 1 {
		t.Fatalf("terms acceptances %v; want one per account", terms)
	}
	// The audit trail links the two accounts by ID only.
	ended := e.registerAudit(t, old.ID)
	if ended.Outcome != audit.Success || ended.Metadata["result"] != "superseded" || ended.Metadata["superseded_by"] != cur.ID.String() {
		t.Fatalf("superseded record %+v", ended)
	}
	opened := e.registerAudit(t, cur.ID)
	if opened.Metadata["supersedes"] != old.ID.String() || opened.Metadata["consents_not_recorded"] != 1 ||
		opened.ActorUserID == nil || *opened.ActorUserID != cur.ID {
		t.Fatalf("new account record %+v", opened)
	}

	// Verified, it still has nothing of the first registration.
	if err := e.svc.ConfirmPasswordReset(ctx, anon, e.lastToken(t, "identity.signup_password"), goodPassword); err != nil {
		t.Fatal(err)
	}
	st, err := e.terms.TermsStatus(ctx, cur.ID, consent.AudienceStudent, identity.LocaleTR)
	if err != nil || st.Accepted == nil || st.Required {
		t.Fatalf("terms status %+v, %v; want the new registration's acceptance", st, err)
	}
	for _, c := range e.consent.calls {
		if c.UserID == cur.ID {
			t.Fatalf("consent %s recorded for the new account", c.Purpose)
		}
	}
	if got, err := e.store.SessionsOf(ctx, old.ID); err != nil || len(got) != 0 {
		t.Fatalf("sessions of the superseded account: %d, %v", len(got), err)
	}
}

// TestRegister_PendingAddress_ResendAndResetSetThePassword (BE-268): the
// account of a superseding registration has no password, so every link it
// asks for sets one: a resent verification and a password reset alike
// (both its e-mail); the account e-mail link is never issued for it.
func TestRegister_PendingAddress_ResendAndResetSetThePassword(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, anon := t.Context(), authz.Anonymous()
	const address = "owner@example.com"
	for range 2 {
		if err := e.svc.Register(ctx, anon, e.registration(address)); err != nil {
			t.Fatal(err)
		}
	}
	signupLink := e.lastToken(t, "identity.signup_password")
	verifyMails := 0
	for _, m := range e.mail.sent() {
		if m.Template == "identity.verify_email" {
			verifyMails++
		}
	}
	if err := e.svc.ResendVerification(ctx, anon, address); err != nil {
		t.Fatal(err)
	}
	resent := e.lastToken(t, "identity.signup_password")
	if resent == signupLink {
		t.Fatal("no new link resent")
	}
	problemtest.WantErr(t, e.svc.ConfirmPasswordReset(ctx, anon, signupLink, goodPassword), identity.ErrInvalidToken) // replaced
	problemtest.WantErr(t, e.svc.ConfirmEmail(ctx, anon, resent), identity.ErrInvalidToken)                           // not a verification link
	if err := e.svc.RequestPasswordReset(ctx, anon, address); err != nil {
		t.Fatal(err)
	}
	reset := e.lastToken(t, "identity.signup_password")
	n := 0
	for _, m := range e.mail.sent() {
		if m.Template == "identity.verify_email" {
			n++
		}
	}
	if n != verifyMails {
		t.Fatalf("%d verification e-mails after the resend and the reset, want %d", n, verifyMails)
	}
	if err := e.svc.ConfirmPasswordReset(ctx, anon, reset, goodPassword); err != nil {
		t.Fatal(err)
	}
	if err := e.signIn(t, address, goodPassword); err != nil {
		t.Fatal(err)
	}
}

// TestRegister_PendingAddress_CancelsWaitingIYS (BE-268, BE-267): the
// registration that supersedes an unverified account hands exactly that
// account to consent in its own transaction, so the İYS submission that
// waited for the address is cancelled with the tombstone. No other
// registration does; when consent fails, the registration fails before it
// opens an account (in the database the tombstone rolls back with it).
func TestRegister_PendingAddress_CancelsWaitingIYS(t *testing.T) {
	t.Parallel()
	holds := &iysHoldsRec{}
	e := newEnv(t, func(d *identity.Deps) { d.IYSHolds = holds })
	ctx, anon := t.Context(), authz.Anonymous()
	const address = "owner@example.com"
	cancelled := func() ([][]uuid.UUID, []bool) {
		holds.mu.Lock()
		defer holds.mu.Unlock()
		return slices.Clone(holds.calls), slices.Clone(holds.inTx)
	}
	e.activeUser(t, "active@example.com")
	for _, a := range []string{"active@example.com", address} { // a verified address, a new one
		if err := e.svc.Register(ctx, anon, e.otherRegistration(a)); err != nil {
			t.Fatal(err)
		}
	}
	if calls, _ := cancelled(); len(calls) != 0 {
		t.Fatalf("consent got %v from registrations that superseded nothing", calls)
	}
	old := e.accountOf(t, address)
	if err := e.svc.Register(ctx, anon, e.registration(address)); err != nil {
		t.Fatal(err)
	}
	if calls, inTx := cancelled(); len(calls) != 1 || !slices.Equal(calls[0], []uuid.UUID{old.ID}) || !inTx[0] {
		t.Fatalf("consent got %v (in a transaction: %v), want the superseded account once, in the registration's transaction", calls, inTx)
	}

	down := errors.New("consent: connection reset")
	holds.mu.Lock()
	holds.err = down
	holds.mu.Unlock()
	if err := e.svc.Register(ctx, anon, e.registration("second@example.com")); err != nil {
		t.Fatal(err)
	}
	events, inserts := len(e.out.Events()), len(e.store.insertTx)
	if err := e.svc.Register(ctx, anon, e.registration("second@example.com")); !errors.Is(err, down) {
		t.Fatalf("registration while consent fails = %v, want its error", err)
	}
	if len(e.out.Events()) != events || len(e.store.insertTx) != inserts {
		t.Fatal("a registration whose cancellation failed opened an account")
	}
}

// TestSignupEmailBudget_PasswordLinks (BE-268): the link that sets the
// password of an account opened in place of an unverified one is a sign-up
// e-mail like the verification link (BE-265), whoever asked for it: a
// registration, a resend or a password reset request wait alike once the
// platform's budget is spent. A password reset of an account that has a
// password is not one.
func TestSignupEmailBudget_PasswordLinks(t *testing.T) {
	t.Parallel()
	const address, other = "owner@example.com", "other@example.com"
	e, _ := signupEnv(t, identity.Budget{PerHour: 2, PerDay: 2}) // a source: 1
	anon := authz.Anonymous()
	for _, ip := range []string{"198.51.100.1", "198.51.100.2"} {
		if err := e.svc.Register(from(t, ip), anon, e.registration(address)); err != nil {
			t.Fatal(err)
		}
		e.deliver(t)
	}
	if v, p := e.sentOf("identity.verify_email"), e.sentOf("identity.signup_password"); v != 1 || p != 1 {
		t.Fatalf("%d verification and %d password links sent, want one of each", v, p)
	}
	spent := len(e.out.Events())
	requests := []struct {
		name string
		do   func(ctx context.Context) error
	}{
		{"registration", func(ctx context.Context) error { return e.svc.Register(ctx, anon, e.registration(address)) }},
		{"resend", func(ctx context.Context) error { return e.svc.ResendVerification(ctx, anon, address) }},
		{"reset request", func(ctx context.Context) error { return e.svc.RequestPasswordReset(ctx, anon, address) }},
	}
	for i, r := range requests {
		events := len(e.out.Events())
		if err := r.do(from(t, "198.51.100.1"+string(rune('0'+i)))); err != nil {
			t.Fatalf("%s = %v, want nil (202)", r.name, err)
		}
		errs := e.sendTokens(t, events)
		if len(errs) != 1 {
			t.Fatalf("%s: send answers = %v, want one link", r.name, errs)
		}
		if _, ok := queue.DeferredFor(errs[0]); !ok {
			t.Fatalf("%s: link = %v, want a deferral (the budget is spent)", r.name, errs[0])
		}
	}
	cs := e.mod.SignupEmailCounters()
	if counter(cs, identity.SignupEmailVerify, identity.SignupEmailSent) != 2 || counter(cs, identity.SignupEmailVerify, identity.SignupEmailDeferred) != 3 {
		t.Fatalf("koro_signup_emails_total = %+v", cs)
	}

	// An account that has a password: its reset link goes.
	if err := e.svc.Register(from(t, "198.51.100.20"), anon, e.registration(other)); err != nil {
		t.Fatal(err)
	}
	events := len(e.out.Events())
	if err := e.svc.RequestPasswordReset(from(t, "198.51.100.20"), anon, other); err != nil {
		t.Fatal(err)
	}
	if errs := e.sendTokens(t, events); len(errs) != 1 || errs[0] != nil || e.sentOf("identity.password_reset") != 1 {
		t.Fatalf("the reset link of an account with a password = %v, want sent", errs)
	}

	// A link that expires while it waits is not sent.
	e.clk.Advance(25 * time.Hour)
	for _, err := range e.sendTokens(t, spent)[:len(requests)] {
		if err != nil {
			t.Fatalf("an expired link = %v, want done", err)
		}
	}
	if n := e.sentOf("identity.signup_password"); n != 1 {
		t.Fatalf("%d password links sent, want 1", n)
	}
}

// TestUnverifiedCleanup_SupersedingAccount (BE-268, BE-265): the account a
// registration opened in place of an unverified one is cleaned up like any
// other, UnverifiedAccountRetention after its own registration or its last
// unsuspension; the links that set its password do not keep it, and
// consent gets it with its tombstone.
func TestUnverifiedCleanup_SupersedingAccount(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	holds, rec := &iysHoldsRec{}, &destructionRec{}
	e := newEnv(t, func(d *identity.Deps) { d.Destructions, d.IYSHolds = rec, holds })
	ctx, anon := t.Context(), authz.Anonymous()
	const address, lifted = "owner@example.com", "lifted@example.com"
	job := e.mod.UnverifiedAccountJobs(nil)[0]
	run := func(when string, want map[uuid.UUID]identity.Status) {
		t.Helper()
		if err := job.Handle(ctx); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		for id, st := range want {
			if u, err := e.store.User(ctx, id); err != nil || u.Status != st {
				t.Fatalf("%s: account %s, %v; want %s", when, u.Status, err, st)
			}
		}
	}
	for _, a := range []string{address, lifted} {
		if err := e.svc.Register(ctx, anon, e.registration(a)); err != nil {
			t.Fatal(err)
		}
	}
	e.clk.Advance(5 * day)
	for _, a := range []string{address, lifted} {
		if err := e.svc.Register(ctx, anon, e.registration(a)); err != nil {
			t.Fatal(err)
		}
	}
	plain, back := e.accountOf(t, address), e.accountOf(t, lifted)
	holds.mu.Lock()
	holds.calls = nil // the two superseded accounts
	holds.mu.Unlock()

	e.clk.Advance(3 * day)
	run("8 days after the first registration, 3 after the second",
		map[uuid.UUID]identity.Status{plain.ID: identity.StatusPendingEmail, back.ID: identity.StatusPendingEmail})

	e.clk.Advance(4*day - time.Hour) // an hour before the retention ends
	if err := e.svc.ResendVerification(ctx, anon, address); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.RequestPasswordReset(ctx, anon, address); err != nil {
		t.Fatal(err)
	}
	now := e.clk.Now()
	back.UnsuspendedAt = &now
	if err := e.store.UpdateUser(ctx, back); err != nil {
		t.Fatal(err)
	}
	link := e.lastToken(t, "identity.signup_password")
	e.clk.Advance(2 * time.Hour)
	run("7 days after the second registration",
		map[uuid.UUID]identity.Status{plain.ID: identity.StatusErased, back.ID: identity.StatusPendingEmail})
	holds.mu.Lock()
	calls := slices.Clone(holds.calls)
	holds.mu.Unlock()
	if len(calls) != 1 || !slices.Equal(calls[0], []uuid.UUID{plain.ID}) {
		t.Fatalf("consent got %v, want the erased account once", calls)
	}
	if rows := rec.all(); len(rows) != 1 || rows[0].Count != 1 {
		t.Fatalf("destruction rows = %+v", rows)
	}
	problemtest.WantErr(t, e.svc.ConfirmPasswordReset(ctx, anon, link, goodPassword), identity.ErrInvalidToken)

	e.clk.Advance(7 * day)
	run("7 days after the unsuspension", map[uuid.UUID]identity.Status{back.ID: identity.StatusErased})
}

// TestSignupPasswordTemplate_Renders (BE-268): the e-mail of the link that
// sets the password of a superseding registration renders in both locales
// with the link, the code and its lifetime, as a transactional security
// e-mail (it cannot be turned off).
func TestSignupPasswordTemplate_Renders(t *testing.T) {
	t.Parallel()
	tpl, err := notify.EmbeddedTemplates()
	if err != nil {
		t.Fatal(err)
	}
	meta, ok := tpl.Meta("identity.signup_password")
	if !ok || meta.Category != notify.CategoryTransactional || meta.Preference != notify.PrefSecurity {
		t.Fatalf("meta %+v, %v", meta, ok)
	}
	data := map[string]any{"name": "Ada", "link": "https://app.koro.test/reset-password?token=T0KEN", "token": "T0KEN", "valid_minutes": "30"}
	for _, loc := range []string{"tr", "en"} {
		r, err := tpl.Render("identity.signup_password", loc, notify.RenderInput{Data: data})
		if err != nil {
			t.Fatalf("%s: %v", loc, err)
		}
		if r.Locale != loc || r.Subject == "" {
			t.Fatalf("%s: rendered %s, subject %q", loc, r.Locale, r.Subject)
		}
		for _, body := range []string{r.Text, r.HTML} {
			for _, want := range []string{"Ada", "https://app.koro.test/reset-password?token=T0KEN", "T0KEN", "30"} {
				if !strings.Contains(body, want) {
					t.Fatalf("%s: %q missing from %q", loc, want, body)
				}
			}
		}
	}
}
