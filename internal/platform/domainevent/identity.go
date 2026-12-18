package domainevent

import (
	"time"
	"uuid"

	"koro/internal/platform/civil"
)

// Topics of the identity module (01 §6.2). Owner: identity tickets.
const (
	TopicIdentityEmailTokenIssued  = "identity.email_token_issued"
	TopicIdentityNewSignInDetected = "identity.new_sign_in_detected"
	TopicIdentityAccountPromoted   = "identity.account_promoted"
	TopicUserEduVerified           = "user.edu_verified"
	TopicUserEmailVerified         = "user.email_verified"
	TopicUserEduVerificationLapsed = "user.edu_verification_lapsed"
	TopicUserActiveDay             = "user.active_day"
)

var _ = register(
	spec("identity", Outbox, IdentityEmailTokenIssued{}),
	spec("identity", Outbox, IdentityNewSignInDetected{}),
	spec("identity", Outbox, IdentityAccountPromoted{}),
	spec("identity", Outbox, UserEduVerified{}),
	spec("identity", Outbox, UserEmailVerified{}),
	spec("identity", Outbox, UserEduVerificationLapsed{}),
	spec("identity", AfterCommit, UserActiveDay{}),
)

// IdentityEmailTokenIssued: the worker sends the verification or reset
// e-mail; the token itself is re-derived there (DerivedToken("email_token",
// token_id)) and never travels in the event.
type IdentityEmailTokenIssued struct {
	TokenID uuid.UUID `json:"token_id"`
	UserID  uuid.UUID `json:"user_id"`
	Purpose string    `json:"purpose"`
}

// Topic implements Payload.
func (IdentityEmailTokenIssued) Topic() string { return TopicIdentityEmailTokenIssued }

// IdentityNewSignInDetected: a session opened from a device or a network
// the account had not used (BE-209). Written in the sign-in's transaction,
// so no later request of that session can hold the alert back; the worker
// sends it by e-mail, in the app and by push (identity.send_new_sign_in_alert).
type IdentityNewSignInDetected struct {
	UserID    uuid.UUID `json:"user_id"`
	SessionID uuid.UUID `json:"session_id"`
}

// Topic implements Payload.
func (IdentityNewSignInDetected) Topic() string { return TopicIdentityNewSignInDetected }

// IdentityAccountPromoted: the operator's bootstrap made an existing
// account a platform admin and removed what could have signed somebody else
// in (BE-269). The worker tells its holder by e-mail
// (identity.send_promotion_notice).
type IdentityAccountPromoted struct {
	UserID       uuid.UUID `json:"user_id"`
	AssignmentID uuid.UUID `json:"assignment_id"`
}

// Topic implements Payload.
func (IdentityAccountPromoted) Topic() string { return TopicIdentityAccountPromoted }

// UserEduVerified: a student verification was confirmed (or renewed).
type UserEduVerified struct {
	UserID       uuid.UUID `json:"user_id"`
	UniversityID uuid.UUID `json:"university_id"`
	ExpiresAt    time.Time `json:"expires_at"`
	Renewal      bool      `json:"renewal"`
}

// Topic implements Payload.
func (UserEduVerified) Topic() string { return TopicUserEduVerified }

// UserEmailVerified: the owner of an account proved its e-mail address
// for the first time (pending_email → active: confirmEmail or a password
// reset), in that transaction (BE-267). consent sends the İYS submissions
// that waited for a verified address.
type UserEmailVerified struct {
	UserID uuid.UUID `json:"user_id"`
}

// Topic implements Payload.
func (UserEmailVerified) Topic() string { return TopicUserEmailVerified }

// UserEduVerificationLapsed: a verification expired (identity.edu_expire).
type UserEduVerificationLapsed struct {
	UserID         uuid.UUID `json:"user_id"`
	VerificationID uuid.UUID `json:"verification_id"`
}

// Topic implements Payload.
func (UserEduVerificationLapsed) Topic() string { return TopicUserEduVerificationLapsed }

// UserActiveDay: first activity of a user on a calendar day (Europe/Istanbul).
type UserActiveDay struct {
	UserID uuid.UUID  `json:"user_id"`
	Day    civil.Date `json:"day"`
}

// Topic implements Payload.
func (UserActiveDay) Topic() string { return TopicUserActiveDay }
