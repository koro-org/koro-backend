package identity_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/audit/audittest"
	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/problem/problemtest"
	"koro/internal/platform/sms/smsfake"
	"koro/internal/platform/token"
)

// open is the reason of a session that has not ended (wantSessions).
const open identity.RevokeReason = ""

// wantSessions checks every session user ever had: open, or why it ended.
func (e *env) wantSessions(t *testing.T, when string, user uuid.UUID, want map[uuid.UUID]identity.RevokeReason) {
	t.Helper()
	got := map[uuid.UUID]identity.RevokeReason{}
	for _, s := range e.sessionsOf(t, user) {
		if (s.RevokedAt == nil) != (s.RevokeReason == open) {
			t.Fatalf("%s: session revoked at %v for %q", when, s.RevokedAt, s.RevokeReason)
		}
		got[s.ID] = s.RevokeReason
	}
	if !maps.Equal(got, want) {
		t.Fatalf("%s: sessions %v, want %v", when, got, want)
	}
}

// session returns one session of user.
func (e *env) session(t *testing.T, user, id uuid.UUID) identity.Session {
	t.Helper()
	for _, s := range e.sessionsOf(t, user) {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("no session %s", id)
	return identity.Session{}
}

// signInCarrying is the password step of a request that carries caller's session.
func (e *env) signInCarrying(t *testing.T, caller authz.Actor, email, password string, client identity.ClientKind) (identity.LoginResult, error) {
	t.Helper()
	return e.svc.CreateSession(t.Context(), caller, identity.Login{Email: email, Password: password, Client: client})
}

// TestSignIn_ReplacesTheSessionItCameWith (BE-302): the session a sign-in
// carries ends when the new one of the same kind of client opens, also
// another account's, and is recorded once as that user's sign-out. The other
// sessions, one of the other kind of client and everybody's on a refused
// sign-in stay.
func TestSignIn_ReplacesTheSessionItCameWith(t *testing.T) {
	t.Parallel()
	for _, client := range []identity.ClientKind{identity.ClientWeb, identity.ClientMobile} {
		t.Run(string(client), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			u, v := e.activeUser(t, "ada@example.com"), e.activeUser(t, "bora@example.com")
			first, a := e.login(t, u.Email, client)
			elsewhere, _ := e.login(t, u.Email, client)
			theirs, _ := e.login(t, v.Email, client)
			ofU := map[uuid.UUID]identity.RevokeReason{first.Session.ID: open, elsewhere.Session.ID: open}
			ofV := map[uuid.UUID]identity.RevokeReason{theirs.Session.ID: open}

			if _, err := e.signInCarrying(t, a, u.Email, "Yanlis-Parola-Deneme-1", client); err == nil {
				t.Fatal("signed in with a wrong password")
			}
			e.wantSessions(t, "after a refused sign-in", u.ID, ofU)

			second, err := e.signInCarrying(t, a, u.Email, goodPassword, client)
			if err != nil {
				t.Fatal(err)
			}
			ofU[first.Session.ID], ofU[second.Session.ID] = identity.RevokeReplaced, open
			e.wantSessions(t, "after the sign-in", u.ID, ofU)
			ended := e.audit.of(string(authz.IdentitySessionDeleteCurrent))
			if len(ended) != 1 || ended[0].Outcome != audit.Success || ended[0].ResourceID == nil || *ended[0].ResourceID != first.Session.ID ||
				ended[0].ActorUserID == nil || *ended[0].ActorUserID != u.ID || ended[0].Metadata["replaced"] != true {
				t.Fatalf("records of the replaced session = %+v", ended)
			}

			// The same request again (its session has ended): only a new session.
			third, err := e.signInCarrying(t, a, u.Email, goodPassword, client)
			if err != nil {
				t.Fatal(err)
			}
			ofU[third.Session.ID] = open
			e.wantSessions(t, "after a sign-in with an ended session", u.ID, ofU)

			// Another account on the client that holds the second session.
			b := a
			b.SessionID = second.Session.ID
			fourth, err := e.signInCarrying(t, b, v.Email, goodPassword, client)
			if err != nil {
				t.Fatal(err)
			}
			ofU[second.Session.ID], ofV[fourth.Session.ID] = identity.RevokeReplaced, open
			e.wantSessions(t, "after another account's sign-in", u.ID, ofU)
			e.wantSessions(t, "the other account's", v.ID, ofV)
			ended = e.audit.of(string(authz.IdentitySessionDeleteCurrent))
			if len(ended) != 2 || *ended[1].ActorUserID != u.ID || *ended[1].ResourceID != second.Session.ID {
				t.Fatalf("records of the replaced sessions = %+v", ended)
			}

			// The other kind of client keeps its credential next to the new one.
			otherKind := map[identity.ClientKind]identity.ClientKind{identity.ClientWeb: identity.ClientMobile, identity.ClientMobile: identity.ClientWeb}[client]
			c := a
			c.SessionID = third.Session.ID
			fifth, err := e.signInCarrying(t, c, u.Email, goodPassword, otherKind)
			if err != nil {
				t.Fatal(err)
			}
			ofU[fifth.Session.ID] = open
			e.wantSessions(t, "after a sign-in of the other kind of client", u.ID, ofU)
		})
	}
}

// TestSignIn_SecondStepReplacesTheSession: on an account with a second step
// the password alone closes nothing, a refused code neither; the session
// closes with the step that opens the new one.
func TestSignIn_SecondStepReplacesTheSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u, a, _, codes := e.mfaUser(t, "ada@example.com")
	sessions := map[uuid.UUID]identity.RevokeReason{a.SessionID: open}
	res, err := e.signInCarrying(t, a, u.Email, goodPassword, identity.ClientMobile)
	if err != nil || !res.MFARequired {
		t.Fatalf("password step = %+v, %v", res, err)
	}
	e.wantSessions(t, "after the password step", u.ID, sessions)
	_, err = e.svc.CompleteMFALogin(t.Context(), a, identity.MFALogin{ChallengeID: res.Challenge.ID, RecoveryCode: "aaaaa-aaaaa"})
	problemtest.WantErr(t, err, identity.ErrMFALoginFailed)
	e.wantSessions(t, "after a wrong code", u.ID, sessions)
	done, err := e.svc.CompleteMFALogin(t.Context(), a, identity.MFALogin{ChallengeID: res.Challenge.ID, RecoveryCode: codes[0]})
	if err != nil {
		t.Fatal(err)
	}
	sessions[a.SessionID], sessions[done.Session.ID] = identity.RevokeReplaced, open
	e.wantSessions(t, "after the second step", u.ID, sessions)
}

// secondStepChange is one operation that changes how an account signs in.
type secondStepChange struct {
	name   string
	action authz.Action
	// setup makes the account e's user and returns the change, ready to run
	// for the session of a.
	setup func(t *testing.T, e *reauthEnv, email string) (a authz.Actor, change func(ctx context.Context) (identity.SessionRenewal, error))
}

// secondStepChanges are all of them (renewSession).
func secondStepChanges() []secondStepChange {
	withNumber := func(t *testing.T, e *reauthEnv, email string) authz.Actor {
		t.Helper()
		e.activeUser(t, email)
		_, a := e.login(t, email, identity.ClientWeb)
		e.verifiedPhone(t, e.sms, a, testPhone)
		return a
	}
	withStep := func(t *testing.T, e *reauthEnv, email string) authz.Actor {
		t.Helper()
		e.smsMFAUser(t, e.sms, email, testPhone)
		_, a := e.login2(t, e.sms, email)
		return a
	}
	return []secondStepChange{
		{"TOTP on", authz.IdentityMfaConfirm, func(t *testing.T, e *reauthEnv, email string) (authz.Actor, func(context.Context) (identity.SessionRenewal, error)) {
			e.activeUser(t, email)
			_, a := e.login(t, email, identity.ClientWeb)
			enr, err := e.svc.EnrollTOTP(t.Context(), a, pwProof)
			if err != nil {
				t.Fatal(err)
			}
			return a, func(ctx context.Context) (identity.SessionRenewal, error) {
				_, r, err := e.svc.ConfirmTOTP(ctx, a, totpCode(t, enr.Secret, e.clk.Now()), pwProof, "")
				return r, err
			}
		}},
		{"TOTP off", authz.IdentityMfaDisable, func(t *testing.T, e *reauthEnv, email string) (authz.Actor, func(context.Context) (identity.SessionRenewal, error)) {
			_, a, secret, _ := e.mfaUser(t, email)
			return a, func(ctx context.Context) (identity.SessionRenewal, error) {
				return e.svc.DisableTOTP(ctx, a, identity.ReauthProof{TOTPCode: e.nextCode(t, secret)})
			}
		}},
		{"another authenticator", authz.IdentityMfaChangeConfirm, func(t *testing.T, e *reauthEnv, email string) (authz.Actor, func(context.Context) (identity.SessionRenewal, error)) {
			_, a, secret, _ := e.mfaUser(t, email)
			c := e.startChange(t, a, byCode(e.nextCode(t, secret)))
			return a, func(ctx context.Context) (identity.SessionRenewal, error) {
				_, r, err := e.svc.ConfirmTOTPChange(ctx, a, totpCode(t, c.Secret, e.clk.Now()), pwProof)
				return r, err
			}
		}},
		{"new recovery codes", authz.IdentityMfaRecoveryRegenerate, func(t *testing.T, e *reauthEnv, email string) (authz.Actor, func(context.Context) (identity.SessionRenewal, error)) {
			_, a, secret, _ := e.mfaUser(t, email)
			return a, func(ctx context.Context) (identity.SessionRenewal, error) {
				_, r, err := e.svc.RegenerateRecoveryCodes(ctx, a, identity.ReauthProof{TOTPCode: e.nextCode(t, secret)})
				return r, err
			}
		}},
		{"SMS step on", authz.IdentitySmsMfaEnable, func(t *testing.T, e *reauthEnv, email string) (authz.Actor, func(context.Context) (identity.SessionRenewal, error)) {
			a := withNumber(t, e, email)
			return a, func(ctx context.Context) (identity.SessionRenewal, error) { return e.svc.EnableSMSMFA(ctx, a, pwProof) }
		}},
		{smsStepOff, authz.IdentitySmsMfaDisable, func(t *testing.T, e *reauthEnv, email string) (authz.Actor, func(context.Context) (identity.SessionRenewal, error)) {
			a := withStep(t, e, email)
			code := e.changeCode(t, e.sms, a, testPhone)
			return a, func(ctx context.Context) (identity.SessionRenewal, error) {
				return e.svc.DisableSMSMFA(ctx, a, pwProof, code)
			}
		}},
		{smsNumberRemoved, authz.IdentityPhoneChange, func(t *testing.T, e *reauthEnv, email string) (authz.Actor, func(context.Context) (identity.SessionRenewal, error)) {
			a := withStep(t, e, email)
			code := e.changeCode(t, e.sms, a, testPhone)
			return a, func(ctx context.Context) (identity.SessionRenewal, error) {
				return e.svc.RemovePhone(ctx, a, pwProof, code)
			}
		}},
		{"another number under the SMS step", authz.IdentityPhoneVerify, func(t *testing.T, e *reauthEnv, email string) (authz.Actor, func(context.Context) (identity.SessionRenewal, error)) {
			a := withStep(t, e, email)
			if _, err := e.svc.StartPhoneVerification(t.Context(), a, testPhone2, pwProof, e.changeCode(t, e.sms, a, testPhone)); err != nil {
				t.Fatal(err)
			}
			e.sendSMS(t)
			code := lastSMSCode(t, e.sms, testPhone2)
			return a, func(ctx context.Context) (identity.SessionRenewal, error) {
				_, r, err := e.svc.ConfirmPhoneVerification(ctx, a, code)
				return r, err
			}
		}},
		{totpNextToSMS, authz.IdentityMfaConfirm, func(t *testing.T, e *reauthEnv, email string) (authz.Actor, func(context.Context) (identity.SessionRenewal, error)) {
			a := withStep(t, e, email)
			enr, err := e.svc.EnrollTOTP(t.Context(), a, pwProof)
			if err != nil {
				t.Fatal(err)
			}
			code := e.changeCode(t, e.sms, a, testPhone)
			return a, func(ctx context.Context) (identity.SessionRenewal, error) {
				_, r, err := e.svc.ConfirmTOTP(ctx, a, totpCode(t, enr.Secret, e.clk.Now()), pwProof, code)
				return r, err
			}
		}},
	}
}

// The changes of an account with the SMS step on whose proof is the password
// and the code of the current number.
const (
	smsStepOff       = "SMS step off"
	smsNumberRemoved = "number of the SMS step removed"
	totpNextToSMS    = "TOTP on next to the SMS step"
)

// locksBeforeTheWrite is how often c locks the account before the lock it
// writes under: a proof that clears the lockout counter locks the row a first
// time to do so; the new number's code does not, nor does the password alone on
// an account with a second step.
func (c secondStepChange) locksBeforeTheWrite() int {
	if c.action == authz.IdentityPhoneVerify || c.action == authz.IdentityMfaChangeConfirm ||
		slices.Contains([]string{smsStepOff, smsNumberRemoved, totpNextToSMS}, c.name) {
		return 0
	}
	return 1
}

// foreignSession opens a session of user next to the public flow: whoever
// holds it got it before the change under test.
func (e *env) foreignSession(t *testing.T, user uuid.UUID, client identity.ClientKind) uuid.UUID {
	t.Helper()
	_, hash, err := token.New()
	if err != nil {
		t.Fatal(err)
	}
	now := e.clk.Now()
	s := identity.Session{ID: uuid.NewV7(), UserID: user, TokenHash: hash, ClientKind: client, CreatedAt: now, LastSeenAt: now,
		IdleExpiresAt: now.Add(time.Hour), AbsoluteExpiresAt: now.Add(2 * time.Hour)}
	if err := e.store.InsertSession(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	return s.ID
}

// TestSecondStep_ChangeEndsTheOtherSessions (BE-302): whatever changes how
// the account signs in closes every session but the one that did it, with
// reason mfa_change; that one goes on as the same session with a new token,
// and the token is in the answer alone.
func TestSecondStep_ChangeEndsTheOtherSessions(t *testing.T) {
	t.Parallel()
	for _, tc := range secondStepChanges() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newReauthEnv(t)
			a, change := tc.setup(t, e, "ada@example.com")
			want := map[uuid.UUID]identity.RevokeReason{}
			live := 0
			for _, s := range e.sessionsOf(t, a.UserID) {
				if want[s.ID] = s.RevokeReason; s.RevokedAt == nil && s.ID != a.SessionID {
					want[s.ID] = identity.RevokeMFAChange
					live++
				}
			}
			for _, client := range []identity.ClientKind{identity.ClientWeb, identity.ClientMobile} {
				want[e.foreignSession(t, a.UserID, client)] = identity.RevokeMFAChange
				live++
			}
			other := e.activeUser(t, "bora@example.com")
			theirs, _ := e.login(t, other.Email, identity.ClientWeb)
			before := e.session(t, a.UserID, a.SessionID)

			r, err := change(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			e.wantSessions(t, "after the change", a.UserID, want)
			e.wantSessions(t, "another account's", other.ID, map[uuid.UUID]identity.RevokeReason{theirs.Session.ID: open})
			after := e.session(t, a.UserID, a.SessionID)
			if r.Token == "" || !bytes.Equal(after.TokenHash, token.Hash(r.Token)) || bytes.Equal(after.TokenHash, before.TokenHash) {
				t.Fatal("the current session did not get the token of the answer")
			}
			if r.Client != before.ClientKind || !r.AbsoluteExpiresAt.Equal(before.AbsoluteExpiresAt) || !after.AbsoluteExpiresAt.Equal(before.AbsoluteExpiresAt) ||
				!after.IdleExpiresAt.Equal(before.IdleExpiresAt) || !after.CreatedAt.Equal(before.CreatedAt) {
				t.Fatalf("the current session changed: %v → %v", before.AbsoluteExpiresAt, after.AbsoluteExpiresAt)
			}

			records := e.audit.of(string(tc.action))
			last := records[len(records)-1]
			if last.Outcome != audit.Success || last.Metadata["sessions_revoked"] != live {
				t.Fatalf("record %+v, want sessions_revoked %d", last, live)
			}
			all, err := json.Marshal(e.audit.rows())
			if err != nil {
				t.Fatal(err)
			}
			hasNoSecret(t, "the audit records", string(all), r.Token)
			hasNoSecret(t, "a printed renewal", fmt.Sprintf("%v %+v %#v %s", r, r, r, r), r.Token)

			// The number is on its own once the step is off: nothing about the
			// sign-in changes any more, the token stays.
			if tc.name == smsStepOff {
				r, err := e.svc.RemovePhone(t.Context(), a, pwProof, "")
				if err != nil || r != (identity.SessionRenewal{}) {
					t.Fatalf("removing the number without the step = %v, %v; want no renewal", r, err)
				}
				if !bytes.Equal(e.session(t, a.UserID, a.SessionID).TokenHash, after.TokenHash) {
					t.Fatal("the session's token changed")
				}
			}
		})
	}
}

// TestSecondStep_NoChangeKeepsTheSessions: a refused change, a step that is
// already as asked and a number the sign-in does not use leave every session
// and its token alone.
func TestSecondStep_NoChangeKeepsTheSessions(t *testing.T) {
	t.Parallel()
	e, f := smsEnv(t)
	ctx := t.Context()
	u := e.activeUser(t, "ada@example.com")
	_, a := e.login(t, u.Email, identity.ClientWeb)
	other, _ := e.login(t, u.Email, identity.ClientMobile)
	hash := e.session(t, u.ID, a.SessionID).TokenHash
	kept := func(when string) {
		t.Helper()
		e.wantSessions(t, when, u.ID, map[uuid.UUID]identity.RevokeReason{a.SessionID: open, other.Session.ID: open})
		if !bytes.Equal(e.session(t, u.ID, a.SessionID).TokenHash, hash) {
			t.Fatalf("%s: the current session has another token", when)
		}
	}
	unchanged := func(when string, r identity.SessionRenewal, err error) {
		t.Helper()
		if err != nil || r != (identity.SessionRenewal{}) {
			t.Fatalf("%s = %v, %v; want no renewal", when, r, err)
		}
		kept(when)
	}
	wrong := identity.ReauthProof{Password: "Yanlis-Parola-Deneme-1"}

	r, err := e.svc.DisableSMSMFA(ctx, a, pwProof, "")
	unchanged("turning the step off that is off", r, err)
	if _, err := e.svc.StartPhoneVerification(ctx, a, testPhone, pwProof, ""); err != nil {
		t.Fatal(err)
	}
	e.sendSMS(t)
	_, r, err = e.svc.ConfirmPhoneVerification(ctx, a, lastSMSCode(t, f, testPhone))
	unchanged("the first number", r, err)
	problemtest.WantErr(t, renewErr(e.svc.EnableSMSMFA(ctx, a, wrong)), identity.ErrReauthFailed)
	kept("after a wrong proof for the SMS step")
	enr, err := e.svc.EnrollTOTP(ctx, a, pwProof)
	if err != nil {
		t.Fatal(err)
	}
	kept("after an enrollment that is not confirmed")
	_, r, err = e.svc.ConfirmTOTP(ctx, a, totpCode(t, enr.Secret, e.clk.Now()), wrong, "")
	problemtest.WantErr(t, renewErr(r, err), identity.ErrReauthFailed)
	kept("after a wrong proof for TOTP")

	if r, err = e.svc.EnableSMSMFA(ctx, a, pwProof); err != nil {
		t.Fatal(err)
	}
	other.Session.ID = e.foreignSession(t, u.ID, identity.ClientMobile)
	hash = token.Hash(r.Token)
	n := len(e.audit.of(string(authz.IdentitySmsMfaEnable)))
	r, err = e.svc.EnableSMSMFA(ctx, a, pwProof)
	if err != nil || r != (identity.SessionRenewal{}) || e.liveSessions(t, u.ID) != 2 ||
		!bytes.Equal(e.session(t, u.ID, a.SessionID).TokenHash, hash) || len(e.audit.of(string(authz.IdentitySmsMfaEnable))) != n {
		t.Fatalf("turning the step on that is on = %v, %v with %d sessions; want no change", r, err, e.liveSessions(t, u.ID))
	}
}

// TestSecondStep_TheSameChangeTwice: the SMS step turned on by two requests
// at once: the one that comes second finds it on and leaves the first one's
// token alone.
func TestSecondStep_TheSameChangeTwice(t *testing.T) {
	t.Parallel()
	e := newReauthEnv(t)
	u := e.activeUser(t, "ada@example.com")
	_, a := e.login(t, u.Email, identity.ClientWeb)
	e.verifiedPhone(t, e.sms, a, testPhone)
	var first identity.SessionRenewal
	e.lock.armAfter(1, func() { // the first lock accepts the proof, the second writes
		var err error
		if first, err = e.svc.EnableSMSMFA(t.Context(), a, pwProof); err != nil {
			t.Error(err)
		}
	})
	second, err := e.svc.EnableSMSMFA(t.Context(), a, pwProof)
	if err != nil || second != (identity.SessionRenewal{}) {
		t.Fatalf("the second request = %v, %v; want no change", second, err)
	}
	if first.Token == "" || !bytes.Equal(e.session(t, u.ID, a.SessionID).TokenHash, token.Hash(first.Token)) {
		t.Fatal("the session does not have the first request's token")
	}
	if n := len(e.audit.of(string(authz.IdentitySmsMfaEnable))); n != 1 {
		t.Fatalf("%d records, want one", n)
	}
}

// TestSecondStep_EndedSessionChangesNothing: a session that ends, or gets
// another token, while its request is under way decides nothing about the
// account: 401, and no session stays open or gets a token by it. (What the
// transaction wrote before is rolled back: TestSessionCleanup_Postgres.)
func TestSecondStep_EndedSessionChangesNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range credentialCases() {
		for how, end := range map[string]func(e *reauthEnv, a authz.Actor) error{
			"ended": func(e *reauthEnv, a authz.Actor) error {
				_, err := e.store.RevokeSession(context.Background(), a.UserID, a.SessionID, e.clk.Now(), identity.RevokeLogout)
				return err
			},
			"renewed": func(e *reauthEnv, a authz.Actor) error {
				s, err := e.store.Session(context.Background(), a.SessionID)
				if err != nil {
					return err
				}
				if ok, err := e.store.RotateSessionToken(context.Background(), a.UserID, a.SessionID, s.TokenHash, token.Hash("renewed")); !ok || err != nil {
					return fmt.Errorf("rotate = %v, %w", ok, err)
				}
				return nil
			},
		} {
			t.Run(tc.name+"/"+how, func(t *testing.T) {
				t.Parallel()
				e := newReauthEnv(t)
				a, change := tc.setup(t, e, "ada@example.com")
				other := e.foreignSession(t, a.UserID, identity.ClientWeb)
				tasks := len(e.q.Tasks())
				ran := false
				e.lock.armAfter(tc.locksBeforeTheWrite(), func() {
					ran = true
					if err := end(e, a); err != nil {
						t.Error(err)
					}
				})
				r, err := change(t.Context())
				if !ran {
					t.Fatalf("the account was not locked: %v", err)
				}
				problemtest.WantErr(t, err, identity.ErrUnauthenticated)
				if r != (identity.SessionRenewal{}) {
					t.Fatal("a refused change answered a token")
				}
				if s := e.session(t, a.UserID, other); s.RevokedAt != nil {
					t.Fatal("a session that had ended closed another one")
				}
				if len(e.q.Tasks()) != tasks {
					t.Fatal("a notice of the refused change went out")
				}
			})
		}
	}
}

// TestSignIn_SecondStepChangedMeanwhile (BE-302): a sign-in whose last factor
// was accepted before the second step changed opens no session after it:
// the change closed every session of the account, and this one belongs to
// them. It answers like a wrong password or a wrong code; a new sign-in works
// by the account's rules of now.
func TestSignIn_SecondStepChangedMeanwhile(t *testing.T) {
	t.Parallel()
	const email = "ada@example.com"
	type signIn func(ctx context.Context) (identity.LoginResult, error)
	password := func(e *reauthEnv) signIn {
		return func(ctx context.Context) (identity.LoginResult, error) {
			return e.svc.CreateSession(ctx, authz.Anonymous(), identity.Login{Email: email, Password: goodPassword, Client: identity.ClientWeb})
		}
	}
	second := func(e *reauthEnv, in identity.MFALogin) signIn {
		return func(ctx context.Context) (identity.LoginResult, error) {
			return e.svc.CompleteMFALogin(ctx, authz.Anonymous(), in)
		}
	}
	smsStep := func(t *testing.T, e *reauthEnv, f *smsfake.Fake) signIn {
		t.Helper()
		ch := e.passwordStep(t, email, identity.ClientWeb)
		if _, err := e.svc.SendMFALoginSMS(t.Context(), authz.Anonymous(), ch.ID); err != nil {
			t.Fatal(err)
		}
		e.sendSMS(t)
		return second(e, identity.MFALogin{ChallengeID: ch.ID, SMSCode: lastSMSCode(t, f, testPhone)})
	}
	for _, tc := range []struct {
		name string
		skip int // locks the sign-in takes before the one that opens the session
		want error
		// setup makes the account and returns the sign-in and the change.
		setup func(t *testing.T, e *reauthEnv) (authz.Actor, signIn, func(ctx context.Context) error)
	}{
		{"password, TOTP turned on", 0, identity.ErrInvalidCredentials, func(t *testing.T, e *reauthEnv) (authz.Actor, signIn, func(context.Context) error) {
			a, change := secondStepChanges()[0].setup(t, e, email)
			return a, password(e), func(ctx context.Context) error { return renewErr(change(ctx)) }
		}},
		{"password, SMS step turned on", 0, identity.ErrInvalidCredentials, func(t *testing.T, e *reauthEnv) (authz.Actor, signIn, func(context.Context) error) {
			a, change := secondStepChanges()[4].setup(t, e, email)
			return a, password(e), func(ctx context.Context) error { return renewErr(change(ctx)) }
		}},
		{"recovery code, codes replaced", 0, identity.ErrMFALoginFailed, func(t *testing.T, e *reauthEnv) (authz.Actor, signIn, func(context.Context) error) {
			_, a, secret, codes := e.mfaUser(t, email)
			ch := e.passwordStep(t, email, identity.ClientWeb)
			return a, second(e, identity.MFALogin{ChallengeID: ch.ID, RecoveryCode: codes[0]}), func(ctx context.Context) error {
				_, r, err := e.svc.RegenerateRecoveryCodes(ctx, a, identity.ReauthProof{TOTPCode: e.nextCode(t, secret)})
				return renewErr(r, err)
			}
		}},
		{"TOTP code, another authenticator", 0, identity.ErrMFALoginFailed, func(t *testing.T, e *reauthEnv) (authz.Actor, signIn, func(context.Context) error) {
			_, a, secret, _ := e.mfaUser(t, email)
			c := e.startChange(t, a, byCode(e.nextCode(t, secret)))
			ch := e.passwordStep(t, email, identity.ClientWeb)
			return a, second(e, identity.MFALogin{ChallengeID: ch.ID, TOTPCode: e.nextCode(t, secret)}), func(ctx context.Context) error {
				_, r, err := e.svc.ConfirmTOTPChange(ctx, a, totpCode(t, c.Secret, e.clk.Now()), pwProof)
				return renewErr(r, err)
			}
		}},
		{"TOTP code, SMS step turned on", 0, identity.ErrMFALoginFailed, func(t *testing.T, e *reauthEnv) (authz.Actor, signIn, func(context.Context) error) {
			_, a, secret, _ := e.mfaUser(t, email)
			e.clk.Advance(time.Minute)
			if _, err := e.svc.StartPhoneVerification(t.Context(), a, testPhone, identity.ReauthProof{TOTPCode: totpCode(t, secret, e.clk.Now())}, ""); err != nil {
				t.Fatal(err)
			}
			e.sendSMS(t)
			if _, _, err := e.svc.ConfirmPhoneVerification(t.Context(), a, lastSMSCode(t, e.sms, testPhone)); err != nil {
				t.Fatal(err)
			}
			e.clk.Advance(time.Minute)
			ch := e.passwordStep(t, email, identity.ClientWeb)
			return a, second(e, identity.MFALogin{ChallengeID: ch.ID, TOTPCode: totpCode(t, secret, e.clk.Now())}), func(ctx context.Context) error {
				return renewErr(e.svc.EnableSMSMFA(ctx, a, identity.ReauthProof{TOTPCode: e.nextCode(t, secret)}))
			}
		}},
		{"SMS code, step turned off", 0, identity.ErrMFALoginFailed, func(t *testing.T, e *reauthEnv) (authz.Actor, signIn, func(context.Context) error) {
			a, change := secondStepChanges()[5].setup(t, e, email)
			return a, smsStep(t, e, e.sms), func(ctx context.Context) error { return renewErr(change(ctx)) }
		}},
		{"SMS code, number removed", 0, identity.ErrMFALoginFailed, func(t *testing.T, e *reauthEnv) (authz.Actor, signIn, func(context.Context) error) {
			a, change := secondStepChanges()[6].setup(t, e, email)
			return a, smsStep(t, e, e.sms), func(ctx context.Context) error { return renewErr(change(ctx)) }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newReauthEnv(t)
			a, in, change := tc.setup(t, e)
			ran := false
			e.lock.armAfter(tc.skip, func() {
				ran = true
				if err := change(t.Context()); err != nil {
					t.Error(err)
				}
			})
			res, err := in(t.Context())
			if !ran {
				t.Fatalf("the account was not locked: %v", err)
			}
			problemtest.WantErr(t, err, tc.want)
			if res.Token != "" || e.liveSessions(t, a.UserID) != 1 || e.session(t, a.UserID, a.SessionID).RevokedAt != nil {
				t.Fatalf("%d live sessions after the change, want the one that made it", e.liveSessions(t, a.UserID))
			}
			if res, err := e.signInCarrying(t, authz.Anonymous(), email, goodPassword, identity.ClientWeb); err != nil || res.Token == "" && !res.MFARequired {
				t.Fatalf("a new sign-in = %v", err)
			}
		})
	}
}

// TestSignIn_LastRecoveryCode: using a code is no change of the second step,
// also when it was the last one.
func TestSignIn_LastRecoveryCode(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u, _, _, codes := e.mfaUser(t, "ada@example.com")
	for _, c := range codes {
		e.clk.Advance(time.Hour)
		e.loginMFA(t, u.Email, c)
	}
	if left, err := e.store.RecoveryCodesLeft(t.Context(), u.ID); err != nil || left != 0 {
		t.Fatalf("%d codes left (%v)", left, err)
	}
}

// TestRevokeMyOtherSessions (BE-302): every session of the account but the
// caller's ends as a sign-out, on every kind of client; another account's
// stay, the caller's keeps its token, and each call leaves one record with
// what it closed.
func TestRevokeMyOtherSessions(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	u, v := e.activeUser(t, "ada@example.com"), e.activeUser(t, "bora@example.com")
	mine, a := e.login(t, u.Email, identity.ClientMobile)
	web, _ := e.login(t, u.Email, identity.ClientWeb)
	phone, _ := e.login(t, u.Email, identity.ClientMobile)
	theirs, _ := e.login(t, v.Email, identity.ClientWeb)
	sessions := map[uuid.UUID]identity.RevokeReason{mine.Session.ID: open, web.Session.ID: open, phone.Session.ID: open}

	problemtest.WantErr(t, e.svc.RevokeMyOtherSessions(ctx, authz.Anonymous(), pwProof), authz.ErrForbidden)
	problemtest.WantErr(t, e.svc.RevokeMyOtherSessions(ctx, a, identity.ReauthProof{}), identity.ErrReauthRequired)
	e.wantSessions(t, "without a proof", u.ID, sessions)

	records := func() (ok []audit.Event) {
		for _, r := range e.audit.of(string(authz.IdentitySessionRevokeOthers)) {
			if r.Outcome == audit.Success {
				ok = append(ok, r)
			}
		}
		return ok
	}
	sessions[web.Session.ID], sessions[phone.Session.ID] = identity.RevokeLogout, identity.RevokeLogout
	for i, closed := range []int{2, 0} {
		if err := e.svc.RevokeMyOtherSessions(ctx, a, pwProof); err != nil {
			t.Fatal(err)
		}
		e.wantSessions(t, "after the call", u.ID, sessions)
		ok := records()
		if len(ok) != i+1 || ok[i].Metadata["sessions_revoked"] != closed || ok[i].Metadata[audit.MetaReauth] != "password" ||
			ok[i].ActorUserID == nil || *ok[i].ActorUserID != u.ID || ok[i].ResourceID == nil || *ok[i].ResourceID != u.ID {
			t.Fatalf("call %d: records %+v, want sessions_revoked %d", i+1, ok, closed)
		}
	}
	e.wantSessions(t, "another account's", v.ID, map[uuid.UUID]identity.RevokeReason{theirs.Session.ID: open})
	if !bytes.Equal(e.session(t, u.ID, a.SessionID).TokenHash, token.Hash(mine.Token)) {
		t.Fatal("the current session got another token")
	}
}

// TestRevokeMySession (BE-321): the session named by the request ends as a
// sign-out, the account's others stay and the caller's keeps its token. The
// proof comes first: without the right one nothing closes, and the refusal is
// the same whoever has the session and whether there is one.
func TestRevokeMySession(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	u, v := e.activeUser(t, "ada@example.com"), e.activeUser(t, "bora@example.com")
	mine, a := e.login(t, u.Email, identity.ClientMobile)
	web, _ := e.login(t, u.Email, identity.ClientWeb)
	phone, _ := e.login(t, u.Email, identity.ClientMobile)
	theirs, _ := e.login(t, v.Email, identity.ClientWeb)
	unknown := uuid.NewV7()
	sessions := map[uuid.UUID]identity.RevokeReason{mine.Session.ID: open, web.Session.ID: open, phone.Session.ID: open}
	check := func(when string) {
		t.Helper()
		e.wantSessions(t, when, u.ID, sessions)
		e.wantSessions(t, when+", another account's", v.ID, map[uuid.UUID]identity.RevokeReason{theirs.Session.ID: open})
		if !bytes.Equal(e.session(t, u.ID, a.SessionID).TokenHash, token.Hash(mine.Token)) {
			t.Fatalf("%s: the current session got another token", when)
		}
	}
	problemtest.WantErr(t, e.svc.RevokeMySession(ctx, authz.Anonymous(), web.Session.ID, pwProof), authz.ErrForbidden)

	for name, refused := range map[string]struct {
		proof identity.ReauthProof
		want  error
	}{
		"without a proof":    {identity.ReauthProof{}, identity.ErrReauthRequired},
		"with a wrong proof": {identity.ReauthProof{Password: "Yanlis-Parola-Deneme-1"}, identity.ErrReauthFailed},
	} {
		for _, id := range []uuid.UUID{web.Session.ID, theirs.Session.ID, unknown} {
			before, failures := len(e.audit.rows()), e.failures(t, u.ID)
			problemtest.WantErr(t, e.svc.RevokeMySession(ctx, a, id, refused.proof), refused.want)
			audittest.WantDenied(t, e.audit.rows()[before:], deniedRow(authz.IdentitySessionRevokeOwn, u.ID, "session", &id, nil))
			counted := map[bool]int{true: 1}[errors.Is(refused.want, identity.ErrReauthFailed)]
			if n := e.failures(t, u.ID); n != failures+counted {
				t.Fatalf("%s: %d failures counted, want %d", name, n-failures, counted)
			}
		}
		check(name)
	}

	rows := func() []audittest.Row {
		var out []audittest.Row
		for _, r := range e.audit.rows() {
			if r.Action == string(authz.IdentitySessionRevokeOwn) && r.Outcome == audittest.Success {
				out = append(out, r)
			}
		}
		return out
	}
	for _, id := range []uuid.UUID{theirs.Session.ID, unknown} {
		problemtest.WantErr(t, e.svc.RevokeMySession(ctx, a, id, pwProof), identity.ErrNotFound)
	}
	check("after a session that is not the caller's")
	if n := len(rows()); n != 0 {
		t.Fatalf("%d records before anything closed", n)
	}

	sessions[web.Session.ID] = identity.RevokeLogout
	for range 2 { // the second time it has ended already
		if err := e.svc.RevokeMySession(ctx, a, web.Session.ID, pwProof); err != nil {
			t.Fatal(err)
		}
		check("after the call")
		r := rows()
		if len(r) != 1 || r[0].Metadata[audittest.MetaReauth] != "password" || r[0].ResourceType != "session" ||
			r[0].ResourceID == nil || *r[0].ResourceID != web.Session.ID || r[0].ActorUserID == nil || *r[0].ActorUserID != u.ID {
			t.Fatalf("records %+v, want the one that closed the session", r)
		}
	}

	// The current session may be named; it stands for nothing afterwards, and
	// no proof is looked at for it.
	if err := e.svc.RevokeMySession(ctx, a, a.SessionID, pwProof); err != nil {
		t.Fatal(err)
	}
	sessions[mine.Session.ID] = identity.RevokeLogout
	check("after the current session")
	n, failures := len(e.audit.rows()), e.failures(t, u.ID)
	for _, p := range []identity.ReauthProof{pwProof, {Password: "Yanlis-Parola-Deneme-1"}} {
		problemtest.WantErr(t, e.svc.RevokeMySession(ctx, a, phone.Session.ID, p), identity.ErrUnauthenticated)
	}
	check("after the calls of an ended session")
	if e.failures(t, u.ID) != failures || len(e.audit.rows()) != n {
		t.Fatal("the proof of an ended session was checked")
	}
}
