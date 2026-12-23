package consent

import (
	"context"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
)

// AuditLogger is what consent needs from audit (L1): every write and the
// admin proof reads are logged in the business transaction (03 §6.5).
type AuditLogger interface {
	// Log appends an audit event in the transaction carried by ctx.
	// sync-write: audit.Logger.Log
	Log(ctx context.Context, e audit.Event) error
}

// ReauthProof is the "reauth" body member of an R operation (03 §6.2,
// 04 §1.11): a password (account without MFA) or a TOTP code (MFA account).
// It is never logged or stored; String hides it.
type ReauthProof struct {
	Password string
	TOTPCode string
}

// String implements fmt.Stringer without revealing the proof.
func (ReauthProof) String() string { return "[REDACTED]" }

// GoString keeps %#v from printing the proof.
func (ReauthProof) GoString() string { return "consent.ReauthProof([REDACTED])" }

// Reauthenticator verifies a re-authentication proof (03 §6.2:
// identity.Reauth.Verify, after authz.Can and before any business data).
// identity is L4, above consent: the composition root binds it late
// (cmd/koro/wire_consent.go). It returns the accepted proof, through which
// the operation writes (BE-277), or identity's 403 identity.reauth_required /
// identity.reauth_failed; it also counts failed attempts (rate limit class
// reauth, 429). Any other error is no verdict on the proof: the request
// context ended before the check (overload, BE-070), or a dependency
// failed; it is returned unchanged and never audited as denied (BE-072).
type Reauthenticator interface {
	Verify(ctx context.Context, a authz.Actor, proof ReauthProof) (audit.Proven, error)
}

// TermsWatcher hears of a new terms of use version (BE-124): identity tells
// the readers the version applies to (in-app and transactional e-mail) and
// drops its terms gate's cached view of the version in force. identity is
// L4, above consent: the composition root binds it late
// (cmd/koro/wire_consent.go).
type TermsWatcher interface {
	// TermsPublished runs in the publishing transaction (ctx carries it)
	// once noticeID, a terms_of_use version, is published. It only
	// schedules work for after the commit (queue.AfterCommit,
	// db.AfterCommit): a publication that rolls back tells nobody.
	TermsPublished(ctx context.Context, noticeID uuid.UUID)
}

// RecipientState is what identity knows of the address of a user for
// İYS (BE-267, T-465).
type RecipientState string

// Recipient states.
const (
	// RecipientVerified: the owner proved the address; İYS may get it.
	RecipientVerified RecipientState = "verified"
	// RecipientUnverified: nobody has proved the address yet (an account
	// still pending_email): its İYS submissions wait (held).
	RecipientUnverified RecipientState = "unverified"
	// RecipientGone: no account or an erased one: a held submission is
	// cancelled (nothing reached İYS, so no refusal is owed).
	RecipientGone RecipientState = "gone"
)

// IYSRecipients tells consent whose address may reach İYS (BE-267, T-465):
// a registration's commercial consent is given before anyone proves the
// address, so a bot could register a stranger's address with the box
// ticked. Only a verified address goes to İYS. identity is L4, above
// consent: the composition root binds it at call time
// (cmd/koro/wire_consent.go).
type IYSRecipients interface {
	// RecipientStates returns the state of the address of each of userIDs
	// (every one is in the map), in the transaction carried by ctx if any:
	// the registration records its consents in the account's own
	// transaction.
	RecipientStates(ctx context.Context, userIDs []uuid.UUID) (map[uuid.UUID]RecipientState, error)
}
