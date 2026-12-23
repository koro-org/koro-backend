package consent

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"
	"uuid"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"koro/internal/platform/db"
)

// NewGormStore returns the PostgreSQL store over consent_purposes,
// notice_versions, consents (+ the consent_current view),
// iys_submissions (02 §4) and iys_status_syncs (000143, BE-103).
func NewGormStore(orm *gorm.DB) Store { return gormStore{orm: orm} }

type gormStore struct{ orm *gorm.DB }

// noticeConstraints maps the notice_versions constraints to module errors.
var noticeConstraints = db.Constraints{
	"notice_versions_version_uq":        ErrNoticeVersionTaken,
	"notice_versions_current_uq":        ErrNoticeState,
	"notice_versions_purpose_code_fkey": ErrUnknownPurpose,
}

// consentCols are the selected consents columns; ip is read as host text
// (the canonical form the in-memory store keeps).
const consentCols = `id, user_id, purpose_code, action, notice_version_id, text_sha256, scope_type, scope_id,
	channel, host(ip) AS ip, user_agent, occurred_at, created_at`

// consentRow scans one consents (or consent_current) row.
type consentRow struct {
	ID              uuid.UUID  `gorm:"column:id"`
	UserID          uuid.UUID  `gorm:"column:user_id"`
	PurposeCode     string     `gorm:"column:purpose_code"`
	Action          string     `gorm:"column:action"`
	NoticeVersionID *uuid.UUID `gorm:"column:notice_version_id"`
	TextSHA256      []byte     `gorm:"column:text_sha256"`
	ScopeType       string     `gorm:"column:scope_type"`
	ScopeID         *uuid.UUID `gorm:"column:scope_id"`
	Channel         string     `gorm:"column:channel"`
	IP              *string    `gorm:"column:ip"`
	UserAgent       *string    `gorm:"column:user_agent"`
	OccurredAt      time.Time  `gorm:"column:occurred_at"`
	CreatedAt       time.Time  `gorm:"column:created_at"`
}

// toConsent converts a scanned row.
func toConsent(r consentRow) Consent {
	c := Consent{
		ID: r.ID, UserID: r.UserID, PurposeCode: Purpose(r.PurposeCode), Action: Action(r.Action),
		NoticeVersionID: r.NoticeVersionID, TextSHA256: r.TextSHA256, ScopeType: ScopeType(r.ScopeType),
		ScopeID: r.ScopeID, Channel: Channel(r.Channel), OccurredAt: r.OccurredAt.UTC(), CreatedAt: r.CreatedAt.UTC(),
	}
	if r.IP != nil {
		c.IP = canonicalIP(*r.IP)
	}
	if r.UserAgent != nil {
		c.UserAgent = *r.UserAgent
	}
	return c
}

func consents(rows []consentRow) []Consent {
	out := make([]Consent, len(rows))
	for i, r := range rows {
		out[i] = toConsent(r)
	}
	return out
}

// canonicalIP returns the canonical text of an IP address ("" if s is not
// one), as PostgreSQL's host(inet) prints a host address.
func canonicalIP(s string) string {
	a, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil {
		return ""
	}
	return a.Unmap().WithZone("").String()
}

// noticeUTC normalises the timestamps of a scanned notice.
func noticeUTC(n Notice) Notice {
	n.PublishedAt, n.RetiredAt, n.CreatedAt = db.UTCPtr(n.PublishedAt), db.UTCPtr(n.RetiredAt), n.CreatedAt.UTC()
	return n
}

// Purposes implements Store.
//
// cross-org: platform reference table.
func (s gormStore) Purposes(ctx context.Context) ([]PurposeDef, error) {
	var out []PurposeDef
	if err := db.Conn(ctx, s.orm).Order("code").Find(&out).Error; err != nil {
		return nil, fmt.Errorf("consent: purposes: %w", err)
	}
	for i := range out {
		out[i].CreatedAt = out[i].CreatedAt.UTC()
	}
	return out, nil
}

// Purpose implements Store.
//
// cross-org: platform reference table.
func (s gormStore) Purpose(ctx context.Context, code Purpose) (PurposeDef, error) {
	return s.purpose(ctx, code, false)
}

// LockPurpose implements Store.
//
// cross-org: platform reference table.
func (s gormStore) LockPurpose(ctx context.Context, code Purpose) (PurposeDef, error) {
	return s.purpose(ctx, code, true)
}

// cross-org: platform reference table.
func (s gormStore) purpose(ctx context.Context, code Purpose, lock bool) (PurposeDef, error) {
	q := db.Conn(ctx, s.orm)
	if lock {
		q = q.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate})
	}
	var p PurposeDef
	if err := q.Where("code = ?", string(code)).Take(&p).Error; err != nil {
		if db.IsNotFound(err) {
			return PurposeDef{}, ErrUnknownPurpose
		}
		return PurposeDef{}, fmt.Errorf("consent: purpose: %w", err)
	}
	p.CreatedAt = p.CreatedAt.UTC()
	return p, nil
}

// UpdatePurpose implements Store.
//
// cross-org: platform reference table.
func (s gormStore) UpdatePurpose(ctx context.Context, p PurposeDef) error {
	res := db.Conn(ctx, s.orm).Model(&PurposeDef{}).Where("code = ?", string(p.Code)).
		Updates(map[string]any{"description_tr": p.DescriptionTR, "active": p.Active})
	if res.Error != nil {
		return fmt.Errorf("consent: update purpose: %w", db.Translate(res.Error))
	}
	if res.RowsAffected == 0 {
		return ErrUnknownPurpose
	}
	return nil
}

// InsertNotice implements Store.
//
// cross-org: platform-wide texts.
func (s gormStore) InsertNotice(ctx context.Context, n Notice) error {
	n.PublishedAt, n.RetiredAt = nil, nil
	if err := db.Conn(ctx, s.orm).Create(&n).Error; err != nil {
		return fmt.Errorf("consent: insert notice: %w", noticeConstraints.Translate(err))
	}
	return nil
}

// Notice implements Store.
//
// cross-org: platform-wide texts.
func (s gormStore) Notice(ctx context.Context, id uuid.UUID) (Notice, error) {
	return s.notice(ctx, id, false)
}

// LockNotice implements Store.
//
// cross-org: platform-wide texts.
func (s gormStore) LockNotice(ctx context.Context, id uuid.UUID) (Notice, error) {
	return s.notice(ctx, id, true)
}

// cross-org: platform-wide texts.
func (s gormStore) notice(ctx context.Context, id uuid.UUID, lock bool) (Notice, error) {
	q := db.Conn(ctx, s.orm)
	if lock {
		q = q.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate})
	}
	var n Notice
	if err := q.Where("id = ?", id).Take(&n).Error; err != nil {
		if db.IsNotFound(err) {
			return Notice{}, ErrNotFound
		}
		return Notice{}, fmt.Errorf("consent: notice: %w", err)
	}
	return noticeUTC(n), nil
}

// LockCurrent implements Store.
//
// cross-org: platform-wide texts.
func (s gormStore) LockCurrent(ctx context.Context, key NoticeKey) (Notice, bool, error) {
	var out []Notice
	err := db.Conn(ctx, s.orm).Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
		Where("kind = ? AND coalesce(purpose_code, '') = ? AND audience = ? AND locale = ?",
			string(key.Kind), string(key.purpose()), string(key.Audience), key.Locale).
		Where("published_at IS NOT NULL AND retired_at IS NULL").Limit(1).Find(&out).Error
	if err != nil {
		return Notice{}, false, fmt.Errorf("consent: lock current notice: %w", err)
	}
	if len(out) == 0 {
		return Notice{}, false, nil
	}
	return noticeUTC(out[0]), true, nil
}

// ListNotices implements Store.
//
// cross-org: platform-wide texts.
func (s gormStore) ListNotices(ctx context.Context, f NoticeListFilter, after *uuid.UUID, limit int) ([]Notice, error) {
	tx := db.Conn(ctx, s.orm).Model(&Notice{})
	if f.Kind != nil {
		tx = tx.Where("kind = ?", string(*f.Kind))
	}
	if f.Purpose != nil {
		tx = tx.Where("purpose_code = ?", string(*f.Purpose))
	}
	if f.Audience != nil {
		tx = tx.Where("audience = ?", string(*f.Audience))
	}
	if f.Locale != nil {
		tx = tx.Where("locale = ?", *f.Locale)
	}
	if f.Status != nil {
		switch *f.Status {
		case StatusDraft:
			tx = tx.Where("published_at IS NULL AND retired_at IS NULL")
		case StatusPublished:
			tx = tx.Where("published_at IS NOT NULL AND retired_at IS NULL")
		default:
			tx = tx.Where("retired_at IS NOT NULL")
		}
	}
	if after != nil {
		tx = tx.Where("id < ?", *after)
	}
	var out []Notice
	if err := tx.Order("id DESC").Limit(limit).Find(&out).Error; err != nil {
		return nil, fmt.Errorf("consent: list notices: %w", err)
	}
	for i := range out {
		out[i] = noticeUTC(out[i])
	}
	return out, nil
}

// CurrentNotices implements Store.
//
// cross-org: platform-wide texts.
func (s gormStore) CurrentNotices(ctx context.Context, q CurrentQuery) ([]Notice, error) {
	tx := db.Conn(ctx, s.orm).Where("published_at IS NOT NULL AND retired_at IS NULL")
	if q.Kind != nil {
		tx = tx.Where("kind = ?", string(*q.Kind))
	}
	if q.Purpose != nil {
		tx = tx.Where("purpose_code = ?", string(*q.Purpose))
	}
	if len(q.Audiences) > 0 {
		aud := make([]string, len(q.Audiences))
		for i, a := range q.Audiences {
			aud[i] = string(a)
		}
		tx = tx.Where("audience IN ?", aud)
	}
	if len(q.Locales) > 0 {
		tx = tx.Where("locale IN ?", q.Locales)
	}
	var out []Notice
	if err := tx.Order("kind, coalesce(purpose_code, ''), audience, locale").Find(&out).Error; err != nil {
		return nil, fmt.Errorf("consent: current notices: %w", err)
	}
	for i := range out {
		out[i] = noticeUTC(out[i])
	}
	return out, nil
}

// Publish implements Store.
//
// cross-org: platform-wide texts.
func (s gormStore) Publish(ctx context.Context, id uuid.UUID, at time.Time) error {
	res := db.Conn(ctx, s.orm).Model(&Notice{}).Where("id = ? AND published_at IS NULL", id).Update("published_at", at)
	if res.Error != nil {
		return fmt.Errorf("consent: publish notice: %w", noticeConstraints.Translate(res.Error))
	}
	if res.RowsAffected == 0 {
		return ErrNoticeState
	}
	return nil
}

// Retire implements Store: the one change notice_versions_guard allows on
// a published row.
//
// cross-org: platform-wide texts.
func (s gormStore) Retire(ctx context.Context, id uuid.UUID, at time.Time) error {
	res := db.Conn(ctx, s.orm).Model(&Notice{}).
		Where("id = ? AND published_at IS NOT NULL AND retired_at IS NULL", id).Update("retired_at", at)
	if res.Error != nil {
		return fmt.Errorf("consent: retire notice: %w", noticeConstraints.Translate(res.Error))
	}
	if res.RowsAffected == 0 {
		return ErrNoticeState
	}
	return nil
}

// InsertConsent implements Store (the only write of the append-only
// ledger; app_rw has no UPDATE or DELETE on consents).
//
// cross-org: personal ledger addressed by user.
func (s gormStore) InsertConsent(ctx context.Context, c Consent) error {
	err := db.Conn(ctx, s.orm).Exec(`INSERT INTO consents (id, user_id, purpose_code, action, notice_version_id,
		text_sha256, scope_type, scope_id, channel, ip, user_agent, occurred_at)
		VALUES ( ?, ?, ?, ?, ?, ?, ?, ?, ?, CAST( ? AS inet), ?, ?)`,
		c.ID, c.UserID, string(c.PurposeCode), string(c.Action), c.NoticeVersionID, c.TextSHA256,
		string(c.ScopeType), c.ScopeID, string(c.Channel), db.Nullable(c.IP), db.Nullable(c.UserAgent), c.OccurredAt).Error
	if err != nil {
		return fmt.Errorf("consent: insert consent: %w", db.Translate(err))
	}
	return nil
}

// Latest implements Store (index consents_current_idx).
//
// cross-org: personal ledger addressed by user.
func (s gormStore) Latest(ctx context.Context, userID uuid.UUID, purpose Purpose, scopeID *uuid.UUID) (Consent, bool, error) {
	q := db.Conn(ctx, s.orm).Table("consents").Select(consentCols).
		Where("user_id = ? AND purpose_code = ?", userID, string(purpose))
	if scopeID == nil {
		q = q.Where("scope_id IS NULL")
	} else {
		q = q.Where("scope_id = ?", *scopeID)
	}
	var rows []consentRow
	if err := q.Order("occurred_at DESC, id DESC").Limit(1).Find(&rows).Error; err != nil {
		return Consent{}, false, fmt.Errorf("consent: latest: %w", err)
	}
	if len(rows) == 0 {
		return Consent{}, false, nil
	}
	return toConsent(rows[0]), true, nil
}

// subjectLockKey namespaces the advisory locks of LockSubject.
const subjectLockKey = "consent.subject:"

// LockSubject implements Store with a transaction-scoped advisory lock on
// (user, purpose) (released at commit or rollback).
//
// cross-org: personal ledger addressed by user.
func (s gormStore) LockSubject(ctx context.Context, userID uuid.UUID, purpose Purpose) error {
	err := db.Conn(ctx, s.orm).Exec(`SELECT pg_advisory_xact_lock(hashtextextended( ?, 0))`,
		subjectLockKey+userID.String()+":"+string(purpose)).Error
	if err != nil {
		return fmt.Errorf("consent: lock subject: %w", err)
	}
	return nil
}

// CurrentOf implements Store over the consent_current view.
//
// cross-org: personal ledger addressed by user.
func (s gormStore) CurrentOf(ctx context.Context, userID uuid.UUID) ([]Consent, error) {
	var rows []consentRow
	err := db.Conn(ctx, s.orm).Table("consent_current").Select(consentCols).Where("user_id = ?", userID).
		Order("purpose_code, scope_id NULLS FIRST").Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("consent: current of user: %w", err)
	}
	return consents(rows), nil
}

// grantedBatch bounds the IN list of one query over many users
// (GrantedAmong, GrantedSince, IYSGrants).
const grantedBatch = 1000

// GrantedAmong implements Store over the consent_current view: the
// user_id/purpose_code/scope_id predicates are pushed into the DISTINCT ON
// (they are its keys), action is filtered after it.
//
// cross-org: personal ledger addressed by user.
func (s gormStore) GrantedAmong(ctx context.Context, purpose Purpose, userIDs []uuid.UUID) ([]uuid.UUID, error) {
	ids := sortedIDs(userIDs)
	out := make([]uuid.UUID, 0, len(ids))
	for start := 0; start < len(ids); start += grantedBatch {
		batch := ids[start:min(start+grantedBatch, len(ids))]
		var got []uuid.UUID
		err := db.Conn(ctx, s.orm).Table("consent_current").
			Where("purpose_code = ? AND scope_id IS NULL AND action = 'granted' AND user_id IN ?", string(purpose), batch).
			Order("user_id").Pluck("user_id", &got).Error
		if err != nil {
			return nil, fmt.Errorf("consent: granted among: %w", err)
		}
		out = append(out, got...)
	}
	return out, nil
}

// GrantedSince implements Store: the oldest grant of each user that no
// withdrawal follows (consents_current_idx for both sides). A user whose
// newest row is a withdrawal has none.
//
// cross-org: personal ledger addressed by user.
func (s gormStore) GrantedSince(ctx context.Context, purpose Purpose, userIDs []uuid.UUID) (map[uuid.UUID]time.Time, error) {
	ids := sortedIDs(userIDs)
	out := make(map[uuid.UUID]time.Time, len(ids))
	for batch := range slices.Chunk(ids, grantedBatch) {
		var rows []struct {
			UserID uuid.UUID `gorm:"column:user_id"`
			Since  time.Time `gorm:"column:since"`
		}
		err := db.Conn(ctx, s.orm).Table("consents c").Select("c.user_id, min(c.occurred_at) AS since").
			Where("c.purpose_code = ? AND c.scope_id IS NULL AND c.action = 'granted' AND c.user_id IN ?", string(purpose), batch).
			Where(`NOT EXISTS (SELECT 1 FROM consents w WHERE w.user_id = c.user_id AND w.purpose_code = c.purpose_code
				AND w.scope_id IS NULL AND w.action = 'withdrawn' AND (w.occurred_at, w.id) > (c.occurred_at, c.id))`).
			Group("c.user_id").Find(&rows).Error
		if err != nil {
			return nil, fmt.Errorf("consent: granted since: %w", err)
		}
		for _, r := range rows {
			out[r.UserID] = r.Since.UTC()
		}
	}
	return out, nil
}

// GrantedChains implements Store over the consent_current view: the
// purpose_code, scope_id and user_id predicates are pushed into the
// DISTINCT ON (they are its keys; consents_current_idx), action and the
// submission are filtered after it.
//
// cross-org: platform job over every user.
func (s gormStore) GrantedChains(ctx context.Context, purpose Purpose, after uuid.UUID, limit int) ([]Consent, error) {
	var rows []consentRow
	err := db.Conn(ctx, s.orm).Table("consent_current").Select(consentCols).
		Where("purpose_code = ? AND scope_id IS NULL AND action = 'granted' AND user_id > ?", string(purpose), after).
		Where(`NOT EXISTS (SELECT 1 FROM iys_submissions s WHERE s.consent_id = consent_current.id
			AND s.status IN ('held','cancelled'))`).
		Order("user_id").Limit(max(limit, 1)).Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("consent: granted chains: %w", err)
	}
	return consents(rows), nil
}

// ListConsents implements Store (keyset over occurred_at DESC, id DESC).
//
// cross-org: personal ledger addressed by user.
func (s gormStore) ListConsents(ctx context.Context, q ListQuery) ([]Consent, error) {
	tx := db.Conn(ctx, s.orm).Table("consents").Select(consentCols).Where("user_id = ?", q.UserID)
	if q.Purpose != nil {
		tx = tx.Where("purpose_code = ?", string(*q.Purpose))
	}
	if q.After != nil {
		tx = tx.Where("(occurred_at, id) < ( ?, ? )", q.After.At, q.After.ID)
	}
	if q.Limit > 0 {
		tx = tx.Limit(q.Limit)
	}
	var rows []consentRow
	if err := tx.Order("occurred_at DESC, id DESC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("consent: list consents: %w", err)
	}
	return consents(rows), nil
}

// ConsentByID implements Store.
//
// cross-org: personal ledger addressed by ID.
func (s gormStore) ConsentByID(ctx context.Context, id uuid.UUID) (Consent, error) {
	var rows []consentRow
	if err := db.Conn(ctx, s.orm).Table("consents").Select(consentCols).Where("id = ?", id).Find(&rows).Error; err != nil {
		return Consent{}, fmt.Errorf("consent: consent: %w", err)
	}
	if len(rows) == 0 {
		return Consent{}, ErrNotFound
	}
	return toConsent(rows[0]), nil
}

// AllOf implements Store.
//
// cross-org: personal ledger addressed by user.
func (s gormStore) AllOf(ctx context.Context, userID uuid.UUID) ([]Consent, error) {
	var rows []consentRow
	err := db.Conn(ctx, s.orm).Table("consents").Select(consentCols).Where("user_id = ?", userID).
		Order("occurred_at, id").Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("consent: consents of user: %w", err)
	}
	return consents(rows), nil
}

// InsertSubmission implements Store.
//
// cross-org: delivery rows of the personal ledger.
func (s gormStore) InsertSubmission(ctx context.Context, n Submission) error {
	if err := db.Conn(ctx, s.orm).Create(&n).Error; err != nil {
		return fmt.Errorf("consent: insert iys submission: %w", db.Translate(err))
	}
	return nil
}

// SubmissionOf implements Store.
//
// cross-org: delivery rows of the personal ledger.
func (s gormStore) SubmissionOf(ctx context.Context, consentID uuid.UUID) (Submission, error) {
	return s.submission(ctx, "consent_id = ?", consentID, false)
}

// LockSubmission implements Store.
//
// cross-org: delivery rows of the personal ledger.
func (s gormStore) LockSubmission(ctx context.Context, id uuid.UUID) (Submission, error) {
	return s.submission(ctx, "id = ?", id, true)
}

// cross-org: delivery rows of the personal ledger.
func (s gormStore) submission(ctx context.Context, cond string, id uuid.UUID, lock bool) (Submission, error) {
	q := db.Conn(ctx, s.orm)
	if lock {
		q = q.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate})
	}
	var n Submission
	if err := q.Where(cond, id).Take(&n).Error; err != nil {
		if db.IsNotFound(err) {
			return Submission{}, ErrNotFound
		}
		return Submission{}, fmt.Errorf("consent: iys submission: %w", err)
	}
	n.CreatedAt, n.UpdatedAt, n.SentAt = n.CreatedAt.UTC(), n.UpdatedAt.UTC(), db.UTCPtr(n.SentAt)
	return n, nil
}

// UpdateSubmission implements Store.
//
// cross-org: delivery rows of the personal ledger.
func (s gormStore) UpdateSubmission(ctx context.Context, n Submission) error {
	res := db.Conn(ctx, s.orm).Model(&Submission{}).Where("id = ?", n.ID).Updates(map[string]any{
		"status": string(n.Status), "iys_transaction_id": n.IYSTransactionID, "attempts": n.Attempts,
		"last_error": n.LastError, "sent_at": n.SentAt,
	})
	if res.Error != nil {
		return fmt.Errorf("consent: update iys submission: %w", db.Translate(res.Error))
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// DueSubmissions implements Store (index iys_submissions_pending_idx).
//
// cross-org: platform job over every user.
func (s gormStore) DueSubmissions(ctx context.Context, before time.Time, after uuid.UUID, limit int) ([]Submission, error) {
	var out []Submission
	err := db.Conn(ctx, s.orm).
		Where("status IN ('pending','failed') AND updated_at < ? AND id > ?", before, after).
		Order("id").Limit(limit).Find(&out).Error
	if err != nil {
		return nil, fmt.Errorf("consent: due iys submissions: %w", err)
	}
	return out, nil
}

// heldRow is a held submission with the user of its consent.
type heldRow struct {
	Submission `gorm:"embedded"`
	UserID     uuid.UUID `gorm:"column:user_id"`
}

// heldCols are the iys_submissions columns of heldRow and the consent's user.
const heldCols = `s.id, s.consent_id, s.channel, s.status, s.iys_transaction_id, s.attempts, s.last_error, s.sent_at,
	s.created_at, s.updated_at, c.user_id`

// HeldSubmissions implements Store (index iys_submissions_held_idx; one
// user's through consents_current_idx).
//
// cross-org: delivery rows of the personal ledger (a platform job over
// every user, or one user's).
func (s gormStore) HeldSubmissions(ctx context.Context, q HeldQuery) ([]HeldSubmission, error) {
	tx := db.Conn(ctx, s.orm).Table("iys_submissions s").Select(heldCols).
		Joins("JOIN consents c ON c.id = s.consent_id").
		Where("s.status = 'held' AND s.id > ?", q.After)
	if q.UserID != nil {
		tx = tx.Where("c.user_id = ?", *q.UserID)
	}
	if q.Limit > 0 {
		tx = tx.Limit(q.Limit)
	}
	var rows []heldRow
	if err := tx.Order("s.id").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("consent: held iys submissions: %w", err)
	}
	out := make([]HeldSubmission, len(rows))
	for i, r := range rows {
		n := r.Submission
		n.CreatedAt, n.UpdatedAt, n.SentAt = n.CreatedAt.UTC(), n.UpdatedAt.UTC(), db.UTCPtr(n.SentAt)
		out[i] = HeldSubmission{Submission: n, UserID: r.UserID}
	}
	return out, nil
}

// CancelHeld implements Store, in batches of grantedBatch users.
//
// cross-org: delivery rows of the personal ledger addressed by user.
func (s gormStore) CancelHeld(ctx context.Context, userIDs []uuid.UUID, reason string) (int, error) {
	ids := sortedIDs(userIDs)
	n := 0
	for start := 0; start < len(ids); start += grantedBatch {
		batch := ids[start:min(start+grantedBatch, len(ids))]
		res := db.Conn(ctx, s.orm).Exec(`UPDATE iys_submissions SET status = 'cancelled', last_error = ?
			WHERE status = 'held' AND consent_id IN (SELECT id FROM consents WHERE user_id IN ?)`, reason, batch)
		if res.Error != nil {
			return n, fmt.Errorf("consent: cancel held iys submissions: %w", db.Translate(res.Error))
		}
		n += int(res.RowsAffected)
	}
	return n, nil
}

// iysGrantRow is a grant in the ledger with its submission's status.
type iysGrantRow struct {
	UserID     uuid.UUID `gorm:"column:user_id"`
	OccurredAt time.Time `gorm:"column:occurred_at"`
	Status     *string   `gorm:"column:status"`
}

// IYSGrants implements Store over the consent_current view (its keys are
// pushed into the DISTINCT ON, as in GrantedAmong) and the submission of
// each row (iys_submissions_consent_id_uq), in batches of grantedBatch
// users.
//
// cross-org: personal ledger addressed by user.
func (s gormStore) IYSGrants(ctx context.Context, purpose Purpose, userIDs []uuid.UUID) ([]IYSGrant, error) {
	ids := sortedIDs(userIDs)
	out := make([]IYSGrant, 0, len(ids))
	for batch := range slices.Chunk(ids, grantedBatch) {
		var rows []iysGrantRow
		err := db.Conn(ctx, s.orm).Table("consent_current c").Select("c.user_id, c.occurred_at, s.status").
			Joins("LEFT JOIN iys_submissions s ON s.consent_id = c.id").
			Where("c.purpose_code = ? AND c.scope_id IS NULL AND c.action = 'granted' AND c.user_id IN ?", string(purpose), batch).
			Order("c.user_id").Find(&rows).Error
		if err != nil {
			return nil, fmt.Errorf("consent: iys grants: %w", err)
		}
		for _, r := range rows {
			g := IYSGrant{UserID: r.UserID, OccurredAt: r.OccurredAt.UTC()}
			if r.Status != nil {
				g.Status = SubmissionStatus(*r.Status)
			}
			out = append(out, g)
		}
	}
	return out, nil
}

// IYSSync implements Store.
//
// cross-org: platform state of an İYS channel (no org, no user).
func (s gormStore) IYSSync(ctx context.Context, ch IYSChannel) (IYSSync, bool, error) {
	var rows []IYSSync
	if err := db.Conn(ctx, s.orm).Where("channel = ?", string(ch)).Limit(1).Find(&rows).Error; err != nil {
		return IYSSync{}, false, fmt.Errorf("consent: iys status sync: %w", err)
	}
	if len(rows) == 0 {
		return IYSSync{}, false, nil
	}
	st := rows[0]
	st.SyncedAt, st.UpdatedAt = st.SyncedAt.UTC(), st.UpdatedAt.UTC()
	return st, true, nil
}

// SaveIYSSync implements Store: an upsert that never moves synced_at back
// (updated_at: the column default, then koro_touch_updated_at).
//
// cross-org: platform state of an İYS channel (no org, no user).
func (s gormStore) SaveIYSSync(ctx context.Context, st IYSSync) error {
	err := db.Conn(ctx, s.orm).Exec(`INSERT INTO iys_status_syncs (channel, synced_at, checked, withdrawn)
		VALUES ( ?, ?, ?, ?)
		ON CONFLICT (channel) DO UPDATE SET synced_at = EXCLUDED.synced_at, checked = EXCLUDED.checked,
			withdrawn = EXCLUDED.withdrawn
		WHERE iys_status_syncs.synced_at <= EXCLUDED.synced_at`,
		string(st.Channel), st.SyncedAt, st.Checked, st.Withdrawn).Error
	if err != nil {
		return fmt.Errorf("consent: save iys status sync: %w", db.Translate(err))
	}
	return nil
}

// IYSFeed implements Store.
//
// cross-org: platform state of an İYS change feed (no org, no user).
func (s gormStore) IYSFeed(ctx context.Context, feed string) (IYSFeedState, bool, error) {
	var rows []IYSFeedState
	if err := db.Conn(ctx, s.orm).Where("feed = ?", feed).Limit(1).Find(&rows).Error; err != nil {
		return IYSFeedState{}, false, fmt.Errorf("consent: iys change feed: %w", err)
	}
	if len(rows) == 0 {
		return IYSFeedState{}, false, nil
	}
	st := rows[0]
	st.Horizon, st.SweepDueAt, st.UpdatedAt = db.UTCPtr(st.Horizon), db.UTCPtr(st.SweepDueAt), st.UpdatedAt.UTC()
	return st, true, nil
}

// AdvanceIYSFeed implements Store: an upsert that never moves the horizon
// back.
//
// cross-org: platform state of an İYS change feed (no org, no user).
func (s gormStore) AdvanceIYSFeed(ctx context.Context, feed, cursor string, horizon time.Time) error {
	err := db.Conn(ctx, s.orm).Exec(`INSERT INTO iys_change_feeds (feed, cursor_token, horizon) VALUES ( ?, ?, ?)
		ON CONFLICT (feed) DO UPDATE SET cursor_token = EXCLUDED.cursor_token, horizon = EXCLUDED.horizon
		WHERE iys_change_feeds.horizon IS NULL OR iys_change_feeds.horizon <= EXCLUDED.horizon`,
		feed, cursor, horizon).Error
	if err != nil {
		return fmt.Errorf("consent: advance iys change feed: %w", db.Translate(err))
	}
	return nil
}

// MarkIYSSweep implements Store (GREATEST keeps the latest mark and ignores
// NULL).
//
// cross-org: platform state of an İYS change feed (no org, no user).
func (s gormStore) MarkIYSSweep(ctx context.Context, feed string, at time.Time) error {
	err := db.Conn(ctx, s.orm).Exec(`INSERT INTO iys_change_feeds (feed, sweep_due_at) VALUES ( ?, ?)
		ON CONFLICT (feed) DO UPDATE SET sweep_due_at = GREATEST(iys_change_feeds.sweep_due_at, EXCLUDED.sweep_due_at)`,
		feed, at).Error
	if err != nil {
		return fmt.Errorf("consent: mark iys sweep: %w", db.Translate(err))
	}
	return nil
}

// ClearIYSSweep implements Store.
//
// cross-org: platform state of an İYS change feed (no org, no user).
func (s gormStore) ClearIYSSweep(ctx context.Context, feed string, upTo time.Time) error {
	err := db.Conn(ctx, s.orm).Exec(`UPDATE iys_change_feeds SET sweep_due_at = NULL WHERE feed = ? AND sweep_due_at <= ?`,
		feed, upTo).Error
	if err != nil {
		return fmt.Errorf("consent: clear iys sweep: %w", db.Translate(err))
	}
	return nil
}

// PurgeProof implements Store.
//
// cross-org: retention spans every user.
func (s gormStore) PurgeProof(ctx context.Context, cutoff time.Time, limit int, dryRun bool) (int, error) {
	var n int64
	if err := db.Conn(ctx, s.orm).Raw(`SELECT consents_purge( ?, ?, ?)`, cutoff, max(limit, 1), dryRun).Scan(&n).Error; err != nil {
		return 0, fmt.Errorf("consent: purge proof: %w", db.Translate(err))
	}
	return int(n), nil
}
