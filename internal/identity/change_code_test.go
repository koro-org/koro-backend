package identity_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/problem"
	"koro/internal/platform/problem/problemtest"
	"koro/internal/platform/sms/smsfake"
)

// BE-318: while the SMS second step is on, a new password and a new e-mail
// address take a code of the current number, like every change of the second
// step (second_step_setup_test.go, sms_reset_test.go).

// codeChange is one of the two operations.
type codeChange struct {
	name string
	act  authz.Action
	do   func(ctx context.Context, e *env, a authz.Actor, p identity.ReauthProof, phoneCode string) error
	// elsewise is do with a new value that is refused with refusal.
	elsewise func(ctx context.Context, e *env, a authz.Actor, p identity.ReauthProof, phoneCode string) error
	refusal  error
	// after is the password once do succeeded.
	after string
}

func codeChanges(email string) []codeChange {
	password := func(pw string) func(context.Context, *env, authz.Actor, identity.ReauthProof, string) error {
		return func(ctx context.Context, e *env, a authz.Actor, p identity.ReauthProof, phoneCode string) error {
			return renewErr(e.svc.ChangePassword(ctx, a, identity.PasswordChange{CurrentPassword: p.Password, TOTPCode: p.TOTPCode, NewPassword: pw, PhoneCode: phoneCode}))
		}
	}
	address := func(to string) func(context.Context, *env, authz.Actor, identity.ReauthProof, string) error {
		return func(ctx context.Context, e *env, a authz.Actor, p identity.ReauthProof, phoneCode string) error {
			return e.svc.RequestEmailChange(ctx, a, to, p, phoneCode)
		}
	}
	return []codeChange{
		{"password", authz.IdentityPasswordChange, password(otherPassword), password("short"), identity.ErrWeakPassword, otherPassword},
		{"e-mail address", authz.IdentityEmailChangeRequest, address("new." + email), address(email), identity.ErrInvalidEmail, goodPassword},
	}
}

// accountState is what the two operations write about an account.
type accountState struct {
	password string
	links    int // e-mail links asked for, by any account
	sessions int
}

func (e *env) accountState(t *testing.T, id uuid.UUID) accountState {
	t.Helper()
	u, err := e.store.User(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return accountState{u.PasswordHash, len(e.out.Events()), e.liveSessions(t, id)}
}

// openChangeCode reports whether userID has an unused code of its number.
func (e *env) openChangeCode(t *testing.T, userID uuid.UUID) bool {
	t.Helper()
	_, ok, err := e.store.OpenSMSCode(t.Context(), userID, identity.SMSPhoneChange)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// TestSecurityChange_TakesTheCodeOfTheCurrentNumber: without the code and with
// a wrong one nothing changes, and a wrong one counts towards the lockout and
// is recorded. A change refused for something else leaves the code to the next
// try, so one SMS is enough. The right code works once, in the session that
// asked for it, and clears the failures.
func TestSecurityChange_TakesTheCodeOfTheCurrentNumber(t *testing.T) {
	t.Parallel()
	const email = "ada@example.com"
	for _, tc := range codeChanges(email) {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, f := smsEnv(t)
			ctx := t.Context()
			u := e.smsMFAUser(t, f, email, testPhone)
			_, a := e.login2(t, f, email)
			elsewhere := a
			elsewhere.SessionID = e.foreignSession(t, u.ID, identity.ClientWeb)
			before := e.accountState(t, u.ID)
			refused := func(when string, err, want error, failures int) {
				t.Helper()
				problemtest.WantErr(t, err, want)
				if now := e.accountState(t, u.ID); now != before {
					t.Fatalf("%s: the change went on", when)
				}
				if n := e.failures(t, u.ID); n != failures {
					t.Fatalf("%s: %d failures, want %d", when, n, failures)
				}
			}
			last := func() audit.Event {
				t.Helper()
				rec := e.audit.of(string(tc.act))
				if len(rec) == 0 {
					t.Fatal("no record")
				}
				return rec[len(rec)-1]
			}

			refused("without a code", tc.do(ctx, e, a, pwProof, ""), identity.ErrPhoneCodeRequired, 0)
			sent := len(f.Sent())
			code := e.changeCode(t, f, a, testPhone)
			refused("with a wrong code", tc.do(ctx, e, a, pwProof, wrongCode(t, code)), identity.ErrInvalidSMSCode, 1)
			if r := last(); r.Outcome != audit.Denied || r.Reason != "invalid_sms_code" || r.Metadata["sms_purpose"] != "phone_change" || *r.ActorUserID != u.ID {
				t.Fatalf("the record of a wrong code: %+v", r)
			}
			refused("from another session", tc.do(ctx, e, elsewhere, pwProof, code), identity.ErrInvalidSMSCode, 2)
			refused("with a wrong password", tc.do(ctx, e, a, identity.ReauthProof{Password: wrongPassword}, code), identity.ErrReauthFailed, 3)
			refused("to a refused value", tc.elsewise(ctx, e, a, pwProof, code), tc.refusal, 3)
			if !e.openChangeCode(t, u.ID) {
				t.Fatal("a refused change used the code")
			}

			if err := tc.do(ctx, e, a, pwProof, code[:3]+" "+code[3:]); err != nil {
				t.Fatalf("with the code: %v", err)
			}
			if e.accountState(t, u.ID) == before {
				t.Fatal("nothing changed")
			}
			if n := e.failures(t, u.ID); n != 0 {
				t.Fatalf("the right code left %d failures", n)
			}
			if n := len(f.Sent()) - sent; n != 1 {
				t.Fatalf("the change took %d SMS, want one", n)
			}
			if r := last(); r.Outcome != audit.Success || r.Metadata["phone_change_code_id"] == nil {
				t.Fatalf("record %+v, want the code named", r)
			}
			if e.openChangeCode(t, u.ID) {
				t.Fatal("the code is still open")
			}
			problemtest.WantErr(t, tc.do(ctx, e, a, identity.ReauthProof{Password: tc.after}, code), identity.ErrInvalidSMSCode)
		})
	}
}

// TestSecurityChange_CodeSpentWithTheChange: the code is used in the
// transaction that writes the change (TestSecurityChangeCode_Postgres rolls
// one back).
func TestSecurityChange_CodeSpentWithTheChange(t *testing.T) {
	t.Parallel()
	const email = "ada@example.com"
	for _, tc := range codeChanges(email) {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, f, st := newTxEnv(t)
			e.smsMFAUser(t, f, email, testPhone)
			_, a := e.login2(t, f, email)
			code := e.changeCode(t, f, a, testPhone)
			st.txs = map[string]any{}
			if err := tc.do(t.Context(), e, a, pwProof, code); err != nil {
				t.Fatal(err)
			}
			if st.txs["SMS code"] == nil || st.txs["SMS code"] != st.txs["e-mail links"] {
				t.Fatalf("transactions %v, want one", st.txs)
			}
		})
	}
}

// TestSecurityChange_OnlyTheSMSStepAsksForACode: an account without a number,
// one whose SMS step is off and one with an authenticator app change both with
// their proof alone, as before; a code sent along is not looked at.
func TestSecurityChange_OnlyTheSMSStepAsksForACode(t *testing.T) {
	t.Parallel()
	const email = "ada@example.com"
	totp := func(t *testing.T, e *env, secret string) identity.ReauthProof {
		return identity.ReauthProof{Password: goodPassword, TOTPCode: e.nextCode(t, secret)}
	}
	accounts := map[string]func(t *testing.T, e *env, f *smsfake.Fake) (authz.Actor, identity.ReauthProof){
		"no number": func(t *testing.T, e *env, _ *smsfake.Fake) (authz.Actor, identity.ReauthProof) {
			e.activeUser(t, email)
			_, a := e.login(t, email, identity.ClientWeb)
			return a, pwProof
		},
		"SMS step off": func(t *testing.T, e *env, f *smsfake.Fake) (authz.Actor, identity.ReauthProof) {
			e.activeUser(t, email)
			_, a := e.login(t, email, identity.ClientWeb)
			e.verifiedPhone(t, f, a, testPhone)
			return a, pwProof
		},
		"TOTP": func(t *testing.T, e *env, _ *smsfake.Fake) (authz.Actor, identity.ReauthProof) {
			_, a, secret, _ := e.mfaUser(t, email)
			return a, totp(t, e, secret)
		},
		"TOTP next to the SMS step": func(t *testing.T, e *env, f *smsfake.Fake) (authz.Actor, identity.ReauthProof) {
			e.smsMFAUser(t, f, email, testPhone)
			_, a := e.login2(t, f, email)
			secret, _ := e.enableMFA(t, a, e.changeCode(t, f, a, testPhone))
			return a, totp(t, e, secret)
		},
	}
	for _, tc := range codeChanges(email) {
		for name, account := range accounts {
			for sent, phoneCode := range map[string]string{"no code": "", "a code": "000000"} {
				t.Run(tc.name+"/"+name+"/"+sent, func(t *testing.T) {
					t.Parallel()
					e, f := smsEnv(t)
					a, proof := account(t, e, f)
					if err := tc.do(t.Context(), e, a, proof, phoneCode); err != nil {
						t.Fatal(err)
					}
					if n := e.failures(t, a.UserID); n != 0 {
						t.Fatalf("%d failures", n)
					}
					rec := e.audit.of(string(tc.act))
					if r := rec[len(rec)-1]; r.Outcome != audit.Success || r.Metadata["phone_change_code_id"] != nil {
						t.Fatalf("record %+v", r)
					}
				})
			}
		}
	}
}

// TestSecurityChange_CodeUnderTheLock: what the code was accepted for is
// decided again under the account's lock. A code that went meanwhile (another
// request used it, the number changed) changes nothing; with the SMS step off
// by then the code still serves the change it was given for. The step that went
// on meanwhile: TestSecondStep_StepTurnedOnMeanwhile.
func TestSecurityChange_CodeUnderTheLock(t *testing.T) {
	t.Parallel()
	const email = "ada@example.com"
	for _, tc := range codeChanges(email) {
		setup := func(t *testing.T) (*reauthEnv, identity.User, authz.Actor, string) {
			t.Helper()
			e := newReauthEnv(t)
			u := e.smsMFAUser(t, e.sms, email, testPhone)
			_, a := e.login2(t, e.sms, email)
			return e, u, a, e.changeCode(t, e.sms, a, testPhone)
		}
		t.Run(tc.name+"/the code went", func(t *testing.T) {
			t.Parallel()
			e, u, a, code := setup(t)
			before := e.accountState(t, u.ID)
			e.lock.arm(func() {
				if err := e.store.CloseOpenSMSCodes(t.Context(), u.ID, identity.SMSPhoneChange, e.clk.Now()); err != nil {
					t.Error(err)
				}
			})
			problemtest.WantErr(t, tc.do(t.Context(), e.env, a, pwProof, code), identity.ErrInvalidSMSCode)
			if e.accountState(t, u.ID) != before {
				t.Fatal("the change went on")
			}
		})
		t.Run(tc.name+"/the step went off", func(t *testing.T) {
			t.Parallel()
			e, u, a, code := setup(t)
			e.lock.arm(func() {
				if ok, err := e.store.SetSMSMFA(t.Context(), u.ID, nil); !ok || err != nil {
					t.Errorf("SetSMSMFA = %v, %v", ok, err)
				}
			})
			if err := tc.do(t.Context(), e.env, a, pwProof, code); err != nil {
				t.Fatal(err)
			}
			if e.openChangeCode(t, u.ID) {
				t.Fatal("the code is still open")
			}
		})
	}
}

// TestSecurityChange_PasswordAloneIsNotEnough: a session and the password
// change neither the password nor the address of an account with the SMS step
// on: not without a code, not with the one its holder asked for in another
// session, and guesses end at the lock. The holder goes on with the same
// password, address and number and was told of no change.
func TestSecurityChange_PasswordAloneIsNotEnough(t *testing.T) {
	t.Parallel()
	const email = "ada@example.com"
	e, f := smsEnv(t)
	ctx := t.Context()
	u := e.smsMFAUser(t, f, email, testPhone)
	_, holder := e.login2(t, f, email)
	other := holder
	other.SessionID = e.foreignSession(t, u.ID, identity.ClientWeb)
	code := e.changeCode(t, f, holder, testPhone)
	e.runNotices(t)
	before := e.accountState(t, u.ID)

	changes := codeChanges(email)
	for _, tc := range changes {
		problemtest.WantErr(t, tc.do(ctx, e, other, pwProof, ""), identity.ErrPhoneCodeRequired)
		problemtest.WantErr(t, tc.do(ctx, e, other, pwProof, code), identity.ErrInvalidSMSCode)
	}
	problemtest.WantErr(t, e.svc.EnableSMSReset(ctx, other, pwProof), identity.ErrSMSResetNotAllowed)
	for i := e.failures(t, u.ID); i < 5; i++ {
		problemtest.WantErr(t, changes[i%2].do(ctx, e, other, pwProof, "000000"), identity.ErrInvalidSMSCode)
	}
	for _, tc := range changes {
		problemtest.WantErr(t, tc.do(ctx, e, other, pwProof, code), problem.ErrRateLimited)
	}

	if e.accountState(t, u.ID) != before {
		t.Fatal("something changed")
	}
	for _, kind := range []string{identity.NoticePasswordChanged, identity.NoticeEmailChangeRequested} {
		if n := e.noticesOf(t, kind); n != 0 {
			t.Fatalf("%d %s notices", n, kind)
		}
	}
	e.clk.Advance(2 * time.Hour) // past the lock and the limits of the SMS
	e.login2(t, f, email)
	if p, _, _ := e.store.Phone(ctx, u.ID); p.SMSMFAEnabledAt == nil || p.Number != testPhone {
		t.Fatalf("the SMS step changed: %+v", p)
	}
}

// TestRequestEmailChange_CodeSaysNothingAboutTheAddress: with the SMS step on
// too, the caller sees the same whether or not another account has the
// address: a missing and a wrong code are refused at once, before the address
// is looked up, and the right one is used, answered and told after the same
// time. Only a free address gets a link.
func TestRequestEmailChange_CodeSaysNothingAboutTheAddress(t *testing.T) {
	t.Parallel()
	sharedHasher() // outside the bubble: the shared hasher's semaphore must not belong to it
	synctest.Test(t, func(t *testing.T) {
		const email = "ada@example.com"
		e, f := smsEnv(t, func(d *identity.Deps) { d.Pace = nil }) // nil → the production timer
		e.activeUser(t, "bora@example.com")
		u := e.smsMFAUser(t, f, email, testPhone)
		_, a := e.login2(t, f, email)
		for _, c := range []struct {
			target string
			links  int
		}{{"nobody@example.com", 1}, {"bora@example.com", 0}} {
			ask := func(code string) func(context.Context) error {
				return func(ctx context.Context) error { return e.svc.RequestEmailChange(ctx, a, c.target, pwProof, code) }
			}
			code := e.changeCode(t, f, a, testPhone)
			for name, refused := range map[string]struct {
				code   string
				want   error
				audits int
			}{"no code": {"", identity.ErrPhoneCodeRequired, 0}, "a wrong code": {wrongCode(t, code), identity.ErrInvalidSMSCode, 1}} {
				before, start := e.answerTrace(f), time.Now()
				problemtest.WantErr(t, ask(refused.code)(t.Context()), refused.want)
				if took, left := time.Since(start), e.answerTrace(f).minus(before); took != 0 || left != (answerTrace{audits: refused.audits}) {
					t.Errorf("%s, %s: answered after %v, left %+v", c.target, name, took, left)
				}
			}
			if n := e.failures(t, u.ID); n != 1 {
				t.Errorf("%s: %d failures after a wrong code", c.target, n)
			}
			left, took, err := heldAnswer(t, e, f, 0, ask(code))
			if err != nil || took != identity.AnswerFloor || left != (answerTrace{events: c.links, tasks: 1, audits: 1}) {
				t.Errorf("%s = %v after %v, left %+v", c.target, err, took, left)
			}
			if e.openChangeCode(t, u.ID) || e.failures(t, u.ID) != 0 {
				t.Errorf("%s: the code was not used", c.target)
			}
		}
	})
}
