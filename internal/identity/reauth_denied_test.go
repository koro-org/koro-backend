package identity_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/audit/audittest"
	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/db"
	"koro/internal/platform/problem"
	"koro/internal/platform/sms/smsfake"
)

// BE-075: identity's own R operations follow 03 §6.2 like every other
// module's (audit.ReauthFailed, BE-074). Only a verdict on the proof is
// audited: a wrong or a missing proof, and 429 once the account is locked
// or the reauth class is exhausted, is one denied reauth_failed record of
// the operation by its actor; an overloaded server (the hasher or the TOTP
// read past the request budget) writes nothing and counts nothing.
// Before BE-075 identity wrote the denied record of a wrong proof itself,
// inside the lockout counter: without reason and actor, and none at all
// for a missing proof or a 429.

// lateTOTPStore is the identity store on an overloaded database for the
// TOTP read of a re-authentication: while late is set it answers once the
// request context has ended, with the context error wrapped like a store
// error.
type lateTOTPStore struct {
	identity.Store
	late atomic.Bool
}

func (s *lateTOTPStore) TOTP(ctx context.Context, userID uuid.UUID) (identity.TOTP, bool, error) {
	if s.late.Load() {
		<-ctx.Done()
		return identity.TOTP{}, false, fmt.Errorf("identity: totp: %w", ctx.Err())
	}
	return s.Store.TOTP(ctx, userID)
}

// rows returns every accepted audit record (all actions) as audittest rows.
func (a *auditRec) rows() []audittest.Row {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]audittest.Row, len(a.events))
	for i, e := range a.events {
		out[i] = audittest.Row{Action: e.Action, Outcome: string(e.Outcome), Reason: e.Reason, ActorUserID: e.ActorUserID,
			ActorOrgID: e.ActorOrgID, SystemJob: e.SystemJob, OrgID: e.OrgID, ResourceType: e.ResourceType,
			ResourceID: e.ResourceID, Metadata: e.Metadata}
	}
	return out
}

// lockRaceStore runs the armed function right before an account's row is
// locked: the concurrent request that held the lock until then.
type lockRaceStore struct {
	identity.Store
	mu   sync.Mutex
	skip int
	next func()
}

func (s *lockRaceStore) arm(f func()) { s.armAfter(0, f) }

// armAfter is arm after the next skip locks.
func (s *lockRaceStore) armAfter(skip int, f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.skip, s.next = skip, f
}

func (s *lockRaceStore) LockUser(ctx context.Context, id uuid.UUID) (identity.User, error) {
	s.race()
	return s.Store.LockUser(ctx, id)
}

func (s *lockRaceStore) ShareLockUser(ctx context.Context, id uuid.UUID) (identity.User, error) {
	s.race()
	return s.Store.ShareLockUser(ctx, id)
}

// race runs the armed function, once.
func (s *lockRaceStore) race() {
	s.mu.Lock()
	f := s.next
	if f != nil && s.skip > 0 {
		s.skip--
		f = nil
	} else {
		s.next = nil
	}
	s.mu.Unlock()
	if f != nil {
		f()
	}
}

// reauthEnv is an identity module with the in-memory SMS adapter whose
// hasher and TOTP read can be overloaded and whose accounts can change
// between a proof's check and the operation's write.
type reauthEnv struct {
	*env
	h    *lateHasher
	totp *lateTOTPStore
	lock *lockRaceStore
	sms  *smsfake.Fake
}

func newReauthEnv(t *testing.T) *reauthEnv {
	t.Helper()
	h, lt, lr := &lateHasher{inner: sharedHasher()}, &lateTOTPStore{}, &lockRaceStore{}
	e, f := smsEnv(t, func(d *identity.Deps) {
		d.Hasher = h
		lt.Store = d.Store
		lr.Store, d.Store = lt, lr
	})
	return &reauthEnv{env: e, h: h, totp: lt, lock: lr, sms: f}
}

// failures is the lockout counter of userID.
func (e *env) failures(t *testing.T, userID uuid.UUID) int {
	t.Helper()
	u, err := e.store.User(t.Context(), userID)
	if err != nil {
		t.Fatal(err)
	}
	return u.FailedLogins
}

// wrongCode is a six-digit code that no step of the accepted window shows
// for secret at the env's time.
func (e *reauthEnv) wrongCode(t *testing.T, secret string) string {
	t.Helper()
	var window []string
	for d := -2; d <= 2; d++ {
		window = append(window, totpCode(t, secret, e.clk.Now().Add(time.Duration(d)*30*time.Second)))
	}
	for i := range 10 {
		c := fmt.Sprintf("%06d", i*111111)
		if !slices.Contains(window, c) {
			return c
		}
	}
	t.Fatal("no wrong code")
	return ""
}

// rOperation is one of identity's R operations under test.
type rOperation struct {
	call   func(ctx context.Context, p identity.ReauthProof) error
	actor  authz.Actor // whose proof and session it is
	wrong  func() identity.ReauthProof
	good   func() identity.ReauthProof
	late   func(on bool) // overloads the proof check (hasher or TOTP read)
	denied audittest.Row // the record of a refused proof
	kind   string        // metadata.reauth of the success record
	// writeOnly: only the write locks the account. The others lock it once
	// before, to clear the failure counter with the accepted proof.
	writeOnly bool
}

// password is an R operation of a password account: wrong and good
// passwords, the hasher overloaded.
func (e *reauthEnv) password(op rOperation) rOperation {
	op.wrong = func() identity.ReauthProof { return identity.ReauthProof{Password: "Yanlis-Parola-Deneme-1"} }
	op.good = func() identity.ReauthProof { return pwProof }
	op.late = func(on bool) {
		e.h.late = nil
		if on {
			e.h.late = map[string]bool{"verify": true}
		}
	}
	op.kind = "password"
	return op
}

// totpProof is an R operation of an MFA account: wrong and good codes of
// secret (with the password too when withPassword), the TOTP read
// overloaded.
func (e *reauthEnv) totpProof(t *testing.T, op rOperation, secret string, withPassword bool) rOperation {
	pw := ""
	if withPassword {
		pw = goodPassword
	}
	op.wrong = func() identity.ReauthProof {
		return identity.ReauthProof{Password: pw, TOTPCode: e.wrongCode(t, secret)}
	}
	op.good = func() identity.ReauthProof {
		return identity.ReauthProof{Password: pw, TOTPCode: totpCode(t, secret, e.clk.Now())}
	}
	op.late = e.totp.late.Store
	op.kind = "totp"
	return op
}

// run checks op (03 §6.2, BE-075):
//
//   - an overload is no verdict: the bare request deadline after the whole
//     budget (httpx: 503), no audit record of any action, nothing counted;
//   - the right proof of an account that changed before the operation
//     locked it is refused like a wrong one, and not counted (changed);
//     one of an account locked out meanwhile like any proof of a locked
//     account, and the lock stays, whether it came before the proof was
//     accepted or before the write (BE-272);
//   - the right proof of a request whose session ended before the write is
//     401, like any request without a session, and leaves no record
//     (sessionEnded; BE-322);
//   - a wrong and a missing proof are 403 identity.reauth_failed /
//     reauth_required and exactly one record each: the denied
//     reauth_failed record of the operation by its actor (no second record
//     of any action);
//   - wrong proofs until the account is locked or the reauth class is
//     exhausted: every refusal, the 429 included, is that one record;
//   - once the lock is over, the right proof is one success record naming
//     the proof's kind.
func (op rOperation) run(t *testing.T, e *reauthEnv) {
	t.Helper()
	n := len(e.audit.rows())
	op.late(true)
	audittest.Overloaded(t, func(ctx context.Context) error { return op.call(ctx, op.good()) })
	op.late(false)
	if rows := e.audit.rows()[n:]; len(rows) != 0 {
		t.Fatalf("%s: %d audit records on an overload; it is no verdict on the proof: %+v", op.denied.Action, len(rows), rows)
	}
	if f := e.failures(t, op.actor.UserID); f != 0 {
		t.Fatalf("%s: the overload counted as a wrong proof: failed_logins=%d", op.denied.Action, f)
	}

	for name, change := range accountChanges {
		op.changed(t, e, name, 0, change, identity.ErrReauthFailed)
	}
	lock := func(u *identity.User) {
		until := e.clk.Now().Add(time.Minute)
		u.FailedLogins, u.LockedUntil = 5, &until
	}
	op.changed(t, e, "locked out before the proof was accepted", 0, lock, problem.ErrRateLimited)
	if !op.writeOnly {
		op.changed(t, e, "locked out before the write", 1, lock, problem.ErrRateLimited)
	}
	for name, change := range sessionEnds {
		op.sessionEnded(t, e, name, change)
	}

	for _, refused := range []struct {
		name  string
		proof identity.ReauthProof
		want  error
	}{{"wrong proof", op.wrong(), identity.ErrReauthFailed}, {"missing proof", identity.ReauthProof{}, identity.ErrReauthRequired}} {
		n := len(e.audit.rows())
		err := op.call(t.Context(), refused.proof)
		if !errors.Is(err, refused.want) {
			t.Fatalf("%s %s: err %v, want %v", op.denied.Action, refused.name, err, refused.want)
		}
		wantStatus(t, err, http.StatusForbidden)
		audittest.WantDenied(t, e.audit.rows()[n:], op.denied)
	}

	for i := 0; ; i++ {
		if i == 10 {
			t.Fatalf("%s: no 429 after %d wrong proofs", op.denied.Action, i)
		}
		n := len(e.audit.rows())
		err := op.call(t.Context(), op.wrong())
		audittest.WantDenied(t, e.audit.rows()[n:], op.denied)
		if errors.Is(err, problem.ErrRateLimited) {
			wantStatus(t, err, http.StatusTooManyRequests)
			break
		}
		if !errors.Is(err, identity.ErrReauthFailed) {
			t.Fatalf("%s wrong proof %d: err %v", op.denied.Action, i+2, err)
		}
	}

	e.advance(t, op.actor, 16*time.Minute) // the lock (1 min) and the reauth class window (15 min) are over
	n = len(e.audit.rows())
	if err := op.call(t.Context(), op.good()); err != nil {
		t.Fatalf("%s with the right proof after the refusals: %v", op.denied.Action, err)
	}
	rows := e.audit.rows()[n:]
	if len(rows) != 1 || rows[0].Action != op.denied.Action || rows[0].Outcome != audittest.Success ||
		rows[0].Metadata[audittest.MetaReauth] != op.kind {
		t.Fatalf("%s success records = %+v, want one naming the %s proof", op.denied.Action, rows, op.kind)
	}
}

// accountChanges are what another request can do to an account while an
// operation of its holder is under way (BE-269; TOTP on or off: BE-302).
var accountChanges = map[string]func(u *identity.User){
	"TOTP on or off":   func(u *identity.User) { u.MFAEnabled = !u.MFAEnabled },
	"another password": func(u *identity.User) { u.PasswordHash = "$argon2id$another" },
	"no password":      func(u *identity.User) { u.PasswordHash = "" },
	"suspended": func(u *identity.User) {
		at := u.CreatedAt
		u.Status, u.SuspendedAt = identity.StatusSuspended, &at
	},
}

// changed calls op with the right proof while change, named name, commits
// between the proof's check and the operation's write, after skip locks of
// the account's row: the answer want, the operation's denied record and no
// other, no failure counted, nobody told, no link issued. The account is
// then put back.
func (op rOperation) changed(t *testing.T, e *reauthEnv, name string, skip int, change func(u *identity.User), want error) {
	t.Helper()
	e.advance(t, op.actor, 24*time.Hour) // a new TOTP step (a code is accepted once) and full rate limits
	before, err := e.store.User(t.Context(), op.actor.UserID)
	if err != nil {
		t.Fatal(err)
	}
	after := before
	change(&after)
	ran := false
	e.lock.armAfter(skip, func() {
		ran = true
		if err := e.store.UpdateUser(t.Context(), after); err != nil {
			t.Error(err)
		}
	})
	n, tasks, events := len(e.audit.rows()), len(e.q.Tasks()), len(e.out.Events())
	err = op.call(t.Context(), op.good())
	if !ran {
		t.Fatalf("%s: the account's row was not locked (%v)", op.denied.Action, err)
	}
	if !errors.Is(err, want) {
		t.Fatalf("%s, %s meanwhile: err %v, want %v", op.denied.Action, name, err, want)
	}
	audittest.WantDenied(t, e.audit.rows()[n:], op.denied)
	if u, err := e.store.User(t.Context(), op.actor.UserID); err != nil || u.FailedLogins != after.FailedLogins || (u.LockedUntil == nil) != (after.LockedUntil == nil) {
		t.Fatalf("%s, %s meanwhile: failed_logins=%d, locked until %v (%v); the proof was not wrong and lifts no lock",
			op.denied.Action, name, u.FailedLogins, u.LockedUntil, err)
	}
	if len(e.q.Tasks()) != tasks || len(e.out.Events()) != events {
		t.Fatalf("%s, %s meanwhile: a notice or a link went out", op.denied.Action, name)
	}
	if err := e.store.UpdateUser(t.Context(), before); err != nil {
		t.Fatal(err)
	}
}

// deniedRow is the denied record of act by actor on a resource.
func deniedRow(act authz.Action, actor uuid.UUID, resType string, resID *uuid.UUID, meta map[string]any) audittest.Row {
	return audittest.Row{Action: string(act), ActorUserID: &actor, ResourceType: resType, ResourceID: resID, Metadata: meta}
}

// phoneOperation is the R operation act, run by call, of a password account
// with a verified number.
func (e *reauthEnv) phoneOperation(t *testing.T, act authz.Action, call func(ctx context.Context, a authz.Actor, p identity.ReauthProof) error) rOperation {
	t.Helper()
	u := e.activeUser(t, "phone@example.com")
	_, a := e.login(t, "phone@example.com", identity.ClientMobile)
	e.verifiedPhone(t, e.sms, a, testPhone)
	return e.password(rOperation{actor: a,
		call:   func(ctx context.Context, p identity.ReauthProof) error { return call(ctx, a, p) },
		denied: deniedRow(act, u.ID, "user", &u.ID, nil)})
}

// startOperation is startTotpChange (BE-311) by a, u's session.
func (e *reauthEnv) startOperation(u identity.User, a authz.Actor) rOperation {
	return rOperation{actor: a,
		call: func(ctx context.Context, p identity.ReauthProof) error {
			_, err := e.svc.StartTOTPChange(ctx, a, p)
			return err
		},
		denied: deniedRow(authz.IdentityMfaChangeRequest, u.ID, "user", &u.ID, nil)}
}

func TestReauthDenied_EveryIdentityROperation(t *testing.T) {
	t.Parallel()
	goodPasswordHash() // the shared hasher outside the bubbles
	const reason = "lost the authenticator phone"
	cases := []struct {
		name  string
		setup func(t *testing.T, e *reauthEnv) rOperation
	}{
		{"changeMyPassword", func(t *testing.T, e *reauthEnv) rOperation {
			u := e.activeUser(t, "pw@example.com")
			_, a := e.login(t, "pw@example.com", identity.ClientMobile)
			return e.password(rOperation{actor: a,
				call: func(ctx context.Context, p identity.ReauthProof) error {
					return renewErr(e.svc.ChangePassword(ctx, a, identity.PasswordChange{CurrentPassword: p.Password, TOTPCode: p.TOTPCode, NewPassword: newPassword}))
				},
				denied: deniedRow(authz.IdentityPasswordChange, u.ID, "user", &u.ID, nil)})
		}},
		{"revokeMyOtherSessions", func(t *testing.T, e *reauthEnv) rOperation {
			u := e.activeUser(t, "others@example.com")
			_, a := e.login(t, "others@example.com", identity.ClientMobile)
			return e.password(rOperation{actor: a,
				call:   func(ctx context.Context, p identity.ReauthProof) error { return e.svc.RevokeMyOtherSessions(ctx, a, p) },
				denied: deniedRow(authz.IdentitySessionRevokeOthers, u.ID, "user", &u.ID, nil)})
		}},
		{"revokeMySession", func(t *testing.T, e *reauthEnv) rOperation {
			u := e.activeUser(t, "one@example.com")
			_, a := e.login(t, "one@example.com", identity.ClientMobile)
			id := e.foreignSession(t, u.ID, identity.ClientWeb)
			return e.password(rOperation{actor: a,
				call:   func(ctx context.Context, p identity.ReauthProof) error { return e.svc.RevokeMySession(ctx, a, id, p) },
				denied: deniedRow(authz.IdentitySessionRevokeOwn, u.ID, "session", &id, nil)})
		}},
		{"revokeMySession MFA account", func(t *testing.T, e *reauthEnv) rOperation {
			u, a, secret, _ := e.mfaUser(t, "onemfa@example.com")
			id := e.foreignSession(t, u.ID, identity.ClientWeb)
			return e.totpProof(t, rOperation{actor: a,
				call:   func(ctx context.Context, p identity.ReauthProof) error { return e.svc.RevokeMySession(ctx, a, id, p) },
				denied: deniedRow(authz.IdentitySessionRevokeOwn, u.ID, "session", &id, nil)}, secret, false)
		}},
		{"changeMyPassword MFA account", func(t *testing.T, e *reauthEnv) rOperation {
			u, a, secret, _ := e.mfaUser(t, "pwmfa@example.com")
			return e.totpProof(t, rOperation{actor: a,
				call: func(ctx context.Context, p identity.ReauthProof) error {
					return renewErr(e.svc.ChangePassword(ctx, a, identity.PasswordChange{CurrentPassword: p.Password, TOTPCode: p.TOTPCode, NewPassword: newPassword}))
				},
				denied: deniedRow(authz.IdentityPasswordChange, u.ID, "user", &u.ID, nil)}, secret, true)
		}},
		{"requestEmailChange", func(t *testing.T, e *reauthEnv) rOperation {
			u := e.activeUser(t, "mail@example.com")
			_, a := e.login(t, "mail@example.com", identity.ClientMobile)
			return e.password(rOperation{actor: a,
				call: func(ctx context.Context, p identity.ReauthProof) error {
					return e.svc.RequestEmailChange(ctx, a, "new-mail@example.com", p, "")
				},
				denied: deniedRow(authz.IdentityEmailChangeRequest, u.ID, "user", &u.ID, nil)})
		}},
		{"enrollTotp", func(t *testing.T, e *reauthEnv) rOperation {
			u := e.activeUser(t, "enroll@example.com")
			_, a := e.login(t, "enroll@example.com", identity.ClientMobile)
			return e.password(rOperation{actor: a,
				call: func(ctx context.Context, p identity.ReauthProof) error {
					_, err := e.svc.EnrollTOTP(ctx, a, p)
					return err
				},
				denied: deniedRow(authz.IdentityMfaEnroll, u.ID, "user", &u.ID, nil)})
		}},
		{"confirmTotp", func(t *testing.T, e *reauthEnv) rOperation {
			u := e.activeUser(t, "confirm@example.com")
			_, a := e.login(t, "confirm@example.com", identity.ClientMobile)
			enr, err := e.svc.EnrollTOTP(t.Context(), a, pwProof)
			if err != nil {
				t.Fatal(err)
			}
			return e.password(rOperation{actor: a,
				call: func(ctx context.Context, p identity.ReauthProof) error {
					_, _, err := e.svc.ConfirmTOTP(ctx, a, totpCode(t, enr.Secret, e.clk.Now()), p, "")
					return err
				},
				denied: deniedRow(authz.IdentityMfaConfirm, u.ID, "user", &u.ID, nil)})
		}},
		{"startTotpChange", func(t *testing.T, e *reauthEnv) rOperation {
			u, a, secret, _ := e.mfaUser(t, "app@example.com")
			return e.totpProof(t, e.startOperation(u, a), secret, true)
		}},
		{"startTotpChange recovery code", func(t *testing.T, e *reauthEnv) rOperation {
			u, a, secret, codes := e.mfaUser(t, "app@example.com")
			op := e.totpProof(t, e.startOperation(u, a), secret, true)
			op.wrong = func() identity.ReauthProof { return byRecovery("aaaaa-aaaaa-aaaaa-aaaaa-aaaaaa") }
			op.good = func() identity.ReauthProof { return byRecovery(codes[0]) } // the same one: a refusal leaves it unused
			op.kind = "recovery_code"
			return op
		}},
		{"confirmTotpChange", func(t *testing.T, e *reauthEnv) rOperation {
			u, a, _, _ := e.mfaUser(t, "newapp@example.com")
			row, _, err := e.store.TOTP(t.Context(), u.ID)
			if err != nil {
				t.Fatal(err)
			}
			const secret = "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"
			sealed, err := testEnvelope().Seal(t.Context(), identity.TOTPSecretPurpose(u.ID), []byte(secret))
			if err != nil {
				t.Fatal(err)
			}
			op := e.password(rOperation{actor: a,
				call: func(ctx context.Context, p identity.ReauthProof) error {
					_, _, err := e.svc.ConfirmTOTPChange(ctx, a, totpCode(t, secret, e.clk.Now()), p)
					return err
				},
				denied: deniedRow(authz.IdentityMfaChangeConfirm, u.ID, "user", &u.ID, nil)})
			// A change is open whenever a proof is made: the clock moves past
			// its lifetime between the steps of run.
			open := func(proof func() identity.ReauthProof) func() identity.ReauthProof {
				return func() identity.ReauthProof {
					if err := identity.SeedTOTPChange(t.Context(), e.chal, row, a.SessionID, sealed, e.clk.Now().Add(identity.TOTPChangeTTL), e.clk.Now()); err != nil {
						t.Fatal(err)
					}
					return proof()
				}
			}
			op.wrong, op.good = open(op.wrong), open(op.good)
			op.writeOnly = true // the password alone clears no counter of an MFA account
			return op
		}},
		{"disableTotp", func(t *testing.T, e *reauthEnv) rOperation {
			u, a, secret, _ := e.mfaUser(t, "disable@example.com")
			return e.totpProof(t, rOperation{actor: a,
				call:   func(ctx context.Context, p identity.ReauthProof) error { return renewErr(e.svc.DisableTOTP(ctx, a, p)) },
				denied: deniedRow(authz.IdentityMfaDisable, u.ID, "user", &u.ID, nil)}, secret, false)
		}},
		{"regenerateRecoveryCodes", func(t *testing.T, e *reauthEnv) rOperation {
			u, a, secret, _ := e.mfaUser(t, "codes@example.com")
			return e.totpProof(t, rOperation{actor: a,
				call: func(ctx context.Context, p identity.ReauthProof) error {
					_, _, err := e.svc.RegenerateRecoveryCodes(ctx, a, p)
					return err
				},
				denied: deniedRow(authz.IdentityMfaRecoveryRegenerate, u.ID, "user", &u.ID, nil)}, secret, false)
		}},
		{"sendPhoneChangeCode", func(t *testing.T, e *reauthEnv) rOperation {
			u := e.smsMFAUser(t, e.sms, "code@example.com", testPhone)
			_, a := e.login2(t, e.sms, "code@example.com")
			return e.password(rOperation{actor: a,
				call: func(ctx context.Context, p identity.ReauthProof) error {
					_, err := e.svc.SendPhoneChangeCode(ctx, a, p)
					return err
				},
				denied:    deniedRow(authz.IdentityPhoneChange, u.ID, "user", &u.ID, map[string]any{"step": "phone_change_code"}),
				writeOnly: true}) // the password alone clears nothing next to the SMS step
		}},
		{"startPhoneVerification", func(t *testing.T, e *reauthEnv) rOperation {
			u := e.activeUser(t, "number@example.com")
			_, a := e.login(t, "number@example.com", identity.ClientMobile)
			return e.password(rOperation{actor: a,
				call: func(ctx context.Context, p identity.ReauthProof) error {
					_, err := e.svc.StartPhoneVerification(ctx, a, testPhone, p, "")
					return err
				},
				denied: deniedRow(authz.IdentityPhoneChange, u.ID, "user", &u.ID, nil)})
		}},
		{"removeMyPhone", func(t *testing.T, e *reauthEnv) rOperation {
			return e.phoneOperation(t, authz.IdentityPhoneChange, func(ctx context.Context, a authz.Actor, p identity.ReauthProof) error {
				return renewErr(e.svc.RemovePhone(ctx, a, p, ""))
			})
		}},
		{"enableSmsMfa", func(t *testing.T, e *reauthEnv) rOperation {
			return e.phoneOperation(t, authz.IdentitySmsMfaEnable, func(ctx context.Context, a authz.Actor, p identity.ReauthProof) error {
				return renewErr(e.svc.EnableSMSMFA(ctx, a, p))
			})
		}},
		{"disableSmsMfa MFA account", func(t *testing.T, e *reauthEnv) rOperation {
			u := e.smsMFAUser(t, e.sms, "smsoff@example.com", testPhone)
			_, a := e.login2(t, e.sms, "smsoff@example.com")
			secret, _ := e.enableMFA(t, a, e.changeCode(t, e.sms, a, testPhone))
			return e.totpProof(t, rOperation{actor: a,
				call: func(ctx context.Context, p identity.ReauthProof) error {
					return renewErr(e.svc.DisableSMSMFA(ctx, a, p, ""))
				},
				denied: deniedRow(authz.IdentitySmsMfaDisable, u.ID, "user", &u.ID, nil)}, secret, false)
		}},
		{"enableSmsPasswordReset", func(t *testing.T, e *reauthEnv) rOperation {
			return e.phoneOperation(t, authz.IdentitySmsResetEnable, e.svc.EnableSMSReset)
		}},
		{"disableSmsPasswordReset", func(t *testing.T, e *reauthEnv) rOperation {
			u, a := e.smsResetUser(t, e.sms, "resetoff@example.com", testPhone)
			return e.password(rOperation{actor: a,
				call:   func(ctx context.Context, p identity.ReauthProof) error { return e.svc.DisableSMSReset(ctx, a, p) },
				denied: deniedRow(authz.IdentitySmsResetDisable, u.ID, "user", &u.ID, nil)})
		}},
		{"adminResetUserMfa", func(t *testing.T, e *reauthEnv) rOperation {
			s := &staffEnv{env: e.env}
			admin := s.admin(t, "admin-a@koro.test")
			target := e.activeUser(t, "target@example.com")
			return e.password(rOperation{actor: admin,
				call: func(ctx context.Context, p identity.ReauthProof) error {
					_, err := e.svc.ResetUserMFA(ctx, admin, target.ID, reason, p)
					return err
				},
				denied: deniedRow(authz.IdentityUserResetMfa, admin.UserID, "user", &target.ID, nil)})
		}},
		{"adminGrantPlatformRole", func(t *testing.T, e *reauthEnv) rOperation {
			s := &staffEnv{env: e.env}
			admin := s.admin(t, "admin-a@koro.test")
			target := e.activeUser(t, "target@example.com")
			return e.password(rOperation{actor: admin,
				call: func(ctx context.Context, p identity.ReauthProof) error {
					_, err := e.svc.GrantPlatformRole(ctx, admin, identity.RoleGrant{UserID: target.ID, Role: authz.PlatformModerator,
						Reason: "needs the role for the pilot", Proof: p})
					return err
				},
				denied: deniedRow(authz.IdentityPlatformRoleGrant, admin.UserID, "platform_role_assignment", nil, map[string]any{"step": "request"})})
		}},
		{"adminApprovePlatformRole", func(t *testing.T, e *reauthEnv) rOperation {
			s := &staffEnv{env: e.env}
			a, b := s.admin(t, "admin-a@koro.test"), s.admin(t, "admin-b@koro.test")
			target := e.activeUser(t, "target@example.com")
			ra, err := s.grant(t, a, target.ID, authz.PlatformFinanceAdmin)
			if err != nil || ra.Status != identity.RolePending {
				t.Fatalf("request: %+v %v", ra, err)
			}
			return e.password(rOperation{actor: b,
				call: func(ctx context.Context, p identity.ReauthProof) error {
					_, err := e.svc.ApprovePlatformRole(ctx, b, ra.ID, p)
					return err
				},
				denied: deniedRow(authz.IdentityPlatformRoleGrant, b.UserID, "platform_role_assignment", &ra.ID, map[string]any{"step": "approve"})})
		}},
		{"adminRevokePlatformRole", func(t *testing.T, e *reauthEnv) rOperation {
			s := &staffEnv{env: e.env}
			admin := s.admin(t, "admin-a@koro.test")
			target := e.activeUser(t, "target@example.com")
			ra, err := s.grant(t, admin, target.ID, authz.PlatformModerator)
			if err != nil || ra.Status != identity.RoleActive {
				t.Fatalf("grant: %+v %v", ra, err)
			}
			return e.password(rOperation{actor: admin,
				call: func(ctx context.Context, p identity.ReauthProof) error {
					_, err := e.svc.RevokePlatformRole(ctx, admin, ra.ID, "no longer needed for the pilot", p)
					return err
				},
				denied: deniedRow(authz.IdentityPlatformRoleRevoke, admin.UserID, "platform_role_assignment", &ra.ID, nil)})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newReauthEnv(t)
			tc.setup(t, e).run(t, e)
		})
	}
}

// TestVerify_ProofOverBeforeTheWrite (BE-277): an R operation of another
// module writes through the proof identity's Verify accepted. The account is
// read again in the operation's transaction as in identity's own (whileProven,
// BE-269): a password changed, a suspension or a lockout between the proof
// and the write ends the operation like a refused proof (rOperation.run).
func TestVerify_ProofOverBeforeTheWrite(t *testing.T) {
	t.Parallel()
	t.Run("password account", func(t *testing.T) {
		t.Parallel()
		e := newReauthEnv(t)
		e.activeUser(t, "port@example.com")
		_, a := e.login(t, "port@example.com", identity.ClientMobile)
		e.password(e.portOperation(a)).run(t, e)
	})
	t.Run("MFA account", func(t *testing.T) {
		t.Parallel()
		e := newReauthEnv(t)
		_, a, secret, _ := e.mfaUser(t, "portmfa@example.com")
		e.totpProof(t, e.portOperation(a), secret, false).run(t, e)
	})
}

// portOperation is an R operation of another module by a: the proof through
// identity's Verify and the write, one audit record, through audit.Proven.
func (e *reauthEnv) portOperation(a authz.Actor) rOperation {
	const act = authz.PaymentsRefundApprove
	ev := audit.Event{Action: string(act), ResourceType: authz.TypeRefund}.By(a)
	return rOperation{actor: a, denied: deniedRow(act, a.UserID, authz.TypeRefund, nil, nil),
		call: func(ctx context.Context, p identity.ReauthProof) error {
			proven, err := e.svc.Verify(ctx, a, p)
			if err != nil {
				return audit.ReauthFailed(ctx, e.audit, nil, ev, err)
			}
			return proven.DeniedAs(e.audit, nil, ev).WithTx(ctx, db.NopTx{}, func(ctx context.Context) error {
				ok := ev
				ok.Outcome, ok.Metadata = audit.Success, map[string]any{audit.MetaReauth: proven.Kind()}
				return e.audit.Log(ctx, ok)
			})
		}}
}

// TestReauthVerify_PortAuditsNothing_CallerWritesTheOneRecord: identity's
// Verify, the port every other module checks its proof with, writes no
// record of any action for a wrong or a missing proof or a 429, on a
// password and on an MFA account (failures still count); the denied record
// is the calling module's (audit.ReauthFailed), so a refused proof of
// another module's R operation is exactly one record (BE-074, BE-075; over
// HTTP with payments and orgs: TestWire_IdentityReauthDenied_OneRecordPerRefusal).
func TestReauthVerify_PortAuditsNothing_CallerWritesTheOneRecord(t *testing.T) {
	t.Parallel()
	e := newReauthEnv(t)
	pw := e.activeUser(t, "port@example.com")
	mfa, _, secret, _ := e.mfaUser(t, "portmfa@example.com")
	for _, acct := range []struct {
		name         string
		id           uuid.UUID
		wrong, right func() identity.ReauthProof
	}{
		{"password account", pw.ID,
			func() identity.ReauthProof { return identity.ReauthProof{Password: "Yanlis-Parola-Deneme-1"} },
			func() identity.ReauthProof { return pwProof }},
		{"MFA account", mfa.ID,
			func() identity.ReauthProof { return identity.ReauthProof{TOTPCode: e.wrongCode(t, secret)} },
			func() identity.ReauthProof { return identity.ReauthProof{TOTPCode: totpCode(t, secret, e.clk.Now())} }},
	} {
		// A module's R operation over the port (payments, orgs …: reauth then
		// audit.ReauthFailed with its own record).
		denied := audit.Event{Action: string(authz.PaymentsCollectionAccountCreate), ResourceType: authz.TypeCollectionAccount}.
			By(authz.Actor{Kind: authz.KindUser, UserID: acct.id})
		module := func(p identity.ReauthProof) error {
			_, err := e.svc.Verify(t.Context(), authz.Actor{Kind: authz.KindUser, UserID: acct.id}, p)
			if err != nil {
				return audit.ReauthFailed(t.Context(), e.audit, nil, denied, err)
			}
			return nil
		}
		want := audittest.Row{Action: denied.Action, ActorUserID: &acct.id, ResourceType: denied.ResourceType}
		for i, step := range []struct {
			proof identity.ReauthProof
			want  error
		}{
			{acct.wrong(), identity.ErrReauthFailed}, {identity.ReauthProof{}, identity.ErrReauthRequired},
			{acct.wrong(), identity.ErrReauthFailed}, {acct.wrong(), identity.ErrReauthFailed},
			{acct.wrong(), identity.ErrReauthFailed}, {acct.wrong(), identity.ErrReauthFailed}, // the fifth failure locks
			{acct.right(), problem.ErrRateLimited},
		} {
			n := len(e.audit.rows())
			_, err := e.svc.Verify(t.Context(), authz.Actor{Kind: authz.KindUser, UserID: acct.id}, step.proof)
			if !errors.Is(err, step.want) {
				t.Fatalf("%s Verify %d: err %v, want %v", acct.name, i+1, err, step.want)
			}
			if rows := e.audit.rows()[n:]; len(rows) != 0 {
				t.Fatalf("%s Verify %d wrote %d records; the calling module audits its own action: %+v", acct.name, i+1, len(rows), rows)
			}
		}
		if f := e.failures(t, acct.id); f != 5 {
			t.Fatalf("%s: failed_logins=%d after five wrong proofs, want 5", acct.name, f)
		}
		n := len(e.audit.rows())
		if err := module(acct.right()); !errors.Is(err, problem.ErrRateLimited) {
			t.Fatalf("%s: the module's R operation on a locked account: %v", acct.name, err)
		}
		audittest.WantDenied(t, e.audit.rows()[n:], want)
		e.clk.Advance(16 * time.Minute)
		if err := module(acct.right()); err != nil {
			t.Fatalf("%s: the right proof after the lock: %v", acct.name, err)
		}
		n = len(e.audit.rows())
		if err := module(acct.wrong()); !errors.Is(err, identity.ErrReauthFailed) {
			t.Fatalf("%s: the module's R operation with a wrong proof: %v", acct.name, err)
		}
		audittest.WantDenied(t, e.audit.rows()[n:], want)
	}
}
