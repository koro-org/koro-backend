package identity_test

import (
	"net/http"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/notify"
	"koro/internal/platform/obs"
	"koro/internal/platform/problem/problemtest"
)

func newBootstrapper(t *testing.T, e *env) *identity.Bootstrapper {
	t.Helper()
	b, err := identity.NewBootstrapper(identity.BootstrapDeps{Store: e.store, Tx: e.tx, Audit: e.audit, Outbox: e.out, Clock: e.clk, Log: obs.Discard()})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestBootstrapAdmin_Idempotent(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	b := newBootstrapper(t, e)
	existing := e.activeUser(t, "ada@koro.test")
	res, _ := e.login(t, "ada@koro.test", identity.ClientWeb)
	admins := []identity.AdminSeed{
		{Email: "Ada@koro.test", FirstName: "Ada", LastName: "Yılmaz", PromoteReason: promoteReason},
		{Email: "can@koro.test", FirstName: "Can", LastName: "Demir"},
	}
	out, err := b.Run(ctx, admins)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 || out[0].UserID != existing.ID || out[0].UserCreated || !out[1].UserCreated || !out[0].RoleGranted || !out[1].RoleGranted {
		t.Fatalf("first run = %+v", out)
	}
	holders, _ := e.store.UsersWithRole(ctx, authz.PlatformAdmin)
	if len(holders) != 2 {
		t.Fatalf("platform admins %v", holders)
	}
	as, _ := e.store.RoleAssignmentsOf(ctx, out[1].UserID)
	if len(as) != 1 || as[0].RequestedBy != nil || as[0].Reason != "bootstrap" || as[0].Status != identity.RoleActive || as[0].GrantedAt == nil {
		t.Fatalf("bootstrap row = %+v", as)
	}
	// 03 §2.2-6: the role change closed the existing admin's sessions.
	if s, _ := e.store.Session(ctx, res.Session.ID); s.RevokeReason != identity.RevokeRoleChange {
		t.Fatalf("session after role grant: %q", s.RevokeReason)
	}
	grants := len(e.audit.of(string(authz.IdentityPlatformRoleGrant)))
	if grants != 2 {
		t.Fatalf("%d audited grants", grants)
	}
	// A new user has no password (set through the reset flow) and is active.
	created, _ := e.store.User(ctx, out[1].UserID)
	if created.PasswordHash != "" || created.Status != identity.StatusActive || created.Persona != identity.PersonaPlatform {
		t.Fatalf("created admin = %+v", created)
	}

	// Second run: nothing changes.
	again, err := b.Run(ctx, admins)
	if err != nil {
		t.Fatal(err)
	}
	if again[0].RoleGranted || again[1].RoleGranted || again[1].UserCreated || again[1].UserID != out[1].UserID {
		t.Fatalf("second run = %+v", again)
	}
	if n := len(e.audit.of(string(authz.IdentityPlatformRoleGrant))); n != grants {
		t.Fatalf("second run audited %d more grants", n-grants)
	}
	if as, _ := e.store.RoleAssignmentsOf(ctx, out[1].UserID); len(as) != 1 {
		t.Fatalf("second run added rows: %d", len(as))
	}

	// Other admins exist: the bootstrap refuses (the four-eyes flow applies).
	_, err = b.Run(ctx, []identity.AdminSeed{admins[0], {Email: "eve@koro.test", FirstName: "Eve", LastName: "Kara"}})
	problemtest.WantErr(t, err, identity.ErrBootstrap)
	if _, found, _ := e.store.UserByEmail(ctx, "eve@koro.test"); found {
		t.Fatal("a refused bootstrap left an account behind (in production the transaction rolls back)")
	}
	// Exactly two distinct admins.
	problemtest.WantErr(t, mustErr(b.Run(ctx, admins[:1])), identity.ErrBootstrap)
	problemtest.WantErr(t, mustErr(b.Run(ctx, []identity.AdminSeed{admins[0], admins[0]})), identity.ErrBootstrap)
}

func mustErr(_ []identity.BootstrapOutcome, err error) error { return err }

// promoteReason is the operator's reason in the tests of a promotion.
const promoteReason = "kurucu ekip, kimligi yuz yuze dogrulandi"

// bootstrapSeeds are the two admins of the tests below.
func bootstrapSeeds() []identity.AdminSeed {
	return []identity.AdminSeed{
		{Email: "ada@koro.test", FirstName: "Ada", LastName: "Yılmaz"},
		{Email: "can@koro.test", FirstName: "Can", LastName: "Demir"},
	}
}

// TestBootstrapAdmin_UnverifiedRegistrationGivesWay (BE-269, T-468): an
// unverified registration of an admin's address leaves nothing to the
// admin. It becomes a tombstone, its links die, and the admin gets a new
// account with the operator's names and without a password, opened by a
// password reset like any bootstrap account. A second run changes nothing.
func TestBootstrapAdmin_UnverifiedRegistrationGivesWay(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, anon := t.Context(), authz.Anonymous()
	b := newBootstrapper(t, e)
	e.mustRegister(t, e.otherRegistration("ada@koro.test"))
	old := e.accountOf(t, "ada@koro.test")
	verify := e.lastToken(t, "identity.verify_email")
	if err := e.svc.RequestPasswordReset(ctx, anon, "ada@koro.test"); err != nil {
		t.Fatal(err)
	}
	reset := e.lastToken(t, "identity.password_reset")

	out, err := b.Run(ctx, bootstrapSeeds())
	if err != nil {
		t.Fatal(err)
	}
	if o := out[0]; !o.UserCreated || !o.Superseded || !o.RoleGranted || o.Promoted || o.UserID == old.ID || out[1].Superseded {
		t.Fatalf("outcome %+v", out)
	}
	if tomb, err := e.store.User(ctx, old.ID); err != nil || tomb.Status != identity.StatusErased || tomb.PasswordHash != "" || tomb.FirstName != "" {
		t.Fatalf("registration %+v, %v; want a tombstone", tomb, err)
	}
	admin := e.accountOf(t, "ada@koro.test")
	if admin.ID != out[0].UserID || admin.Status != identity.StatusActive || admin.EmailVerifiedAt == nil || admin.PasswordHash != "" ||
		admin.FirstName != "Ada" || admin.LastName != "Yılmaz" || admin.BirthDate != nil || admin.Persona != identity.PersonaPlatform {
		t.Fatalf("admin account %+v", admin)
	}
	problemtest.WantErr(t, e.signIn(t, "ada@koro.test", otherPassword), identity.ErrInvalidCredentials)
	problemtest.WantErr(t, e.svc.ConfirmEmail(ctx, anon, verify), identity.ErrInvalidToken)
	problemtest.WantErr(t, e.svc.ConfirmPasswordReset(ctx, anon, reset, otherPassword), identity.ErrInvalidToken)
	ended, opened := e.registerAudit(t, old.ID), e.registerAudit(t, admin.ID)
	if ended.SystemJob != identity.BootstrapJob || ended.Outcome != audit.Success || ended.Metadata["superseded_by"] != admin.ID.String() ||
		opened.SystemJob != identity.BootstrapJob || opened.Metadata["supersedes"] != old.ID.String() {
		t.Fatalf("records %+v, %+v", ended, opened)
	}
	if again, err := b.Run(ctx, bootstrapSeeds()); err != nil || again[0].UserID != admin.ID || again[0].UserCreated || again[0].Superseded || again[0].RoleGranted {
		t.Fatalf("second run %+v, %v", again, err)
	}

	// The account opens with a password reset, an ordinary one (not a
	// sign-up e-mail, whose budget could hold it back).
	if err := e.svc.RequestPasswordReset(ctx, anon, "ada@koro.test"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.ConfirmPasswordReset(ctx, anon, e.lastToken(t, "identity.password_reset"), goodPassword); err != nil {
		t.Fatal(err)
	}
	if err := e.signIn(t, "ada@koro.test", goodPassword); err != nil {
		t.Fatal(err)
	}
	if u := e.accountOf(t, "ada@koro.test"); u.OwnerSince != nil || len(e.consent.withdrawn) != 0 {
		t.Fatalf("the admin's first reset counted as an owner change: %v, %v", u.OwnerSince, e.consent.withdrawn)
	}
}

// TestBootstrapAdmin_ExistingAccountNeedsApproval (BE-269): a verified
// account of an admin's address gets the role only when the operator
// approves it with a reason. A refusal writes nothing. Approved, it keeps
// its data and loses its password, its second factors, its phone number,
// its sessions and everything that could set a password, finish a sign-in
// or move the account to another address; its holder is told.
func TestBootstrapAdmin_ExistingAccountNeedsApproval(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, anon := t.Context(), authz.Anonymous()
	b := newBootstrapper(t, e)
	existing := e.activeUser(t, "can@koro.test")
	res, a := e.login(t, "can@koro.test", identity.ClientWeb)
	if err := e.svc.RequestEmailChange(ctx, a, "can.yeni@koro.test", identity.ReauthProof{Password: goodPassword}, ""); err != nil {
		t.Fatal(err)
	}
	change := e.lastToken(t, "identity.email_change")
	if err := e.svc.RequestPasswordReset(ctx, anon, "can@koro.test"); err != nil {
		t.Fatal(err)
	}
	reset := e.lastToken(t, "identity.password_reset")
	// Second factors somebody enrolled, and a sign-in that waits for one.
	_, codes := e.enableMFA(t, a)
	now := e.clk.Now()
	if err := e.store.PutPhone(ctx, identity.Phone{UserID: a.UserID, Number: testPhone, VerifiedAt: now, SMSMFAEnabledAt: &now}); err != nil {
		t.Fatal(err)
	}
	before, err := e.svc.CreateSession(ctx, anon, identity.Login{Email: "can@koro.test", Password: goodPassword})
	if err != nil || !before.MFARequired {
		t.Fatalf("sign-in with second factors = %+v, %v", before, err)
	}
	code := identity.SMSCode{ID: uuid.NewV7(), UserID: existing.ID, Purpose: identity.SMSResetGrant, Number: testPhone,
		KeyID: "k1", CodeHash: make([]byte, 32), CreatedAt: e.clk.Now(), ExpiresAt: e.clk.Now().Add(10 * time.Minute)}
	if err := e.store.InsertSMSCode(ctx, code); err != nil {
		t.Fatal(err)
	}

	records := e.audit.count()
	seeds := bootstrapSeeds()
	problemtest.WantErr(t, mustErr(b.Run(ctx, seeds)), identity.ErrBootstrap)
	if _, found, _ := e.store.UserByEmail(ctx, "ada@koro.test"); found || e.audit.count() != records || e.accountOf(t, "can@koro.test").PasswordHash != existing.PasswordHash {
		t.Fatal("a refused bootstrap wrote something")
	}

	seeds[1].PromoteReason = "ok"
	wantStatus(t, mustErr(b.Run(ctx, seeds)), http.StatusUnprocessableEntity) // too short to say why
	seeds[1].PromoteReason = promoteReason
	out, err := b.Run(ctx, seeds)
	if err != nil {
		t.Fatal(err)
	}
	if o := out[1]; o.UserID != existing.ID || !o.RoleGranted || !o.Promoted || o.UserCreated || o.Superseded || out[0].Promoted {
		t.Fatalf("outcome %+v", out)
	}
	u := e.accountOf(t, "can@koro.test")
	if u.PasswordHash != "" || u.MFAEnabled || u.Status != identity.StatusActive || u.FirstName != existing.FirstName || u.BirthDate == nil {
		t.Fatalf("promoted account %+v; want its data and no password", u)
	}
	if s, _ := e.store.Session(ctx, res.Session.ID); s.RevokeReason != identity.RevokeRoleChange {
		t.Fatalf("session after the promotion: %q", s.RevokeReason)
	}
	problemtest.WantErr(t, e.signIn(t, "can@koro.test", goodPassword), identity.ErrInvalidCredentials)
	problemtest.WantErr(t, e.svc.ConfirmEmailChange(ctx, anon, change), identity.ErrInvalidToken)
	problemtest.WantErr(t, e.svc.ConfirmPasswordReset(ctx, anon, reset, otherPassword), identity.ErrInvalidToken)
	if _, found, err := e.store.OpenSMSCode(ctx, existing.ID, identity.SMSResetGrant); err != nil || found {
		t.Fatalf("open SMS reset after the promotion: %v, %v", found, err)
	}
	if _, found, err := e.store.TOTP(ctx, existing.ID); err != nil || found {
		t.Fatalf("TOTP after the promotion: %v, %v", found, err)
	}
	if n, err := e.store.RecoveryCodesLeft(ctx, existing.ID); err != nil || n != 0 {
		t.Fatalf("%d recovery codes after the promotion, %v", n, err)
	}
	if _, found, err := e.store.Phone(ctx, existing.ID); err != nil || found {
		t.Fatalf("phone after the promotion: %v, %v", found, err)
	}
	// The sign-in that waited is over.
	_, err = e.svc.CompleteMFALogin(ctx, anon, identity.MFALogin{ChallengeID: before.Challenge.ID, RecoveryCode: codes[0]})
	problemtest.WantErr(t, err, identity.ErrMFALoginFailed)
	grants := e.audit.of(string(authz.IdentityPlatformRoleGrant))
	last := grants[len(grants)-1]
	for k, want := range map[string]any{"promoted_existing": true, "password_removed": true, "mfa_removed": true, "phone_removed": true,
		"operator_names_match": false, audit.MetaSubjectUserID: existing.ID.String()} { // the account is Ada Yılmaz's
		if last.Metadata[k] != want {
			t.Errorf("grant record %s = %v, want %v", k, last.Metadata[k], want)
		}
	}
	if last.Reason != promoteReason {
		t.Errorf("grant record reason %q, want the operator's", last.Reason)
	}
	e.deliver(t)
	sent := e.mail.sent()
	if m := sent[len(sent)-1]; m.Template != "identity.promotion_notice" || m.ToEmail != "can@koro.test" || e.sentOf("identity.promotion_notice") != 1 {
		t.Fatalf("last e-mail %s to %s, want the holder told once", m.Template, m.ToEmail)
	}

	// Once an admin, the approval is no longer needed and nothing changes.
	if err := e.svc.RequestPasswordReset(ctx, anon, "can@koro.test"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.ConfirmPasswordReset(ctx, anon, e.lastToken(t, "identity.password_reset"), goodPassword); err != nil {
		t.Fatal(err)
	}
	again, err := b.Run(ctx, bootstrapSeeds())
	if err != nil || again[1].RoleGranted || again[1].Promoted {
		t.Fatalf("second run %+v, %v", again, err)
	}
	if err := e.signIn(t, "can@koro.test", goodPassword); err != nil {
		t.Fatalf("the admin's own password after a second run: %v", err)
	}
}

// TestBootstrapAdmin_PromotedAccountIsNoSignUp (BE-269): an account its
// owner took over from a registration, still without a password, becomes
// an admin: the link that sets its password is an ordinary reset (30
// minutes, never held back by the sign-up e-mail budget), and a resend of
// the verification sends nothing. Its terms state and its details stay the
// owner's to settle.
func TestBootstrapAdmin_PromotedAccountIsNoSignUp(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, anon := t.Context(), authz.Anonymous()
	e.mustRegister(t, e.otherRegistration("can@koro.test"))
	u := e.accountOf(t, "can@koro.test")
	u.PasswordHash = ""
	if err := e.store.UpdateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.ConfirmEmail(ctx, anon, e.lastToken(t, "identity.verify_email")); err != nil {
		t.Fatal(err)
	}
	signupLink := e.lastToken(t, "identity.signup_password")
	seeds := bootstrapSeeds()
	seeds[1].PromoteReason = promoteReason
	if _, err := newBootstrapper(t, e).Run(ctx, seeds); err != nil {
		t.Fatal(err)
	}
	problemtest.WantErr(t, e.svc.ConfirmPasswordReset(ctx, anon, signupLink, otherPassword), identity.ErrInvalidToken)
	e.deliver(t)
	mails := len(e.mail.sent())
	if err := e.svc.ResendVerification(ctx, anon, "can@koro.test"); err != nil {
		t.Fatal(err)
	}
	e.deliver(t)
	if n := len(e.mail.sent()) - mails; n != 0 {
		t.Fatalf("a resend sent %d e-mails to an admin", n)
	}
	if err := e.svc.RequestPasswordReset(ctx, anon, "can@koro.test"); err != nil {
		t.Fatal(err)
	}
	link := e.lastToken(t, "identity.password_reset")
	sent := e.mail.sent()
	if m := sent[len(sent)-1]; m.Template != "identity.password_reset" || m.Data["valid_minutes"] != "30" {
		t.Fatalf("e-mail %s for %v minutes, want an ordinary reset", m.Template, m.Data["valid_minutes"])
	}
	if err := e.svc.ConfirmPasswordReset(ctx, anon, link, goodPassword); err != nil {
		t.Fatal(err)
	}
	if m := e.me(t, e.ownerActor(t, "can@koro.test")); !m.DetailsUnconfirmed || !m.Terms.Required {
		t.Fatalf("getMe %+v; want the details and the terms still the owner's to settle", m)
	}
}

// TestPromotionNotice_Renders (BE-269): the e-mail to the holder of a
// promoted account renders in both locales with the link, as a security
// e-mail that cannot be turned off.
func TestPromotionNotice_Renders(t *testing.T) {
	t.Parallel()
	tpl, err := notify.EmbeddedTemplates()
	if err != nil {
		t.Fatal(err)
	}
	meta, ok := tpl.Meta("identity.promotion_notice")
	if !ok || meta.Category != notify.CategoryTransactional || meta.Preference != notify.PrefSecurity {
		t.Fatalf("meta %+v, %v", meta, ok)
	}
	for _, loc := range []string{"tr", "en"} {
		r, err := tpl.Render("identity.promotion_notice", loc, notify.RenderInput{Data: map[string]any{"name": "Ada",
			"kind": identity.NoticeAccountPromoted, "link": "https://app.koro.test/reset-password"}})
		if err != nil || r.Locale != loc || r.Subject == "" {
			t.Fatalf("%s: %+v, %v", loc, r, err)
		}
		for _, body := range []string{r.Text, r.HTML} {
			if !strings.Contains(body, "Ada") || !strings.Contains(body, "https://app.koro.test/reset-password") {
				t.Fatalf("%s: name or link missing from %q", loc, body)
			}
		}
	}
}
