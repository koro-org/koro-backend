package identity_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/problem"
	"koro/internal/platform/problem/problemtest"
	"koro/internal/platform/token"
)

// BE-320: a new password and a step-up give the session that asked for them a
// new token.

// credentialRenewal is one of these operations.
type credentialRenewal struct {
	name   string
	action authz.Action
	others identity.RevokeReason // how the account's other sessions end; open: they do not
	locks  int                   // locks of the account before the one the operation writes under
	// setup makes the account e's user and returns the operation, ready to run
	// for the session of a.
	setup func(t *testing.T, e *reauthEnv, email string) (a authz.Actor, run func(ctx context.Context) (identity.SessionRenewal, error))
}

func credentialRenewals() []credentialRenewal {
	password := func(e *reauthEnv, a authz.Actor, code func() string) func(context.Context) (identity.SessionRenewal, error) {
		return func(ctx context.Context) (identity.SessionRenewal, error) {
			return e.svc.ChangePassword(ctx, a, identity.PasswordChange{CurrentPassword: goodPassword, NewPassword: otherPassword, TOTPCode: code()})
		}
	}
	return []credentialRenewal{
		{"password", authz.IdentityPasswordChange, identity.RevokePasswordChange, 1,
			func(t *testing.T, e *reauthEnv, email string) (authz.Actor, func(context.Context) (identity.SessionRenewal, error)) {
				e.activeUser(t, email)
				_, a := e.login(t, email, identity.ClientWeb)
				return a, password(e, a, func() string { return "" })
			}},
		{"password of a TOTP account", authz.IdentityPasswordChange, identity.RevokePasswordChange, 1,
			func(t *testing.T, e *reauthEnv, email string) (authz.Actor, func(context.Context) (identity.SessionRenewal, error)) {
				_, a, secret, _ := e.mfaUser(t, email)
				return a, password(e, a, func() string { return e.nextCode(t, secret) })
			}},
		{"step-up", authz.IdentityMfaVerify, open, 0,
			func(t *testing.T, e *reauthEnv, email string) (authz.Actor, func(context.Context) (identity.SessionRenewal, error)) {
				u, a, secret, _ := e.mfaUser(t, email)
				a.SessionID, a.MFAVerified = e.foreignSession(t, u.ID, identity.ClientWeb), false
				return a, func(ctx context.Context) (identity.SessionRenewal, error) {
					return e.svc.VerifyMFA(ctx, a, e.nextCode(t, secret))
				}
			}},
		{"step-up of a verified session", authz.IdentityMfaVerify, open, 0,
			func(t *testing.T, e *reauthEnv, email string) (authz.Actor, func(context.Context) (identity.SessionRenewal, error)) {
				_, a, secret, _ := e.mfaUser(t, email)
				return a, func(ctx context.Context) (identity.SessionRenewal, error) {
					return e.svc.VerifyMFA(ctx, a, e.nextCode(t, secret))
				}
			}},
	}
}

// TestCredentialRenewal_TheSessionGoesOn: the session is the same one with a
// new token, which is in the answer alone. A new password closes the account's
// other sessions, a step-up none; another account's stay.
func TestCredentialRenewal_TheSessionGoesOn(t *testing.T) {
	t.Parallel()
	for _, tc := range credentialRenewals() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newReauthEnv(t)
			a, run := tc.setup(t, e, "ada@example.com")
			for _, client := range []identity.ClientKind{identity.ClientWeb, identity.ClientMobile} {
				e.foreignSession(t, a.UserID, client)
			}
			want, live := map[uuid.UUID]identity.RevokeReason{}, 0
			for _, s := range e.sessionsOf(t, a.UserID) {
				if want[s.ID] = s.RevokeReason; s.RevokedAt == nil && s.ID != a.SessionID {
					want[s.ID] = tc.others
					live++
				}
			}
			other := e.activeUser(t, "bora@example.com")
			theirs, _ := e.login(t, other.Email, identity.ClientWeb)
			before := e.session(t, a.UserID, a.SessionID)

			r, err := run(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			e.wantSessions(t, "after the operation", a.UserID, want)
			e.wantSessions(t, "another account's", other.ID, map[uuid.UUID]identity.RevokeReason{theirs.Session.ID: open})
			after := e.session(t, a.UserID, a.SessionID)
			if r.Token == "" || !bytes.Equal(after.TokenHash, token.Hash(r.Token)) || bytes.Equal(after.TokenHash, before.TokenHash) {
				t.Fatal("the current session did not get the token of the answer")
			}
			if r.Client != before.ClientKind || !r.AbsoluteExpiresAt.Equal(before.AbsoluteExpiresAt) || !after.AbsoluteExpiresAt.Equal(before.AbsoluteExpiresAt) ||
				!after.IdleExpiresAt.Equal(before.IdleExpiresAt) || !after.CreatedAt.Equal(before.CreatedAt) {
				t.Fatalf("the current session changed: %v → %v", before.AbsoluteExpiresAt, after.AbsoluteExpiresAt)
			}
			if verified := after.MFAVerifiedAt != nil; verified != (before.MFAVerifiedAt != nil || tc.action == authz.IdentityMfaVerify) {
				t.Fatalf("the current session MFA-verified: %v", verified)
			}

			records := e.audit.of(string(tc.action))
			last := records[len(records)-1]
			if last.Outcome != audit.Success || (tc.action == authz.IdentityPasswordChange && last.Metadata["sessions_revoked"] != live) {
				t.Fatalf("record %+v, want a success (sessions_revoked %d)", last, live)
			}
			all, err := json.Marshal(e.audit.rows())
			if err != nil {
				t.Fatal(err)
			}
			hasNoSecret(t, "the audit records", string(all), r.Token)
			hasNoSecret(t, "a printed renewal", fmt.Sprintf("%v %+v %#v %s", r, r, r, r), r.Token)
		})
	}
}

// TestCredentialRenewal_OneTransaction: the session gets its token in the
// transaction that locks the account and writes the rest: with a new password
// the end of the other proofs, with a step-up the session's MFA mark.
func TestCredentialRenewal_OneTransaction(t *testing.T) {
	t.Parallel()
	for name, with := range map[string]string{"password": "e-mail links", "step-up": "session raised"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, _, st := newTxEnv(t)
			_, a, secret, _ := e.mfaUser(t, "ada@example.com")
			code := e.nextCode(t, secret)
			st.txs = map[string]any{}
			var err error
			if name == "password" {
				_, err = e.svc.ChangePassword(t.Context(), a, identity.PasswordChange{CurrentPassword: goodPassword, NewPassword: otherPassword, TOTPCode: code})
			} else {
				_, err = e.svc.VerifyMFA(t.Context(), a, code)
			}
			if err != nil {
				t.Fatal(err)
			}
			if tx := st.txs["session renewed"]; tx == nil || tx != st.txs[with] || tx != st.txs["account locked"] {
				t.Fatalf("transactions %v, want one", st.txs)
			}
		})
	}
}

// TestCredentialRenewal_ARefusalKeepsTheToken: whatever is refused leaves the
// account's sessions and the caller's token as they were.
func TestCredentialRenewal_ARefusalKeepsTheToken(t *testing.T) {
	t.Parallel()
	kept := func(t *testing.T, e *reauthEnv, a authz.Actor, what string, r identity.SessionRenewal, err error, want *problem.Error, hash []byte, live int) {
		t.Helper()
		problemtest.WantErr(t, err, want)
		if r != (identity.SessionRenewal{}) {
			t.Fatalf("%s: a refusal answered a token", what)
		}
		if n := e.liveSessions(t, a.UserID); n != live || !bytes.Equal(e.session(t, a.UserID, a.SessionID).TokenHash, hash) {
			t.Fatalf("%s: %d live sessions, want %d; or another token", what, n, live)
		}
	}

	t.Run("password", func(t *testing.T) {
		t.Parallel()
		e := newReauthEnv(t)
		e.smsMFAUser(t, e.sms, "ada@example.com", testPhone)
		_, a := e.login2(t, e.sms, "ada@example.com")
		e.foreignSession(t, a.UserID, identity.ClientMobile)
		hash, live := e.session(t, a.UserID, a.SessionID).TokenHash, e.liveSessions(t, a.UserID)
		code := e.changeCode(t, e.sms, a, testPhone)
		for _, tc := range []struct {
			what string
			in   identity.PasswordChange
			want *problem.Error
		}{
			{"no proof", identity.PasswordChange{NewPassword: otherPassword}, identity.ErrReauthRequired},
			{"wrong password", identity.PasswordChange{CurrentPassword: wrongPassword, NewPassword: otherPassword}, identity.ErrReauthFailed},
			{"no code of the number", identity.PasswordChange{CurrentPassword: goodPassword, NewPassword: otherPassword}, identity.ErrPhoneCodeRequired},
			{"wrong code of the number", identity.PasswordChange{CurrentPassword: goodPassword, NewPassword: otherPassword, PhoneCode: wrongCode(t, code)}, identity.ErrInvalidSMSCode},
			{"weak password", identity.PasswordChange{CurrentPassword: goodPassword, NewPassword: "kisa", PhoneCode: code}, identity.ErrWeakPassword},
			{"the same password", identity.PasswordChange{CurrentPassword: goodPassword, NewPassword: goodPassword, PhoneCode: code}, identity.ErrPasswordUnchanged},
		} {
			r, err := e.svc.ChangePassword(t.Context(), a, tc.in)
			kept(t, e, a, tc.what, r, err, tc.want, hash, live)
		}
		r, err := e.svc.ChangePassword(t.Context(), a, identity.PasswordChange{CurrentPassword: goodPassword, NewPassword: otherPassword, PhoneCode: code})
		if err != nil || r.Token == "" || e.liveSessions(t, a.UserID) != 1 {
			t.Fatalf("the change afterwards = %v, %v with %d live sessions", r, err, e.liveSessions(t, a.UserID))
		}
	})

	t.Run("step-up", func(t *testing.T) {
		t.Parallel()
		e := newReauthEnv(t)
		u, a, secret, codes := e.mfaUser(t, "ada@example.com")
		hash := e.session(t, u.ID, a.SessionID).TokenHash
		used := e.nextCode(t, secret)
		r, err := e.svc.VerifyMFA(t.Context(), a, used)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(token.Hash(r.Token), hash) {
			t.Fatal("the session kept its token")
		}
		hash = token.Hash(r.Token)
		for what, code := range map[string]string{"used code": used, "wrong code": e.wrongCode(t, secret), "recovery code": codes[0], "no code": ""} {
			r, err := e.svc.VerifyMFA(t.Context(), a, code)
			kept(t, e, a, what, r, err, identity.ErrInvalidMFACode, hash, 1)
		}
		until := e.clk.Now().Add(time.Hour)
		cur, err := e.store.User(t.Context(), u.ID)
		if err != nil {
			t.Fatal(err)
		}
		cur.LockedUntil = &until
		if err := e.store.UpdateUser(t.Context(), cur); err != nil {
			t.Fatal(err)
		}
		r, err = e.svc.VerifyMFA(t.Context(), a, e.nextCode(t, secret))
		kept(t, e, a, "locked account", r, err, problem.ErrRateLimited, hash, 1)
	})

	t.Run("step-up without TOTP", func(t *testing.T) {
		t.Parallel()
		e := newReauthEnv(t)
		u := e.activeUser(t, "ada@example.com")
		_, a := e.login(t, u.Email, identity.ClientWeb)
		hash := e.session(t, u.ID, a.SessionID).TokenHash
		r, err := e.svc.VerifyMFA(t.Context(), a, "123456")
		kept(t, e, a, "no TOTP", r, err, identity.ErrMFANotEnabled, hash, 1)
	})
}

// TestCredentialRenewal_SessionOverMeanwhile: a session that ended, or got
// another token, before the request or while it is under way gets no new one:
// 401, and the account's other sessions stay. (What the transaction wrote is
// rolled back: TestCredentialRenewal_Postgres.)
func TestCredentialRenewal_SessionOverMeanwhile(t *testing.T) {
	t.Parallel()
	for _, tc := range credentialRenewals() {
		for how, end := range map[string]func(e *reauthEnv, a authz.Actor) (bool, error){
			"ended": func(e *reauthEnv, a authz.Actor) (bool, error) {
				return e.store.RevokeSession(context.Background(), a.UserID, a.SessionID, e.clk.Now(), identity.RevokeLogout)
			},
			"renewed": func(e *reauthEnv, a authz.Actor) (bool, error) {
				s, err := e.store.Session(context.Background(), a.SessionID)
				if err != nil {
					return false, err
				}
				return e.store.RotateSessionToken(context.Background(), a.UserID, a.SessionID, s.TokenHash, token.Hash("renewed"))
			},
		} {
			for when, before := range map[string]bool{"before": true, "under way": false} {
				t.Run(tc.name+"/"+how+" "+when, func(t *testing.T) {
					t.Parallel()
					e := newReauthEnv(t)
					a, run := tc.setup(t, e, "ada@example.com")
					other := e.foreignSession(t, a.UserID, identity.ClientWeb)
					account, tasks := e.accountState(t, a.UserID).password, len(e.q.Tasks())
					came := e.session(t, a.UserID, a.SessionID)
					ran := false
					over := func() {
						ran = true
						if ok, err := end(e, a); !ok || err != nil {
							t.Errorf("%s = %v, %v", how, ok, err)
						}
					}
					if before {
						over()
					} else {
						e.lock.armAfter(tc.locks, over)
					}
					r, err := run(withCredential(t.Context(), came))
					if !ran {
						t.Fatalf("the account was not locked: %v", err)
					}
					problemtest.WantErr(t, err, identity.ErrUnauthenticated)
					if r != (identity.SessionRenewal{}) {
						t.Fatal("a refused request answered a token")
					}
					if s := e.session(t, a.UserID, other); s.RevokedAt != nil {
						t.Fatal("a session that was over closed another one")
					}
					if s := e.session(t, a.UserID, a.SessionID); how == "renewed" && !bytes.Equal(s.TokenHash, token.Hash("renewed")) {
						t.Fatal("the renewed session lost its token")
					}
					if e.accountState(t, a.UserID).password != account || len(e.q.Tasks()) != tasks {
						t.Fatal("the refused request changed the password or sent a notice")
					}
				})
			}
		}
	}
}
