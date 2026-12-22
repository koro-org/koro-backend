package identity

import (
	"context"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/consent"
	"koro/internal/files"
	"koro/internal/notify"
	"koro/internal/platform/ratelimit"
	"koro/internal/platform/sms"
)

// AuditLogger is what identity needs from audit (L1): every write, failed
// logins and failed re-authentications are logged in the business
// transaction.
type AuditLogger interface {
	// Log appends an audit event in the transaction carried by ctx.
	// sync-write: audit.Logger.Log
	Log(ctx context.Context, e audit.Event) error
}

// ConsentRecorder is the consents of a registration: recorded in the
// registration transaction (01 §6.3 "identity kayıt → consent.Recorder.Record")
// and withdrawn in the one that hands the account to the owner of its
// address (BE-269, owner_change.go; 01 §6.3 doc patch).
type ConsentRecorder interface {
	// Record appends one consent act in the transaction carried by ctx.
	// sync-write: consent.Recorder.Record
	Record(ctx context.Context, in consent.RecordInput) (uuid.UUID, error)
	// WithdrawUnproven withdraws every consent of userID still granted, in
	// the transaction carried by ctx, and returns how many. İYS learns
	// nothing about an approval that never reached it.
	// sync-write: consent.RegistrationConsents.WithdrawUnproven
	WithdrawUnproven(ctx context.Context, userID uuid.UUID) (int, error)
}

// IYSHolds is consent's side of an account erased before anyone verified
// its address (BE-267, T-465): the İYS submissions of its consents waited
// for the verification (never sent), and what made it a tombstone (the
// unverified account cleanup, a registration that superseded it: BE-268)
// cancels them in the tombstone's transaction (01 §6.3 "identity temizlik →
// consent.IYSHolds.CancelHeldIYS"). No ONAY went, so no RET is due.
type IYSHolds interface {
	// CancelHeldIYS cancels the held İYS submissions of userIDs in the
	// transaction carried by ctx and returns how many.
	// sync-write: consent.IYSHolds.CancelHeldIYS
	CancelHeldIYS(ctx context.Context, userIDs []uuid.UUID) (int, error)
}

// TermsLedger is consent's terms of use acceptance ledger (BE-118, Q-17):
// registration and acceptTerms record the acceptance in identity's
// transaction; getMe reads whether the current terms are accepted.
type TermsLedger interface {
	// CheckTerms returns consent.ErrTermsNotCurrent unless noticeID is the
	// current terms of use of the audience (read only: before the address
	// lookup of a registration).
	CheckTerms(ctx context.Context, noticeID uuid.UUID, aud consent.Audience) error
	// RecordTerms appends one acceptance in the transaction carried by ctx;
	// consent.ErrTermsNotCurrent when the notice is not the current terms
	// of use of the audience. A version accepted before is not recorded
	// twice, except by the owner of an account that was taken over
	// (in.AfterOwnerChange, BE-269).
	// sync-write: consent.TermsLedger.RecordTerms
	RecordTerms(ctx context.Context, in consent.TermsInput) (consent.TermsAcceptance, error)
	// TermsStatus returns the terms of use in force for the audience and
	// locale and whether userID accepted them.
	TermsStatus(ctx context.Context, userID uuid.UUID, aud consent.Audience, locale string) (consent.TermsStatus, error)
	// Current returns the published version of key (consent.Notices:
	// audience all, then locale tr-TR, as fallbacks) or consent.ErrNoNotice:
	// the terms gate's view of the terms in force and the readers of a new
	// version (BE-124).
	Current(ctx context.Context, key consent.NoticeKey) (consent.Notice, error)
}

// NoticeInfo is what registration needs to know about the privacy notice
// and the terms of use the client showed (02 §4.2).
type NoticeInfo struct {
	ID         uuid.UUID
	Kind       consent.NoticeKind
	Purpose    consent.Purpose // consent texts only
	Audience   consent.Audience
	Version    string
	BodySHA256 []byte
	Published  bool // published and not retired: the current version of its key
}

// NoticeLookup finds a notice version (consent, L2). Adapted in
// cmd/koro/wire_identity.go from consent.Service.GetNotice.
type NoticeLookup interface {
	// NoticeByID returns the notice or ErrNotFound (drafts are not found).
	NoticeByID(ctx context.Context, id uuid.UUID) (NoticeInfo, error)
}

// Mailer sends e-mail, in-app notifications and push in the worker
// (notify, L3; 01 §5.3: identity passes the address, notify never resolves
// recipients).
type Mailer interface {
	Send(ctx context.Context, m notify.Message) (uuid.UUID, error)
}

// SMSSender sends one SMS (internal/platform/sms; BE-172): the adapter
// SMS_PROVIDER names (cmd/koro/wire_identity.go smsSenders). Only the worker
// sends (identity.send_sms_code); the API holds it to know whether SMS is
// available. The adapter maps its provider's answers to sms.ErrRejected,
// sms.ErrInvalidNumber and sms.ErrThrottled (smscontract).
type SMSSender interface {
	Send(ctx context.Context, m sms.Message) (sms.Receipt, error)
}

// Limiter is the rate limiter of the classes the middleware cannot key
// (04 §1.9: auth_email's e-mail digest, reauth's failed attempts; 06 H-6)
// and of the failed sign-ins per client IP (sign_in_limit.go).
type Limiter interface {
	Allow(ctx context.Context, rule ratelimit.Rule, key string) (ratelimit.Result, error)
	Refund(ctx context.Context, rule ratelimit.Rule, key string) error
}

// MFAChallenge is the answer of a login that needs a second factor
// (03 §6.4-1: no half-authenticated session exists).
type MFAChallenge struct {
	ID        string // a token (token.New)
	ExpiresAt time.Time
	// Methods are the second factors the account may complete with:
	// "totp", "recovery_code", "sms" (BE-172).
	Methods []string
	// PhoneHint is the masked number an SMS code goes to ("" without sms).
	PhoneHint string
}

// SecretBox seals and opens secrets at rest (crypto.Envelope).
type SecretBox interface {
	Seal(ctx context.Context, purpose string, plaintext []byte) ([]byte, error)
	Open(ctx context.Context, purpose string, sealed []byte) ([]byte, error)
}

// ChallengeStore keeps short-lived login challenges and the open change of an
// account's authenticator app (Redis in production, 06 H-16; cmd/koro adapts
// go-redis, identity never imports it). The key of a challenge is the digest
// of its ID, so the store never holds a usable ID; a change is keyed by its
// account and holds the new secret sealed (SecretBox).
type ChallengeStore interface {
	// Put stores value under key for ttl (> 0), in place of an earlier one.
	Put(ctx context.Context, key string, value []byte, ttl time.Duration) error
	// Get returns the value of key and leaves it. found=false when there is
	// none or it expired.
	Get(ctx context.Context, key string) (value []byte, found bool, err error)
	// Take returns the value of key and removes it atomically (GETDEL):
	// a challenge is used at most once. found=false when there is none or
	// it expired.
	Take(ctx context.Context, key string) (value []byte, found bool, err error)
}

// MembershipsFunc returns the active org memberships of a user (orgs,
// through cmd/koro's hooks.memberships; 03 §2.1). identity needs them for
// the session policy (03 §6.4: MFA roles get 30 min / 12 h sessions) and
// hands them to the Actor; it never imports orgs (01 §5.3).
type MembershipsFunc func(ctx context.Context, userID uuid.UUID) ([]authz.Membership, error)

// Files is what identity needs from files (L2) for student documents
// (01 §4.6): the upload's metadata, attaching it to its verification and
// the short-lived download of the review.
type Files interface {
	// Get returns the file's metadata or files.ErrNotFound.
	Get(ctx context.Context, fileID uuid.UUID) (files.FileMeta, error)
	// Attach binds the document to its verification in the caller's
	// transaction (orphan cleanup leaves it alone).
	// sync-write: files.Files.Attach
	Attach(ctx context.Context, a authz.Actor, fileID uuid.UUID, owner files.Owner) error
	// PresignGet returns a download URL valid for ttl (≤ 5 minutes) of a
	// clean file; files.ErrNotClean otherwise.
	PresignGet(ctx context.Context, fileID uuid.UUID, ttl time.Duration) (files.Download, error)
	// Delete removes a student document in the caller's transaction once
	// identity has cleared its reference: erasure, a document the virus
	// scan rejected (01 §6.2 file.rejected) and the end of its retention
	// (edu_document, BE-057). The objects go after the commit. The pair is
	// on the 01 §6.3 allow-list (T-221, BE-057).
	// sync-write: files.Files.Delete
	Delete(ctx context.Context, a authz.Actor, fileID uuid.UUID) error
}

// DomainResolver maps the domain of a student address to a university
// (hooks.domainResolver: directory.Catalog.StudentUniversityByEmailDomain,
// 01 §5.3; identity never imports directory). found=false: not a student
// domain of a known university (unlisted, a subdomain of a listed one, or
// a staff or alumni domain; BE-228).
type DomainResolver func(ctx context.Context, domain string) (universityID uuid.UUID, found bool, err error)

// UniversityNames returns the display names of universities (directory).
// Optional: nil, or a missing ID, leaves the name out of the answers.
type UniversityNames func(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error)
