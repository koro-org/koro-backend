package identity_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/notify"
	"koro/internal/platform/httpx"
	"koro/internal/platform/problem"
	"koro/internal/platform/problem/problemtest"
	"koro/internal/platform/sms/smsfake"
	"koro/internal/platform/token"
)

// BE-314: what a change of the second step asks for, which request may renew
// a session, and what clears the lockout counter.

// txStore remembers the transaction in which codes were spent, e-mail links
// closed, the authenticator was confirmed and the session got its new token,
// and can fail the insert of a session.
type txStore struct {
	*spyStore
	mu        sync.Mutex
	txs       map[string]any
	noSession error
}

func newTxEnv(t *testing.T) (*env, *smsfake.Fake, *txStore) {
	t.Helper()
	st := &txStore{txs: map[string]any{}}
	e, f := smsEnv(t, func(d *identity.Deps) { st.spyStore = d.Store.(*spyStore); d.Store = st })
	return e, f, st
}

func (s *txStore) saw(ctx context.Context, what string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.txs[what] = ctx.Value(txKey{})
}

func (s *txStore) ConsumeSMSCode(ctx context.Context, id uuid.UUID, at time.Time) (bool, error) {
	s.saw(ctx, "SMS code")
	return s.spyStore.ConsumeSMSCode(ctx, id, at)
}

func (s *txStore) UseRecoveryCode(ctx context.Context, userID uuid.UUID, hash []byte, at time.Time) (bool, error) {
	s.saw(ctx, "recovery code")
	return s.spyStore.UseRecoveryCode(ctx, userID, hash, at)
}

func (s *txStore) ConfirmTOTP(ctx context.Context, userID uuid.UUID, secretEnc []byte, step int64, at time.Time) (bool, error) {
	s.saw(ctx, "TOTP")
	return s.spyStore.ConfirmTOTP(ctx, userID, secretEnc, step, at)
}

func (s *txStore) CloseOpenTokens(ctx context.Context, userID uuid.UUID, purpose identity.TokenPurpose, at time.Time) error {
	s.saw(ctx, "e-mail links")
	return s.spyStore.CloseOpenTokens(ctx, userID, purpose, at)
}

func (s *txStore) RotateSessionToken(ctx context.Context, userID, id uuid.UUID, old, hash []byte) (bool, error) {
	s.saw(ctx, "session renewed")
	return s.spyStore.RotateSessionToken(ctx, userID, id, old, hash)
}

func (s *txStore) MarkSessionMFA(ctx context.Context, userID, id uuid.UUID, at time.Time) (bool, error) {
	s.saw(ctx, "session raised")
	return s.spyStore.MarkSessionMFA(ctx, userID, id, at)
}

func (s *txStore) LockUser(ctx context.Context, id uuid.UUID) (identity.User, error) {
	s.saw(ctx, "account locked")
	return s.spyStore.LockUser(ctx, id)
}

func (s *txStore) InsertSession(ctx context.Context, x identity.Session) error {
	s.saw(ctx, "session")
	if s.noSession != nil {
		return s.noSession
	}
	return s.spyStore.InsertSession(ctx, x)
}

// noticesOf returns how many security notices of kind left since the last
// call, by e-mail.
func (e *env) noticesOf(t *testing.T, kind string) int {
	t.Helper()
	count := func() (n int) {
		for _, m := range e.mail.sent() {
			if m.Channel == notify.ChannelEmail && m.Data["kind"] == kind {
				n++
			}
		}
		return n
	}
	before := count()
	e.runNotices(t)
	return count() - before
}

// TestConfirmTOTP_TakesTheCodeOfTheCurrentNumber: while the SMS step is on, an
// authenticator app is set up with a code of the current number, like every
// other change of the second step. One SMS covers the setup: enrollTotp asks
// for none, and a confirmation refused for something else leaves the code to
// the next try. The step itself stays as it is.
func TestConfirmTOTP_TakesTheCodeOfTheCurrentNumber(t *testing.T) {
	t.Parallel()
	e, f := smsEnv(t)
	ctx := t.Context()
	const email = "setup@example.com"
	u := e.smsMFAUser(t, f, email, testPhone)
	_, a := e.login2(t, f, email)
	other := e.foreignSession(t, u.ID, identity.ClientWeb)
	enr, err := e.svc.EnrollTOTP(ctx, a, pwProof)
	if err != nil {
		t.Fatalf("EnrollTOTP: %v", err)
	}
	confirm := func(totp, phoneCode string) error {
		_, r, err := e.svc.ConfirmTOTP(ctx, a, totp, pwProof, phoneCode)
		return renewErr(r, err)
	}
	unchanged := func(when string) {
		t.Helper()
		cur, _ := e.store.User(ctx, u.ID)
		sec, _, _ := e.store.TOTP(ctx, u.ID)
		if left, _ := e.store.RecoveryCodesLeft(ctx, u.ID); cur.MFAEnabled || sec.ConfirmedAt != nil || left != 0 {
			t.Fatalf("%s: MFA %v, confirmed %v, %d recovery codes", when, cur.MFAEnabled, sec.ConfirmedAt, left)
		}
		if s, err := e.store.Session(ctx, other); err != nil || s.RevokedAt != nil {
			t.Fatalf("%s: another session ended (%v)", when, err)
		}
	}
	right := totpCode(t, enr.Secret, e.clk.Now())
	problemtest.WantErr(t, confirm(right, ""), identity.ErrPhoneCodeRequired)
	unchanged("without the code")
	if n := e.failures(t, u.ID); n != 0 {
		t.Fatalf("a missing code counted as %d failures", n)
	}

	sent := len(f.Sent())
	code := e.changeCode(t, f, a, testPhone)
	problemtest.WantErr(t, confirm(right, wrongCode(t, code)), identity.ErrInvalidSMSCode)
	unchanged("with a wrong code")
	rec := e.audit.of(string(authz.IdentityMfaConfirm))
	if last := rec[len(rec)-1]; last.Outcome != audit.Denied || last.Reason != "invalid_sms_code" || last.Metadata["sms_purpose"] != "phone_change" ||
		*last.ActorUserID != u.ID || e.failures(t, u.ID) != 1 {
		t.Fatalf("a wrong code: record %+v, %d failures", last, e.failures(t, u.ID))
	}
	problemtest.WantErr(t, confirm(wrongCode(t, right), code), identity.ErrInvalidMFACode)
	unchanged("with a wrong TOTP code")

	codes, r, err := e.svc.ConfirmTOTP(ctx, a, right, pwProof, code[:3]+" "+code[3:])
	if err != nil || len(codes) != 10 || r.Token == "" {
		t.Fatalf("ConfirmTOTP = %d codes, %v", len(codes), err)
	}
	if n := len(f.Sent()) - sent; n != 1 {
		t.Fatalf("the setup took %d SMS, want one", n)
	}
	rec = e.audit.of(string(authz.IdentityMfaConfirm))
	if last := rec[len(rec)-1]; last.Outcome != audit.Success || last.Metadata["phone_change_code_id"] == nil {
		t.Fatalf("record %+v, want the code named", last)
	}
	if s := e.session(t, u.ID, other); s.RevokeReason != identity.RevokeMFAChange {
		t.Fatalf("the other session = %q", s.RevokeReason)
	}
	if p, _, _ := e.store.Phone(ctx, u.ID); p.SMSMFAEnabledAt == nil || p.Number != testPhone {
		t.Fatalf("the SMS step changed: %+v", p)
	}
	// The code went with the setup.
	if _, ok, _ := e.store.OpenSMSCode(ctx, u.ID, identity.SMSPhoneChange); ok {
		t.Fatal("the code of the current number is still open")
	}
}

// TestConfirmTOTP_CodeSpentWithTheConfirmation: the code of the current number
// is spent in the transaction that confirms the authenticator.
func TestConfirmTOTP_CodeSpentWithTheConfirmation(t *testing.T) {
	t.Parallel()
	e, f, st := newTxEnv(t)
	e.smsMFAUser(t, f, "tx@example.com", testPhone)
	_, a := e.login2(t, f, "tx@example.com")
	code := e.changeCode(t, f, a, testPhone)
	st.txs = map[string]any{}
	e.enableMFA(t, a, code)
	if st.txs["SMS code"] == nil || st.txs["SMS code"] != st.txs["TOTP"] {
		t.Fatalf("transactions %v, want one", st.txs)
	}
}

// TestSecondStep_StepTurnedOnMeanwhile: whether a change needs the code of the
// current number is decided under the account's lock: the SMS step that went
// on after the proof was accepted asks for it.
func TestSecondStep_StepTurnedOnMeanwhile(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(ctx context.Context, e *reauthEnv, a authz.Actor, totp string) error{
		"authenticator": func(ctx context.Context, e *reauthEnv, a authz.Actor, totp string) error {
			_, r, err := e.svc.ConfirmTOTP(ctx, a, totp, pwProof, "")
			return renewErr(r, err)
		},
		"another number": func(ctx context.Context, e *reauthEnv, a authz.Actor, _ string) error {
			_, err := e.svc.StartPhoneVerification(ctx, a, testPhone2, pwProof, "")
			return err
		},
		"number removed": func(ctx context.Context, e *reauthEnv, a authz.Actor, _ string) error {
			return renewErr(e.svc.RemovePhone(ctx, a, pwProof, ""))
		},
		"password": func(ctx context.Context, e *reauthEnv, a authz.Actor, _ string) error {
			return renewErr(e.svc.ChangePassword(ctx, a, identity.PasswordChange{CurrentPassword: goodPassword, NewPassword: otherPassword}))
		},
		"e-mail address": func(ctx context.Context, e *reauthEnv, a authz.Actor, _ string) error {
			return e.svc.RequestEmailChange(ctx, a, "new.ada@example.com", pwProof, "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newReauthEnv(t)
			ctx := t.Context()
			u := e.activeUser(t, "ada@example.com")
			_, a := e.login(t, u.Email, identity.ClientWeb)
			e.verifiedPhone(t, e.sms, a, testPhone)
			enr, err := e.svc.EnrollTOTP(ctx, a, pwProof)
			if err != nil {
				t.Fatal(err)
			}
			tasks, before := len(e.q.Tasks()), e.accountState(t, u.ID)
			e.lock.armAfter(1, func() { // the first lock accepts the proof, the second writes
				now := e.clk.Now()
				if ok, err := e.store.SetSMSMFA(ctx, u.ID, &now); !ok || err != nil {
					t.Errorf("SetSMSMFA = %v, %v", ok, err)
				}
			})
			problemtest.WantErr(t, change(ctx, e, a, totpCode(t, enr.Secret, e.clk.Now())), identity.ErrPhoneCodeRequired)
			p, found, _ := e.store.Phone(ctx, u.ID)
			sec, _, _ := e.store.TOTP(ctx, u.ID)
			if !found || p.SMSMFAEnabledAt == nil || p.Number != testPhone || sec.ConfirmedAt != nil || len(e.q.Tasks()) != tasks {
				t.Fatalf("after the refusal: phone %+v, TOTP confirmed %v, %d new tasks", p, sec.ConfirmedAt, len(e.q.Tasks())-tasks)
			}
			if e.accountState(t, u.ID) != before {
				t.Fatal("the refused change wrote the password, a link or a session")
			}
		})
	}
}

// TestConfirmTOTP_ConfirmsTheCheckedSecret: the confirmation turns on the
// secret whose code was checked. An enrollment that another one replaced
// meanwhile is none any more, and the new one can still be confirmed.
func TestConfirmTOTP_ConfirmsTheCheckedSecret(t *testing.T) {
	t.Parallel()
	e := newReauthEnv(t)
	ctx := t.Context()
	u := e.activeUser(t, "ada@example.com")
	_, a := e.login(t, u.Email, identity.ClientWeb)
	_, b := e.login(t, u.Email, identity.ClientMobile)
	first, err := e.svc.EnrollTOTP(ctx, a, pwProof)
	if err != nil {
		t.Fatal(err)
	}
	var second identity.TOTPEnrollment
	e.lock.armAfter(1, func() { // after the code was checked, before the write
		var err error
		if second, err = e.svc.EnrollTOTP(ctx, b, pwProof); err != nil {
			t.Error(err)
		}
	})
	codes, r, err := e.svc.ConfirmTOTP(ctx, a, totpCode(t, first.Secret, e.clk.Now()), pwProof, "")
	problemtest.WantErr(t, err, identity.ErrMFANotEnrolled)
	cur, _ := e.store.User(ctx, u.ID)
	if sec, _, _ := e.store.TOTP(ctx, u.ID); codes != nil || r.Token != "" || cur.MFAEnabled || sec.ConfirmedAt != nil {
		t.Fatalf("after the refusal: %d codes, MFA %v, confirmed %v", len(codes), cur.MFAEnabled, sec.ConfirmedAt)
	}
	if s := e.session(t, u.ID, b.SessionID); s.RevokedAt != nil {
		t.Fatal("the refused confirmation ended another session")
	}
	if _, _, err := e.svc.ConfirmTOTP(ctx, b, totpCode(t, second.Secret, e.clk.Now()), pwProof, ""); err != nil {
		t.Fatalf("the enrollment in place: %v", err)
	}
}

// credentialCases are the operations that act for the session of their
// request: every change of the second step, revokeMyOtherSessions and
// revokeMySession.
func credentialCases() []secondStepChange {
	return append(secondStepChanges(), secondStepChange{"other sessions", authz.IdentitySessionRevokeOthers,
		func(t *testing.T, e *reauthEnv, email string) (authz.Actor, func(context.Context) (identity.SessionRenewal, error)) {
			t.Helper()
			e.activeUser(t, email)
			_, a := e.login(t, email, identity.ClientWeb)
			return a, func(ctx context.Context) (identity.SessionRenewal, error) {
				return identity.SessionRenewal{}, e.svc.RevokeMyOtherSessions(ctx, a, pwProof)
			}
		}}, secondStepChange{"one session", authz.IdentitySessionRevokeOwn,
		func(t *testing.T, e *reauthEnv, email string) (authz.Actor, func(context.Context) (identity.SessionRenewal, error)) {
			t.Helper()
			e.activeUser(t, email)
			_, a := e.login(t, email, identity.ClientWeb)
			return a, func(ctx context.Context) (identity.SessionRenewal, error) {
				return identity.SessionRenewal{}, e.svc.RevokeMySession(ctx, a, e.elsewhere(ctx, t, a), pwProof)
			}
		}})
}

// elsewhere is an open session of a's account that is not a's.
func (e *env) elsewhere(ctx context.Context, t *testing.T, a authz.Actor) uuid.UUID {
	t.Helper()
	all, err := e.store.SessionsOf(ctx, a.UserID)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range all {
		if s.RevokedAt == nil && s.ID != a.SessionID {
			return s.ID
		}
	}
	t.Fatal("no other session is open")
	return uuid.Nil()
}

// TestRenewal_StandsForTheRequestsCredential: a request stands for its session
// only with the credential the session has. One that came before the session
// was renewed is refused (401), changes nothing and gets no credential,
// whatever proof it brings; the one of the holder goes on working.
func TestRenewal_StandsForTheRequestsCredential(t *testing.T) {
	t.Parallel()
	for _, tc := range credentialCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newReauthEnv(t)
			ctx := t.Context()
			a, change := tc.setup(t, e, "ada@example.com")
			other := e.foreignSession(t, a.UserID, identity.ClientMobile)
			came := e.session(t, a.UserID, a.SessionID)
			raw, hash, err := token.New()
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := e.store.RotateSessionToken(ctx, a.UserID, a.SessionID, came.TokenHash, hash); !ok || err != nil {
				t.Fatalf("RotateSessionToken = %v, %v", ok, err)
			}
			tasks := len(e.q.Tasks())
			r, err := change(withCredential(ctx, came))
			problemtest.WantErr(t, err, identity.ErrUnauthenticated)
			if r != (identity.SessionRenewal{}) || !bytes.Equal(e.session(t, a.UserID, a.SessionID).TokenHash, token.Hash(raw)) {
				t.Fatal("the earlier request renewed the session")
			}
			if s := e.session(t, a.UserID, other); s.RevokedAt != nil || len(e.q.Tasks()) != tasks {
				t.Fatalf("the earlier request ended a session (%v) or sent a notice", s.RevokedAt)
			}
			if r, err := change(ctx); err != nil {
				t.Fatalf("the holder's request = %v, %v", r, err)
			}
		})
	}
}

// TestRenewal_NeedsACredential: an actor without a credential stands for no
// session.
func TestRenewal_NeedsACredential(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	_, a, secret, _ := e.mfaUser(t, "ada@example.com")
	_, err := e.mod.Service.DisableTOTP(t.Context(), a, identity.ReauthProof{TOTPCode: e.nextCode(t, secret)})
	problemtest.WantErr(t, err, identity.ErrUnauthenticated)
}

// TestRenewal_DigestStaysInside: the digest of the request's credential is in
// no audit record and no log of a change, accepted or refused.
func TestRenewal_DigestStaysInside(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	e := newEnv(t, func(d *identity.Deps) {
		d.Log = slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	_, a, secret, _ := e.mfaUser(t, "ada@example.com")
	ctx := t.Context()
	came := e.session(t, a.UserID, a.SessionID)
	if _, _, err := e.svc.RegenerateRecoveryCodes(ctx, a, identity.ReauthProof{TOTPCode: e.nextCode(t, secret)}); err != nil {
		t.Fatal(err)
	}
	_, _, err := e.svc.RegenerateRecoveryCodes(withCredential(ctx, came), a, identity.ReauthProof{TOTPCode: e.nextCode(t, secret)})
	problemtest.WantErr(t, err, identity.ErrUnauthenticated)
	records, merr := json.Marshal(e.audit.rows())
	if merr != nil {
		t.Fatal(merr)
	}
	for where, text := range map[string]string{"audit": string(records), "logs": logs.String(), "error": fmt.Sprintf("%v %+v", err, err)} {
		for form, digest := range map[string]string{"hex": hex.EncodeToString(came.TokenHash), "base64": base64.StdEncoding.EncodeToString(came.TokenHash),
			"base64url": base64.RawURLEncoding.EncodeToString(came.TokenHash), "bytes": fmt.Sprintf("%d", came.TokenHash)} {
			if strings.Contains(text, digest) {
				t.Errorf("the %s holds the digest (%s)", where, form)
			}
		}
	}
}

// TestLockout_CodesAddUpUnderTheSMSStep: on an account with the SMS step on,
// the right password alone clears no failures, whichever operation it was
// for, so wrong codes add up to the lock. The right code clears them, and so
// does a completed sign-in.
func TestLockout_CodesAddUpUnderTheSMSStep(t *testing.T) {
	t.Parallel()
	e, f := smsEnv(t)
	ctx := t.Context()
	const email = "lock@example.com"
	u := e.smsMFAUser(t, f, email, testPhone)
	_, a := e.login2(t, f, email)
	enr, err := e.svc.EnrollTOTP(ctx, a, pwProof)
	if err != nil {
		t.Fatal(err)
	}
	wrong := wrongCode(t, e.changeCode(t, f, a, testPhone))
	tries := []func(code string) error{
		func(code string) error { return renewErr(e.svc.RemovePhone(ctx, a, pwProof, code)) },
		func(code string) error { return renewErr(e.svc.DisableSMSMFA(ctx, a, pwProof, code)) },
		func(code string) error {
			_, err := e.svc.StartPhoneVerification(ctx, a, testPhone2, pwProof, code)
			return err
		},
		func(code string) error {
			_, r, err := e.svc.ConfirmTOTP(ctx, a, totpCode(t, enr.Secret, e.clk.Now()), pwProof, code)
			return renewErr(r, err)
		},
		func(code string) error {
			return renewErr(e.svc.ChangePassword(ctx, a, identity.PasswordChange{CurrentPassword: goodPassword, NewPassword: otherPassword, PhoneCode: code}))
		},
		func(code string) error {
			return e.svc.RequestEmailChange(ctx, a, "new.lock@example.com", pwProof, code)
		},
	}
	second := e.foreignSession(t, u.ID, identity.ClientWeb)
	passwordAlone := map[string]func() error{
		"revokeMySession":       func() error { return e.svc.RevokeMySession(ctx, a, second, pwProof) },
		"sendPhoneChangeCode":   func() error { _, err := e.svc.SendPhoneChangeCode(ctx, a, pwProof); return err },
		"revokeMyOtherSessions": func() error { return e.svc.RevokeMyOtherSessions(ctx, a, pwProof) },
		"another module": func() error {
			p, err := e.svc.Verify(ctx, u.ID, pwProof)
			if err != nil {
				return err
			}
			denied := audit.Event{Action: string(authz.PaymentsRefundApprove), ResourceType: authz.TypeRefund}.By(a)
			return p.DeniedAs(e.audit, nil, denied).WithTx(ctx, e.tx, func(context.Context) error { return nil })
		},
	}
	const lock = 5 // failures that lock the account
	for i, try := range tries[:lock-1] {
		problemtest.WantErr(t, try(wrong), identity.ErrInvalidSMSCode)
		if n := e.failures(t, u.ID); n != i+1 {
			t.Fatalf("%d failures after %d wrong codes", n, i+1)
		}
	}
	for name, op := range passwordAlone {
		if err := op(); err != nil {
			t.Fatalf("%s = %v", name, err)
		}
		if n := e.failures(t, u.ID); n != lock-1 {
			t.Fatalf("%s left %d failures, want %d", name, n, lock-1)
		}
	}
	problemtest.WantErr(t, tries[lock-1](wrong), identity.ErrInvalidSMSCode)
	cur, _ := e.store.User(ctx, u.ID)
	if cur.LockedUntil == nil {
		t.Fatalf("no lock after %d wrong codes", cur.FailedLogins)
	}
	for _, try := range tries {
		problemtest.WantErr(t, try(wrong), problem.ErrRateLimited)
	}

	// The right code clears them.
	e.clk.Advance(2 * time.Hour) // past the lock and the limits of the SMS
	if _, err := e.svc.StartPhoneVerification(ctx, a, testPhone2, pwProof, e.changeCode(t, f, a, testPhone)); err != nil {
		t.Fatalf("the right code after the lock: %v", err)
	}
	if n := e.failures(t, u.ID); n != 0 {
		t.Fatalf("the right code left %d failures", n)
	}
	// So does a sign-in, not its password step.
	problemtest.WantErr(t, tries[0](wrong), identity.ErrInvalidSMSCode)
	e.passwordStep(t, email, identity.ClientWeb)
	if n := e.failures(t, u.ID); n != 1 {
		t.Fatalf("the password step left %d failures", n)
	}
	e.login2(t, f, email)
	if n := e.failures(t, u.ID); n != 0 {
		t.Fatalf("the sign-in left %d failures", n)
	}
}

// TestLockout_PasswordClearsWithoutASecondStep: on an account without a second
// step the right password is the whole proof and clears the failures, as
// always; a verified number alone is no second step. A password reset clears
// them on every account.
func TestLockout_PasswordClearsWithoutASecondStep(t *testing.T) {
	t.Parallel()
	e, f := smsEnv(t)
	ctx := t.Context()
	wrong := identity.ReauthProof{Password: "Yanlis-Parola-Deneme-1"}
	for _, email := range []string{"plain@example.com", "number@example.com"} {
		u := e.activeUser(t, email)
		_, a := e.login(t, email, identity.ClientWeb)
		if email == "number@example.com" {
			e.verifiedPhone(t, f, a, testPhone)
		}
		for name, op := range map[string]func() error{
			"revokeMyOtherSessions": func() error { return e.svc.RevokeMyOtherSessions(ctx, a, pwProof) },
			"changeMyPassword": func() error {
				if err := renewErr(e.svc.ChangePassword(ctx, a, identity.PasswordChange{CurrentPassword: goodPassword, NewPassword: otherPassword})); err != nil {
					return err
				}
				return renewErr(e.svc.ChangePassword(ctx, a, identity.PasswordChange{CurrentPassword: otherPassword, NewPassword: goodPassword}))
			},
		} {
			for range 2 {
				problemtest.WantErr(t, e.svc.RevokeMyOtherSessions(ctx, a, wrong), identity.ErrReauthFailed)
			}
			if err := op(); err != nil {
				t.Fatalf("%s: %s = %v", email, name, err)
			}
			if n := e.failures(t, u.ID); n != 0 {
				t.Fatalf("%s: %s left %d failures", email, name, n)
			}
		}
	}

	const email = "reset@example.com"
	u := e.smsMFAUser(t, f, email, testPhone2)
	_, a := e.login2(t, f, email)
	problemtest.WantErr(t, e.svc.RevokeMyOtherSessions(ctx, a, wrong), identity.ErrReauthFailed)
	if err := e.svc.RequestPasswordReset(ctx, authz.Anonymous(), email); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.ConfirmPasswordReset(ctx, authz.Anonymous(), e.lastToken(t, "identity.password_reset"), otherPassword); err != nil {
		t.Fatal(err)
	}
	if n := e.failures(t, u.ID); n != 0 {
		t.Fatalf("the reset left %d failures", n)
	}

	const bySMS = "sms.reset@example.com"
	u, _ = e.smsResetUser(t, f, bySMS, "+905550000003")
	problemtest.WantErr(t, e.signIn(t, bySMS, wrongPassword), identity.ErrInvalidCredentials)
	if err := e.completeReset(t, e.resetGrant(t, f, bySMS, "+905550000003"), otherPassword); err != nil {
		t.Fatal(err)
	}
	if n := e.failures(t, u.ID); n != 0 {
		t.Fatalf("the reset by SMS left %d failures", n)
	}
}

// TestLockout_PepperRotation: a pepper rotation (BE-313) changes nothing about
// the counter. A password step that renews the hash clears no failures next to
// the SMS step, alone or as the later one of two sent together, and the
// completed sign-in does. A password whose pepper was retired proves nothing:
// its refused sign-in leaves the counter as it is, a re-authentication with it
// is a refused proof, and the password reset clears them.
func TestLockout_PepperRotation(t *testing.T) {
	t.Parallel()
	const email = "ada@example.com"
	setup := func(t *testing.T) (*env, *smsfake.Fake, *deployed, identity.User, authz.Actor) {
		t.Helper()
		d := &deployed{}
		d.h.Store(sharedHasher())
		e, f := smsEnv(t, func(x *identity.Deps) { x.Hasher = d })
		u := e.smsMFAUser(t, f, email, testPhone)
		_, a := e.login2(t, f, email)
		code := wrongCode(t, e.changeCode(t, f, a, testPhone))
		problemtest.WantErr(t, renewErr(e.svc.DisableSMSMFA(t.Context(), a, pwProof, code)), identity.ErrInvalidSMSCode)
		if n := e.failures(t, u.ID); n != 1 {
			t.Fatalf("%d failures after a wrong code", n)
		}
		return e, f, d, u, a
	}

	t.Run("renewed hash", func(t *testing.T) {
		t.Parallel()
		e, f, d, u, _ := setup(t)
		d.h.Store(rotatedHasher())
		d.meanwhile(func() { e.passwordStep(t, email, identity.ClientMobile) })
		e.passwordStep(t, email, identity.ClientWeb)
		if n := e.failures(t, u.ID); n != 1 || e.pepperOf(t, email) != "p2" {
			t.Fatalf("two password steps left %d failures, the hash names pepper %q", n, e.pepperOf(t, email))
		}
		e.login2(t, f, email)
		if n := e.failures(t, u.ID); n != 0 {
			t.Fatalf("the sign-in left %d failures", n)
		}
	})

	t.Run("retired pepper", func(t *testing.T) {
		t.Parallel()
		e, _, d, u, a := setup(t)
		ctx := t.Context()
		d.h.Store(retiredHasher())
		problemtest.WantErr(t, e.signIn(t, email, goodPassword), identity.ErrInvalidCredentials)
		if n := e.failures(t, u.ID); n != 1 {
			t.Fatalf("the refused sign-in left %d failures, want the one before", n)
		}
		problemtest.WantErr(t, e.svc.RevokeMyOtherSessions(ctx, a, pwProof), identity.ErrReauthFailed)
		if n := e.failures(t, u.ID); n != 2 {
			t.Fatalf("%d failures after a refused proof, want 2", n)
		}
		if err := e.svc.RequestPasswordReset(ctx, authz.Anonymous(), email); err != nil {
			t.Fatal(err)
		}
		if err := e.svc.ConfirmPasswordReset(ctx, authz.Anonymous(), e.lastToken(t, "identity.password_reset"), otherPassword); err != nil {
			t.Fatal(err)
		}
		if n := e.failures(t, u.ID); n != 0 {
			t.Fatalf("the reset left %d failures", n)
		}
	})
}

// TestMFALogin_RecoveryCodeGoesWithItsSession: a recovery code is spent in the
// transaction that opens the session, and its holder is told then. A sign-in
// that opens none leaves the code unused and tells nothing.
func TestMFALogin_RecoveryCodeGoesWithItsSession(t *testing.T) {
	t.Parallel()
	signIn := func(t *testing.T, e *env, email, code string) error {
		t.Helper()
		ch := e.passwordStep(t, email, identity.ClientMobile)
		_, err := e.svc.CompleteMFALogin(t.Context(), authz.Anonymous(), identity.MFALogin{ChallengeID: ch.ID, RecoveryCode: code})
		return err
	}
	const email = "ada@example.com"

	t.Run("one transaction", func(t *testing.T) {
		t.Parallel()
		e, _, st := newTxEnv(t)
		u, _, _, codes := e.mfaUser(t, email)
		e.runNotices(t)
		if err := signIn(t, e, email, codes[0]); err != nil {
			t.Fatal(err)
		}
		if st.txs["recovery code"] == nil || st.txs["recovery code"] != st.txs["session"] {
			t.Fatalf("transactions %v, want one", st.txs)
		}
		if left, _ := e.store.RecoveryCodesLeft(t.Context(), u.ID); left != 9 || e.noticesOf(t, identity.NoticeRecoveryCodeUsed) != 1 {
			t.Fatalf("%d codes left, want 9 and one notice", left)
		}
		// The transaction takes the code and the notice with it.
		st.noSession = errors.New("no session today")
		if err := signIn(t, e, email, codes[1]); !errors.Is(err, st.noSession) {
			t.Fatalf("sign-in = %v", err)
		}
		if tx := st.txs["recovery code"]; tx != st.txs["session"] || !slices.Contains(e.tx.failed, tx) {
			t.Fatalf("the code was spent in %v, the refused session in %v", tx, st.txs["session"])
		}
		if n := e.noticesOf(t, identity.NoticeRecoveryCodeUsed); n != 0 {
			t.Fatalf("%d notices of a sign-in that opened no session", n)
		}
	})

	t.Run("locked meanwhile", func(t *testing.T) {
		t.Parallel()
		e := newReauthEnv(t)
		u, _, _, codes := e.mfaUser(t, email)
		e.runNotices(t)
		e.lock.armAfter(1, func() { // the password step locks once, the session's transaction next
			cur, _ := e.store.User(t.Context(), u.ID)
			until := e.clk.Now().Add(time.Minute)
			cur.FailedLogins, cur.LockedUntil = 5, &until
			if err := e.store.UpdateUser(t.Context(), cur); err != nil {
				t.Error(err)
			}
		})
		sessions := e.liveSessions(t, u.ID)
		problemtest.WantErr(t, signIn(t, e.env, email, codes[0]), identity.ErrMFALoginFailed)
		if left, _ := e.store.RecoveryCodesLeft(t.Context(), u.ID); left != 10 || e.noticesOf(t, identity.NoticeRecoveryCodeUsed) != 0 || e.liveSessions(t, u.ID) != sessions {
			t.Fatalf("%d codes left, want all ten, no notice and no session", left)
		}
		e.clk.Advance(2 * time.Minute)
		if err := signIn(t, e.env, email, codes[0]); err != nil {
			t.Fatalf("the same code after the lock: %v", err)
		}
	})

	t.Run("used meanwhile", func(t *testing.T) {
		t.Parallel()
		e := newReauthEnv(t)
		u, _, _, codes := e.mfaUser(t, email)
		var first error
		e.lock.armAfter(1, func() { first = signIn(t, e.env, email, codes[0]) })
		problemtest.WantErr(t, signIn(t, e.env, email, codes[0]), identity.ErrMFALoginFailed)
		if first != nil {
			t.Fatalf("the first sign-in = %v", first)
		}
		if n := e.failures(t, u.ID); n != 1 {
			t.Fatalf("%d failures, want the used code counted", n)
		}
		rec := e.audit.of(string(authz.IdentitySessionCreate))
		if last := rec[len(rec)-1]; last.Outcome != audit.Denied || last.Reason != "invalid_mfa_code" || last.Metadata["mfa"] != "recovery_code" {
			t.Fatalf("record %+v", last)
		}
	})
}

// TestDisableTOTP_SessionNoLongerVerified: with the authenticator goes what its
// code proved: the session goes on, not MFA-verified.
func TestDisableTOTP_SessionNoLongerVerified(t *testing.T) {
	t.Parallel()
	for client, transport := range map[identity.ClientKind]httpx.Transport{identity.ClientWeb: httpx.TransportCookie, identity.ClientMobile: httpx.TransportBearer} {
		t.Run(string(client), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			ctx := t.Context()
			e.activeUser(t, "ada@example.com")
			_, a := e.login(t, "ada@example.com", client)
			verified := func(raw string) bool {
				t.Helper()
				p, err := e.svc.Authenticate(ctx, httpx.Credential{Transport: transport, TokenHash: [32]byte(token.Hash(raw))})
				if err != nil {
					t.Fatal(err)
				}
				return p.MFAVerified
			}
			enr, err := e.svc.EnrollTOTP(ctx, a, pwProof)
			if err != nil {
				t.Fatal(err)
			}
			_, r, err := e.svc.ConfirmTOTP(ctx, a, totpCode(t, enr.Secret, e.clk.Now()), pwProof, "")
			if err != nil || !verified(r.Token) {
				t.Fatalf("ConfirmTOTP = %v, want an MFA-verified session", err)
			}
			if r, err = e.svc.DisableTOTP(ctx, a, identity.ReauthProof{TOTPCode: e.nextCode(t, enr.Secret)}); err != nil {
				t.Fatal(err)
			}
			if verified(r.Token) {
				t.Fatal("the session is still MFA-verified")
			}
		})
	}
}

// TestRequestEmailChange_SameForEveryAddress: the caller sees the same whether
// or not another account has the address: the answer, the notice, the end of
// an earlier request and the time it takes. Only a free one gets a link.
func TestRequestEmailChange_SameForEveryAddress(t *testing.T) {
	t.Parallel()
	for name, target := range map[string]string{"free": "nobody@example.com", "taken": "bora@example.com"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			ctx := t.Context()
			e.activeUser(t, "bora@example.com")
			e.activeUser(t, "ada@example.com")
			_, a := e.login(t, "ada@example.com", identity.ClientWeb)
			if err := e.svc.RequestEmailChange(ctx, a, "earlier@example.com", pwProof, ""); err != nil {
				t.Fatal(err)
			}
			earlier := e.lastToken(t, "identity.email_change")
			e.runNotices(t)
			links := func() (n int) {
				e.deliver(t)
				for _, m := range e.mail.sent() {
					if m.Template == "identity.email_change" {
						n++
					}
				}
				return n
			}
			before := links()

			if err := e.svc.RequestEmailChange(ctx, a, target, pwProof, ""); err != nil {
				t.Fatal(err)
			}
			if n := e.noticesOf(t, identity.NoticeEmailChangeRequested); n != 1 {
				t.Fatalf("%d notices, want one", n)
			}
			problemtest.WantErr(t, e.svc.ConfirmEmailChange(ctx, authz.Anonymous(), earlier), identity.ErrInvalidToken)
			if n := links() - before; n != map[string]int{"free": 1, "taken": 0}[name] {
				t.Fatalf("%d links to the new address", n)
			}
		})
	}
}

// TestRequestEmailChange_AnswerFloor: from the lookup on, the answer takes
// AnswerFloor whether or not another account has the address (the production
// timer, in a synctest bubble); a refused proof answers at once.
func TestRequestEmailChange_AnswerFloor(t *testing.T) {
	t.Parallel()
	sharedHasher() // outside the bubble: the shared hasher's semaphore must not belong to it
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, func(d *identity.Deps) { d.Pace = nil }) // nil → the production timer
		e.activeUser(t, "bora@example.com")
		e.activeUser(t, "ada@example.com")
		_, a := e.login(t, "ada@example.com", identity.ClientWeb)
		for _, c := range []struct {
			target string
			want   answerTrace
		}{
			{"nobody@example.com", answerTrace{events: 1, tasks: 1, audits: 1}}, // the link, by the worker
			{"bora@example.com", answerTrace{tasks: 1, audits: 1}},
		} {
			got, took, err := heldAnswer(t, e, nil, 0, func(ctx context.Context) error {
				return e.svc.RequestEmailChange(ctx, a, c.target, pwProof, "")
			})
			if err != nil || took != identity.AnswerFloor || got != c.want {
				t.Errorf("%s = %v after %v, left %+v; want nil after %v, %+v", c.target, err, took, got, identity.AnswerFloor, c.want)
			}
		}
		start := time.Now()
		problemtest.WantErr(t, e.svc.RequestEmailChange(t.Context(), a, "nobody@example.com", identity.ReauthProof{}, ""), identity.ErrReauthRequired)
		if took := time.Since(start); took != 0 {
			t.Errorf("a missing proof answered after %v", took)
		}
	})
}
