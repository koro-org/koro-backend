package identity

import (
	"context"
	"time"
	"uuid"
)

// sessionStore is the sessions rows (02 §5.2): login (and its new sign-in
// alert), authentication and its sliding idle window, step-up, logout and
// every revocation, the caller's session list and the cleanup job (jobs.go).
type sessionStore interface {
	// InsertSession writes a session.
	InsertSession(ctx context.Context, s Session) error
	// SessionByTokenHash returns the session of a token hash; found=false
	// when none.
	SessionByTokenHash(ctx context.Context, hash []byte) (s Session, found bool, err error)
	// Session returns a session or ErrNotFound.
	Session(ctx context.Context, id uuid.UUID) (Session, error)
	// ShareLockSession returns a session with the row held against every
	// change of it for the rest of the transaction (SELECT … FOR SHARE), or
	// ErrNotFound: an R operation writes while its session is open
	// (holdSession). In a SERIALIZABLE transaction a session that changed since
	// the snapshot is a serialization failure, which runs it again.
	ShareLockSession(ctx context.Context, id uuid.UUID) (Session, error)
	// TouchSession slides an unrevoked session: last_seen_at and
	// idle_expires_at (never past absolute_expires_at).
	TouchSession(ctx context.Context, id uuid.UUID, lastSeen, idleExpires time.Time) error
	// RevokeSession revokes an unrevoked session of userID; revoked=false
	// when there is none (already revoked, or another user's).
	RevokeSession(ctx context.Context, userID, id uuid.UUID, at time.Time, reason RevokeReason) (revoked bool, err error)
	// MarkSessionMFA sets mfa_verified_at of an unrevoked session of userID
	// (step-up, 03 §6.4-2); marked=false when there is none.
	MarkSessionMFA(ctx context.Context, userID, id uuid.UUID, at time.Time) (marked bool, err error)
	// ClearSessionsMFA clears mfa_verified_at of every unrevoked session of
	// userID: the second factor they were verified with is gone (BE-314).
	ClearSessionsMFA(ctx context.Context, userID uuid.UUID) error
	// RotateSessionToken gives an unrevoked session of userID a new token:
	// its stored hash goes from the one the caller saw (old) to hash.
	// rotated=false when there is no such session or its token is another one
	// by now. The session, its ID and its windows stay (BE-302).
	RotateSessionToken(ctx context.Context, userID, id uuid.UUID, old, hash []byte) (rotated bool, err error)
	// RevokeUserSessions revokes every unrevoked session of userID except
	// keep (nil: all) and returns how many it revoked.
	RevokeUserSessions(ctx context.Context, userID uuid.UUID, keep *uuid.UUID, at time.Time, reason RevokeReason) (int, error)
	// ActiveSessions returns up to limit live sessions (unrevoked, inside
	// both windows at now) of userID, newest first (id DESC), after the
	// session ID after (nil: from the start).
	ActiveSessions(ctx context.Context, userID uuid.UUID, now time.Time, after *uuid.UUID, limit int) ([]Session, error)
	// RecentSessions returns up to limit of userID's session rows, newest
	// first (id DESC), whatever their state: live, expired or revoked, as
	// long as identity.sessions_cleanup has not removed them (30 days after
	// they ended). The sign-in's own history (new sign-in alert, BE-209).
	RecentSessions(ctx context.Context, userID uuid.UUID, limit int) ([]Session, error)
	// UnrevokedSessionIDs returns the IDs of userID's sessions without a
	// revocation, expired ones included until DeleteEndedSessions removes them.
	UnrevokedSessionIDs(ctx context.Context, userID uuid.UUID) ([]uuid.UUID, error)
	// DeleteEndedSessions deletes up to limit sessions that ended (revoked,
	// or a window closed) before cutoff, and returns how many.
	DeleteEndedSessions(ctx context.Context, cutoff time.Time, limit int) (int, error)
}
