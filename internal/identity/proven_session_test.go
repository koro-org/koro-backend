package identity_test

import (
	"errors"
	"net/http"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit/audittest"
	"koro/internal/authz"
	"koro/internal/identity"
)

// BE-322: an R operation writes only while the session of its request is
// open. The one check is identity's (holdSession), in the writing transaction
// of its own operations (whileProven) and of the other modules' (Verify).

// sessionEnds are the ends of a session, as they are in its row at now.
var sessionEnds = map[string]func(s *identity.Session, now time.Time){
	"revoked": func(s *identity.Session, now time.Time) {
		s.RevokedAt, s.RevokeReason = &now, identity.RevokeLogout
	},
	"idle too long": func(s *identity.Session, now time.Time) { s.IdleExpiresAt = now },
	"past its lifetime": func(s *identity.Session, now time.Time) {
		s.IdleExpiresAt, s.AbsoluteExpiresAt = now, now
	},
}

// advance moves the clock by d while the holder of a's session goes on using
// it: the session is as good as a new one afterwards.
func (e *env) advance(t *testing.T, a authz.Actor, d time.Duration) {
	t.Helper()
	e.clk.Advance(d)
	s, now := e.session(t, a.UserID, a.SessionID), e.clk.Now()
	s.LastSeenAt, s.IdleExpiresAt, s.AbsoluteExpiresAt = now, now.Add(time.Hour), now.Add(time.Hour)
	e.store.PutSession(s)
}

// sessionEnded calls op with the right proof while its session ends as change
// does, named name, between the proof's check and the operation's write: 401
// and nothing else, no record of any action, no failure counted, nobody told,
// no link issued. The session is then put back.
func (op rOperation) sessionEnded(t *testing.T, e *reauthEnv, name string, change func(s *identity.Session, now time.Time)) {
	t.Helper()
	e.advance(t, op.actor, 24*time.Hour)
	before := e.session(t, op.actor.UserID, op.actor.SessionID)
	after := before
	change(&after, e.clk.Now())
	skip := 1 // the first lock clears the failure counter with the accepted proof
	if op.writeOnly {
		skip = 0
	}
	ran := false
	e.lock.armAfter(skip, func() {
		ran = true
		e.store.PutSession(after)
	})
	n, tasks, events := len(e.audit.rows()), len(e.q.Tasks()), len(e.out.Events())
	err := op.call(t.Context(), op.good())
	if !ran {
		t.Fatalf("%s: the account's row was not locked for the write (%v)", op.denied.Action, err)
	}
	if !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatalf("%s, session %s meanwhile: err %v, want %v", op.denied.Action, name, err, identity.ErrUnauthenticated)
	}
	wantStatus(t, err, http.StatusUnauthorized)
	if rows := e.audit.rows()[n:]; len(rows) != 0 {
		t.Fatalf("%s, session %s meanwhile: %d records, want none: %+v", op.denied.Action, name, len(rows), rows)
	}
	if f := e.failures(t, op.actor.UserID); f != 0 {
		t.Fatalf("%s, session %s meanwhile: failed_logins=%d; the proof was right", op.denied.Action, name, f)
	}
	if len(e.q.Tasks()) != tasks || len(e.out.Events()) != events {
		t.Fatalf("%s, session %s meanwhile: a notice or a link went out", op.denied.Action, name)
	}
	e.store.PutSession(before)
}

// TestVerify_SessionOverBeforeTheWrite (BE-322): an R operation of another
// module whose session ends between the proof and the write, by any of the
// operations that end sessions, writes nothing and answers 401; one whose
// session only got a new credential goes on. The session is the one the
// request came with: no other open session of the account stands in for it.
func TestVerify_SessionOverBeforeTheWrite(t *testing.T) {
	t.Parallel()
	const reason = "no longer needed for the pilot"
	ended := identity.ErrUnauthenticated
	for _, tc := range []struct {
		name  string
		actor func(a, boss authz.Actor) authz.Actor // as the request brought it (nil: a's own session)
		// meanwhile runs between the proof and the write; other is another
		// session of a's account, boss another administrator.
		meanwhile func(t *testing.T, s *staffEnv, a, other, boss authz.Actor, secret string) error
		want      error
	}{
		{name: "nothing"},
		{name: "signed out", want: ended, meanwhile: func(t *testing.T, s *staffEnv, a, _, _ authz.Actor, _ string) error {
			return s.svc.DeleteCurrentSession(t.Context(), a)
		}},
		{name: "revoked from another session", want: ended, meanwhile: func(t *testing.T, s *staffEnv, a, other, _ authz.Actor, secret string) error {
			return s.svc.RevokeMySession(t.Context(), other, a.SessionID, identity.ReauthProof{TOTPCode: s.nextCode(t, secret)})
		}},
		{name: "every other session revoked", want: ended, meanwhile: func(t *testing.T, s *staffEnv, _, other, _ authz.Actor, secret string) error {
			return s.svc.RevokeMyOtherSessions(t.Context(), other, identity.ReauthProof{TOTPCode: s.nextCode(t, secret)})
		}},
		{name: "revoked by an administrator", want: ended, meanwhile: func(t *testing.T, s *staffEnv, a, _, boss authz.Actor, _ string) error {
			// Four eyes: a holds a platform role.
			for _, by := range []authz.Actor{boss, s.admin(t, "admin-c@koro.test")} {
				if _, err := s.svc.RevokeUserSessions(t.Context(), by, a.UserID, reason); err != nil {
					return err
				}
			}
			return nil
		}},
		{name: "platform role revoked", want: ended, meanwhile: func(t *testing.T, s *staffEnv, a, _, boss authz.Actor, _ string) error {
			ras, err := s.store.RoleAssignments(t.Context(), identity.RoleQuery{Role: authz.PlatformModerator, Limit: 2})
			if err != nil || len(ras) != 1 || ras[0].UserID != a.UserID {
				t.Fatalf("roles of the operator = %+v, %v", ras, err)
			}
			_, err = s.svc.RevokePlatformRole(t.Context(), boss, ras[0].ID, reason, proof)
			return err
		}},
		{name: "revoked by another module", want: ended, meanwhile: func(t *testing.T, s *staffEnv, a, _, _ authz.Actor, _ string) error {
			_, err := s.svc.RevokeAll(t.Context(), a.UserID, identity.RevokeAdmin)
			return err
		}},
		{name: "expired", want: ended, meanwhile: func(_ *testing.T, s *staffEnv, _, _, _ authz.Actor, _ string) error {
			s.clk.Advance(31 * time.Minute)
			return nil
		}},
		{name: "another session revoked", meanwhile: func(t *testing.T, s *staffEnv, a, other, _ authz.Actor, secret string) error {
			return s.svc.RevokeMySession(t.Context(), a, other.SessionID, identity.ReauthProof{TOTPCode: s.nextCode(t, secret)})
		}},
		{name: "stepped up", meanwhile: func(t *testing.T, s *staffEnv, a, _, _ authz.Actor, secret string) error {
			return renewErr(s.svc.VerifyMFA(t.Context(), a, s.nextCode(t, secret)))
		}},
		{name: "second step changed in the session", meanwhile: func(t *testing.T, s *staffEnv, a, _, _ authz.Actor, secret string) error {
			_, _, err := s.svc.RegenerateRecoveryCodes(t.Context(), a, identity.ReauthProof{TOTPCode: s.nextCode(t, secret)})
			return err
		}},
		{name: "without a session", want: ended, actor: func(a, _ authz.Actor) authz.Actor {
			a.SessionID = uuid.Nil()
			return a
		}},
		{name: "with an unknown session", want: ended, actor: func(a, _ authz.Actor) authz.Actor {
			a.SessionID = uuid.NewV7()
			return a
		}},
		{name: "with another account's session", want: ended, actor: func(a, boss authz.Actor) authz.Actor {
			a.SessionID = boss.SessionID
			return a
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newReauthEnv(t)
			s := &staffEnv{env: e.env}
			boss := s.admin(t, "admin-b@koro.test")
			a := s.admin(t, "moderator@koro.test", authz.PlatformModerator)
			secret, _ := e.enableMFA(t, a)
			other := a
			other.SessionID = e.foreignSession(t, a.UserID, identity.ClientWeb)
			if tc.actor != nil {
				a = tc.actor(a, boss)
			}
			op := e.totpProof(t, e.portOperation(a), secret, false)
			e.clk.Advance(time.Minute) // a TOTP step after the enrolment's
			good, n := op.good(), 0
			e.lock.armAfter(1, func() {
				if tc.meanwhile != nil {
					if err := tc.meanwhile(t, s, a, other, boss, secret); err != nil {
						t.Errorf("%s: %v", tc.name, err)
					}
				}
				n = len(e.audit.rows())
			})
			if err := op.call(t.Context(), good); !errors.Is(err, tc.want) {
				t.Fatalf("operation = %v, want %v", err, tc.want)
			}
			rows := e.audit.rows()[n:]
			if tc.want != nil {
				if len(rows) != 0 {
					t.Fatalf("%d records after the session ended: %+v", len(rows), rows)
				}
				return
			}
			if len(rows) != 1 || rows[0].Action != op.denied.Action || rows[0].Outcome != audittest.Success {
				t.Fatalf("records = %+v, want the operation's", rows)
			}
		})
	}
}

// TestVerify_ProofAndSessionOver (BE-322): when the proof is over too, the
// refusal stays the proof's, with its denied record: a new password, which
// also ends the account's other sessions, answers what it did before.
func TestVerify_ProofAndSessionOver(t *testing.T) {
	t.Parallel()
	e := newReauthEnv(t)
	e.activeUser(t, "both@example.com")
	_, a := e.login(t, "both@example.com", identity.ClientMobile)
	_, other := e.login(t, "both@example.com", identity.ClientWeb)
	op := e.password(e.portOperation(a))
	n := 0
	e.lock.armAfter(1, func() {
		if err := renewErr(e.svc.ChangePassword(t.Context(), other, identity.PasswordChange{CurrentPassword: goodPassword, NewPassword: newPassword})); err != nil {
			t.Error(err)
		}
		n = len(e.audit.rows())
	})
	if err := op.call(t.Context(), op.good()); !errors.Is(err, identity.ErrReauthFailed) {
		t.Fatalf("operation = %v, want %v", err, identity.ErrReauthFailed)
	}
	if s := e.session(t, a.UserID, a.SessionID); s.RevokedAt == nil {
		t.Fatal("the password change left the session open")
	}
	audittest.WantDenied(t, e.audit.rows()[n:], op.denied)
}

// TestRevokeAll_LocksTheAccountFirst (BE-322): it takes the account's row
// before it closes a session, the order of the R operations.
func TestRevokeAll_LocksTheAccountFirst(t *testing.T) {
	t.Parallel()
	e := newReauthEnv(t)
	e.activeUser(t, "order@example.com")
	_, a := e.login(t, "order@example.com", identity.ClientMobile)
	locked := false
	e.lock.arm(func() { locked = e.session(t, a.UserID, a.SessionID).RevokedAt == nil })
	if n, err := e.svc.RevokeAll(t.Context(), a.UserID, identity.RevokeRoleChange); n != 1 || err != nil {
		t.Fatalf("RevokeAll = %d, %v, want 1", n, err)
	}
	if !locked {
		t.Fatal("the account's row was not locked before the session closed")
	}
}

// TestRevokeAll_UnknownAccount: an account that does not exist has no session
// to close, which is no error for the module that asks.
func TestRevokeAll_UnknownAccount(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if n, err := e.svc.RevokeAll(t.Context(), uuid.NewV7(), identity.RevokeRoleChange); n != 0 || err != nil {
		t.Fatalf("RevokeAll = %d, %v, want 0 and no error", n, err)
	}
}

// TestVerify_SystemActor (BE-322): a job has neither an account nor a
// session, so no proof of it is accepted.
func TestVerify_SystemActor(t *testing.T) {
	t.Parallel()
	e := newReauthEnv(t)
	if _, err := e.svc.Verify(t.Context(), authz.SystemActor("retention"), pwProof); !errors.Is(err, identity.ErrReauthFailed) {
		t.Fatalf("proof of a job = %v, want %v", err, identity.ErrReauthFailed)
	}
}
