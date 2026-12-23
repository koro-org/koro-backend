package identity_test

import (
	"testing"
	"uuid"

	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/problem/problemtest"
	"koro/internal/platform/sms/smsfake"
)

// TestSetPassword_ClosesEveryResetProof (BE-241): a password set by any way
// (the holder's change, the e-mail link, the reset by SMS in one step or
// two) closes every proof of a reset opened before it: the e-mail link, the
// SMS code and the reset grant. None of them sets a password afterwards. The
// unconfirmed change of the address closes with them (T-475, BE-269): its
// link is 422 identity.invalid_token and the address stays. A proof or an
// address change asked for after the change works, and another account's
// stay open.
func TestSetPassword_ClosesEveryResetProof(t *testing.T) {
	t.Parallel()
	const (
		email      = "proofs@example.com"
		other      = "other-proofs@example.com"
		moving     = "moving@example.com"
		changed    = "Baska-Bir-Uzun-Parola-31"
		fromProof  = "Yepyeni-Uzun-Parola-2026"
		otherSetTo = "Komsunun-Uzun-Parolasi-58"
	)
	// proofs are the open proofs of one account at the moment of the change.
	type proofs struct {
		link, code, address string
		grant               identity.ResetGrant
	}
	confirmSMS := func(t *testing.T, e *env, code, pw string) error {
		t.Helper()
		return e.svc.ConfirmPasswordResetSMS(t.Context(), authz.Anonymous(), identity.PasswordResetSMS{Email: email, Code: code, NewPassword: pw})
	}
	for _, tc := range []struct {
		name string
		set  func(t *testing.T, e *env, a authz.Actor, p proofs) error
	}{
		{"the holder's change", func(t *testing.T, e *env, a authz.Actor, _ proofs) error {
			return renewErr(e.svc.ChangePassword(t.Context(), a, identity.PasswordChange{CurrentPassword: goodPassword, NewPassword: changed}))
		}},
		{"the e-mail link", func(t *testing.T, e *env, _ authz.Actor, p proofs) error {
			return e.svc.ConfirmPasswordReset(t.Context(), authz.Anonymous(), p.link, changed)
		}},
		{"the SMS code in one step", func(t *testing.T, e *env, _ authz.Actor, p proofs) error {
			return confirmSMS(t, e, p.code, changed)
		}},
		{"the SMS code in two steps", func(t *testing.T, e *env, _ authz.Actor, p proofs) error {
			return e.completeReset(t, p.grant, changed)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, f := smsEnv(t)
			ctx := t.Context()
			_, a := e.smsResetUser(t, f, email, testPhone)
			link := func(address string) string {
				t.Helper()
				if err := e.svc.RequestPasswordReset(t.Context(), authz.Anonymous(), address); err != nil {
					t.Fatal(err)
				}
				return e.lastToken(t, "identity.password_reset")
			}
			smsCode := func(f *smsfake.Fake) string {
				t.Helper()
				if !e.resetBySMS(t, f, email) {
					t.Fatal("no reset code")
				}
				return lastSMSCode(t, f, testPhone)
			}
			moveTo := func(a authz.Actor, address, password string) string {
				t.Helper()
				if err := e.svc.RequestEmailChange(t.Context(), a, address, identity.ReauthProof{Password: password}, ""); err != nil {
					t.Fatal(err)
				}
				return e.lastToken(t, "identity.email_change")
			}
			e.activeUser(t, other)
			neighbour := link(other)
			e.activeUser(t, moving)
			_, m := e.login(t, moving, identity.ClientWeb)
			neighbourMove := moveTo(m, "moved-"+moving, goodPassword)
			p := proofs{address: moveTo(a, "moved-"+email, goodPassword)}
			p.grant = e.resetGrant(t, f, email, testPhone) // spends its own code …
			p.code, p.link = smsCode(f), link(email)       // … so a second one is open next to it

			if err := tc.set(t, e, a, p); err != nil {
				t.Fatalf("set the password: %v", err)
			}
			problemtest.WantErr(t, e.svc.ConfirmPasswordReset(ctx, authz.Anonymous(), p.link, fromProof), identity.ErrInvalidToken)
			problemtest.WantErr(t, confirmSMS(t, e, p.code, fromProof), identity.ErrInvalidSMSCode)
			_, err := e.verifyReset(t, email, p.code)
			problemtest.WantErr(t, err, identity.ErrInvalidSMSCode)
			problemtest.WantErr(t, e.completeReset(t, p.grant, fromProof), identity.ErrInvalidToken)
			problemtest.WantErr(t, e.svc.ConfirmEmailChange(ctx, authz.Anonymous(), p.address), identity.ErrInvalidToken)
			if _, err := e.svc.CreateSession(ctx, authz.Anonymous(), identity.Login{Email: email, Password: changed}); err != nil {
				t.Fatalf("login with the address and the password that was set: %v", err)
			}

			if err := e.svc.ConfirmEmailChange(ctx, authz.Anonymous(), neighbourMove); err != nil {
				t.Fatalf("another account's address change: %v", err)
			}
			if err := e.svc.ConfirmPasswordReset(ctx, authz.Anonymous(), neighbour, otherSetTo); err != nil {
				t.Fatalf("another account's link: %v", err)
			}
			if err := e.svc.ConfirmPasswordReset(ctx, authz.Anonymous(), link(email), fromProof); err != nil {
				t.Fatalf("a link asked for after the change: %v", err)
			}
			res, err := e.svc.CreateSession(ctx, authz.Anonymous(), identity.Login{Email: email, Password: fromProof})
			if err != nil {
				t.Fatalf("login after the link: %v", err)
			}
			a.SessionID = res.Session.ID // the earlier session ended with the password
			if err := e.svc.ConfirmEmailChange(ctx, authz.Anonymous(), moveTo(a, "again-"+email, fromProof)); err != nil {
				t.Fatalf("an address change asked for after the change: %v", err)
			}
		})
	}
}

// TestSetPassword_KeepsTheStudentLink: a link of another purpose outlives
// the password; it proves an address and opens no way into the account.
func TestSetPassword_KeepsTheStudentLink(t *testing.T) {
	t.Parallel()
	const email = "student-link@example.com"
	e := newEduEnv(t)
	ctx := t.Context()
	u, a := e.student(t, email)
	if err := e.svc.StartEduVerification(ctx, a, identity.EduStart{Email: "ada@ogr.uni.edu.tr"}); err != nil {
		t.Fatal(err)
	}
	student := e.lastToken(t, "identity.edu_verify")
	if err := e.svc.RequestPasswordReset(ctx, authz.Anonymous(), email); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.ConfirmPasswordReset(ctx, authz.Anonymous(), e.lastToken(t, "identity.password_reset"), newPassword); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.ConfirmEduVerification(ctx, authz.Anonymous(), student); err != nil {
		t.Fatalf("the student link after the reset: %v", err)
	}
	if n := len(e.eduRows(t, u.ID)); n != 1 {
		t.Fatalf("%d student verifications, want 1", n)
	}
}

// TestConfirmEmailChange_ClosesEveryResetProof (BE-241, T-455): once the
// account's address changes, a reset link sent to the old address is 422
// identity.invalid_token, and the SMS code and the grant asked for before
// the change are dead too: the password stays. A link asked for after the
// change goes to the new address and works; another account's link is not
// touched.
func TestConfirmEmailChange_ClosesEveryResetProof(t *testing.T) {
	t.Parallel()
	const (
		oldMail   = "old-address@example.com"
		newMail   = "new-address@example.com"
		other     = "untouched@example.com"
		fromProof = "Yepyeni-Uzun-Parola-2026"
	)
	e, f := smsEnv(t)
	ctx := t.Context()
	_, a := e.smsResetUser(t, f, oldMail, testPhone)
	link := func(address string) string {
		t.Helper()
		if err := e.svc.RequestPasswordReset(t.Context(), authz.Anonymous(), address); err != nil {
			t.Fatal(err)
		}
		token := e.lastToken(t, "identity.password_reset")
		if to := e.mail.sent()[len(e.mail.sent())-1].ToEmail; to != address {
			t.Fatalf("the link went to %s, want %s", to, address)
		}
		return token
	}
	e.activeUser(t, other)
	neighbour := link(other)
	grant := e.resetGrant(t, f, oldMail, testPhone)
	if !e.resetBySMS(t, f, oldMail) {
		t.Fatal("no reset code")
	}
	code, before := lastSMSCode(t, f, testPhone), link(oldMail)

	if err := e.svc.RequestEmailChange(ctx, a, newMail, pwProof, ""); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.ConfirmEmailChange(ctx, authz.Anonymous(), e.lastToken(t, "identity.email_change")); err != nil {
		t.Fatal(err)
	}

	problemtest.WantProblem(t, e.svc.ConfirmPasswordReset(ctx, authz.Anonymous(), before, fromProof), 422, "identity.invalid_token")
	_, err := e.verifyReset(t, newMail, code)
	problemtest.WantProblem(t, err, 422, "identity.invalid_sms_code")
	problemtest.WantProblem(t, e.completeReset(t, grant, fromProof), 422, "identity.invalid_token")
	if _, err := e.svc.CreateSession(ctx, authz.Anonymous(), identity.Login{Email: newMail, Password: goodPassword}); err != nil {
		t.Fatalf("login with the new address and the unchanged password: %v", err)
	}
	if err := e.svc.ConfirmPasswordReset(ctx, authz.Anonymous(), link(newMail), fromProof); err != nil {
		t.Fatalf("a link asked for after the change: %v", err)
	}
	if err := e.svc.ConfirmPasswordReset(ctx, authz.Anonymous(), neighbour, fromProof); err != nil {
		t.Fatalf("another account's link: %v", err)
	}
}

// TestSMSResetOff_KeepsTheEmailLink (BE-241): the end of the reset by SMS
// closes the proofs of that channel only; the password did not change, so
// the e-mail link still works.
func TestSMSResetOff_KeepsTheEmailLink(t *testing.T) {
	t.Parallel()
	e, f := smsEnv(t)
	ctx := t.Context()
	const email = "channel@example.com"
	_, a := e.smsResetUser(t, f, email, testPhone)
	g := e.resetGrant(t, f, email, testPhone)
	if err := e.svc.RequestPasswordReset(ctx, authz.Anonymous(), email); err != nil {
		t.Fatal(err)
	}
	link := e.lastToken(t, "identity.password_reset")
	if err := e.svc.DisableSMSReset(ctx, a, pwProof); err != nil {
		t.Fatal(err)
	}
	problemtest.WantErr(t, e.completeReset(t, g, grantPassword), identity.ErrInvalidToken)
	if err := e.svc.ConfirmPasswordReset(ctx, authz.Anonymous(), link, grantPassword); err != nil {
		t.Fatalf("the e-mail link after the SMS reset went off: %v", err)
	}
}

// TestContactMany (BE-241): the addresses of the live accounts among the ids
// asked for; an erased account and an unknown ID are missing, as Contact
// does not find them.
func TestContactMany(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	live, gone := e.activeUser(t, "live@example.com"), e.activeUser(t, "gone@example.com")
	if _, err := e.mod.Privacy.Erase(ctx, gone.ID); err != nil {
		t.Fatal(err)
	}
	got, err := e.svc.ContactMany(ctx, []uuid.UUID{live.ID, gone.ID, uuid.NewV7()})
	if err != nil || len(got) != 1 || got[live.ID].Email != "live@example.com" || got[live.ID].FirstName != live.FirstName {
		t.Fatalf("ContactMany = %+v, %v", got, err)
	}
	one, err := e.svc.Contact(ctx, live.ID)
	if err != nil || one != got[live.ID] {
		t.Fatalf("Contact = %+v, %v; ContactMany says %+v", one, err, got[live.ID])
	}
	if got, err := e.svc.ContactMany(ctx, nil); err != nil || len(got) != 0 {
		t.Fatalf("no ids = %+v, %v", got, err)
	}
}
