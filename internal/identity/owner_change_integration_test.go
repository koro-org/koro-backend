//go:build integration

package identity_test

import (
	"context"
	"encoding/base32"
	"errors"
	"fmt"
	"testing"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/obs"
	"koro/internal/platform/outbox"
)

// openLink re-derives the open token of purpose of user (the worker's
// e-mail).
func (p *pgIdentity) openLink(ctx context.Context, t *testing.T, user uuid.UUID, purpose identity.TokenPurpose) string {
	t.Helper()
	var id uuid.UUID
	var keyID string
	if err := p.d.Pool.QueryRow(ctx, `SELECT id, key_id FROM email_tokens WHERE user_id = $1 AND purpose = $2 AND consumed_at IS NULL`,
		user, string(purpose)).Scan(&id, &keyID); err != nil {
		t.Fatalf("open %s link: %v", purpose, err)
	}
	b, err := p.der.DerivedToken("identity.email_token", keyID, id[:])
	if err != nil {
		t.Fatal(err)
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
}

// account registers address and returns the ID of its account.
func (p *pgIdentity) account(t *testing.T, svc identity.Service, address string) uuid.UUID {
	t.Helper()
	if err := svc.Register(t.Context(), authz.Anonymous(), p.registration(address)); err != nil {
		t.Fatal(err)
	}
	id, ok, err := svc.FindByEmail(t.Context(), address)
	if err != nil || !ok {
		t.Fatalf("account of %s missing: %v", address, err)
	}
	return id
}

// TestOwnerChange_Postgres (BE-269): over PostgreSQL with the real consent
// module, the link that opens an unverified account, a password reset or a
// verification link after the form's password was voided, hands it to the
// owner in one transaction: owner_since set and the birth date gone
// (users_student_birth_date_chk), the grant withdrawn by the system, no İYS
// submission left to send, and a second acceptance of the same terms
// version (terms_acceptances_user_notice_uq).
func TestOwnerChange_Postgres(t *testing.T) {
	t.Parallel()
	p := newPGIdentity(t)
	svc := p.build(t, nil)
	ctx, anon := t.Context(), authz.Anonymous()
	open := map[string]func(t *testing.T, id uuid.UUID, address string){
		"pg.reset@example.com": func(t *testing.T, id uuid.UUID, address string) {
			if err := svc.RequestPasswordReset(ctx, anon, address); err != nil {
				t.Fatal(err)
			}
		},
		"pg.verify@example.com": func(t *testing.T, id uuid.UUID, _ string) {
			if _, err := p.d.Pool.Exec(ctx, `UPDATE users SET password_hash = NULL WHERE id = $1`, id); err != nil {
				t.Fatal(err)
			}
			if err := svc.ConfirmEmail(ctx, anon, p.openLink(ctx, t, id, identity.PurposeAccountEmail)); err != nil {
				t.Fatal(err)
			}
		},
	}
	for address, reach := range open {
		id := p.account(t, svc, address)
		reach(t, id, address)
		if err := svc.ConfirmPasswordReset(ctx, anon, p.openLink(ctx, t, id, identity.PurposePasswordReset), goodPassword); err != nil {
			t.Fatalf("%s: %v", address, err)
		}
		res, err := svc.CreateSession(ctx, anon, identity.Login{Email: address, Password: goodPassword, Client: identity.ClientWeb})
		if err != nil {
			t.Fatalf("%s: %v", address, err)
		}
		a := authz.Actor{Kind: authz.KindUser, UserID: id, SessionID: res.Session.ID}
		if m, err := svc.Me(ctx, a); err != nil || !m.Terms.Required || !m.BirthDateRequired || !m.IsMinor || !m.DetailsUnconfirmed {
			t.Fatalf("%s: getMe = %+v, %v", address, m, err)
		}
		if st, err := svc.AcceptTerms(ctx, a, identity.TermsAcceptanceInput{NoticeVersionID: p.terms.ID}); err != nil || st.Required {
			t.Fatalf("%s: AcceptTerms = %+v, %v", address, st, err)
		}
		company := identity.PersonaCompany
		if m, err := svc.UpdateMe(ctx, a, identity.MePatch{Persona: &company}); err != nil || m.Persona != company || m.BirthDateRequired || m.Terms.Required {
			t.Fatalf("%s: UpdateMe = %+v, %v", address, m, err)
		}
		for _, c := range []struct {
			what, sql string
			want      int
		}{
			{"account", `SELECT count(*) FROM users WHERE id = $1 AND status = 'active' AND owner_since IS NOT NULL AND birth_date IS NULL
				AND signup_persona = 'company'`, 1},
			{"withdrawals", `SELECT count(*) FROM consents WHERE user_id = $1 AND action = 'withdrawn' AND channel = 'system'`, 1},
			{"grants in force", `SELECT count(*) FROM consent_current WHERE user_id = $1 AND action = 'granted'`, 0},
			{"cancelled submissions", `SELECT count(*) FROM iys_submissions s JOIN consents c ON c.id = s.consent_id
				WHERE c.user_id = $1 AND s.status = 'cancelled' AND s.last_error LIKE '%BE-269%'`, 2},
			{"other submissions", `SELECT count(*) FROM iys_submissions s JOIN consents c ON c.id = s.consent_id
				WHERE c.user_id = $1 AND s.status <> 'cancelled'`, 0},
			{"acceptances", `SELECT count(*) FROM terms_acceptances WHERE user_id = $1`, 2},
			{"the owner's acceptance", `SELECT count(*) FROM terms_acceptances WHERE user_id = $1 AND after_owner_change`, 1},
		} {
			if n := p.count(t, c.sql, id); n != c.want {
				t.Errorf("%s: %s: %d rows, want %d", address, c.what, n, c.want)
			}
		}
	}
}

// TestBootstrapAdmin_Postgres_ExistingAddresses (BE-269): over PostgreSQL an
// unverified registration of an admin's address becomes a tombstone and a
// verified account is refused, and nothing is written, until the operator
// approves it; then it has no password, second factor, phone number or
// open link, and its holder's notice waits in the outbox.
func TestBootstrapAdmin_Postgres_ExistingAddresses(t *testing.T) {
	t.Parallel()
	p := newPGIdentity(t)
	svc := p.build(t, nil)
	store := identity.NewGormStore(p.d.ORM)
	au := audit.New(audit.Deps{Store: audit.NewGormStore(p.d.ORM), Tx: p.d.Tx, Clock: p.clk, Log: obs.Discard()}).Service
	ob := outbox.New(outbox.Deps{Store: outbox.NewGormStore(p.d.ORM), Tx: p.d.Tx, Subs: outbox.NewRegistry(), Clock: p.clk, Log: obs.Discard()})
	b, err := identity.NewBootstrapper(identity.BootstrapDeps{Store: store, Tx: p.d.Tx, Audit: au, Outbox: ob, Clock: p.clk, Log: obs.Discard()})
	if err != nil {
		t.Fatal(err)
	}
	pending := p.account(t, svc, "ada@koro.test")
	active := p.pgUser(t, store, "can@koro.test").UserID
	if err := svc.RequestPasswordReset(t.Context(), authz.Anonymous(), "can@koro.test"); err != nil {
		t.Fatal(err)
	}
	now := p.clk.Now()
	if err := store.PutPhone(t.Context(), identity.Phone{UserID: active, Number: testPhone, VerifiedAt: now, SMSMFAEnabledAt: &now}); err != nil {
		t.Fatal(err)
	}
	if err := store.ReplaceRecoveryCodes(t.Context(), active, [][]byte{make([]byte, 32)}, now); err != nil {
		t.Fatal(err)
	}
	seeds := bootstrapSeeds()
	if _, err := b.Run(t.Context(), seeds); err == nil {
		t.Fatal("a verified account became an admin without an approval")
	}
	if p.count(t, `SELECT count(*) FROM users WHERE id = $1 AND status = 'pending_email'`, pending) != 1 ||
		p.count(t, `SELECT count(*) FROM platform_role_assignments`) != 0 {
		t.Fatal("the refused bootstrap wrote something")
	}
	seeds[1].PromoteReason = promoteReason
	out, err := b.Run(t.Context(), seeds)
	if err != nil {
		t.Fatal(err)
	}
	if !out[0].Superseded || out[0].UserID == pending || out[1].UserID != active || !out[1].Promoted {
		t.Fatalf("outcome %+v", out)
	}
	for _, c := range []struct {
		what, sql string
		id        uuid.UUID
		want      int
	}{
		{"tombstone", `SELECT count(*) FROM users WHERE id = $1 AND status = 'erased' AND email IS NULL AND password_hash IS NULL`, pending, 1},
		{"links of the registration", `SELECT count(*) FROM email_tokens WHERE user_id = $1`, pending, 0},
		{"new admin", `SELECT count(*) FROM users WHERE id = $1 AND status = 'active' AND password_hash IS NULL AND signup_persona = 'platform'`,
			out[0].UserID, 1},
		{"promoted account", `SELECT count(*) FROM users WHERE id = $1 AND status = 'active' AND password_hash IS NULL`, active, 1},
		{"links of the promoted account", `SELECT count(*) FROM email_tokens WHERE user_id = $1`, active, 0},
		{"its phone number", `SELECT count(*) FROM user_phones WHERE user_id = $1`, active, 0},
		{"its recovery codes", `SELECT count(*) FROM mfa_recovery_codes WHERE user_id = $1`, active, 0},
		{"its holder's notice", `SELECT count(*) FROM outbox WHERE topic = 'identity.account_promoted' AND payload->>'user_id' = $1::text`, active, 1},
		{"its role", `SELECT count(*) FROM platform_role_assignments WHERE user_id = $1 AND role = 'platform_admin' AND status = 'active'`, active, 1},
	} {
		if n := p.count(t, c.sql, c.id); n != c.want {
			t.Errorf("%s: %d rows, want %d", c.what, n, c.want)
		}
	}
	if again, err := b.Run(t.Context(), bootstrapSeeds()); err != nil || again[0].RoleGranted || again[1].RoleGranted || again[1].Promoted {
		t.Fatalf("second run %+v, %v", again, err)
	}
}

// TestOwnerChange_Postgres_ReregistrationRace (BE-269): the owner sets the
// password with the mailed link while somebody registers the address again.
// Both lock the account's row first, so neither deadlocks, and one wins
// whole: the owner has the account, with the password of the link and no
// consent in force, or the registration replaced it, the link is refused
// and the new account has no password.
func TestOwnerChange_Postgres_ReregistrationRace(t *testing.T) {
	t.Parallel()
	p := newPGIdentity(t)
	svc := p.build(t, nil, func(d *identity.Deps) { d.IYSHolds = p.consent })
	ctx, anon := t.Context(), authz.Anonymous()
	for i := range 8 {
		address := fmt.Sprintf("pg.race%d@example.com", i)
		id := p.account(t, svc, address)
		if err := svc.RequestPasswordReset(ctx, anon, address); err != nil {
			t.Fatal(err)
		}
		link := p.openLink(ctx, t, id, identity.PurposePasswordReset)
		start, confirmed, registered := make(chan struct{}), make(chan error, 1), make(chan error, 1)
		go func() {
			<-start
			confirmed <- svc.ConfirmPasswordReset(ctx, anon, link, otherPassword)
		}()
		go func() {
			<-start
			registered <- svc.Register(ctx, anon, p.registration(address))
		}()
		close(start)
		if err := <-registered; err != nil {
			t.Fatalf("%s: Register = %v, want nil (202)", address, err)
		}
		won := <-confirmed
		cur, ok, err := svc.FindByEmail(ctx, address)
		if err != nil || !ok {
			t.Fatalf("%s: no account: %v", address, err)
		}
		_, signIn := svc.CreateSession(ctx, anon, identity.Login{Email: address, Password: otherPassword, Client: identity.ClientWeb})
		granted := p.count(t, `SELECT count(*) FROM consent_current WHERE user_id = $1 AND action = 'granted'`, cur)
		switch {
		case won == nil:
			if cur != id || signIn != nil || granted != 0 {
				t.Fatalf("%s: the owner won: account %s of %s, sign-in %v, %d consents in force", address, cur, id, signIn, granted)
			}
		case errors.Is(won, identity.ErrInvalidToken):
			if cur == id || signIn == nil || granted != 0 ||
				p.count(t, `SELECT count(*) FROM users WHERE id = $1 AND status = 'pending_email' AND password_hash IS NULL`, cur) != 1 {
				t.Fatalf("%s: the registration won: account %s of %s, sign-in %v, %d consents in force", address, cur, id, signIn, granted)
			}
		default:
			t.Fatalf("%s: ConfirmPasswordReset = %v", address, won)
		}
	}
}
