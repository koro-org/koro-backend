package identity_test

import (
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/consent"
	"koro/internal/identity"
	"koro/internal/platform/civil"
	"koro/internal/platform/problem/problemtest"
)

// BE-269: an account a mailed link alone opened belongs to the owner of the
// address, not to whoever filled in the registration form.

// ownerActor signs the account of address in and returns its actor.
func (e *env) ownerActor(t *testing.T, address string) authz.Actor {
	t.Helper()
	_, a := e.login(t, address, identity.ClientWeb)
	return a
}

// me is getMe of a.
func (e *env) me(t *testing.T, a authz.Actor) identity.Me {
	t.Helper()
	m, err := e.svc.Me(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// lastOf is the last record of action.
func (e *env) lastOf(t *testing.T, action authz.Action) audit.Event {
	t.Helper()
	evs := e.audit.of(string(action))
	if len(evs) == 0 {
		t.Fatalf("no %s record", action)
	}
	return evs[len(evs)-1]
}

// TestOwnerChange_PasswordResetOpensTheAccount: the password reset of an
// unverified account opens it for the owner of its address. The
// registration's consents are withdrawn in that transaction, its birth date
// is gone and its acceptance of the terms no longer counts; getMe asks for
// both again and says that the names may be somebody else's. The steps the
// clients already have finish it: the terms gate closes until the owner
// accepts, the birth date is set once.
func TestOwnerChange_PasswordResetOpensTheAccount(t *testing.T) {
	t.Parallel()
	const address = "owner@example.com"
	for name, registrations := range map[string]int{"registered once": 1, "registered twice": 2} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			ctx, anon := t.Context(), authz.Anonymous()
			for range registrations {
				e.mustRegister(t, e.otherRegistration(address))
			}
			template, withdrawn := "identity.password_reset", 1
			if registrations == 2 {
				template, withdrawn = "identity.signup_password", 0 // the second one records no consent (BE-268)
			}
			if err := e.svc.RequestPasswordReset(ctx, anon, address); err != nil {
				t.Fatal(err)
			}
			if err := e.svc.ConfirmPasswordReset(ctx, anon, e.lastToken(t, template), goodPassword); err != nil {
				t.Fatal(err)
			}
			u := e.accountOf(t, address)
			if u.Status != identity.StatusActive || u.OwnerSince == nil || u.BirthDate != nil || u.EmailVerifiedAt == nil {
				t.Fatalf("account %s, owner since %v, born %v; want an active one its owner took over", u.Status, u.OwnerSince, u.BirthDate)
			}
			if !slices.Equal(e.consent.withdrawn, []uuid.UUID{u.ID}) || e.consent.withdrawTxs[0] == nil {
				t.Fatalf("consents withdrawn of %v in transaction %v, want the account's once", e.consent.withdrawn, e.consent.withdrawTxs)
			}
			if ev := e.lastOf(t, authz.IdentityPasswordReset); ev.Metadata["owner_change_consents_withdrawn"] != withdrawn {
				t.Fatalf("record %+v, want %d consents withdrawn", ev.Metadata, withdrawn)
			}
			if got := e.verifiedEvents(t); !slices.Equal(got, []uuid.UUID{u.ID}) {
				t.Fatalf("user.email_verified of %v", got)
			}

			a := e.ownerActor(t, address)
			m := e.me(t, a)
			if !m.DetailsUnconfirmed || !m.BirthDateRequired || !m.IsMinor || !m.Terms.Required || m.Terms.AcceptedID != nil {
				t.Fatalf("getMe %+v; want the terms and the birth date asked for, a minor's protection until then", m)
			}
			problemtest.WantErr(t, e.mod.TermsGate.CheckTerms(ctx, u.ID), consent.ErrTermsAcceptanceRequired)

			// The owner accepts the same version: an acceptance of their own.
			st, err := e.svc.AcceptTerms(ctx, a, identity.TermsAcceptanceInput{NoticeVersionID: e.notices.terms.ID})
			if err != nil || st.Required || st.AcceptedID == nil {
				t.Fatalf("AcceptTerms = %+v, %v", st, err)
			}
			if last := e.terms.calls[len(e.terms.calls)-1]; last.UserID != u.ID || !last.AfterOwnerChange {
				t.Fatalf("recorded acceptance %+v", last)
			}
			if err := e.mod.TermsGate.CheckTerms(ctx, u.ID); err != nil {
				t.Fatalf("the terms gate after the acceptance: %v", err)
			}
			// 17 years old: the registration said 1999.
			born, _ := civil.New(2009, time.January, 5)
			first := "Ada"
			m, err = e.svc.UpdateMe(ctx, a, identity.MePatch{FirstName: &first, BirthDate: &born})
			if err != nil || m.BirthDateRequired || !m.IsMinor || m.FirstName != "Ada" || m.BirthDate == nil || *m.BirthDate != born {
				t.Fatalf("UpdateMe = %+v, %v; want the owner's details", m, err)
			}
			again, _ := civil.New(1999, time.January, 2)
			_, err = e.svc.UpdateMe(ctx, a, identity.MePatch{BirthDate: &again})
			problemtest.WantErr(t, err, identity.ErrBirthDateLocked)
			if sum, err := e.svc.Get(ctx, u.ID); err != nil || !sum.IsMinor {
				t.Fatalf("summary %+v, %v; want a minor", sum, err)
			}

			// A later reset is an ordinary one.
			if err := e.svc.RequestPasswordReset(ctx, anon, address); err != nil {
				t.Fatal(err)
			}
			if err := e.svc.ConfirmPasswordReset(ctx, anon, e.lastToken(t, "identity.password_reset"), otherPassword); err != nil {
				t.Fatal(err)
			}
			if cur := e.accountOf(t, address); len(e.consent.withdrawn) != 1 || cur.BirthDate == nil || !cur.OwnerSince.Equal(*u.OwnerSince) {
				t.Fatalf("a later reset changed the account: withdrawn %v, born %v", e.consent.withdrawn, cur.BirthDate)
			}
		})
	}
}

// TestOwnerChange_VerificationLinkWithoutAPassword: the verification link of
// an account whose form's password was voided opens it for the owner too,
// and the link that sets the password is mailed in the same transaction. A
// resend sends another one. The student verification the link carried is
// left to the owner, whose birth date is not known yet.
func TestOwnerChange_VerificationLinkWithoutAPassword(t *testing.T) {
	t.Parallel()
	const address = "ogrenci@uni.edu.tr"
	e := newEduEnv(t)
	ctx, anon := t.Context(), authz.Anonymous()
	e.mustRegister(t, e.otherRegistration(address))
	link := e.lastToken(t, "identity.verify_email")
	u := e.accountOf(t, address)
	u.PasswordHash = "" // a registration of the address that opened no account (BE-268)
	if err := e.store.UpdateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.ConfirmEmail(ctx, anon, link); err != nil {
		t.Fatal(err)
	}
	u = e.accountOf(t, address)
	if u.Status != identity.StatusActive || u.OwnerSince == nil || u.BirthDate != nil || !slices.Equal(e.consent.withdrawn, []uuid.UUID{u.ID}) {
		t.Fatalf("account %+v, consents withdrawn of %v", u, e.consent.withdrawn)
	}
	ev := e.lastOf(t, authz.IdentityEmailVerify)
	if ev.Metadata["owner_change_consents_withdrawn"] != 1 || ev.Metadata["edu"] != "owner_change" {
		t.Fatalf("record %+v", ev.Metadata)
	}
	if st, err := e.mod.Students.StudentStatus(ctx, u.ID); err != nil || st.Status != authz.StudentNone {
		t.Fatalf("student status %+v, %v; want none", st, err)
	}
	mailed := e.lastToken(t, "identity.signup_password")
	if n := e.sentOf("identity.signup_password"); n != 1 {
		t.Fatalf("%d password links, want one with the verification", n)
	}
	if err := e.svc.ResendVerification(ctx, anon, address); err != nil {
		t.Fatal(err)
	}
	resent := e.lastToken(t, "identity.signup_password")
	if resent == mailed {
		t.Fatal("no new link resent")
	}
	problemtest.WantErr(t, e.svc.ConfirmPasswordReset(ctx, anon, mailed, goodPassword), identity.ErrInvalidToken)
	if err := e.svc.ConfirmPasswordReset(ctx, anon, resent, goodPassword); err != nil {
		t.Fatal(err)
	}
	if m := e.me(t, e.ownerActor(t, address)); !m.Terms.Required || !m.BirthDateRequired {
		t.Fatalf("getMe %+v", m)
	}
	if len(e.consent.withdrawn) != 1 {
		t.Fatalf("consents withdrawn of %v, want once", e.consent.withdrawn)
	}
	// It has a password now: nothing is resent.
	events := len(e.out.Events())
	if err := e.svc.ResendVerification(ctx, anon, address); err != nil || len(e.out.Events()) != events {
		t.Fatalf("resend for a finished account: %v, %d events", err, len(e.out.Events())-events)
	}
}

// TestOwnerChange_PasswordLinkWithinTheShare: the link that follows such a
// verification spends the source's share of the sign-up e-mails (BE-265):
// past it the account opens and no link goes; a password reset request
// still sends one, held to the platform's budget.
func TestOwnerChange_PasswordLinkWithinTheShare(t *testing.T) {
	t.Parallel()
	const address, spent = "owner@example.com", "203.0.113.5"
	e, _ := signupEnv(t, identity.Budget{PerHour: 4, PerDay: 8}) // a source: 2
	anon := authz.Anonymous()
	if err := e.svc.Register(from(t, "198.51.100.7"), anon, e.registration(address)); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"n1@example.com", "n2@example.com", address} { // the last one sends nothing
		if err := e.svc.Register(from(t, spent), anon, e.registration(a)); err != nil {
			t.Fatal(err)
		}
	}
	e.wantVoided(t, "past the source's share", address)
	link := ""
	e.deliver(t)
	for _, m := range e.mail.sent() {
		if m.Template == "identity.verify_email" && m.ToEmail == address {
			link, _ = m.Data["token"].(string)
		}
	}
	events := len(e.out.Events())
	if err := e.svc.ConfirmEmail(from(t, spent), anon, link); err != nil {
		t.Fatal(err)
	}
	if u := e.accountOf(t, address); u.Status != identity.StatusActive || u.PasswordHash != "" {
		t.Fatalf("account %s", u.Status)
	}
	if n := len(e.out.Events()) - events; n != 1 { // user.email_verified alone
		t.Fatalf("%d events, want no link past the share", n)
	}
	if err := e.svc.RequestPasswordReset(from(t, spent), anon, address); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.ConfirmPasswordReset(t.Context(), anon, e.lastToken(t, "identity.signup_password"), goodPassword); err != nil {
		t.Fatal(err)
	}
	if n := counter(e.mod.SignupEmailCounters(), identity.SignupEmailVerify, identity.SignupEmailSent); n != 4 {
		t.Fatalf("koro_signup_emails_total sent = %d, want the three verification links and the password link", n)
	}
}

// TestOwnerChange_VerificationByTheRegistrant: the verification link of the
// one registration of an address opens the account as registered: nothing
// is withdrawn, cleared or asked for again, and the persona is fixed.
func TestOwnerChange_VerificationByTheRegistrant(t *testing.T) {
	t.Parallel()
	const address = "ada@example.com"
	e := newEnv(t)
	r := e.otherRegistration(address)
	r.Password = goodPassword
	e.mustRegister(t, r)
	if err := e.svc.ConfirmEmail(t.Context(), authz.Anonymous(), e.lastToken(t, "identity.verify_email")); err != nil {
		t.Fatal(err)
	}
	if len(e.consent.withdrawn) != 0 || e.sentOf("identity.signup_password") != 0 {
		t.Fatalf("consents withdrawn of %v, %d password links", e.consent.withdrawn, e.sentOf("identity.signup_password"))
	}
	a := e.ownerActor(t, address)
	if m := e.me(t, a); m.DetailsUnconfirmed || m.BirthDateRequired || m.Terms.Required || m.BirthDate == nil {
		t.Fatalf("getMe %+v", m)
	}
	company := identity.PersonaCompany
	_, err := e.svc.UpdateMe(t.Context(), a, identity.MePatch{Persona: &company})
	problemtest.WantErr(t, err, identity.ErrPersonaLocked)
	wantStatus(t, err, http.StatusConflict)
	same := identity.PersonaStudent
	if m, err := e.svc.UpdateMe(t.Context(), a, identity.MePatch{Persona: &same}); err != nil || m.Persona != same {
		t.Fatalf("the stored persona again = %v, %v; want no change", m.Persona, err)
	}
}

// TestUpdateMe_PersonaAfterAnOwnerChange: the owner corrects the signup
// persona. A company's account needs no birth date; the terms gate looks at
// the new audience at once; the platform persona is never one to choose.
func TestUpdateMe_PersonaAfterAnOwnerChange(t *testing.T) {
	t.Parallel()
	const address = "owner@example.com"
	e := newEnv(t)
	ctx, anon := t.Context(), authz.Anonymous()
	for range 2 {
		e.mustRegister(t, e.registration(address))
	}
	if err := e.svc.ConfirmPasswordReset(ctx, anon, e.lastToken(t, "identity.signup_password"), goodPassword); err != nil {
		t.Fatal(err)
	}
	a := e.ownerActor(t, address)
	if _, err := e.svc.AcceptTerms(ctx, a, identity.TermsAcceptanceInput{NoticeVersionID: e.notices.terms.ID}); err != nil {
		t.Fatal(err)
	}
	if err := e.mod.TermsGate.CheckTerms(ctx, a.UserID); err != nil {
		t.Fatal(err)
	}
	status, _ := e.terms.reads()
	company, platform := identity.PersonaCompany, identity.PersonaPlatform
	m, err := e.svc.UpdateMe(ctx, a, identity.MePatch{Persona: &company})
	if err != nil || m.Persona != company || m.BirthDateRequired || m.IsMinor || !m.DetailsUnconfirmed {
		t.Fatalf("UpdateMe = %+v, %v; want the persona corrected, the details still to confirm", m, err)
	}
	if ev := e.lastOf(t, authz.IdentityAccountUpdateOwn); !slices.Equal(ev.Metadata["fields"].([]string), []string{"signup_persona"}) {
		t.Fatalf("record %+v", ev.Metadata)
	}
	if err := e.mod.TermsGate.CheckTerms(ctx, a.UserID); err != nil {
		t.Fatal(err)
	}
	if after, _ := e.terms.reads(); after != status+2 { // getMe's answer and the gate's
		t.Fatalf("%d status reads after the change, want the gate to ask again", after-status)
	}
	_, err = e.svc.UpdateMe(ctx, a, identity.MePatch{Persona: &platform})
	wantStatus(t, err, http.StatusUnprocessableEntity)

	// The owner confirms, correcting once more in the same step: the notice
	// ends and the persona is fixed like any other account's.
	club, last := identity.PersonaClub, "Demir"
	m, err = e.svc.UpdateMe(ctx, a, identity.MePatch{LastName: &last, Persona: &club, ConfirmDetails: true})
	if err != nil || m.DetailsUnconfirmed || m.Persona != club || m.LastName != last {
		t.Fatalf("UpdateMe with the confirmation = %+v, %v", m, err)
	}
	if ev := e.lastOf(t, authz.IdentityAccountUpdateOwn); !slices.Contains(ev.Metadata["fields"].([]string), "signup_details_confirmed") {
		t.Fatalf("record %+v", ev.Metadata)
	}
	_, err = e.svc.UpdateMe(ctx, a, identity.MePatch{Persona: &company})
	problemtest.WantErr(t, err, identity.ErrPersonaLocked)
	records := e.audit.count()
	if m, err = e.svc.UpdateMe(ctx, a, identity.MePatch{ConfirmDetails: true}); err != nil || m.DetailsUnconfirmed || e.audit.count() != records {
		t.Fatalf("a second confirmation = %+v, %v; want no change", m, err)
	}
	if u := e.accountOf(t, address); u.OwnerSince == nil || u.OwnerConfirmedAt == nil {
		t.Fatalf("owner since %v, confirmed %v", u.OwnerSince, u.OwnerConfirmedAt)
	}
}

// TestOwnerChange_ConsentFailureOpensNothing: an account never opens with a
// consent that could not be withdrawn.
func TestOwnerChange_ConsentFailureOpensNothing(t *testing.T) {
	t.Parallel()
	const address = "owner@example.com"
	e := newEnv(t)
	ctx, anon := t.Context(), authz.Anonymous()
	e.mustRegister(t, e.otherRegistration(address))
	if err := e.svc.RequestPasswordReset(ctx, anon, address); err != nil {
		t.Fatal(err)
	}
	link := e.lastToken(t, "identity.password_reset")
	down := errors.New("consent: connection reset")
	e.consent.withdrawErr = down
	if err := e.svc.ConfirmPasswordReset(ctx, anon, link, goodPassword); !errors.Is(err, down) {
		t.Fatalf("ConfirmPasswordReset = %v, want consent's error", err)
	}
	if u := e.accountOf(t, address); u.Status != identity.StatusPendingEmail {
		t.Fatalf("account %s although its consents stand", u.Status)
	}
	if n := len(e.tx.failed); n != 1 || e.tx.failed[0] != e.consent.withdrawTxs[0] {
		t.Fatalf("failed transactions %v, withdrawal in %v: want the same one", e.tx.failed, e.consent.withdrawTxs)
	}
}
