package identity_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/audit/audittest"
	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/notify"
	"koro/internal/platform/problem"
	"koro/internal/platform/problem/problemtest"
)

// BE-311: an account moves its TOTP to another authenticator app.

// byCode and byRecovery are the two proofs of startTotpChange.
func byCode(code string) identity.ReauthProof {
	return identity.ReauthProof{Password: goodPassword, TOTPCode: code}
}

func byRecovery(code string) identity.ReauthProof {
	return identity.ReauthProof{Password: goodPassword, RecoveryCode: code}
}

func (e *env) startChange(t *testing.T, a authz.Actor, proof identity.ReauthProof) identity.TOTPChange {
	t.Helper()
	c, err := e.svc.StartTOTPChange(t.Context(), a, proof)
	if err != nil {
		t.Fatalf("StartTOTPChange: %v", err)
	}
	return c
}

// secretOf is the sealed secret the account signs in with, and when it was
// confirmed.
func (e *env) secretOf(t *testing.T, user uuid.UUID) (string, time.Time) {
	t.Helper()
	row, found, err := e.store.TOTP(t.Context(), user)
	if err != nil || !found || row.ConfirmedAt == nil {
		t.Fatalf("the account has no authenticator: %v, %v", found, err)
	}
	return string(row.SecretEnc), *row.ConfirmedAt
}

// wantUnchanged checks that the account still has the authenticator and the
// recovery codes it had.
func (e *env) wantUnchanged(t *testing.T, when string, user uuid.UUID, secret string, codes int) {
	t.Helper()
	now, _ := e.secretOf(t, user)
	left, err := e.store.RecoveryCodesLeft(t.Context(), user)
	if err != nil {
		t.Fatal(err)
	}
	u, err := e.store.User(t.Context(), user)
	if err != nil {
		t.Fatal(err)
	}
	if now != secret || left != codes || !u.MFAEnabled {
		t.Fatalf("%s: same authenticator %v, %d recovery codes (want %d), mfa %v", when, now == secret, left, codes, u.MFAEnabled)
	}
}

// signInWith is a whole sign-in with the second factor in.
func (e *env) signInWith(t *testing.T, email string, in identity.MFALogin) error {
	t.Helper()
	in.ChallengeID = e.passwordStep(t, email, identity.ClientMobile).ID
	_, err := e.svc.CompleteMFALogin(t.Context(), authz.Anonymous(), in)
	return err
}

// steadyStore fails the test when the account is without its second step for
// a moment: the row deleted, begun anew, or mfa_enabled off.
type steadyStore struct {
	identity.Store
	t  *testing.T
	on bool
}

func (s *steadyStore) UpdateUser(ctx context.Context, u identity.User) error {
	if s.on && !u.MFAEnabled {
		s.t.Error("mfa_enabled went off")
	}
	return s.Store.UpdateUser(ctx, u)
}

func (s *steadyStore) DeleteTOTP(ctx context.Context, id uuid.UUID) (int, error) {
	if s.on {
		s.t.Error("the authenticator was deleted")
	}
	return s.Store.DeleteTOTP(ctx, id)
}

func (s *steadyStore) PutTOTP(ctx context.Context, t identity.TOTP) error {
	if s.on {
		s.t.Error("an unconfirmed enrollment was written")
	}
	return s.Store.PutTOTP(ctx, t)
}

// TestTOTPChange: the whole change with either proof, for an account with the
// SMS step on too. Until the first code of the new app nothing changes; with
// it the old app and the old recovery codes end, new ones are shown, the
// other sessions close, the holder is told and the records name the proof. The
// account is never without its second step, and the SMS step stays.
func TestTOTPChange(t *testing.T) {
	t.Parallel()
	const email = "ada@example.com"
	for _, tc := range []struct {
		kind  string
		proof func(t *testing.T, e *env, secret string, codes identity.RecoveryCodes) identity.ReauthProof
		left  int // recovery codes after the start
	}{
		{"totp", func(t *testing.T, e *env, secret string, _ identity.RecoveryCodes) identity.ReauthProof {
			return byCode(e.nextCode(t, secret))
		}, 10},
		{"recovery_code", func(_ *testing.T, _ *env, _ string, codes identity.RecoveryCodes) identity.ReauthProof {
			return byRecovery(strings.ToUpper(codes[3])) // as typed, like at the sign-in
		}, 9},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			steady := &steadyStore{t: t}
			e, f := smsEnv(t, func(d *identity.Deps) {
				d.Log = slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
				steady.Store, d.Store = d.Store, steady
			})
			ctx := t.Context()
			u := e.smsMFAUser(t, f, email, testPhone)
			_, a := e.login2(t, f, email)
			secret, codes := e.enableMFA(t, a, e.changeCode(t, f, a, testPhone))
			steady.on = true
			e.clk.Advance(time.Minute)
			other := e.foreignSession(t, u.ID, identity.ClientWeb)
			e.q.Reset()
			sealed, _ := e.secretOf(t, u.ID)
			phone, _, _ := e.store.Phone(ctx, u.ID)
			token := e.session(t, u.ID, a.SessionID).TokenHash
			records := len(e.audit.rows())

			c := e.startChange(t, a, tc.proof(t, e, secret, codes))
			if !c.ExpiresAt.Equal(e.clk.Now().Add(identity.TOTPChangeTTL)) || identity.TOTPChangeTTL != 15*time.Minute {
				t.Fatalf("the change ends at %v", c.ExpiresAt)
			}
			if c.Secret == secret || len(c.Secret) < 32 || !strings.Contains(c.URI, "secret="+c.Secret) || !strings.HasPrefix(c.URI, "otpauth://totp/Koro:") {
				t.Fatal("the new secret is not one an app can take")
			}
			e.wantUnchanged(t, "after the start", u.ID, sealed, tc.left)
			if s := e.session(t, u.ID, other); s.RevokedAt != nil || !bytes.Equal(e.session(t, u.ID, a.SessionID).TokenHash, token) {
				t.Fatal("the start touched the sessions")
			}
			if err := renewErr(e.svc.VerifyMFA(ctx, a, e.nextCode(t, secret))); err != nil {
				t.Fatalf("the app in use after the start: %v", err)
			}
			problemtest.WantErr(t, renewErr(e.svc.VerifyMFA(ctx, a, totpCode(t, c.Secret, e.clk.Now()))), identity.ErrInvalidMFACode)

			// The same 30-second step as the old app's last code: another
			// secret's code of it is a new one.
			first := totpCode(t, c.Secret, e.clk.Now())
			fresh, renewed, err := e.svc.ConfirmTOTPChange(ctx, a, first, pwProof)
			if err != nil {
				t.Fatalf("ConfirmTOTPChange: %v", err)
			}
			if len(fresh) != 10 || slices.ContainsFunc(fresh, func(x string) bool { return slices.Contains(codes, x) }) {
				t.Fatalf("%d recovery codes, or an old one among them", len(fresh))
			}
			now, _ := e.secretOf(t, u.ID)
			if now == sealed {
				t.Fatal("the old secret stayed")
			}
			if s := e.session(t, u.ID, a.SessionID); s.RevokedAt != nil || s.MFAVerifiedAt == nil || renewed.Token == "" || bytes.Equal(s.TokenHash, token) {
				t.Fatalf("the current session = revoked %v, MFA %v", s.RevokedAt, s.MFAVerifiedAt)
			}
			if s := e.session(t, u.ID, other); s.RevokeReason != identity.RevokeMFAChange {
				t.Fatalf("the other session ended for %q", s.RevokeReason)
			}
			if p, _, _ := e.store.Phone(ctx, u.ID); p.SMSMFAEnabledAt == nil || !p.SMSMFAEnabledAt.Equal(*phone.SMSMFAEnabledAt) || p.Number != phone.Number {
				t.Fatalf("the SMS step changed: %+v → %+v", phone.SMSMFAEnabledAt, p.SMSMFAEnabledAt)
			}

			// The new app's code works once, the old app's no more.
			problemtest.WantErr(t, renewErr(e.svc.VerifyMFA(ctx, a, first)), identity.ErrInvalidMFACode)
			problemtest.WantErr(t, renewErr(e.svc.VerifyMFA(ctx, a, e.nextCode(t, secret))), identity.ErrInvalidMFACode)
			if err := renewErr(e.svc.VerifyMFA(ctx, a, totpCode(t, c.Secret, e.clk.Now()))); err != nil {
				t.Fatalf("the new app: %v", err)
			}
			problemtest.WantErr(t, e.signInWith(t, email, identity.MFALogin{RecoveryCode: codes[5]}), identity.ErrMFALoginFailed)
			if err := e.signInWith(t, email, identity.MFALogin{RecoveryCode: fresh[0]}); err != nil {
				t.Fatalf("a new recovery code: %v", err)
			}

			var changes []audittest.Row
			for _, r := range e.audit.rows()[records:] {
				if strings.HasPrefix(r.Action, "identity.mfa_change.") {
					changes = append(changes, r)
				}
			}
			if len(changes) != 2 || changes[0].Action != string(authz.IdentityMfaChangeRequest) || changes[1].Action != string(authz.IdentityMfaChangeConfirm) {
				t.Fatalf("records of the change = %+v", changes)
			}
			for i, meta := range []map[string]any{{audit.MetaReauth: tc.kind}, {audit.MetaReauth: "password", "recovery_code_count": 10, "sessions_revoked": 1}} {
				r := changes[i]
				if r.Outcome != audittest.Success || r.ActorUserID == nil || *r.ActorUserID != u.ID || *r.ResourceID != u.ID || fmt.Sprint(r.Metadata) != fmt.Sprint(meta) {
					t.Fatalf("record %d = %+v, want %v", i, r, meta)
				}
			}
			tasks, err := json.Marshal(e.q.Tasks())
			if err != nil {
				t.Fatal(err)
			}
			e.runNotices(t)
			var told []any
			for _, m := range e.mail.sent() {
				if k := m.Data["kind"]; m.Channel == notify.ChannelEmail && (k == identity.NoticeMFAChanged || k == identity.NoticeMFAChangeRecoveryCode) {
					told = append(told, k)
				}
			}
			want := []any{identity.NoticeMFAChanged}
			if tc.kind == "recovery_code" {
				want = []any{identity.NoticeMFAChangeRecoveryCode, identity.NoticeMFAChanged}
			}
			if !slices.Equal(told, want) {
				t.Fatalf("notices %v, want %v", told, want)
			}

			// The secrets leave the server only in the two answers.
			rows, _ := json.Marshal(e.audit.rows())
			for where, s := range map[string]string{"the log": logs.String(), "the audit records": string(rows), "the queue": string(tasks),
				"a printed change": fmt.Sprintf("%v %+v %#v %s", c, c, c, c), "the sealed row": now} {
				hasNoSecret(t, where, s, append([]string{c.Secret, renewed.Token, codes[3]}, fresh...)...)
			}
		})
	}
}

// TestTOTPChange_OneVerdictOnTheProof: a session needs the password and the
// second factor to start a change. Whichever part of a proof is wrong, the
// answer, the record and the count are the same, no code of it is used up, and
// a right part clears no counter: the fifth wrong proof locks the account.
func TestTOTPChange_OneVerdictOnTheProof(t *testing.T) {
	t.Parallel()
	const wrongPassword = "Yanlis-Parola-Deneme-1"
	e := newReauthEnv(t)
	ctx := t.Context()
	u, a, secret, codes := e.mfaUser(t, "ada@example.com")
	sealed, _ := e.secretOf(t, u.ID)
	e.clk.Advance(time.Minute)
	good, denied := totpCode(t, secret, e.clk.Now()), deniedRow(authz.IdentityMfaChangeRequest, u.ID, "user", &u.ID, nil)

	// Half a proof is none. It is not counted.
	for name, p := range map[string]identity.ReauthProof{
		"nothing": {}, "the password alone": pwProof, "a code alone": {TOTPCode: good}, "a recovery code alone": {RecoveryCode: codes[0]},
		"a wrong password alone": {Password: wrongPassword},
	} {
		n := len(e.audit.rows())
		_, err := e.svc.StartTOTPChange(ctx, a, p)
		if err == nil || !errors.Is(err, identity.ErrReauthRequired) {
			t.Fatalf("%s = %v, want ErrReauthRequired", name, err)
		}
		audittest.WantDenied(t, e.audit.rows()[n:], denied)
	}
	n := len(e.audit.rows())
	_, err := e.svc.StartTOTPChange(ctx, a, identity.ReauthProof{Password: goodPassword, TOTPCode: good, RecoveryCode: codes[0]})
	wantStatus(t, err, http.StatusUnprocessableEntity)
	if f := e.failures(t, u.ID); f != 0 || len(e.audit.rows()) != n {
		t.Fatalf("%d failures, %d records after proofs that were none", f, len(e.audit.rows())-n)
	}

	for i, p := range []identity.ReauthProof{
		{Password: wrongPassword, TOTPCode: good},
		{Password: goodPassword, TOTPCode: e.wrongCode(t, secret)},
		{Password: wrongPassword, RecoveryCode: codes[0]},
		{Password: goodPassword, RecoveryCode: "aaaaa-aaaaa-aaaaa-aaaaa-aaaaaa"},
	} {
		n := len(e.audit.rows())
		_, err := e.svc.StartTOTPChange(ctx, a, p)
		if err != identity.ErrReauthFailed { //nolint:errorlint // the identical answer is the point
			t.Fatalf("wrong proof %d = %v, want the same refusal", i+1, err)
		}
		audittest.WantDenied(t, e.audit.rows()[n:], denied)
		if f := e.failures(t, u.ID); f != i+1 {
			t.Fatalf("%d failures after %d wrong proofs", f, i+1)
		}
	}
	e.wantUnchanged(t, "after the wrong proofs", u.ID, sealed, 10)
	// The right code was not used up by the wrong password next to it.
	e.startChange(t, a, byCode(good))
	if f := e.failures(t, u.ID); f != 0 {
		t.Fatalf("%d failures after the right proof", f)
	}
	// It is now.
	_, err = e.svc.StartTOTPChange(ctx, a, byCode(good))
	problemtest.WantErr(t, err, identity.ErrReauthFailed)

	e.clk.Advance(16 * time.Minute)
	for i := e.failures(t, u.ID); i < 5; i++ {
		if _, err := e.svc.StartTOTPChange(ctx, a, byCode(e.wrongCode(t, secret))); err == nil {
			t.Fatal("a wrong code started a change")
		}
	}
	_, err = e.svc.StartTOTPChange(ctx, a, byRecovery(codes[0]))
	problemtest.WantErr(t, err, problem.ErrRateLimited)
	e.wantUnchanged(t, "on the locked account", u.ID, sealed, 10)
}

// TestTOTPChange_PasswordClearsNoCounter: while a change is open its
// confirmation takes the password alone; that does not clear the count of
// wrong codes. The completed change clears it.
func TestTOTPChange_PasswordClearsNoCounter(t *testing.T) {
	t.Parallel()
	e := newReauthEnv(t)
	ctx := t.Context()
	u, a, secret, _ := e.mfaUser(t, "ada@example.com")
	c := e.startChange(t, a, byCode(e.nextCode(t, secret)))
	wrongStart := func(n int) {
		t.Helper()
		for range n {
			_, err := e.svc.StartTOTPChange(ctx, a, byCode(e.wrongCode(t, secret)))
			problemtest.WantErr(t, err, identity.ErrReauthFailed)
		}
	}
	wrongStart(3)
	_, _, err := e.svc.ConfirmTOTPChange(ctx, a, e.wrongCode(t, c.Secret), pwProof)
	problemtest.WantErr(t, err, identity.ErrInvalidMFACode)
	if f := e.failures(t, u.ID); f != 4 {
		t.Fatalf("%d failures after four wrong codes and a right password", f)
	}
	if _, _, err := e.svc.ConfirmTOTPChange(ctx, a, totpCode(t, c.Secret, e.clk.Now()), pwProof); err != nil {
		t.Fatal(err)
	}
	if f := e.failures(t, u.ID); f != 0 {
		t.Fatalf("%d failures after the completed change", f)
	}

	e.clk.Advance(16 * time.Minute) // the reauth class
	c2 := e.startChange(t, a, byCode(e.nextCode(t, c.Secret)))
	for range 5 {
		if _, _, err := e.svc.ConfirmTOTPChange(ctx, a, e.wrongCode(t, c2.Secret), pwProof); err == nil {
			t.Fatal("a wrong code completed the change")
		}
	}
	sealed, _ := e.secretOf(t, u.ID)
	_, _, err = e.svc.ConfirmTOTPChange(ctx, a, totpCode(t, c2.Secret, e.clk.Now()), pwProof)
	problemtest.WantErr(t, err, problem.ErrRateLimited)
	e.wantUnchanged(t, "on the locked account", u.ID, sealed, 10)
}

// TestTOTPChange_WithoutTOTP: there is nothing to change from; enrollTotp is
// the way to a first authenticator.
func TestTOTPChange_WithoutTOTP(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.activeUser(t, "ada@example.com")
	_, a := e.login(t, "ada@example.com", identity.ClientWeb)
	_, err := e.svc.StartTOTPChange(t.Context(), a, pwProof)
	problemtest.WantErr(t, err, identity.ErrMFANotEnabled)
	wantStatus(t, err, http.StatusConflict)
	_, _, err = e.svc.ConfirmTOTPChange(t.Context(), a, "123456", pwProof)
	problemtest.WantErr(t, err, identity.ErrMFANotEnabled)
	_, err = e.svc.StartTOTPChange(t.Context(), authz.Anonymous(), pwProof)
	problemtest.WantErr(t, err, authz.ErrForbidden)
}

// TestTOTPChange_RecoveryCodeOnce: a recovery code starts one change. Of two
// requests at once with the same code one is refused like a wrong proof, not
// counted, and the other one's change is the open one.
func TestTOTPChange_RecoveryCodeOnce(t *testing.T) {
	t.Parallel()
	e := newReauthEnv(t)
	ctx := t.Context()
	u, a, _, codes := e.mfaUser(t, "ada@example.com")
	sealed, _ := e.secretOf(t, u.ID)
	e.clk.Advance(time.Minute)

	var won identity.TOTPChange
	e.lock.armAfter(1, func() { won = e.startChange(t, a, byRecovery(codes[0])) }) // the first lock accepts the proof, the second spends it
	n := len(e.audit.rows())
	c, err := e.svc.StartTOTPChange(ctx, a, byRecovery(codes[0]))
	problemtest.WantErr(t, err, identity.ErrReauthFailed)
	if c.Secret != "" || won.Secret == "" {
		t.Fatal("want one change of the two requests")
	}
	if rows := e.audit.rows()[n:]; len(rows) != 2 || rows[0].Outcome != audittest.Success || rows[1].Outcome != audittest.Denied {
		t.Fatalf("records %+v, want one success and one refusal", rows)
	}
	if f := e.failures(t, u.ID); f != 0 {
		t.Fatalf("%d failures: the code was not wrong", f)
	}
	e.wantUnchanged(t, "after both", u.ID, sealed, 9)
	// Used is used, here and at the sign-in.
	_, err = e.svc.StartTOTPChange(ctx, a, byRecovery(codes[0]))
	problemtest.WantErr(t, err, identity.ErrReauthFailed)
	problemtest.WantErr(t, e.signInWith(t, u.Email, identity.MFALogin{RecoveryCode: codes[0]}), identity.ErrMFALoginFailed)
	if _, _, err := e.svc.ConfirmTOTPChange(ctx, a, totpCode(t, won.Secret, e.clk.Now()), pwProof); err != nil {
		t.Fatalf("the change that was started: %v", err)
	}
}

// TestTOTPChange_LeftOpen: a change that is not completed ends by itself, and
// starting again ends it at once. The app in use and the unused recovery codes
// work on; a code spent on the start stays spent.
func TestTOTPChange_LeftOpen(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	u, a, secret, codes := e.mfaUser(t, "ada@example.com")
	sealed, _ := e.secretOf(t, u.ID)
	e.clk.Advance(time.Minute)

	first := e.startChange(t, a, byRecovery(codes[0]))
	second := e.startChange(t, a, byRecovery(codes[1]))
	_, _, err := e.svc.ConfirmTOTPChange(ctx, a, totpCode(t, first.Secret, e.clk.Now()), pwProof)
	problemtest.WantErr(t, err, identity.ErrInvalidMFACode)
	e.wantUnchanged(t, "after the first one's code", u.ID, sealed, 8)

	e.clk.Advance(identity.TOTPChangeTTL)
	_, _, err = e.svc.ConfirmTOTPChange(ctx, a, totpCode(t, second.Secret, e.clk.Now()), pwProof)
	problemtest.WantErr(t, err, identity.ErrMFANotEnrolled)
	wantStatus(t, err, http.StatusConflict)
	e.wantUnchanged(t, "after the time was up", u.ID, sealed, 8)
	if n := e.chal.Len(); n != 0 {
		t.Fatalf("%d entries left in the store", n)
	}
	if err := renewErr(e.svc.VerifyMFA(ctx, a, e.nextCode(t, secret))); err != nil {
		t.Fatalf("the app in use: %v", err)
	}

	third := e.startChange(t, a, byCode(e.nextCode(t, secret)))
	e.clk.Advance(identity.TOTPChangeTTL - time.Second)
	if _, _, err := e.svc.ConfirmTOTPChange(ctx, a, totpCode(t, third.Secret, e.clk.Now()), pwProof); err != nil {
		t.Fatalf("in the last second: %v", err)
	}
}

// TestTOTPChange_WhatCompletesIt: the change belongs to the session that
// started it and to the authenticator it was to replace; the password is asked
// again and a wrong first code counts like every wrong code and leaves the
// change open.
func TestTOTPChange_WhatCompletesIt(t *testing.T) {
	t.Parallel()
	const email = "ada@example.com"
	type fixture struct {
		e      *reauthEnv
		u      identity.User
		a      authz.Actor
		secret string
		codes  identity.RecoveryCodes
		change identity.TOTPChange
	}
	setup := func(t *testing.T) *fixture {
		t.Helper()
		x := &fixture{e: newReauthEnv(t)}
		x.u, x.a, x.secret, x.codes = x.e.mfaUser(t, email)
		x.change = x.e.startChange(t, x.a, byCode(x.e.nextCode(t, x.secret)))
		return x
	}
	confirm := func(t *testing.T, x *fixture, a authz.Actor, p identity.ReauthProof) error {
		t.Helper()
		_, r, err := x.e.svc.ConfirmTOTPChange(t.Context(), a, totpCode(t, x.change.Secret, x.e.clk.Now()), p)
		return renewErr(r, err)
	}

	t.Run("not another session", func(t *testing.T) {
		t.Parallel()
		x := setup(t)
		_, b := x.e.loginMFA(t, email, x.codes[0])
		problemtest.WantErr(t, confirm(t, x, b, pwProof), identity.ErrMFANotEnrolled)
		if err := confirm(t, x, x.a, pwProof); err != nil {
			t.Fatalf("its own session: %v", err)
		}
	})
	t.Run("the password again", func(t *testing.T) {
		t.Parallel()
		x := setup(t)
		sealed, _ := x.e.secretOf(t, x.u.ID)
		problemtest.WantErr(t, confirm(t, x, x.a, identity.ReauthProof{}), identity.ErrReauthRequired)
		problemtest.WantErr(t, confirm(t, x, x.a, identity.ReauthProof{TOTPCode: x.e.nextCode(t, x.secret)}), identity.ErrReauthRequired)
		problemtest.WantErr(t, confirm(t, x, x.a, identity.ReauthProof{Password: "Yanlis-Parola-Deneme-1"}), identity.ErrReauthFailed)
		x.e.wantUnchanged(t, "without the password", x.u.ID, sealed, 10)
		if err := confirm(t, x, x.a, pwProof); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("the first code of the new app", func(t *testing.T) {
		t.Parallel()
		x := setup(t)
		sealed, _ := x.e.secretOf(t, x.u.ID)
		denied := audittest.Row{Action: string(authz.IdentityMfaChangeConfirm), ActorUserID: &x.u.ID, ResourceType: "user", ResourceID: &x.u.ID}
		for i, code := range []string{x.e.wrongCode(t, x.change.Secret), "not a code", x.e.nextCode(t, x.secret)} { // the last one is the old app's
			n := len(x.e.audit.rows())
			_, _, err := x.e.svc.ConfirmTOTPChange(t.Context(), x.a, code, pwProof)
			problemtest.WantErr(t, err, identity.ErrInvalidMFACode)
			wantStatus(t, err, http.StatusUnprocessableEntity)
			wantCodeDenied(t, x.e.audit.rows()[n:], denied, x.e.failures(t, x.u.ID))
			if x.e.failures(t, x.u.ID) == 0 {
				t.Fatalf("wrong code %d was not counted", i+1)
			}
		}
		x.e.wantUnchanged(t, "after wrong codes", x.u.ID, sealed, 10)
		if err := confirm(t, x, x.a, pwProof); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("once", func(t *testing.T) {
		t.Parallel()
		x := setup(t)
		if err := confirm(t, x, x.a, pwProof); err != nil {
			t.Fatal(err)
		}
		sealed, _ := x.e.secretOf(t, x.u.ID)
		x.e.clk.Advance(30 * time.Second)
		problemtest.WantErr(t, confirm(t, x, x.a, pwProof), identity.ErrMFANotEnrolled)
		x.e.wantUnchanged(t, "after the second confirmation", x.u.ID, sealed, 10)
	})
	t.Run("not after TOTP went off and on again", func(t *testing.T) {
		t.Parallel()
		x := setup(t)
		if _, err := x.e.svc.DisableTOTP(t.Context(), x.a, identity.ReauthProof{TOTPCode: x.e.nextCode(t, x.secret)}); err != nil {
			t.Fatal(err)
		}
		problemtest.WantErr(t, confirm(t, x, x.a, pwProof), identity.ErrMFANotEnabled)
		x.e.enableMFA(t, x.a)
		sealed, _ := x.e.secretOf(t, x.u.ID)
		problemtest.WantErr(t, confirm(t, x, x.a, pwProof), identity.ErrMFANotEnrolled)
		x.e.wantUnchanged(t, "after the new enrollment", x.u.ID, sealed, 10)
	})
	t.Run("not after an administrator's reset", func(t *testing.T) {
		t.Parallel()
		x := setup(t)
		admin := (&staffEnv{env: x.e.env}).admin(t, "admin-a@koro.test")
		if _, err := x.e.svc.ResetUserMFA(t.Context(), admin, x.u.ID, "lost phone, id checked", pwProof); err != nil {
			t.Fatal(err)
		}
		problemtest.WantErr(t, confirm(t, x, x.a, pwProof), identity.ErrMFANotEnabled)
		_, b := x.e.login(t, email, identity.ClientWeb)
		x.e.enableMFA(t, b)
		sealed, _ := x.e.secretOf(t, x.u.ID)
		for _, a := range []authz.Actor{x.a, b} {
			problemtest.WantErr(t, confirm(t, x, a, pwProof), identity.ErrMFANotEnrolled)
		}
		x.e.wantUnchanged(t, "after the new enrollment", x.u.ID, sealed, 10)
	})
}

// TestTOTPChange_CompletedMeanwhile: what another request commits while a
// confirmation is under way decides: the change is completed once, one that
// was started again is not completed, and an account whose password changed,
// that was suspended, reset or signed out keeps what that request left.
// (Every change of the account itself: TestReauthDenied_EveryIdentityROperation.)
func TestTOTPChange_CompletedMeanwhile(t *testing.T) {
	t.Parallel()
	const email = "ada@example.com"
	for _, tc := range []struct {
		name string
		want error
		// other runs between the proof and the write; codes is what is left of
		// the account's recovery codes after both.
		other func(t *testing.T, e *reauthEnv, a, admin authz.Actor, c identity.TOTPChange, codes identity.RecoveryCodes)
		codes int
	}{
		{"the same change completed", identity.ErrMFANotEnrolled, func(t *testing.T, e *reauthEnv, a, _ authz.Actor, c identity.TOTPChange, _ identity.RecoveryCodes) {
			if _, _, err := e.svc.ConfirmTOTPChange(t.Context(), a, totpCode(t, c.Secret, e.clk.Now()), pwProof); err != nil {
				t.Error(err)
			}
		}, 10},
		{"started again", identity.ErrMFANotEnrolled, func(t *testing.T, e *reauthEnv, a, _ authz.Actor, _ identity.TOTPChange, codes identity.RecoveryCodes) {
			e.startChange(t, a, byRecovery(codes[0]))
		}, 9},
		{"password reset", identity.ErrReauthFailed, func(t *testing.T, e *reauthEnv, _, _ authz.Actor, _ identity.TOTPChange, _ identity.RecoveryCodes) {
			if err := e.svc.RequestPasswordReset(t.Context(), authz.Anonymous(), email); err != nil {
				t.Error(err)
			}
			if err := e.svc.ConfirmPasswordReset(t.Context(), authz.Anonymous(), e.lastToken(t, "identity.password_reset"), otherPassword); err != nil {
				t.Error(err)
			}
		}, 10},
		{"suspended", identity.ErrReauthFailed, func(t *testing.T, e *reauthEnv, a, admin authz.Actor, _ identity.TOTPChange, _ identity.RecoveryCodes) {
			if _, err := e.svc.SuspendUser(t.Context(), admin, a.UserID, "reported account"); err != nil {
				t.Error(err)
			}
		}, 10},
		{"reset by an administrator", identity.ErrReauthFailed, func(t *testing.T, e *reauthEnv, a, admin authz.Actor, _ identity.TOTPChange, _ identity.RecoveryCodes) {
			if _, err := e.svc.ResetUserMFA(t.Context(), admin, a.UserID, "lost phone, id checked", pwProof); err != nil {
				t.Error(err)
			}
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newReauthEnv(t)
			u, a, secret, codes := e.mfaUser(t, email)
			admin := (&staffEnv{env: e.env}).admin(t, "admin-a@koro.test")
			c := e.startChange(t, a, byCode(e.nextCode(t, secret)))
			type state struct {
				TOTP  identity.TOTP
				MFA   bool
				Left  int
				Live  int
				Tasks int
			}
			read := func() (s state) {
				ctx := t.Context()
				s.TOTP, _, _ = e.store.TOTP(ctx, u.ID)
				cur, _ := e.store.User(ctx, u.ID)
				s.MFA, s.Live, s.Tasks = cur.MFAEnabled, e.liveSessions(t, u.ID), len(e.q.Tasks())
				s.Left, _ = e.store.RecoveryCodesLeft(ctx, u.ID)
				return s
			}
			after, ran := state{}, false
			e.lock.arm(func() {
				ran = true
				tc.other(t, e, a, admin, c, codes)
				after = read()
			})
			got, renewed, err := e.svc.ConfirmTOTPChange(t.Context(), a, totpCode(t, c.Secret, e.clk.Now()), pwProof)
			if !ran {
				t.Fatalf("the account was not locked: %v", err)
			}
			problemtest.WantErr(t, err, tc.want)
			if got != nil || renewed != (identity.SessionRenewal{}) {
				t.Fatal("a refused confirmation answered codes or a token")
			}
			now := read()
			if !bytes.Equal(now.TOTP.SecretEnc, after.TOTP.SecretEnc) || now.MFA != after.MFA || now.Left != after.Left || now.Live != after.Live || now.Tasks != after.Tasks {
				t.Fatal("the refused confirmation changed what the other request left")
			}
			if after.Left != tc.codes {
				t.Fatalf("%d recovery codes, want %d", after.Left, tc.codes)
			}
		})
	}
}

// TestTOTPChange_EndsProofsOfTheOldApp: a proof given with a code of the old
// app is over when the change commits before the operation it was for writes:
// identity's own and, through the port, another module's.
func TestTOTPChange_EndsProofsOfTheOldApp(t *testing.T) {
	t.Parallel()
	for name, op := range map[string]func(e *reauthEnv, a authz.Actor, p identity.ReauthProof) error{
		"requestEmailChange": func(e *reauthEnv, a authz.Actor, p identity.ReauthProof) error {
			return e.svc.RequestEmailChange(context.Background(), a, "new@example.com", p, "")
		},
		"another start": func(e *reauthEnv, a authz.Actor, p identity.ReauthProof) error {
			_, err := e.svc.StartTOTPChange(context.Background(), a, p)
			return err
		},
		"another module": func(e *reauthEnv, a authz.Actor, p identity.ReauthProof) error {
			proven, err := e.svc.Verify(context.Background(), a.UserID, p)
			if err != nil {
				return err
			}
			ev := audit.Event{Action: string(authz.PaymentsRefundApprove), ResourceType: authz.TypeRefund}.By(a)
			return proven.DeniedAs(e.audit, nil, ev).WithTx(context.Background(), nopTx{}, func(context.Context) error {
				return errors.New("the operation wrote")
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newReauthEnv(t)
			u, a, secret, codes := e.mfaUser(t, "ada@example.com")
			_, b := e.loginMFA(t, u.Email, codes[0])
			c := e.startChange(t, a, byCode(e.nextCode(t, secret)))
			e.clk.Advance(30 * time.Second)
			e.lock.armAfter(1, func() { // the first lock accepts the proof, the second writes
				if _, _, err := e.svc.ConfirmTOTPChange(t.Context(), a, totpCode(t, c.Secret, e.clk.Now()), pwProof); err != nil {
					t.Error(err)
				}
			})
			problemtest.WantErr(t, op(e, b, byCode(totpCode(t, secret, e.clk.Now()))), identity.ErrReauthFailed)
			if f := e.failures(t, u.ID); f != 0 {
				t.Fatalf("%d failures: the code was not wrong", f)
			}
		})
	}
}

// nopTx runs a transaction's function alone.
type nopTx struct{}

func (nopTx) WithTx(ctx context.Context, fn func(ctx context.Context) error) error { return fn(ctx) }

// TestTOTPChange_EndsSignInsUnderWay: a sign-in that passed its password step
// before the change does not go on after it, with whatever factor; one that
// starts after it does. A challenge without the mark (of the release before
// BE-311) goes on with a factor the account has now.
func TestTOTPChange_EndsSignInsUnderWay(t *testing.T) {
	t.Parallel()
	const email = "ada@example.com"
	e, f := smsEnv(t)
	ctx, anon := t.Context(), authz.Anonymous()
	u := e.smsMFAUser(t, f, email, testPhone)
	_, a := e.login2(t, f, email)
	secret, _ := e.enableMFA(t, a, e.changeCode(t, f, a, testPhone))
	c := e.startChange(t, a, byCode(e.nextCode(t, secret)))
	var open []string
	for range 4 {
		open = append(open, e.passwordStep(t, email, identity.ClientWeb).ID)
	}
	const unmarked = "019e0000-0000-7000-8000-000000000311"
	if err := identity.SeedChallenge(ctx, e.chal, unmarked, u, identity.ClientWeb, e.clk.Now().Add(identity.ChallengeTTL), e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	fresh, _, err := e.svc.ConfirmTOTPChange(ctx, a, totpCode(t, c.Secret, e.clk.Now()), pwProof)
	if err != nil {
		t.Fatal(err)
	}
	live := e.liveSessions(t, u.ID)
	for i, in := range []identity.MFALogin{{TOTPCode: e.nextCode(t, secret)}, {TOTPCode: totpCode(t, c.Secret, e.clk.Now())}, {RecoveryCode: fresh[0]}} {
		in.ChallengeID = open[i]
		_, err := e.svc.CompleteMFALogin(ctx, anon, in)
		problemtest.WantErr(t, err, identity.ErrMFALoginFailed)
	}
	_, err = e.svc.SendMFALoginSMS(ctx, anon, open[3])
	problemtest.WantErr(t, err, identity.ErrMFALoginFailed)
	if n, left := e.liveSessions(t, u.ID), 0; n != live {
		t.Fatalf("%d live sessions, want %d (%d)", n, live, left)
	}
	if left, _ := e.store.RecoveryCodesLeft(ctx, u.ID); left != 10 {
		t.Fatalf("%d recovery codes: an ended sign-in used one", left)
	}
	if cur, _ := e.store.User(ctx, u.ID); cur.FailedLogins != 0 {
		t.Fatalf("%d failures: no code was judged", cur.FailedLogins)
	}
	if _, err := e.svc.CompleteMFALogin(ctx, anon, identity.MFALogin{ChallengeID: unmarked, TOTPCode: totpCode(t, c.Secret, e.clk.Now())}); err != nil {
		t.Fatalf("a challenge without the mark: %v", err)
	}
	if err := e.signInWith(t, email, identity.MFALogin{TOTPCode: e.nextCode(t, c.Secret)}); err != nil {
		t.Fatalf("a new sign-in: %v", err)
	}
}

// TestTOTPChange_RequiredRole: a role that requires MFA changes the app like
// everyone else, and still cannot turn TOTP off, before, during or after.
func TestTOTPChange_RequiredRole(t *testing.T) {
	t.Parallel()
	steady := &steadyStore{t: t}
	e := newEnv(t, func(d *identity.Deps) { steady.Store, d.Store = d.Store, steady })
	ctx := t.Context()
	u, a, secret, codes := e.mfaUser(t, "staff@example.com")
	e.members[u.ID] = []authz.Membership{{OrgID: uuid.NewV7(), OrgKind: authz.OrgCompany, Role: authz.MemberCompanyAdmin}}
	a.PlatformRoles = []authz.PlatformRole{authz.PlatformSupport}
	steady.on = true
	cannotTurnOff := func(secret string) {
		t.Helper()
		_, err := e.svc.DisableTOTP(ctx, a, identity.ReauthProof{TOTPCode: e.nextCode(t, secret)})
		problemtest.WantErr(t, err, identity.ErrMFARequiredByRole)
	}
	cannotTurnOff(secret)
	c := e.startChange(t, a, byRecovery(codes[0]))
	cannotTurnOff(secret)
	if _, _, err := e.svc.ConfirmTOTPChange(ctx, a, totpCode(t, c.Secret, e.clk.Now()), pwProof); err != nil {
		t.Fatal(err)
	}
	cannotTurnOff(c.Secret)
}

// failingChallenges is a store that is down for writes.
type failingChallenges struct{ identity.ChallengeStore }

func (failingChallenges) Put(context.Context, string, []byte, time.Duration) error {
	return errors.New("store down")
}

// TestTOTPChange_StoreDown: without its store no change starts, and nobody
// gets a secret that could never be confirmed. (The recovery code stays
// unused: TestTOTPChange_Postgres.)
func TestTOTPChange_StoreDown(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(d *identity.Deps) { d.Challenges = failingChallenges{d.Challenges} })
	_, a, secret, _ := e.mfaUser(t, "ada@example.com")
	c, err := e.svc.StartTOTPChange(t.Context(), a, byCode(e.nextCode(t, secret)))
	if err == nil || c.Secret != "" {
		t.Fatalf("StartTOTPChange with the store down = %v", err)
	}
	none := newEnv(t, func(d *identity.Deps) { d.Challenges = nil })
	_, err = none.svc.StartTOTPChange(t.Context(), a, pwProof)
	problemtest.WantErr(t, err, identity.ErrMFAUnavailable)
	_, _, err = none.svc.ConfirmTOTPChange(t.Context(), a, "123456", pwProof)
	problemtest.WantErr(t, err, identity.ErrMFAUnavailable)
}

// TestAdminUser_SMSStep: the account summary for staff says whether the SMS
// second step is on, and never shows the number.
func TestAdminUser_SMSStep(t *testing.T) {
	t.Parallel()
	e, f := smsEnv(t)
	s := &staffEnv{env: e}
	admin := s.admin(t, "admin-a@koro.test")
	on := e.smsMFAUser(t, f, "on@example.com", testPhone)
	off := e.activeUser(t, "off@example.com")
	_, a := e.login(t, off.Email, identity.ClientWeb)
	e.verifiedPhone(t, f, a, testPhone2)
	view := func(id uuid.UUID) identity.AdminUser {
		t.Helper()
		v, err := e.svc.AdminUser(t.Context(), admin, id)
		if err != nil {
			t.Fatal(err)
		}
		hasNoSecret(t, "the account summary", fmt.Sprintf("%+v", v), testPhone, testPhone2)
		return v
	}
	if v := view(on.ID); !v.SMSMFAEnabled || v.User.MFAEnabled {
		t.Fatalf("SMS step on: sms %v, totp %v", v.SMSMFAEnabled, v.User.MFAEnabled)
	}
	if view(off.ID).SMSMFAEnabled {
		t.Fatal("a verified number alone is no second step")
	}
	if _, err := e.svc.ResetUserMFA(t.Context(), admin, on.ID, "lost phone, id checked", pwProof); err != nil {
		t.Fatal(err)
	}
	if view(on.ID).SMSMFAEnabled {
		t.Fatal("the reset left the SMS step on")
	}
}
