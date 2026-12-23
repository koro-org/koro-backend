// Package identity is the identity module (01 §4.6; BE-014): registration
// with the age gate, argon2id passwords, opaque server-side sessions (web
// cookie, mobile bearer), derived e-mail tokens (verification, password
// reset, e-mail change), stateless re-authentication, /me and the
// credential → principal step of every request's Actor.
//
// Security rules the package enforces (05 §14, ASVS 5.0 L2):
//
//   - Sessions are 32 random bytes (platform/token), sent once; only their
//     SHA-256 is stored. A session is bound to its transport: a web session
//     (cookie) is never accepted as a bearer token and vice versa
//     (03 §2.2-1). Idle and absolute windows are enforced on the server;
//     MFA roles get 30 min / 12 h whatever the stored window says.
//   - Passwords: argon2id with a pepper (platform/passwd), 15–128
//     characters without MFA (8 with MFA), common and breached passwords
//     refused (embedded list, no network call), account lockout with
//     exponential back-off per account, never per IP (05 §14.1).
//   - No account enumeration: login does one argon2id verification for
//     every request (a dummy one for unknown or locked accounts); register,
//     resend and reset answer 202 whether the address exists or not, and
//     register hashes the password in both cases (ASVS 6.3.8). The
//     operations that look an account up by an address (register, resend,
//     password reset, the start of a .edu.tr verification) answer after
//     the same floor whatever its state (AnswerFloor, pace.go).
//   - E-mail tokens are derived (HMAC, crypto.Deriver) from the token row's
//     ID and never stored or put into an event: the worker re-derives them.
//   - Passwords, tokens and addresses are never logged.
//   - A platform role is in effect only while its assignment is active or
//     revoke_pending (06 H-33): a pending request grants nothing.
//   - A student is a user whose active education is verified (BE-018):
//     by a single-use link to an address at a domain the directory lists
//     for a university (.edu.tr or another official domain, BE-220), or
//     by a student document a platform admin approved (never their own).
//     A verification lasts a year; identity.edu_expire lapses it.
//   - The terms of use in force must be accepted before any write the HTTP
//     terms gate covers (Module.TermsGate, BE-124); a new version is
//     announced to its readers (TermsPublished, in-app and e-mail).
package identity

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/platform/civil"
	"koro/internal/platform/clock"
	"koro/internal/platform/crypto"
	"koro/internal/platform/db"
	"koro/internal/platform/httpx"
	"koro/internal/platform/outbox"
	"koro/internal/platform/privacy"
	"koro/internal/platform/queue"
)

// Authenticator turns a credential into a principal (01 §4.6). Only the
// ActorResolver (cmd/koro/actor.go) calls it.
type Authenticator interface {
	// Authenticate returns the principal of a live session whose client
	// kind matches the transport, of an active user, and slides the idle
	// window (at most once a minute). Every rejection is
	// ErrUnauthenticated (03 §2.2-2); other errors are server failures.
	Authenticate(ctx context.Context, cred httpx.Credential) (Principal, error)
}

// Principal is an authenticated session (01 §4.6).
type Principal struct {
	UserID        uuid.UUID
	SessionID     uuid.UUID
	ClientKind    ClientKind
	MFAVerified   bool
	PlatformRoles []authz.PlatformRole // in effect only (06 H-33)
	Memberships   []authz.Membership   // hooks.memberships (orgs); none until BE-019
	BirthDate     *civil.Date          // the resolver computes IsMinor per request (MinorProtected)
	// StudentSignup: signed up as a student, so an unknown birth date counts
	// as a minor's (MinorProtected; BE-269).
	StudentSignup bool
}

// UserSummary is a user as other modules see it: no e-mail (01 §4.6).
type UserSummary struct {
	ID        uuid.UUID
	Status    Status
	FirstName string
	LastName  string
	Locale    string
	// IsMinor: the minor protections apply (MinorProtected: under 18, or
	// a student, now or before, whose birth date is unknown; BE-202).
	IsMinor bool
}

// UserContact is the address of a user, for the worker/notification path
// only (01 §5.3). Verified: the owner proved the address (email_verified_at
// is set); an account still pending_email has an address nobody proved
// (BE-267: İYS gets only a verified one).
type UserContact struct {
	ID        uuid.UUID
	Email     string
	FirstName string
	LastName  string
	Locale    string
	Verified  bool
}

// Users is the user directory of other modules (01 §4.6).
type Users interface {
	// Get returns a user or ErrNotFound (tombstones included: status erased).
	Get(ctx context.Context, id uuid.UUID) (UserSummary, error)
	// GetMany returns the users of ids that exist.
	GetMany(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]UserSummary, error)
	// Contact returns the address of a live user; ErrNotFound for unknown
	// or erased users. Worker/notification path only.
	Contact(ctx context.Context, id uuid.UUID) (UserContact, error)
	// ContactMany returns the addresses of the live users among ids; an
	// unknown or erased user is missing. For the level 3 views of students
	// who share their address with the reader (students, BE-241): the caller
	// asks only for the users whose address the reader may see.
	ContactMany(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]UserContact, error)
	// FindByEmail returns the account of an address (invitations).
	FindByEmail(ctx context.Context, email string) (uuid.UUID, bool, error)
}

// Sessions is what other modules may do to sessions.
type Sessions interface {
	// RevokeAll closes every open session of userID with reason, in the
	// transaction carried by ctx (03 §2.2-6: role_change; orgs and the
	// platform role flow call it). It returns how many it closed.
	RevokeAll(ctx context.Context, userID uuid.UUID, reason RevokeReason) (int, error)
}

// ReauthProof is the "reauth" member of an R operation (03 §6.2, 04 §1.11).
// It is never logged or stored; String hides it.
type ReauthProof struct {
	Password string
	TOTPCode string
	// RecoveryCode is accepted by StartTOTPChange alone (BE-311); everywhere
	// else it is no proof, as if it were not there.
	RecoveryCode string
}

// String implements fmt.Stringer without revealing the proof.
func (ReauthProof) String() string { return "[REDACTED]" }

// GoString keeps %#v from printing the proof.
func (ReauthProof) GoString() string { return "identity.ReauthProof([REDACTED])" }

// Reauthenticator verifies a re-authentication proof (03 §6.2): after
// authz.Can, before any business data. Stateless: there is no "valid for 5
// minutes" window (T-51).
type Reauthenticator interface {
	// Verify returns the accepted proof (kind "password" | "totp") or
	// ErrReauthRequired (no proof), ErrReauthFailed (wrong proof),
	// problem.ErrRateLimited (too many failures: account lockout or the
	// reauth class) or ErrMFAUnavailable. Failures count towards the
	// account lockout. a is the operation's actor, as the request brought it.
	// The operation writes through the returned proof: its transaction checks
	// again that the account is active, has the same password and is not locked
	// out (audit.Proven, BE-277), and that a's session is still open
	// (ErrUnauthenticated, BE-322).
	Verify(ctx context.Context, a authz.Actor, proof ReauthProof) (audit.Proven, error)
}

// EduVerification is an active student verification (01 §4.6; BE-018).
type EduVerification struct {
	UniversityID uuid.UUID
	VerifiedAt   time.Time
	ExpiresAt    time.Time
	Method       string
}

// StudentVerification answers whether a user is a verified student
// (01 §4.6): status verified and expires_at in the future (03 §2.1).
type StudentVerification interface {
	Active(ctx context.Context, userID uuid.UUID) (EduVerification, bool, error)
	ActiveMany(ctx context.Context, userIDs []uuid.UUID) (map[uuid.UUID]EduVerification, error)
}

// StudentState is the student part of an Actor (03 §2.1): Status none,
// verified or lapsed; Active is set only when verified.
type StudentState struct {
	Status authz.StudentStatus
	Active *EduVerification
}

// Students is StudentVerification plus the Actor's three-valued state
// (cmd/koro/actor.go reads it on every request, without a cache).
type Students interface {
	StudentVerification
	// StudentStatus returns verified (an active verification), lapsed
	// (verified once, now expired or revoked) or none.
	StudentStatus(ctx context.Context, userID uuid.UUID) (StudentState, error)
}

// Service is the identity service: the cross-module contracts plus the
// HTTP use cases (04 §2.1). Every method that takes an actor calls
// authz.Can first (05 §5.3); R operations then verify the proof (03 §6.2).
type Service interface {
	Authenticator
	Users
	AccountAges
	Sessions
	Reauthenticator

	// Register is registerAccount: always nil for a well-formed request,
	// whether the address is new or taken (202, no enumeration).
	Register(ctx context.Context, a authz.Actor, in Registration) error
	// CreateSession is createSession (login). The session a came with closes
	// when the new one of the same client kind opens (BE-302; completeMfaLogin
	// too).
	CreateSession(ctx context.Context, a authz.Actor, in Login) (LoginResult, error)
	// DeleteCurrentSession is deleteCurrentSession (logout).
	DeleteCurrentSession(ctx context.Context, a authz.Actor) error
	// ListMySessions is listMySessions: the caller's live sessions.
	ListMySessions(ctx context.Context, a authz.Actor, q SessionQuery) (SessionPage, error)
	// RevokeMySession is revokeMySession (R; BE-321): one session of the
	// caller closes; another user's is 404.
	RevokeMySession(ctx context.Context, a authz.Actor, id uuid.UUID, proof ReauthProof) error
	// RevokeMyOtherSessions is revokeMyOtherSessions (R; BE-302): every
	// session of the caller but the current one closes.
	RevokeMyOtherSessions(ctx context.Context, a authz.Actor, proof ReauthProof) error
	// ConfirmEmail is confirmEmail: pending_email → active.
	ConfirmEmail(ctx context.Context, a authz.Actor, token string) error
	// ResendVerification is resendEmailVerification (202, no enumeration).
	ResendVerification(ctx context.Context, a authz.Actor, email string) error
	// RequestPasswordReset is requestPasswordReset (202, no enumeration).
	RequestPasswordReset(ctx context.Context, a authz.Actor, email string) error
	// ConfirmPasswordReset is confirmPasswordReset: every session closes.
	ConfirmPasswordReset(ctx context.Context, a authz.Actor, token, newPassword string) error
	// ChangePassword is changeMyPassword (R): the other sessions close and the
	// current one gets a new token (BE-320).
	ChangePassword(ctx context.Context, a authz.Actor, in PasswordChange) (SessionRenewal, error)
	// RequestEmailChange is requestEmailChange (R): a token to the new
	// address, a notice to the old one. phoneCode as in StartPhoneVerification.
	RequestEmailChange(ctx context.Context, a authz.Actor, newEmail string, proof ReauthProof, phoneCode string) error
	// ConfirmEmailChange is confirmEmailChange.
	ConfirmEmailChange(ctx context.Context, a authz.Actor, token string) error
	// Me is getMe.
	Me(ctx context.Context, a authz.Actor) (Me, error)
	// UpdateMe is updateMe (names, locale, the birth date once).
	UpdateMe(ctx context.Context, a authz.Actor, p MePatch) (Me, error)
	// AcceptTerms is acceptTerms: the caller accepts the current terms of
	// use (a new version, or an account older than the ledger; BE-118).
	AcceptTerms(ctx context.Context, a authz.Actor, in TermsAcceptanceInput) (TermsState, error)

	// CompleteMFALogin is completeMfaLogin: the second step of an MFA
	// login opens the session (03 §6.4-1).
	CompleteMFALogin(ctx context.Context, a authz.Actor, in MFALogin) (LoginResult, error)
	// EnrollTOTP is enrollTotp (R, 06 H-46: the password): a new secret,
	// returned only here.
	EnrollTOTP(ctx context.Context, a authz.Actor, proof ReauthProof) (TOTPEnrollment, error)
	// ConfirmTOTP is confirmTotp (R, 06 H-46): MFA on, ten recovery codes,
	// the current session becomes MFA verified. Like every change of the
	// second step, it closes the account's other sessions and gives the
	// current one a new token (SessionRenewal; BE-302). phoneCode as in
	// StartPhoneVerification (BE-314).
	ConfirmTOTP(ctx context.Context, a authz.Actor, code string, proof ReauthProof, phoneCode string) (RecoveryCodes, SessionRenewal, error)
	// VerifyMFA is verifyMfa: step-up of the current session, which gets a new
	// token; the other sessions stay (BE-320).
	VerifyMFA(ctx context.Context, a authz.Actor, code string) (SessionRenewal, error)
	// DisableTOTP is disableTotp (R; 409 for MFA roles, k1).
	DisableTOTP(ctx context.Context, a authz.Actor, proof ReauthProof) (SessionRenewal, error)
	// StartTOTPChange is startTotpChange (R; BE-311): a new secret, returned
	// only here, for the holder of a new phone or app. The proof is the
	// password with the TOTP code or a recovery code (spent here). The
	// authenticator, the recovery codes and the sessions stay as they are
	// until ConfirmTOTPChange; an earlier start ends.
	StartTOTPChange(ctx context.Context, a authz.Actor, proof ReauthProof) (TOTPChange, error)
	// ConfirmTOTPChange is confirmTotpChange (R: the password; BE-311): the
	// first code of the new app makes it the account's authenticator in place
	// of the old one, with ten new recovery codes. Not for a role holder to
	// turn MFA off: it never is.
	ConfirmTOTPChange(ctx context.Context, a authz.Actor, code string, proof ReauthProof) (RecoveryCodes, SessionRenewal, error)
	// RegenerateRecoveryCodes is regenerateRecoveryCodes (R).
	RegenerateRecoveryCodes(ctx context.Context, a authz.Actor, proof ReauthProof) (RecoveryCodes, SessionRenewal, error)

	// SendPhoneChangeCode is sendPhoneChangeCode (R; BE-186): a code by SMS
	// to the current number for a security change.
	SendPhoneChangeCode(ctx context.Context, a authz.Actor, proof ReauthProof) (SMSCodeSent, error)
	// StartPhoneVerification is startPhoneVerification (R; BE-172): a code
	// by SMS to the number (202 whether or not another account holds it).
	// phoneCode is the code of the current number, when the change asks for
	// one (BE-186; also RemovePhone, DisableSMSMFA, ConfirmTOTP, ChangePassword
	// and RequestEmailChange).
	StartPhoneVerification(ctx context.Context, a authz.Actor, phone string, proof ReauthProof, phoneCode string) (SMSCodeSent, error)
	// ConfirmPhoneVerification is confirmPhoneVerification: the code makes
	// its number the caller's. The renewal is zero unless the number replaced
	// another one while the SMS second step is on.
	ConfirmPhoneVerification(ctx context.Context, a authz.Actor, code string) (PhoneView, SessionRenewal, error)
	// RemovePhone is removeMyPhone (R): the number and the SMS second step
	// go. The renewal is zero when the step was off.
	RemovePhone(ctx context.Context, a authz.Actor, proof ReauthProof, phoneCode string) (SessionRenewal, error)
	// EnableSMSMFA is enableSmsMfa (R; 409 for MFA roles, k-sms). The
	// renewal is zero when the step was on already.
	EnableSMSMFA(ctx context.Context, a authz.Actor, proof ReauthProof) (SessionRenewal, error)
	// DisableSMSMFA is disableSmsMfa (R). The renewal is zero when the step
	// was off already.
	DisableSMSMFA(ctx context.Context, a authz.Actor, proof ReauthProof, phoneCode string) (SessionRenewal, error)
	// EnableSMSReset is enableSmsPasswordReset (R; BE-186; 409 for role
	// holders and with the SMS second step on).
	EnableSMSReset(ctx context.Context, a authz.Actor, proof ReauthProof) error
	// DisableSMSReset is disableSmsPasswordReset (R; BE-186).
	DisableSMSReset(ctx context.Context, a authz.Actor, proof ReauthProof) error
	// SendMFALoginSMS is sendMfaLoginSms: the SMS code of a sign-in
	// challenge.
	SendMFALoginSMS(ctx context.Context, a authz.Actor, challengeID string) (SMSCodeSent, error)
	// RequestPasswordResetSMS is requestPasswordReset with channel sms (202,
	// no enumeration; the e-mail link when the account may not reset by SMS).
	RequestPasswordResetSMS(ctx context.Context, a authz.Actor, email string) error
	// ConfirmPasswordResetSMS is confirmPasswordResetSms (deprecated by
	// BE-240: code and new password in one step).
	ConfirmPasswordResetSMS(ctx context.Context, a authz.Actor, in PasswordResetSMS) error
	// VerifyPasswordResetSMS is verifyPasswordResetSmsCode (BE-240): the SMS
	// code is spent for a reset grant, valid SMSResetGrantTTL and once.
	VerifyPasswordResetSMS(ctx context.Context, a authz.Actor, in PasswordResetSMSCode) (ResetGrant, error)
	// CompletePasswordResetSMS is completePasswordResetSms (BE-240): the
	// grant's token sets the new password; every session closes.
	CompletePasswordResetSMS(ctx context.Context, a authz.Actor, in PasswordResetSMSGrant) error

	// SearchUsers is adminQueryUsers (audited).
	SearchUsers(ctx context.Context, a authz.Actor, q AdminUserQuery) (AdminUserPage, error)
	// AdminUser is adminGetUser (no sensitive club membership).
	AdminUser(ctx context.Context, a authz.Actor, id uuid.UUID) (AdminUser, error)
	// SuspendUser is adminSuspendUser: every session closes (suspended);
	// four eyes against a privileged role holder (06 H-47).
	SuspendUser(ctx context.Context, a authz.Actor, id uuid.UUID, reason string) (AdminActionResult, error)
	// UnsuspendUser is adminUnsuspendUser.
	UnsuspendUser(ctx context.Context, a authz.Actor, id uuid.UUID, reason string) (AdminUser, error)
	// RevokeUserSessions is adminRevokeUserSessions (reason admin); a
	// non-nil request: the four-eyes request is pending (06 H-47).
	RevokeUserSessions(ctx context.Context, a authz.Actor, id uuid.UUID, reason string) (*AccountActionRequest, error)
	// ResetUserMFA is adminResetUserMfa (R, k2): TOTP and recovery codes
	// deleted, every session closed, a security notice to the user; a
	// non-nil request: the four-eyes request is pending (06 H-47).
	ResetUserMFA(ctx context.Context, a authz.Actor, id uuid.UUID, reason string, proof ReauthProof) (*AccountActionRequest, error)

	// PlatformRoleAssignments is adminListPlatformRoles.
	PlatformRoleAssignments(ctx context.Context, a authz.Actor, q RoleQuery) (RolePage, error)
	// GrantPlatformRole is adminGrantPlatformRole (R, k3): a privileged
	// role opens a pending request (06 H-17), the others take effect.
	GrantPlatformRole(ctx context.Context, a authz.Actor, in RoleGrant) (RoleAssignment, error)
	// ApprovePlatformRole is adminApprovePlatformRole (R): the second
	// platform_admin activates a pending request.
	ApprovePlatformRole(ctx context.Context, a authz.Actor, id uuid.UUID, proof ReauthProof) (RoleAssignment, error)
	// RevokePlatformRole is adminRevokePlatformRole (R, k3): rejects a
	// pending request, revokes a role (privileged: request, then a second
	// admin's confirmation).
	RevokePlatformRole(ctx context.Context, a authz.Actor, id uuid.UUID, reason string, proof ReauthProof) (RoleAssignment, error)

	// StartEduVerification is startEduVerification: a single-use link to
	// the .edu.tr address (24 h). nil (202) whether or not the address is
	// free (only its holder learns that, at confirmation); an unknown
	// domain is 422 identity.edu_domain_unknown; an account without a
	// birth date that sends none is 422 identity.birth_date_required.
	StartEduVerification(ctx context.Context, a authz.Actor, in EduStart) error
	// ConfirmEduVerification is confirmEduVerification: the token's user
	// becomes a verified student for a year; a renewal supersedes the
	// previous verification.
	ConfirmEduVerification(ctx context.Context, a authz.Actor, token string) error
	// SubmitEduDocument is submitEduDocument: a student document goes to
	// the platform staff queue.
	SubmitEduDocument(ctx context.Context, a authz.Actor, in EduDocumentSubmission) (EduView, error)
	// MyEduVerification is getMyEduVerification.
	MyEduVerification(ctx context.Context, a authz.Actor) (MyEdu, error)
	// EduQueue is adminListEduVerifications (student documents).
	EduQueue(ctx context.Context, a authz.Actor, q EduQuery) (EduPage, error)
	// EduDocument is adminGetEduDocument: a ≤ 5-minute download URL,
	// audited on every call.
	EduDocument(ctx context.Context, a authz.Actor, id uuid.UUID) (EduDocumentLink, error)
	// DecideEduVerification is adminDecideEduVerification.
	DecideEduVerification(ctx context.Context, a authz.Actor, id uuid.UUID, in EduDecision) (EduView, error)
}

// PasswordHasher is platform/passwd.Hasher (an interface so tests can count
// the argon2id work of each path).
type PasswordHasher interface {
	Hash(ctx context.Context, pw string) (string, error)
	Verify(ctx context.Context, pw, encoded string) (ok, needsRehash bool, err error)
	VerifyDummy(ctx context.Context, pw string) error
}

// Deps are the dependencies of the identity module. Everything but Hasher,
// Memberships, Secrets and Challenges is required (New returns an error
// otherwise).
type Deps struct {
	Store   Store
	Tx      db.TxManager
	Outbox  outbox.Writer  // identity.email_token_issued, identity.new_sign_in_detected (O), user.active_day (A)
	Queue   queue.Enqueuer // identity.send_security_notice (A, no topic)
	Audit   AuditLogger
	Clock   clock.Clock
	Log     *slog.Logger
	Limiter Limiter         // auth_email, auth_password_reset and reauth in the service (06 H-6); the new sign-in alert cap (BE-209)
	Deriver *crypto.Deriver // e-mail tokens (CRYPTO_TOKEN_KEYS) and the e-mail digest of rate limit keys
	Consent ConsentRecorder // registration consents (same transaction)
	Terms   TermsLedger     // terms of use acceptances (registration, acceptTerms, getMe, the terms gate; BE-124)
	Notices NoticeLookup    // the privacy notice and the terms shown at registration
	Mailer  Mailer          // worker: verification, reset, change and security e-mails; security alerts in the app (BE-205)

	// LinkBaseURL is APP_LINK_BASE_URL (client origin of the e-mail links; internal/platform/applink).
	LinkBaseURL string

	// Hasher hashes and verifies passwords. nil (worker) → every password
	// operation answers 503: only the API and the seed command load the
	// pepper.
	Hasher PasswordHasher
	// Memberships returns org memberships (hooks.memberships, late bound).
	// nil → none (03 §2.1: personal and public actions only).
	Memberships MembershipsFunc
	// Secrets seals and opens TOTP secrets (crypto.Envelope over
	// CRYPTO_KEKS; 05 §14.1). Challenges keeps the 5-minute login
	// challenges of MFA accounts (Redis; 06 H-16) and the open changes of an
	// authenticator app (BE-311). Either nil (the worker)
	// → every MFA operation, the login and the re-authentication of an MFA
	// account answer 503 identity.mfa_unavailable (fail closed).
	Secrets    SecretBox
	Challenges ChallengeStore

	// Student verification (BE-018). Domains resolves university domains
	// (hooks.domainResolver: the directory's allow-list; BE-220 not only
	// .edu.tr; BE-228 exact student or mixed rows, never an alumni or
	// staff domain); nil → every domain is unknown (422
	// identity.edu_domain_unknown: the document path stays open). Files
	// holds student documents and deletes them on erasure, after a virus
	// finding and at the end of their retention; nil → the document
	// operations answer 503 and a document to delete stays (logged).
	// UniversityNames fills university names (nil → IDs only).
	Domains         DomainResolver
	Files           Files
	UniversityNames UniversityNames

	// SMS sends the one-time codes of phone verification, the SMS second
	// step and the SMS password reset (BE-172; SMS_PROVIDER). nil → every
	// SMS operation answers 503 identity.sms_unavailable and a password
	// reset asked by SMS goes by e-mail.
	SMS SMSSender
	// SMSBudget is the ceiling of the SMS codes of the platform (BE-181;
	// SMS_BUDGET_PER_HOUR, SMS_BUDGET_PER_DAY); a value left at zero takes
	// DefaultSMSBudget's.
	SMSBudget SMSBudget
	// SignupEmailBudget is the ceiling of the e-mails an anonymous sign-up
	// causes (BE-265; IDENTITY_SIGNUP_EMAIL_BUDGET_PER_HOUR, _PER_DAY;
	// signup_mail.go); a value left at zero takes
	// DefaultSignupEmailBudget's.
	SignupEmailBudget Budget
	// Destructions records the destruction_logs row of each batch of the
	// unverified account cleanup (BE-265; kvkk's recorder through
	// hooks.destruction). nil → the cleanup refuses to run: no destruction
	// goes unrecorded.
	Destructions privacy.DestructionRecorder
	// IYSHolds cancels the waiting İYS submissions of the accounts the
	// unverified account cleanup erases or a new registration supersedes,
	// with the tombstone (consent; BE-267, BE-268). nil → they stay held
	// until consent.iys_reconcile cancels them (05:30): nothing is sent
	// for an address nobody verified either way.
	IYSHolds IYSHolds

	// Pace holds the answers of the operations that look an account up by
	// an address until AnswerFloor has passed (BE-195, BE-200; pace.go).
	// nil → a runtime timer (production); tests preset one that answers at
	// once.
	Pace Pacer

	// PasswordMinLen is PASSWORD_MIN_LENGTH (BE-237): the shortest
	// password that may be set (registration, reset, change), for every
	// account, with MFA or without. 0 → DefaultPasswordMinLen; otherwise
	// PasswordMinLenFloor..PasswordMinLenCeiling. Existing passwords are
	// not re-checked.
	PasswordMinLen int
}

func (d *Deps) validate() error {
	var errs []error
	for _, c := range []struct {
		name string
		ok   bool
	}{
		{"Store", d.Store != nil}, {"Tx", d.Tx != nil}, {"Outbox", d.Outbox != nil}, {"Queue", d.Queue != nil},
		{"Audit", d.Audit != nil}, {"Clock", d.Clock != nil}, {"Log", d.Log != nil}, {"Limiter", d.Limiter != nil},
		{"Deriver", d.Deriver != nil}, {"Consent", d.Consent != nil}, {"Terms", d.Terms != nil}, {"Notices", d.Notices != nil},
		{"Mailer", d.Mailer != nil}, {"LinkBaseURL", d.LinkBaseURL != ""},
	} {
		if !c.ok {
			errs = append(errs, fmt.Errorf("identity.Deps.%s is missing", c.name))
		}
	}
	if n := d.PasswordMinLen; n != 0 && (n < PasswordMinLenFloor || n > PasswordMinLenCeiling) {
		errs = append(errs, fmt.Errorf("identity.Deps.PasswordMinLen must be 0 (default %d) or between %d and %d", DefaultPasswordMinLen, PasswordMinLenFloor, PasswordMinLenCeiling))
	}
	return errors.Join(errs...)
}

// Module is what identity hands to the composition root.
type Module struct {
	Service Service
	// Students answers student verification questions (Actor resolution,
	// other modules' StudentVerification).
	Students Students
	// Privacy is the KVKK provider: the account becomes a tombstone and
	// its sessions and tokens are deleted (kvkk calls it last).
	Privacy privacy.Provider
	// Sweeper ends the retention of student documents and verifications,
	// platform role assignments and privileged account requests (02 §24.2;
	// BE-057).
	Sweeper privacy.RetentionSweeper
	// TermsGate answers the HTTP terms gate (httpx.TermsGate; BE-124): has
	// the user accepted the terms of use in force for them.
	TermsGate httpx.TermsChecker

	svc *service
}

// PlatformAdmins returns the users holding platform_admin in effect
// (06 H-33: active or revoke_pending; a pending request does not count).
// notify's admin alerts (06 H-40) read it through cmd/koro.
func (m Module) PlatformAdmins(ctx context.Context) ([]uuid.UUID, error) {
	return m.svc.roles().UsersWithRole(ctx, authz.PlatformAdmin)
}

// UnrevokedSessionIDs returns the sessions of userID that nobody closed: not
// revoked, and their row not yet removed (an expired session's row goes 30
// days after it ended). notify's push transport reads it through cmd/koro
// (BE-182).
func (m Module) UnrevokedSessionIDs(ctx context.Context, userID uuid.UUID) ([]uuid.UUID, error) {
	return m.svc.sessions().UnrevokedSessionIDs(ctx, userID)
}

// New builds the identity module.
func New(d Deps) (Module, error) {
	if err := d.validate(); err != nil {
		return Module{}, err
	}
	if d.Pace == nil {
		d.Pace = timerPacer{}
	}
	if d.PasswordMinLen == 0 {
		d.PasswordMinLen = DefaultPasswordMinLen
	}
	s := &service{d: d, smsBudget: newSMSBudgetRules(d.SMSBudget), smsCounts: newLabelCounters(),
		signup: newSignupRules(d.SignupEmailBudget), signups: newLabelCounters(), signupMails: newLabelCounters(),
		signInFails: newLabelCounters(signInFailures...)}
	s.students = eduStudents{s: s}
	s.gate = newTermsGate(s)
	return Module{Service: s, Students: s.students, Privacy: privacyProvider{s: s}, Sweeper: sweeper{retention: d.Store, edu: s.edu(), files: d.Files, tx: d.Tx}, TermsGate: s.gate, svc: s}, nil
}

type service struct {
	d        Deps
	students Students
	gate     *termsGate // the terms gate's passes and versions in force (BE-124)

	smsBudget smsBudgetRules // the SMS budget's limiter rules (BE-181)
	smsCounts *labelCounters // koro_sms_codes_total (BE-181)

	signup      signupRules    // the sign-up e-mail budget's limiter rules (BE-265)
	signups     *labelCounters // koro_signups_total (BE-265)
	signupMails *labelCounters // koro_signup_emails_total (BE-265)

	signInFails *labelCounters // koro_signin_failed_total (BE-305)
}

var _ Service = (*service)(nil)

// now is the service clock in the database's precision (microseconds), so
// the in-memory store keeps exactly what PostgreSQL stores.
func (s *service) now() time.Time { return s.d.Clock.Now().UTC().Truncate(time.Microsecond) }
