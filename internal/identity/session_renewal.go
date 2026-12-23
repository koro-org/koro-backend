package identity

import (
	"context"
	"log/slog"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/platform/token"
)

// Which sessions end when (BE-302):
//
//   - a sign-in ends the session its own request carried (replaceSession):
//     the client is about to overwrite that credential;
//   - a change of the second step (TOTP on or off, new recovery codes, the
//     SMS step on or off, another number under it) ends every session but the
//     caller's, and the caller's goes on with a new token (renewSession);
//   - a new password ends every other session (setPassword), and the caller's
//     goes on with a new token (ChangePassword; BE-320); a reset ends every one;
//   - a step-up ends none, and the session it raises goes on with a new token
//     (VerifyMFA; BE-320);
//   - an administrator's action ends every one (admin.go, roles.go);
//   - revokeMyOtherSessions ends every session but the caller's on request,
//     revokeMySession the one it names; both take the same proof (BE-321).
//
// Each of them decides under the lock of the account's row, as openSession
// does, so of two that arrive together the later one sees what the earlier
// one did: a session that ended or was renewed meanwhile changes nothing
// (callerSession, RotateSessionToken), and a sign-in whose factors were
// accepted before the change opens none after it (factorState). A platform
// role change and the sign-out lock only the sessions they end.
//
// An R operation of any module writes only while the session of its request is
// open (holdSession; BE-322): it holds the session's row, after the account's
// and before any row of the module, until its transaction ends. Whoever ends
// the session waits for the write, or the operation waits for them and writes
// nothing.
//
// A request stands for its session only while the credential it came with is
// the session's (authz.Actor.Credential; BE-314). The credential is checked
// before the body is read, so a request may still be arriving when another one
// renews the session.

// SessionRenewal is the caller's session after an operation that changed how
// the account signs in or proved its second factor again: the same session
// (ID, windows, step-up) with a new token, returned exactly once; the token of
// the request stopped working when the operation committed. The zero value:
// nothing changed, the session keeps its token.
type SessionRenewal struct {
	Token             string
	Client            ClientKind
	AbsoluteExpiresAt time.Time
	RenewedAt         time.Time
}

// String keeps the token out of %v.
func (SessionRenewal) String() string { return "identity.SessionRenewal([REDACTED])" }

// GoString keeps %#v from printing the token.
func (SessionRenewal) GoString() string { return "identity.SessionRenewal([REDACTED])" }

// callerSession returns the session the request came with. It may have ended
// since the request was authenticated, or have another credential than the
// request's by now (renewSession): ErrUnauthenticated.
func (s *service) callerSession(ctx context.Context, a authz.Actor) (Session, error) {
	sess, err := s.sessions().Session(ctx, a.SessionID)
	switch {
	case isNotFound(err):
		return Session{}, ErrUnauthenticated
	case err != nil:
		return Session{}, err
	case sess.UserID != a.UserID || sess.RevokedAt != nil || !a.Credential.Matches(sess.TokenHash):
		return Session{}, ErrUnauthenticated
	}
	return sess, nil
}

// holdSession locks the session id of userID in the transaction carried by
// ctx, whose caller holds the account's row, and refuses one that ended or
// expired since the request was authenticated: ErrUnauthenticated, as for any
// request without a session. The session counts, not its credential: a step-up
// that arrives meanwhile gives the same session another one (rotateSession),
// and the request it overtakes stays the holder's. An operation that renews or
// ends sessions compares the credential itself (callerSession).
func (s *service) holdSession(ctx context.Context, userID, id uuid.UUID) error {
	sess, err := s.sessions().ShareLockSession(ctx, id)
	switch {
	case isNotFound(err):
		return ErrUnauthenticated
	case err != nil:
		return err
	case sess.UserID != userID || !sess.live(s.now()):
		return ErrUnauthenticated
	}
	return nil
}

// rotateSession gives the session mine, as callerSession accepted it before
// the proof, a new token, in the transaction carried by ctx, whose caller holds
// the account's row. ErrUnauthenticated (roll back) when mine ended or was
// renewed meanwhile: the request's credential no longer stands for the account.
func (s *service) rotateSession(ctx context.Context, mine Session, now time.Time) (SessionRenewal, error) {
	raw, hash, err := token.New()
	if err != nil {
		return SessionRenewal{}, err
	}
	rotated, err := s.sessions().RotateSessionToken(ctx, mine.UserID, mine.ID, mine.TokenHash, hash)
	if err != nil {
		return SessionRenewal{}, err
	}
	if !rotated {
		return SessionRenewal{}, ErrUnauthenticated
	}
	return SessionRenewal{Token: raw, Client: mine.ClientKind, AbsoluteExpiresAt: mine.AbsoluteExpiresAt, RenewedAt: now}, nil
}

// renewSession ends what the earlier way to sign in opened: the session mine
// goes on with a new token (rotateSession, in the same transaction) and every
// other one closes with reason mfa_change. It returns how many closed.
func (s *service) renewSession(ctx context.Context, mine Session, now time.Time) (SessionRenewal, int, error) {
	renewed, err := s.rotateSession(ctx, mine, now)
	if err != nil {
		return SessionRenewal{}, 0, err
	}
	n, err := s.sessions().RevokeUserSessions(ctx, mine.UserID, &mine.ID, now, RevokeMFAChange)
	if err != nil {
		return SessionRenewal{}, 0, err
	}
	return renewed, n, nil
}

// replaceSession closes the session that the sign-in opened by the request of
// caller carried, in the transaction carried by ctx: the client stores the
// new credential over the old one and has no more use for it. That holds only
// for the same kind of client: a browser's cookie survives a sign-in that
// answers a bearer token, and the other way round.
// The session may be another account's (somebody else signs in on the same
// browser); its record is that account's sign-out, by its own user.
func (s *service) replaceSession(ctx context.Context, caller authz.Actor, client ClientKind, now time.Time) error {
	if !caller.IsUser() || caller.SessionID == uuid.Nil() {
		return nil
	}
	old, err := s.sessions().Session(ctx, caller.SessionID)
	switch {
	case isNotFound(err):
		return nil
	case err != nil:
		return err
	case old.UserID != caller.UserID || old.ClientKind != client:
		return nil
	}
	revoked, err := s.sessions().RevokeSession(ctx, old.UserID, old.ID, now, RevokeReplaced)
	if err != nil || !revoked {
		return err
	}
	return s.d.Audit.Log(ctx, event(authz.IdentitySessionDeleteCurrent, audit.Success, resourceSession, old.ID,
		map[string]any{audit.MetaReplaced: true}).By(caller))
}

// RevokeMySession implements Service (revokeMySession, R; BE-321): the session
// id of the caller closes, the others and the caller's credential stay as they
// are. The proof comes before the session is looked up, so a refused one says
// nothing about id. Another user's session is 404 (O cell, 03 §5.0) like an
// unknown one; one that has ended already is a success without a record. The
// current one may be named: it ends like any other.
func (s *service) RevokeMySession(ctx context.Context, a authz.Actor, id uuid.UUID, proof ReauthProof) error {
	me := a.UserID
	if err := authz.Can(ctx, a, authz.IdentitySessionRevokeOwn, authz.Resource{Type: authz.TypeSession, ID: id, OwnerUserID: &me}); err != nil {
		return err
	}
	if _, err := s.callerSession(ctx, a); err != nil {
		return err
	}
	p, err := s.reauth(ctx, a, proof, reauthDenied(authz.IdentitySessionRevokeOwn, resourceSession, &id, nil))
	if err != nil {
		return err
	}
	return s.whileProven(ctx, p, s.d.Tx.WithTx, func(ctx context.Context, _ User) error {
		if _, err := s.callerSession(ctx, a); err != nil { // again under the lock: it may have ended or been renewed
			return err
		}
		sess, err := s.sessions().Session(ctx, id) // an unknown one: ErrNotFound
		if err != nil {
			return err
		}
		if err := authz.Can(ctx, a, authz.IdentitySessionRevokeOwn, sessionResource(sess)); err != nil {
			return err
		}
		revoked, err := s.sessions().RevokeSession(ctx, a.UserID, id, s.now(), RevokeLogout)
		if err != nil || !revoked {
			return err
		}
		return s.d.Audit.Log(ctx, event(authz.IdentitySessionRevokeOwn, audit.Success, resourceSession, id,
			map[string]any{audit.MetaReauth: p.kind}).By(a))
	})
}

// RevokeMyOtherSessions implements Service (revokeMyOtherSessions, R): every
// session of the caller but the current one closes, whatever client opened
// it. The proof shows that the holder asks; a session that ended meanwhile
// closes nothing. Nothing left to close is a success (sessions_revoked 0).
func (s *service) RevokeMyOtherSessions(ctx context.Context, a authz.Actor, proof ReauthProof) error {
	me := a.UserID
	if err := authz.Can(ctx, a, authz.IdentitySessionRevokeOthers, authz.Resource{Type: authz.TypeSession, OwnerUserID: &me}); err != nil {
		return err
	}
	if _, err := s.callerSession(ctx, a); err != nil {
		return err
	}
	p, err := s.reauth(ctx, a, proof, reauthDenied(authz.IdentitySessionRevokeOthers, resourceUser, &a.UserID, nil))
	if err != nil {
		return err
	}
	n := 0
	err = s.whileProven(ctx, p, s.d.Tx.WithTx, func(ctx context.Context, _ User) error {
		mine, err := s.callerSession(ctx, a) // again under the lock: it may have ended or been renewed
		if err != nil {
			return err
		}
		if n, err = s.sessions().RevokeUserSessions(ctx, a.UserID, &mine.ID, s.now(), RevokeLogout); err != nil {
			return err
		}
		return s.d.Audit.Log(ctx, event(authz.IdentitySessionRevokeOthers, audit.Success, resourceUser, a.UserID,
			map[string]any{audit.MetaReauth: p.kind, "sessions_revoked": n}).By(a))
	})
	if err != nil {
		return err
	}
	s.d.Log.LogAttrs(ctx, slog.LevelInfo, "other sessions closed", slog.String("user_id", a.UserID.String()), slog.Int("sessions", n))
	return nil
}
