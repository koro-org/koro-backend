package identity

import (
	"context"
	"time"
	"uuid"
)

// subjectStore is what only the KVKK provider (privacy.go), the unverified
// account cleanup (unverified.go, BE-265) and a registration that
// supersedes an unverified account (register.go, BE-268) or an operator's
// bootstrap of its address (bootstrap.go, BE-269) do to the rows of a data
// subject: the session export, the deletion of sessions and e-mail
// tokens and the tombstone of the account (01 §3.3). No other service file
// holds it.
type subjectStore interface {
	// EraseUser turns the account into a tombstone (status erased, personal
	// columns NULL, erased_at = at). found=false when it already is one.
	EraseUser(ctx context.Context, id uuid.UUID, at time.Time) (erased bool, err error)
	// EraseUnverified turns up to limit unverified accounts into EraseUser's
	// tombstone (erased_at = at), deletes their e-mail tokens and returns
	// the IDs it erased (BE-267: consent cancels their waiting İYS
	// submissions in the same transaction), oldest registration first
	// (BE-265): pending_email
	// accounts registered and last unsuspended before cutoff that hold no
	// open verification link (account_email token) issued at or after
	// cutoff. Accounts locked elsewhere (a registration, a resend) are
	// skipped.
	EraseUnverified(ctx context.Context, cutoff, at time.Time, limit int) ([]uuid.UUID, error)
	// SessionsOf returns every session row of userID, oldest first (KVKK export).
	SessionsOf(ctx context.Context, userID uuid.UUID) ([]Session, error)
	// DeleteUserSessions deletes every session of userID (erasure).
	DeleteUserSessions(ctx context.Context, userID uuid.UUID) (int, error)
	// DeleteUserEmailTokens deletes every token of userID (erasure).
	DeleteUserEmailTokens(ctx context.Context, userID uuid.UUID) (int, error)
}
