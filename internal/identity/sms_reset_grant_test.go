package identity_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/problem/problemtest"
	"koro/internal/platform/sms/smsfake"
	"koro/internal/platform/token"
)

// The password reset by SMS in two steps (BE-240): verifyPasswordResetSmsCode
// spends the code for a reset grant, completePasswordResetSms sets the new
// password with it.

const grantPassword = "Yepyeni-Uzun-Parola-2026"

// verifyReset is the first step for email with code.
func (e *env) verifyReset(t *testing.T, email, code string) (identity.ResetGrant, error) {
	t.Helper()
	return e.svc.VerifyPasswordResetSMS(t.Context(), authz.Anonymous(), identity.PasswordResetSMSCode{Email: email, Code: code})
}

// completeReset is the second step with the token of g.
func (e *env) completeReset(t *testing.T, g identity.ResetGrant, pw string) error {
	t.Helper()
	return e.svc.CompletePasswordResetSMS(t.Context(), authz.Anonymous(), identity.PasswordResetSMSGrant{Token: g.Token, NewPassword: pw})
}

// resetGrant asks for a reset by SMS of email and verifies the code that went
// to number: the grant.
func (e *env) resetGrant(t *testing.T, f *smsfake.Fake, email, number string) identity.ResetGrant {
	t.Helper()
	if !e.resetBySMS(t, f, email) {
		t.Fatal("no reset code")
	}
	g, err := e.verifyReset(t, email, lastSMSCode(t, f, number))
	if err != nil {
		t.Fatalf("verify the reset code: %v", err)
	}
	return g
}

// wrongCode is a code that is not code.
func wrongCode(t *testing.T, code string) string {
	t.Helper()
	return fmt.Sprintf("%06d", (mustAtoi(t, code)+1)%1_000_000)
}

// TestPasswordResetSMS_TwoSteps: the code is checked alone (a wrong code and
// an unknown address answer alike) and spent for a grant, a token of
// SMSResetGrantTTL that neither %v, a log line nor a record shows; neither
// code operation takes the code again. A password the policy refuses leaves
// the grant usable; the grant sets the new password once and every session
// closes. The records tell the steps apart: the verification is anonymous,
// the reset is the holder's.
func TestPasswordResetSMS_TwoSteps(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	e, f := smsEnv(t, func(d *identity.Deps) { d.Log = slog.New(slog.NewJSONHandler(&logs, nil)) })
	ctx := t.Context()
	u, _ := e.smsResetUser(t, f, "two@example.com", testPhone)
	if !e.resetBySMS(t, f, "two@example.com") {
		t.Fatal("no reset code")
	}
	code := lastSMSCode(t, f, testPhone)
	_, err := e.verifyReset(t, "two@example.com", wrongCode(t, code))
	problemtest.WantErr(t, err, identity.ErrInvalidSMSCode)
	_, err = e.verifyReset(t, "ghost@example.com", code)
	problemtest.WantErr(t, err, identity.ErrInvalidSMSCode)
	g, err := e.verifyReset(t, "two@example.com", code)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !token.WellFormed(g.Token) || !g.ExpiresAt.Equal(e.clk.Now().Add(identity.SMSResetGrantTTL)) {
		t.Fatalf("grant expires %v (now %v), well formed %v", g.ExpiresAt, e.clk.Now(), token.WellFormed(g.Token))
	}
	if s := fmt.Sprintf("%v %+v %s", g, g, g); strings.Contains(s, g.Token) {
		t.Fatal("the grant's token in its printed form")
	}
	// The code is spent: neither step takes it again.
	_, err = e.verifyReset(t, "two@example.com", code)
	problemtest.WantErr(t, err, identity.ErrInvalidSMSCode)
	problemtest.WantErr(t, e.svc.ConfirmPasswordResetSMS(ctx, authz.Anonymous(), identity.PasswordResetSMS{
		Email: "two@example.com", Code: code, NewPassword: grantPassword}), identity.ErrInvalidSMSCode)

	// A refused password changes nothing and keeps the grant.
	problemtest.WantErr(t, e.completeReset(t, g, "123"), identity.ErrWeakPassword)
	live := 0
	for _, s := range e.sessionsOf(t, u.ID) {
		if s.RevokedAt == nil {
			live++
		}
	}
	if live == 0 {
		t.Fatal("a refused password closed the sessions")
	}
	if err := e.completeReset(t, g, grantPassword); err != nil {
		t.Fatalf("complete: %v", err)
	}
	for _, s := range e.sessionsOf(t, u.ID) {
		if s.RevokedAt == nil || s.RevokeReason != identity.RevokePasswordChange {
			t.Fatalf("session after the reset: %+v", s.RevokeReason)
		}
	}
	if _, err := e.svc.CreateSession(ctx, authz.Anonymous(), identity.Login{Email: "two@example.com", Password: grantPassword}); err != nil {
		t.Fatalf("login with the new password: %v", err)
	}
	problemtest.WantErr(t, e.completeReset(t, g, "Bir-Baska-Uzun-Parola-77"), identity.ErrInvalidToken)
	problemtest.WantErr(t, e.completeReset(t, identity.ResetGrant{Token: "not a token"}, grantPassword), identity.ErrInvalidToken)
	problemtest.WantErr(t, e.completeReset(t, identity.ResetGrant{Token: strings.Repeat("A", token.EncodedLen)}, grantPassword),
		identity.ErrInvalidToken)
	e.runNotices(t)
	if last := e.mail.sent()[len(e.mail.sent())-1]; last.Data["kind"] != identity.NoticePasswordChanged || *last.UserID != u.ID {
		t.Fatalf("no password_changed notice: %+v", last)
	}

	var verified, reset []audit.Event
	for _, ev := range e.audit.of(string(authz.IdentityPasswordReset)) {
		if ev.Outcome != audit.Success {
			continue
		}
		switch ev.Metadata["step"] {
		case "code_verified":
			verified = append(verified, ev)
		case "new_password":
			reset = append(reset, ev)
		}
	}
	if len(verified) != 1 || verified[0].ActorUserID != nil || verified[0].Metadata["channel"] != "sms" ||
		verified[0].Metadata["sms_code_id"] == nil || verified[0].Metadata["reset_grant_id"] == nil {
		t.Fatalf("verification records %+v", verified)
	}
	if len(reset) != 1 || reset[0].ActorUserID == nil || *reset[0].ActorUserID != u.ID || reset[0].Metadata["channel"] != "sms" ||
		reset[0].Metadata["reset_grant_id"] != verified[0].Metadata["reset_grant_id"] {
		t.Fatalf("reset records %+v", reset)
	}
	b, err := json.Marshal(e.audit.of(string(authz.IdentityPasswordReset)))
	if err != nil {
		t.Fatal(err)
	}
	hasNoSecret(t, "the records", string(b), g.Token, code, testPhone)
	hasNoSecret(t, "the logs", logs.String(), g.Token, code, testPhone)
}

// TestPasswordResetSMS_GrantExpires: a grant past SMSResetGrantTTL is refused
// with a denied record of the account; the password stays.
func TestPasswordResetSMS_GrantExpires(t *testing.T) {
	t.Parallel()
	e, f := smsEnv(t)
	u, _ := e.smsResetUser(t, f, "late@example.com", testPhone)
	g := e.resetGrant(t, f, "late@example.com", testPhone)
	e.clk.Advance(identity.SMSResetGrantTTL)
	problemtest.WantErr(t, e.completeReset(t, g, grantPassword), identity.ErrInvalidToken)
	var denied bool
	for _, ev := range e.audit.of(string(authz.IdentityPasswordReset)) {
		denied = denied || (ev.Outcome == audit.Denied && ev.Reason == "invalid_reset_grant" && *ev.ResourceID == u.ID &&
			ev.Metadata["sms_purpose"] == string(identity.SMSResetGrant))
	}
	if !denied {
		t.Fatal("no denied record of the expired grant")
	}
	if _, err := e.svc.CreateSession(t.Context(), authz.Anonymous(), identity.Login{Email: "late@example.com", Password: goodPassword}); err != nil {
		t.Fatalf("the old password after a refused grant: %v", err)
	}
}

// TestPasswordResetSMS_GrantEndsWithTheReset: a grant dies with what allowed
// it, between the two steps: the holder turning the reset by SMS off, a new
// number, the SMS second step going on, the password changed by another way
// (the holder's change, the e-mail link, the single step), and a newer grant.
func TestPasswordResetSMS_GrantEndsWithTheReset(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, e *env, f *smsfake.Fake, a authz.Actor, email string)
	}{
		{"the choice turned off", func(t *testing.T, e *env, _ *smsfake.Fake, a authz.Actor, _ string) {
			if err := e.svc.DisableSMSReset(t.Context(), a, pwProof); err != nil {
				t.Fatal(err)
			}
		}},
		{"a new number", func(t *testing.T, e *env, f *smsfake.Fake, a authz.Actor, _ string) {
			e.verifiedPhone(t, f, a, testPhone2)
		}},
		{"the SMS second step on", func(t *testing.T, e *env, _ *smsfake.Fake, a authz.Actor, _ string) {
			if _, err := e.svc.EnableSMSMFA(t.Context(), a, pwProof); err != nil {
				t.Fatal(err)
			}
		}},
		{"the holder's change", func(t *testing.T, e *env, _ *smsfake.Fake, a authz.Actor, _ string) {
			if err := renewErr(e.svc.ChangePassword(t.Context(), a, identity.PasswordChange{CurrentPassword: goodPassword,
				NewPassword: "Baska-Bir-Uzun-Parola-31"})); err != nil {
				t.Fatal(err)
			}
		}},
		{"the e-mail link", func(t *testing.T, e *env, _ *smsfake.Fake, _ authz.Actor, email string) {
			if err := e.svc.RequestPasswordReset(t.Context(), authz.Anonymous(), email); err != nil {
				t.Fatal(err)
			}
			if err := e.svc.ConfirmPasswordReset(t.Context(), authz.Anonymous(), e.lastToken(t, "identity.password_reset"),
				"Baska-Bir-Uzun-Parola-31"); err != nil {
				t.Fatal(err)
			}
		}},
		{"the single step", func(t *testing.T, e *env, f *smsfake.Fake, _ authz.Actor, email string) {
			if !e.resetBySMS(t, f, email) {
				t.Fatal("no second reset code")
			}
			if err := e.svc.ConfirmPasswordResetSMS(t.Context(), authz.Anonymous(), identity.PasswordResetSMS{
				Email: email, Code: lastSMSCode(t, f, testPhone), NewPassword: "Baska-Bir-Uzun-Parola-31"}); err != nil {
				t.Fatal(err)
			}
		}},
		{"a newer grant", func(t *testing.T, e *env, f *smsfake.Fake, _ authz.Actor, email string) {
			e.resetGrant(t, f, email, testPhone)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, f := smsEnv(t)
			const email = "ends@example.com"
			_, a := e.smsResetUser(t, f, email, testPhone)
			g := e.resetGrant(t, f, email, testPhone)
			tc.end(t, e, f, a, email)
			problemtest.WantErr(t, e.completeReset(t, g, grantPassword), identity.ErrInvalidToken)
			if _, err := e.svc.CreateSession(t.Context(), authz.Anonymous(), identity.Login{Email: email, Password: grantPassword}); err == nil {
				t.Fatal("the dead grant set the password")
			}
		})
	}
}

// TestPasswordResetSMS_StepsShareTheTries: the wrong codes of the two code
// operations count together, towards the code's five tries and towards the
// account's daily ceiling; the verification opens no way around either.
func TestPasswordResetSMS_StepsShareTheTries(t *testing.T) {
	t.Parallel()
	e, f := smsEnv(t)
	ctx := t.Context()
	e.seededPhone(t, "shared@example.com", testPhone, false)
	newCode := func() string {
		t.Helper()
		e.clk.Advance(time.Hour)
		if err := e.svc.RequestPasswordResetSMS(ctx, authz.Anonymous(), "shared@example.com"); err != nil {
			t.Fatal(err)
		}
		e.sendSMS(t) //nolint:contextcheck // the worker runs with its own task context
		return lastSMSCode(t, f, testPhone)
	}
	confirm := func(code string) error {
		return e.svc.ConfirmPasswordResetSMS(ctx, authz.Anonymous(), identity.PasswordResetSMS{
			Email: "shared@example.com", Code: code, NewPassword: grantPassword})
	}
	verify := func(code string) error {
		_, err := e.verifyReset(t, "shared@example.com", code)
		return err
	}
	// Five tries per code, whichever operation takes them.
	code := newCode()
	for i, try := range []func(string) error{verify, confirm, verify, confirm, verify} {
		if err := try(wrongCode(t, code)); err == nil {
			t.Fatalf("wrong code %d accepted", i)
		}
	}
	problemtest.WantErr(t, verify(code), identity.ErrInvalidSMSCode)
	// The daily ceiling (15 tries) through the verification alone: the
	// right value of an open code is refused at the fifteenth.
	for _, n := range []int{5, 4} {
		c := newCode()
		for range n {
			problemtest.WantErr(t, verify(wrongCode(t, c)), identity.ErrInvalidSMSCode)
		}
	}
	open := newCode()
	problemtest.WantErr(t, verify(wrongCode(t, open)), identity.ErrInvalidSMSCode)
	problemtest.WantErr(t, verify(open), identity.ErrInvalidSMSCode)
	var limited int
	for _, ev := range e.audit.of(string(authz.IdentityPasswordReset)) {
		if ev.Outcome == audit.Denied && ev.Reason == "sms_reset_limit" {
			limited++
		}
	}
	if limited != 1 {
		t.Fatalf("%d denied records of the ceiling, want one", limited)
	}
	if n := e.resetNotices(t); n != 1 {
		t.Fatalf("%d notices of the ceiling, want one", n)
	}
	e.clk.Advance(24 * time.Hour)
	if _, err := e.verifyReset(t, "shared@example.com", newCode()); err != nil {
		t.Fatalf("a day later = %v", err)
	}
}

// TestPasswordResetSMS_GrantOfAnAccountGone: a grant of an account suspended
// meanwhile is refused.
func TestPasswordResetSMS_GrantOfAnAccountGone(t *testing.T) {
	t.Parallel()
	e, f := smsEnv(t)
	ctx := t.Context()
	u, _ := e.smsResetUser(t, f, "gone@example.com", testPhone)
	g := e.resetGrant(t, f, "gone@example.com", testPhone)
	cur, err := e.store.User(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	now := e.clk.Now()
	cur.Status, cur.SuspendedAt, cur.SuspensionReason = identity.StatusSuspended, &now, "test"
	if err := e.store.UpdateUser(ctx, cur); err != nil {
		t.Fatal(err)
	}
	problemtest.WantErr(t, e.completeReset(t, g, grantPassword), identity.ErrInvalidToken)
}
