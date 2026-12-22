package identity

import (
	"bytes"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/platform/civil"
)

// Status is users.status (02 §5.1).
type Status string

// Account statuses.
const (
	StatusPendingEmail Status = "pending_email" // registered, e-mail not verified: cannot sign in
	StatusActive       Status = "active"
	StatusSuspended    Status = "suspended" // every session closed (revoke_reason suspended)
	StatusErased       Status = "erased"    // tombstone: personal columns NULL (KVKK erasure)
)

// Persona is users.signup_persona: what the user signed up as.
type Persona string

// Signup personas. PersonaPlatform is only created by `koro seed
// bootstrap-admin`; public registration accepts the other four.
const (
	PersonaStudent    Persona = "student"
	PersonaCompany    Persona = "company"
	PersonaUniversity Persona = "university"
	PersonaClub       Persona = "club"
	PersonaPlatform   Persona = "platform"
)

// Locales of users.locale.
const (
	LocaleTR = "tr-TR"
	LocaleEN = "en-US"
)

// User is one users row. Personal columns are empty on a tombstone.
type User struct {
	ID               uuid.UUID
	Status           Status
	Email            string // as entered (trimmed); "" on a tombstone
	EmailNormalized  string // textx.NormalizeEmail(Email): the unique key
	EmailVerifiedAt  *time.Time
	PasswordHash     string // argon2id PHC string; "" = no password (bootstrap admin, erased)
	FirstName        string
	LastName         string
	BirthDate        *civil.Date // mandatory for students (age gate); set once (SetBirthDate)
	Persona          Persona
	Locale           string
	MFAEnabled       bool
	LastLoginAt      *time.Time
	SuspendedAt      *time.Time
	SuspensionReason string
	UnsuspendedAt    *time.Time // the last lifted suspension (BE-265: an unverified account's cleanup window starts again)
	OwnerSince       *time.Time // the address's owner took the account over from its registration (owner_change.go, BE-269); nil: the registration is the owner's
	OwnerConfirmedAt *time.Time // that owner confirmed the names and the persona (updateMe); nil: not yet, or no owner change
	ErasedAt         *time.Time
	FailedLogins     int        // consecutive failed logins and re-authentications
	LockedUntil      *time.Time // account lockout (05 §14.1)
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// MinorProtected is the one age rule of the platform (03 student_minor,
// 02 §5.1; Q-52, BE-202): whether the protections of users under 18 apply
// to someone born on birth at now. They apply to a minor, and to a student
// whose age is unknown (fail closed: a student is anyone verified as one
// at some point, the Actor's StudentStatus verified or lapsed, or signed up
// as one: such an account has no birth date only after an owner change,
// BE-269). An account that never was a student and has no birth date
// (company, university, club personas) is not protected as a minor: the
// minor rules are student rules. Computed on every read, never stored. Every IsMinor identity
// hands out (the Actor through the resolver, Me, UserSummary) comes from
// here.
func MinorProtected(birth *civil.Date, student bool, now time.Time) bool {
	if birth == nil {
		return student
	}
	return birth.IsMinor(now)
}

// WasStudent reports whether a student status counts as a student for
// MinorProtected: verified now or before (lapsed).
func WasStudent(s authz.StudentStatus) bool {
	return s == authz.StudentVerified || s == authz.StudentLapsed
}

// countsAsStudent is the student side of MinorProtected for u: verified (now
// or before) as one, or signed up as one.
func (u User) countsAsStudent(verified bool) bool { return verified || u.Persona == PersonaStudent }

// detailsUnconfirmed reports whether the names and the persona of u may be
// somebody else's: its owner took it over and has not confirmed them yet
// (owner_change.go, BE-269).
func (u User) detailsUnconfirmed() bool { return u.OwnerSince != nil && u.OwnerConfirmedAt == nil }

// locked reports whether the account is locked at now.
func (u User) locked(now time.Time) bool { return u.LockedUntil != nil && now.Before(*u.LockedUntil) }

func (u User) clone() User {
	c := u
	c.EmailVerifiedAt, c.LastLoginAt = cloneTime(u.EmailVerifiedAt), cloneTime(u.LastLoginAt)
	c.SuspendedAt, c.ErasedAt, c.LockedUntil = cloneTime(u.SuspendedAt), cloneTime(u.ErasedAt), cloneTime(u.LockedUntil)
	c.UnsuspendedAt, c.OwnerSince, c.OwnerConfirmedAt = cloneTime(u.UnsuspendedAt), cloneTime(u.OwnerSince), cloneTime(u.OwnerConfirmedAt)
	if u.BirthDate != nil {
		d := *u.BirthDate
		c.BirthDate = &d
	}
	return c
}

func cloneTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := *t
	return &v
}

// ClientKind is sessions.client_kind: it fixes the credential transport
// (web → cookie, mobile → bearer; 03 §2.2-1).
type ClientKind string

// Client kinds.
const (
	ClientWeb    ClientKind = "web"
	ClientMobile ClientKind = "mobile"
)

// RevokeReason is sessions.revoke_reason.
type RevokeReason string

// Revoke reasons (02 §5.2).
const (
	RevokeLogout         RevokeReason = "logout"
	RevokePasswordChange RevokeReason = "password_change"
	RevokeAdmin          RevokeReason = "admin"
	RevokeErasure        RevokeReason = "erasure"
	RevokeMFAReset       RevokeReason = "mfa_reset"
	RevokeSuspended      RevokeReason = "suspended"
	RevokeRoleChange     RevokeReason = "role_change"
	// RevokeMFAChange: the account's second step changed (renewSession,
	// 000227; BE-302).
	RevokeMFAChange RevokeReason = "mfa_change"
	// RevokeReplaced: a sign-in on the same client took the session's place
	// (replaceSession, 000227; BE-302).
	RevokeReplaced RevokeReason = "replaced"
)

func (r RevokeReason) valid() bool {
	switch r {
	case RevokeLogout, RevokePasswordChange, RevokeAdmin, RevokeErasure, RevokeMFAReset, RevokeSuspended, RevokeRoleChange,
		RevokeMFAChange, RevokeReplaced:
		return true
	}
	return false
}

// Session is one sessions row. Only the SHA-256 of the opaque token is
// stored (05 §14.2); the raw token exists once, in the login response.
type Session struct {
	ID                uuid.UUID
	UserID            uuid.UUID
	TokenHash         []byte
	ClientKind        ClientKind
	CreatedAt         time.Time
	LastSeenAt        time.Time
	IdleExpiresAt     time.Time
	AbsoluteExpiresAt time.Time
	MFAVerifiedAt     *time.Time
	RevokedAt         *time.Time
	RevokeReason      RevokeReason
	IP                string // canonical text, "" when unknown
	UserAgent         string
	DeviceLabel       string
}

// live reports whether the session is usable at now (not revoked, inside
// both windows).
func (s Session) live(now time.Time) bool {
	return s.RevokedAt == nil && now.Before(s.IdleExpiresAt) && now.Before(s.AbsoluteExpiresAt)
}

func (s Session) clone() Session {
	c := s
	c.TokenHash = bytes.Clone(s.TokenHash)
	c.MFAVerifiedAt, c.RevokedAt = cloneTime(s.MFAVerifiedAt), cloneTime(s.RevokedAt)
	return c
}

// TokenPurpose is email_tokens.purpose.
type TokenPurpose string

// E-mail token purposes. edu_email belongs to BE-018.
const (
	PurposeAccountEmail  TokenPurpose = "account_email"
	PurposeEmailChange   TokenPurpose = "email_change"
	PurposePasswordReset TokenPurpose = "password_reset"
	PurposeEduEmail      TokenPurpose = "edu_email"
)

// EmailToken is one email_tokens row. The token itself is derived
// (DerivedToken("identity.email_token", key_id, id)) and never stored: the
// worker re-derives it for the e-mail, the database keeps its SHA-256.
type EmailToken struct {
	ID          uuid.UUID
	UserID      uuid.UUID
	Purpose     TokenPurpose
	TargetEmail string // email_change / edu_email target; account_email: a student's address (BE-097); "" otherwise
	KeyID       string
	TokenHash   []byte
	ExpiresAt   time.Time
	ConsumedAt  *time.Time
	Attempts    int
	CreatedAt   time.Time
}

func (t EmailToken) clone() EmailToken {
	c := t
	c.TokenHash = bytes.Clone(t.TokenHash)
	c.ConsumedAt = cloneTime(t.ConsumedAt)
	return c
}

// RoleStatus is platform_role_assignments.status.
type RoleStatus string

// Assignment statuses (02 §5.7). A role is IN EFFECT only while the row is
// active or revoke_pending (06 H-33): a pending request grants nothing.
const (
	RolePending       RoleStatus = "pending"
	RoleActive        RoleStatus = "active"
	RoleRevokePending RoleStatus = "revoke_pending"
	RoleRevoked       RoleStatus = "revoked"
	RoleRejected      RoleStatus = "rejected"
)

// InEffect reports whether an assignment in status s grants its role
// (06 H-33). Every reader of a user's roles uses it.
func (s RoleStatus) InEffect() bool { return s == RoleActive || s == RoleRevokePending }

// RoleAssignment is one platform_role_assignments row (the columns this
// ticket reads and writes; the request/approval flow is BE-016).
type RoleAssignment struct {
	ID                uuid.UUID
	UserID            uuid.UUID
	Role              authz.PlatformRole
	Reason            string
	Status            RoleStatus
	RequestedBy       *uuid.UUID
	RequestedAt       time.Time
	ApprovedBy        *uuid.UUID
	ApprovedAt        *time.Time
	GrantedAt         *time.Time
	RejectedBy        *uuid.UUID
	RejectedAt        *time.Time
	RevokeReason      string
	RevokeRequestedBy *uuid.UUID
	RevokeRequestedAt *time.Time
	RevokedBy         *uuid.UUID
	RevokedAt         *time.Time
}

// bootstrapReason is platform_role_assignments.reason of the rows opened by
// `koro seed bootstrap-admin` (the only privileged rows without a second
// approver, 02 §5.7).
const bootstrapReason = "bootstrap"

// privilegedRole reports whether r is one of the four-eyes roles of 06 H-17:
// granting and revoking it needs a second platform_admin.
func privilegedRole(r authz.PlatformRole) bool {
	return r == authz.PlatformAdmin || r == authz.PlatformFinanceAdmin || r == authz.PlatformTalentAuditor
}

// validPersona reports whether p is a users.signup_persona value.
func validPersona(p Persona) bool {
	switch p {
	case PersonaStudent, PersonaCompany, PersonaUniversity, PersonaClub, PersonaPlatform:
		return true
	}
	return false
}

// validPlatformRole reports whether r is a platform role of 02 §5.7.
func validPlatformRole(r authz.PlatformRole) bool {
	switch r {
	case authz.PlatformAdmin, authz.PlatformModerator, authz.PlatformSupport, authz.PlatformDPO,
		authz.PlatformFinanceAdmin, authz.PlatformTalentAuditor:
		return true
	}
	return false
}

func (a RoleAssignment) clone() RoleAssignment {
	c := a
	c.RequestedBy, c.ApprovedBy, c.RejectedBy = cloneID(a.RequestedBy), cloneID(a.ApprovedBy), cloneID(a.RejectedBy)
	c.RevokeRequestedBy, c.RevokedBy = cloneID(a.RevokeRequestedBy), cloneID(a.RevokedBy)
	c.ApprovedAt, c.GrantedAt, c.RejectedAt = cloneTime(a.ApprovedAt), cloneTime(a.GrantedAt), cloneTime(a.RejectedAt)
	c.RevokeRequestedAt, c.RevokedAt = cloneTime(a.RevokeRequestedAt), cloneTime(a.RevokedAt)
	return c
}

func cloneID(p *uuid.UUID) *uuid.UUID {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// RoleQuery is one page of adminListPlatformRoles, newest first.
type RoleQuery struct {
	Role         authz.PlatformRole // "" = every role
	IncludeEnded bool               // revoked and rejected rows too
	After        *uuid.UUID         // the last assignment ID of the previous page
	Limit        int
}

// TOTP is one mfa_totp row (02 §5.5). The secret exists only sealed
// (crypto.Envelope, purpose identity.mfa_secret); the plaintext lives in
// memory for one verification and in the enrollTotp and startTotpChange
// responses, nowhere else.
type TOTP struct {
	UserID       uuid.UUID
	SecretEnc    []byte
	ConfirmedAt  *time.Time // nil: enrollment not confirmed yet (MFA still off)
	LastUsedStep *int64     // replay guard: the last accepted 30-second step
	CreatedAt    time.Time
}

// since tells one confirmed TOTP of an account from the next one: when it was
// confirmed (µs); 0 when none is.
func (t TOTP) since() int64 {
	if t.ConfirmedAt == nil {
		return 0
	}
	return t.ConfirmedAt.UnixMicro()
}

func (t TOTP) clone() TOTP {
	c := t
	c.SecretEnc = bytes.Clone(t.SecretEnc)
	c.ConfirmedAt = cloneTime(t.ConfirmedAt)
	if t.LastUsedStep != nil {
		v := *t.LastUsedStep
		c.LastUsedStep = &v
	}
	return c
}

// UserSearch is one page of adminQueryUsers, newest first. Exactly one of
// Email (normalized, exact) and Name (a fragment of "first last") may be
// set; neither lists every account (Status, Persona and PlatformRole still
// apply).
type UserSearch struct {
	Email   string
	Name    string
	Status  Status  // "" = every status
	Persona Persona // "" = every sign-up role (BE-190)
	// PlatformRole keeps the accounts holding this platform role in effect
	// (06 H-33: active or revoke_pending; a pending request grants
	// nothing); "" = no role filter (BE-190).
	PlatformRole authz.PlatformRole
	After        *uuid.UUID
	Limit        int
}

// AccountActionKind is privileged_account_actions.action: an admin action
// against an account that needs four eyes when the account holds a
// privileged role (06 H-47).
type AccountActionKind string

// Account actions under four eyes.
const (
	AccountSuspend        AccountActionKind = "suspend"
	AccountRevokeSessions AccountActionKind = "revoke_sessions"
	AccountResetMFA       AccountActionKind = "reset_mfa"
)

// AccountActionStatus is privileged_account_actions.status.
type AccountActionStatus string

// Request statuses.
const (
	AccountActionPending  AccountActionStatus = "pending"
	AccountActionApproved AccountActionStatus = "approved"
	AccountActionExpired  AccountActionStatus = "expired"
)

// AccountActionRequest is one privileged_account_actions row: the first
// eye's request (pending) and, once a second platform_admin repeats the
// call, its approval.
type AccountActionRequest struct {
	ID           uuid.UUID
	TargetUserID uuid.UUID
	Action       AccountActionKind
	Reason       string
	Status       AccountActionStatus
	RequestedBy  uuid.UUID
	RequestedAt  time.Time
	ExpiresAt    time.Time
	ApprovedBy   *uuid.UUID
	ApprovedAt   *time.Time
}

func (r AccountActionRequest) clone() AccountActionRequest {
	c := r
	c.ApprovedBy, c.ApprovedAt = cloneID(r.ApprovedBy), cloneTime(r.ApprovedAt)
	return c
}
