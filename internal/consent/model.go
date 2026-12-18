package consent

import (
	"bytes"
	"crypto/sha256"
	"strings"
	"time"
	"uuid"
)

// Purpose is consent_purposes.code (02 §4.1): what a user consents to.
type Purpose string

// The purposes seeded by migration 000011 (02 §4.1).
const (
	PurposeCommercialEmail  Purpose = "commercial_email"
	PurposeCommercialSMS    Purpose = "commercial_sms"
	PurposeCommercialPush   Purpose = "commercial_push"
	PurposeDiscoveryProfile Purpose = "discovery_profile"
	PurposeContactInfoShare Purpose = "contact_info_share"
	PurposeEventSponsor     Purpose = "event_sponsor_share"
	PurposeActivityRanking  Purpose = "activity_ranking"
)

// LegalBasis is consent_purposes.legal_basis. Only explicit_consent purposes
// are recorded in the ledger: a purpose that rests on the contract (or any
// other basis) is not consented to, so consent can never be bundled with
// the terms of service (Kurul 2026/347).
type LegalBasis string

// Legal bases.
const (
	BasisExplicitConsent    LegalBasis = "explicit_consent"
	BasisContract           LegalBasis = "contract"
	BasisLegalObligation    LegalBasis = "legal_obligation"
	BasisLegitimateInterest LegalBasis = "legitimate_interest"
)

// ScopeType is consent_purposes.scope_type and consents.scope_type: whether a
// consent is given once per user ("none") or per event registration.
type ScopeType string

// Scope types.
const (
	ScopeNone         ScopeType = "none"
	ScopeRegistration ScopeType = "registration"
)

// IYSChannel is the İYS (commercial message registry) channel of a purpose.
type IYSChannel string

// İYS channels (02 §4.1, §4.4).
const (
	IYSEmail IYSChannel = "email"
	IYSSMS   IYSChannel = "sms"
	IYSCall  IYSChannel = "call"
)

// PurposeDef is one consent_purposes row (02 §4.1). Rows are never deleted:
// Active=false retires a purpose.
type PurposeDef struct {
	Code          Purpose     `gorm:"column:code;primaryKey"`
	DescriptionTR string      `gorm:"column:description_tr"`
	LegalBasis    LegalBasis  `gorm:"column:legal_basis"`
	RequiresIYS   bool        `gorm:"column:requires_iys"`
	IYSChannel    *IYSChannel `gorm:"column:iys_channel"`
	ScopeType     ScopeType   `gorm:"column:scope_type"`
	Active        bool        `gorm:"column:active"`
	CreatedAt     time.Time   `gorm:"column:created_at"`
}

// TableName implements gorm's Tabler.
func (PurposeDef) TableName() string { return "consent_purposes" }

// minorRestricted is 03 k12: a minor may not grant these purposes (the
// commercial_* channels, Level 2 discovery, contact sharing and sponsor
// sharing). Withdrawing is always allowed.
func (p PurposeDef) minorRestricted() bool {
	switch p.Code {
	case PurposeDiscoveryProfile, PurposeContactInfoShare, PurposeEventSponsor:
		return true
	}
	return strings.HasPrefix(string(p.Code), "commercial_")
}

// NoticeKind is notice_versions.kind (02 §4.2). A privacy notice
// (aydınlatma) is shown, never consented to; a consent text belongs to
// exactly one purpose; terms of use are never consent proof.
type NoticeKind string

// Notice kinds.
const (
	KindPrivacyNotice NoticeKind = "privacy_notice"
	KindConsentText   NoticeKind = "consent_text"
	KindTermsOfUse    NoticeKind = "terms_of_use"
	KindCookieNotice  NoticeKind = "cookie_notice"
)

// Audience is notice_versions.audience.
type Audience string

// Audiences. AudienceAll is the fallback of every other audience.
const (
	AudienceAll        Audience = "all"
	AudienceStudent    Audience = "student"
	AudienceCompany    Audience = "company"
	AudienceClub       Audience = "club"
	AudienceUniversity Audience = "university"
)

// Locales of notice_versions.locale. LocaleTR is the fallback.
const (
	LocaleTR = "tr-TR"
	LocaleEN = "en-US"
)

// NoticeStatus is derived from published_at and retired_at.
type NoticeStatus string

// Notice statuses.
const (
	StatusDraft     NoticeStatus = "draft"     // editable, invisible to the public
	StatusPublished NoticeStatus = "published" // the current version of its key
	StatusRetired   NoticeStatus = "retired"   // replaced or withdrawn; still readable (proof)
)

// Notice is one notice_versions row (02 §4.2). A published row never
// changes again except for retired_at, once (notice_versions_guard).
type Notice struct {
	ID          uuid.UUID  `gorm:"column:id;primaryKey"`
	Kind        NoticeKind `gorm:"column:kind"`
	PurposeCode *Purpose   `gorm:"column:purpose_code"`
	Audience    Audience   `gorm:"column:audience"`
	Locale      string     `gorm:"column:locale"`
	Version     string     `gorm:"column:version"`
	Title       string     `gorm:"column:title"`
	BodyMD      string     `gorm:"column:body_md"`
	BodySHA256  []byte     `gorm:"column:body_sha256"`
	PublishedAt *time.Time `gorm:"column:published_at"`
	RetiredAt   *time.Time `gorm:"column:retired_at"`
	CreatedBy   *uuid.UUID `gorm:"column:created_by"`
	CreatedAt   time.Time  `gorm:"column:created_at"`
}

// TableName implements gorm's Tabler.
func (Notice) TableName() string { return "notice_versions" }

// Status returns the notice's lifecycle state.
func (n Notice) Status() NoticeStatus {
	switch {
	case n.RetiredAt != nil:
		return StatusRetired
	case n.PublishedAt != nil:
		return StatusPublished
	}
	return StatusDraft
}

// Key identifies the slot a published notice occupies (one current version
// per key; notice_versions_current_uq).
func (n Notice) Key() NoticeKey {
	return NoticeKey{Kind: n.Kind, Purpose: n.PurposeCode, Audience: n.Audience, Locale: n.Locale}
}

func (n Notice) clone() Notice {
	c := n
	c.BodySHA256 = bytes.Clone(n.BodySHA256)
	if n.PurposeCode != nil {
		p := *n.PurposeCode
		c.PurposeCode = &p
	}
	return c
}

// NoticeKey is (kind, purpose, audience, locale): the key of
// notice_versions_current_uq.
type NoticeKey struct {
	Kind     NoticeKind
	Purpose  *Purpose // set for consent texts only
	Audience Audience
	Locale   string
}

// same reports whether k and o name the same slot.
func (k NoticeKey) same(o NoticeKey) bool {
	return k.Kind == o.Kind && k.purpose() == o.purpose() && k.Audience == o.Audience && k.Locale == o.Locale
}

func (k NoticeKey) purpose() Purpose {
	if k.Purpose == nil {
		return ""
	}
	return *k.Purpose
}

// BodyDigest is body_sha256: the SHA-256 of the exact UTF-8 bytes of a
// notice body. Clients send it back as text_sha256 to prove which text was
// shown.
func BodyDigest(body string) []byte {
	s := sha256.Sum256([]byte(body))
	return s[:]
}

// Action is consents.action. The ledger only grows: a withdrawal is a new
// row (02 §4.3).
type Action string

// Consent actions.
const (
	Granted   Action = "granted"
	Withdrawn Action = "withdrawn"
)

// Channel is consents.channel: where the consent act happened.
type Channel string

// Channels. ChannelEmailLink is withdrawal-only (one-click unsubscribe): an
// explicit consent is an affirmative act on a page that shows the consent
// text, never a click in a message (and never part of a verification/OTP
// step, Kurul 2025/1072). ChannelIYS is withdrawal-only too: a refusal the
// recipient gave İYS directly (or through another brand channel İYS
// records), written by consent.iys_status_sync (BE-103, T-312; 000143). An
// İYS approval never becomes a Koro grant: the grant needs the shown text.
// ChannelSystem is withdrawal-only as well: Koro itself ended a consent of
// a registration nobody proved to be the address owner's
// (WithdrawUnproven, BE-269; 000217), the only writer of the channel.
const (
	ChannelWeb       Channel = "web"
	ChannelMobile    Channel = "mobile"
	ChannelEmailLink Channel = "email_link"
	ChannelAdmin     Channel = "admin"
	ChannelImport    Channel = "import"
	ChannelIYS       Channel = "iys"
	ChannelSystem    Channel = "system"
)

// Consent is one consents row (02 §4.3, append-only).
type Consent struct {
	ID              uuid.UUID
	UserID          uuid.UUID
	PurposeCode     Purpose
	Action          Action
	NoticeVersionID *uuid.UUID
	TextSHA256      []byte
	ScopeType       ScopeType
	ScopeID         *uuid.UUID
	Channel         Channel
	IP              string // canonical text, "" when unknown
	UserAgent       string
	OccurredAt      time.Time
	CreatedAt       time.Time
}

func (c Consent) clone() Consent {
	out := c
	out.TextSHA256 = bytes.Clone(c.TextSHA256)
	return out
}

// SubmissionStatus is iys_submissions.status.
//
//	held ──► pending        the recipient verified the address (released; BE-267)
//	  ╲
//	   ► cancelled          the account was erased first, a later act superseded it, the
//	                        approval is too late for İYS (BE-271), or the consent was not
//	                        shown to be the address owner's (BE-269; terminal)
//	pending ──► sent        İYS accepted the record (terminal)
//	   │   ╲
//	   │    ► skipped       no real İYS client configured (terminal; dev)
//	   ▼
//	failed ──► sent | failed | skipped   (retried by the task and consent.iys_reconcile)
//	       ──► cancelled    İYS refused an approval as too late (terminal; BE-271)
//
// A submission of an account whose address nobody has verified yet is
// written held (and a pending or failed one found so is held again): it
// never reaches İYS until the address is verified (BE-267, T-465).
type SubmissionStatus string

// Submission statuses.
const (
	SubmissionPending   SubmissionStatus = "pending"
	SubmissionSent      SubmissionStatus = "sent"
	SubmissionFailed    SubmissionStatus = "failed"
	SubmissionSkipped   SubmissionStatus = "skipped"
	SubmissionHeld      SubmissionStatus = "held"
	SubmissionCancelled SubmissionStatus = "cancelled"
)

// open reports whether the submission still has to reach İYS.
func (s SubmissionStatus) open() bool { return s == SubmissionPending || s == SubmissionFailed }

// Submission is one iys_submissions row (02 §4.4): the İYS delivery of one
// consent row of a requires_iys purpose. CreatedAt and UpdatedAt are read
// only: the column defaults and iys_submissions_touch_updated_at stamp them
// with the database clock alone (02 §0.1 [ts], BE-069).
type Submission struct {
	ID               uuid.UUID        `gorm:"column:id;primaryKey"`
	ConsentID        uuid.UUID        `gorm:"column:consent_id"`
	Channel          IYSChannel       `gorm:"column:channel"`
	Status           SubmissionStatus `gorm:"column:status"`
	IYSTransactionID *string          `gorm:"column:iys_transaction_id"`
	Attempts         int              `gorm:"column:attempts"`
	LastError        *string          `gorm:"column:last_error"`
	SentAt           *time.Time       `gorm:"column:sent_at"`
	CreatedAt        time.Time        `gorm:"column:created_at;->"`
	UpdatedAt        time.Time        `gorm:"column:updated_at;->"`
}

// TableName implements gorm's Tabler.
func (Submission) TableName() string { return "iys_submissions" }

// IYSSync is one iys_status_syncs row (000143; BE-103): the last complete
// İYS status reconciliation of an İYS channel. SyncedAt is the start of
// that run: every refusal İYS held at that instant for a recipient with a
// grant in force is in the ledger. UpdatedAt is read only (the column
// default and koro_touch_updated_at stamp it with the database clock).
type IYSSync struct {
	Channel   IYSChannel `gorm:"column:channel;primaryKey"`
	SyncedAt  time.Time  `gorm:"column:synced_at"`
	Checked   int        `gorm:"column:checked"`
	Withdrawn int        `gorm:"column:withdrawn"`
	UpdatedAt time.Time  `gorm:"column:updated_at;->"`
}

// TableName implements gorm's Tabler.
func (IYSSync) TableName() string { return "iys_status_syncs" }

// IYSFeedState is one iys_change_feeds row (000146; BE-105): the read
// position of an İYS change feed. Horizon: every change the feed recorded
// before it has been applied (nil before the first complete page).
// SweepDueAt: the feed lost changes (first read, a horizon older than the
// feed's window) and a full reconciliation of every grant in force is due
// since then; nil when none is. UpdatedAt is read only.
type IYSFeedState struct {
	Feed       string     `gorm:"column:feed;primaryKey"`
	Cursor     string     `gorm:"column:cursor_token"`
	Horizon    *time.Time `gorm:"column:horizon"`
	SweepDueAt *time.Time `gorm:"column:sweep_due_at"`
	UpdatedAt  time.Time  `gorm:"column:updated_at;->"`
}

// TableName implements gorm's Tabler.
func (IYSFeedState) TableName() string { return "iys_change_feeds" }

// CurrentConsent is the newest act of a (purpose, scope) with whether it
// still has to be given again.
type CurrentConsent struct {
	Consent
	// RenewalRequired: a commercial grant that İYS did not get in time
	// (BE-271, iys_deadline.go): it counts for no commercial message until
	// the subject grants it again.
	RenewalRequired bool
}

// After is the keyset position of a consent list (occurred_at DESC, id DESC).
type After struct {
	At time.Time
	ID uuid.UUID
}

// Page is one page of consents, newest first; Next is nil on the last page.
type Page struct {
	Items []Consent
	Next  *After
}
