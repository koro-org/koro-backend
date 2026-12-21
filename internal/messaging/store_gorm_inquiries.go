package messaging

import (
	"context"
	"fmt"
	"time"
	"uuid"

	"koro/internal/platform/db"
)

// The inquiry part of the GORM store (inquiryStore; BE-289):
// club_inquiries and club_inquiry_messages.

const inquiryCols = `id, org_id, host_org_id, host_org_kind, event_id, event_title_snapshot, topic, subject, status,
	sender_user_id, responded_by_user_id, responded_at, closed_at, ended_by_side, expires_at, company_unanswered, company_unread, host_unread,
	last_activity_at, created_at, updated_at`

const inquiryMessageCols = `id, inquiry_id, sender_side, sender_user_id, body, created_at`

// inquiryLockKey is the advisory lock namespace of a company's new
// inquiries (InsertInquiry).
const inquiryLockKey = "messaging.club_inquiries:"

// inquiries runs an inquiry query.
//
// cross-org: an executor; every caller writes its own scope into sql.
func (s gormStore) inquiries(ctx context.Context, op, sql string, args map[string]any) ([]Inquiry, error) {
	var out []Inquiry
	if err := db.Conn(ctx, s.orm).Raw(sql, args).Scan(&out).Error; err != nil {
		return nil, wrap(op, err)
	}
	return out, nil
}

// inquiry runs an inquiry query expecting one row (ErrNotFound without).
//
// cross-org: an executor; every caller writes its own scope into sql.
func (s gormStore) inquiry(ctx context.Context, op, sql string, args map[string]any) (Inquiry, error) {
	rows, err := s.inquiries(ctx, op, sql, args)
	switch {
	case err != nil:
		return Inquiry{}, err
	case len(rows) == 0:
		return Inquiry{}, ErrNotFound
	}
	return rows[0], nil
}

// inquiryMessages runs a message query.
//
// cross-org: an executor; every caller scopes sql by inquiry or sender.
func (s gormStore) inquiryMessages(ctx context.Context, op, sql string, args map[string]any) ([]InquiryMessage, error) {
	var out []InquiryMessage
	if err := db.Conn(ctx, s.orm).Raw(sql, args).Scan(&out).Error; err != nil {
		return nil, wrap(op, err)
	}
	return out, nil
}

// InsertInquiry implements Store: the company's advisory lock first (held
// until the transaction ends), then the count of its day in a statement of
// its own (READ COMMITTED: it sees what the former holder committed), then
// the row. created_at and updated_at come from the column defaults.
func (s gormStore) InsertInquiry(ctx context.Context, q Inquiry, since time.Time, limit int) (Inquiry, error) {
	if q.OrgID == uuid.Nil() {
		return Inquiry{}, fmt.Errorf("messaging: insert inquiry: %w", db.ErrMissingOrgScope)
	}
	conn := db.Conn(ctx, s.orm)
	if err := conn.Exec(`SELECT pg_advisory_xact_lock(hashtextextended( ?, 0))`, inquiryLockKey+q.OrgID.String()).Error; err != nil {
		return Inquiry{}, wrap("lock company inquiries", err)
	}
	var n int64
	if err := conn.Raw(`SELECT count(*) FROM club_inquiries WHERE org_id = @org_id AND created_at >= @since`,
		map[string]any{"org_id": q.OrgID, "since": since}).Scan(&n).Error; err != nil {
		return Inquiry{}, wrap("count company inquiries", err)
	}
	if n >= int64(limit) {
		return Inquiry{}, ErrInquiryDailyLimit
	}
	return s.inquiry(ctx, "insert inquiry", `INSERT INTO club_inquiries
		(id, org_id, host_org_id, host_org_kind, event_id, event_title_snapshot, topic, subject, status, sender_user_id,
		 responded_by_user_id, responded_at, closed_at, ended_by_side, expires_at, company_unanswered, company_unread, host_unread,
		 last_activity_at)
		VALUES ( @id, @org_id, @host, @host_kind, @event, @title, @topic, @subject, @status, @sender, @responder, @responded_at,
		 @closed_at, @ended_by, @expires_at, @unanswered, @company_unread, @host_unread, @activity)
		RETURNING `+inquiryCols, map[string]any{
		"id": q.ID, "org_id": q.OrgID, "host": q.HostOrgID, "host_kind": string(q.HostOrgKind), "event": q.EventID,
		"title": q.EventTitleSnapshot, "topic": string(q.Topic), "subject": q.Subject, "status": string(q.Status),
		"sender": q.SenderUserID, "responder": q.RespondedByUserID, "responded_at": q.RespondedAt, "closed_at": q.ClosedAt,
		"ended_by": sideValue(q.EndedBySide), "expires_at": q.ExpiresAt, "unanswered": q.CompanyUnanswered, "company_unread": q.CompanyUnread,
		"host_unread": q.HostUnread, "activity": q.LastActivityAt,
	})
}

// sideColumn is the org column of a side's path.
func sideColumn(side InquirySide) string {
	if side == InquiryHost {
		return `host_org_id`
	}
	return `org_id`
}

// InquiryOfOrg implements Store.
//
// cross-org: the scope is the path's organization, in the column of its
// side (org_id of a company, host_org_id of a club or university).
func (s gormStore) InquiryOfOrg(ctx context.Context, side InquirySide, orgID, id uuid.UUID) (Inquiry, error) {
	if orgID == uuid.Nil() {
		return Inquiry{}, fmt.Errorf("messaging: get inquiry: %w", db.ErrMissingOrgScope)
	}
	return s.inquiry(ctx, "get inquiry", `SELECT `+inquiryCols+` FROM club_inquiries
		WHERE id = @id AND `+sideColumn(side)+` = @org`, map[string]any{"id": id, "org": orgID})
}

// InquiryByID implements Store.
//
// cross-org: the module's own tasks and the pipeline's link, by the ID an
// event carries.
func (s gormStore) InquiryByID(ctx context.Context, id uuid.UUID) (Inquiry, error) {
	return s.inquiry(ctx, "inquiry by id", `SELECT `+inquiryCols+` FROM club_inquiries WHERE id = @id`, map[string]any{"id": id})
}

// LockInquiry implements Store.
//
// cross-org: the caller read the inquiry through its organization first;
// the lock is by ID.
func (s gormStore) LockInquiry(ctx context.Context, id uuid.UUID) (Inquiry, error) {
	return s.inquiry(ctx, "lock inquiry", `SELECT `+inquiryCols+` FROM club_inquiries WHERE id = @id FOR UPDATE`,
		map[string]any{"id": id})
}

// sideValue is an optional side as a column value.
func sideValue(s *InquirySide) *string {
	if s == nil {
		return nil
	}
	return new(string(*s))
}

// openInquiry is what the two open uniquenesses count: nobody closed the
// inquiry (Inquiry.OpenAt but for the clock: one past its 30 days holds its
// place until it is expired).
const openInquiry = `closed_at IS NULL`

// LockOpenInquiry implements Store.
func (s gormStore) LockOpenInquiry(ctx context.Context, t InquiryTarget) (Inquiry, error) {
	if t.OrgID == uuid.Nil() {
		return Inquiry{}, fmt.Errorf("messaging: open inquiry: %w", db.ErrMissingOrgScope)
	}
	args := map[string]any{"org_id": t.OrgID}
	where := ` AND host_org_id = @host AND event_id IS NULL AND event_title_snapshot IS NULL`
	if t.EventID != nil {
		where, args["event"] = ` AND event_id = @event`, *t.EventID
	} else {
		args["host"] = t.HostOrgID
	}
	return s.inquiry(ctx, "open inquiry", `SELECT `+inquiryCols+` FROM club_inquiries
		WHERE org_id = @org_id AND `+openInquiry+where+` FOR UPDATE`, args)
}

// LockOpenInquiries implements Store.
func (s gormStore) LockOpenInquiries(ctx context.Context, orgID, hostOrgID uuid.UUID) ([]Inquiry, error) {
	if orgID == uuid.Nil() || hostOrgID == uuid.Nil() {
		return nil, fmt.Errorf("messaging: open inquiries: %w", db.ErrMissingOrgScope)
	}
	return s.inquiries(ctx, "open inquiries", `SELECT `+inquiryCols+` FROM club_inquiries
		WHERE org_id = @org_id AND host_org_id = @host AND `+openInquiry+` ORDER BY id FOR UPDATE`,
		map[string]any{"org_id": orgID, "host": hostOrgID})
}

// DeclinedInquirySince implements Store over club_inquiries_declined_idx.
func (s gormStore) DeclinedInquirySince(ctx context.Context, orgID, hostOrgID uuid.UUID, since time.Time) (bool, error) {
	if orgID == uuid.Nil() {
		return false, fmt.Errorf("messaging: declined inquiry: %w", db.ErrMissingOrgScope)
	}
	var n int64
	if err := db.Conn(ctx, s.orm).Raw(`SELECT count(*) FROM club_inquiries
		WHERE org_id = @org_id AND host_org_id = @host AND event_id IS NULL AND event_title_snapshot IS NULL
		AND status = 'declined' AND responded_at > @since`,
		map[string]any{"org_id": orgID, "host": hostOrgID, "since": since}).Scan(&n).Error; err != nil {
		return false, wrap("declined inquiry since", err)
	}
	return n > 0, nil
}

// SaveInquiry implements Store.
//
// cross-org: a change of an inquiry the caller locked through its scope;
// the parties, the subject and the target never change.
func (s gormStore) SaveInquiry(ctx context.Context, q Inquiry) (Inquiry, error) {
	return s.inquiry(ctx, "save inquiry", `UPDATE club_inquiries SET status = @status, responded_by_user_id = @responder,
		responded_at = @responded_at, closed_at = @closed_at, ended_by_side = @ended_by, company_unanswered = @unanswered,
		company_unread = @company_unread, host_unread = @host_unread, last_activity_at = @activity
		WHERE id = @id RETURNING `+inquiryCols, map[string]any{
		"status": string(q.Status), "responder": q.RespondedByUserID, "responded_at": q.RespondedAt, "closed_at": q.ClosedAt,
		"ended_by": sideValue(q.EndedBySide), "unanswered": q.CompanyUnanswered, "company_unread": q.CompanyUnread, "host_unread": q.HostUnread,
		"activity": q.LastActivityAt, "id": q.ID,
	})
}

// ListInquiries implements Store.
//
// cross-org: the scope is the path's organization, in the column of its
// side.
func (s gormStore) ListInquiries(ctx context.Context, q InquiryQuery) ([]Inquiry, error) {
	if q.OrgID == uuid.Nil() {
		return nil, fmt.Errorf("messaging: list inquiries: %w", db.ErrMissingOrgScope)
	}
	args := map[string]any{"org": q.OrgID, "limit": q.Limit}
	where := sideColumn(q.Side) + ` = @org`
	switch q.Status {
	case "":
	case InquirySent, InquirySeen:
		where += ` AND status = @status AND expires_at > @now`
		args["status"], args["now"] = string(q.Status), q.Now
	case InquiryExpired:
		where += ` AND (status = 'expired' OR (status IN ('sent','seen') AND expires_at <= @now))`
		args["now"] = q.Now
	default:
		where += ` AND status = @status`
		args["status"] = string(q.Status)
	}
	switch q.Group {
	case InquiriesOpen:
		where += ` AND closed_at IS NULL AND (status = 'accepted' OR expires_at > @now)`
		args["now"] = q.Now
	case InquiriesWaiting:
		where += ` AND status IN ('sent','seen') AND expires_at > @now`
		args["now"] = q.Now
	case InquiriesClosed:
		where += ` AND (closed_at IS NOT NULL OR (status IN ('sent','seen') AND expires_at <= @now))`
		args["now"] = q.Now
	}
	if q.EventID != nil {
		where += ` AND event_id = @event`
		args["event"] = *q.EventID
	}
	if q.HostOrgID != nil {
		where += ` AND host_org_id = @host`
		args["host"] = *q.HostOrgID
	}
	if q.After != nil {
		where += ` AND (last_activity_at, id) < ( @after_at, @after_id)`
		args["after_at"], args["after_id"] = q.After.At, q.After.ID
	}
	return s.inquiries(ctx, "list inquiries", `SELECT `+inquiryCols+` FROM club_inquiries
		WHERE `+where+` ORDER BY last_activity_at DESC, id DESC LIMIT @limit`, args)
}

// CountInquiries implements Store.
//
// cross-org: the scope is the path's organization, in the column of its
// side.
func (s gormStore) CountInquiries(ctx context.Context, side InquirySide, orgID uuid.UUID, now time.Time) (InquiryCounts, error) {
	if orgID == uuid.Nil() {
		return InquiryCounts{}, fmt.Errorf("messaging: count inquiries: %w", db.ErrMissingOrgScope)
	}
	unread, attention := `company_unread`, `is_unread`
	if side == InquiryHost {
		unread, attention = `host_unread`, `is_unread OR is_waiting`
	}
	var out InquiryCounts
	err := db.Conn(ctx, s.orm).Raw(`SELECT count(*) FILTER (WHERE is_unread) AS unread, count(*) FILTER (WHERE is_waiting) AS waiting,
		count(*) FILTER (WHERE `+attention+`) AS attention
		FROM (SELECT `+unread+` > 0 AS is_unread, status IN ('sent','seen') AND expires_at > @now AS is_waiting
		  FROM club_inquiries WHERE `+sideColumn(side)+` = @org) q`, map[string]any{"org": orgID, "now": now}).Scan(&out).Error
	if err != nil {
		return InquiryCounts{}, wrap("count inquiries", err)
	}
	return out, nil
}

// CurrentInquiries implements Store: one statement per kind of target.
func (s gormStore) CurrentInquiries(ctx context.Context, orgID uuid.UUID, eventIDs, hostIDs []uuid.UUID) ([]Inquiry, error) {
	if orgID == uuid.Nil() {
		return nil, fmt.Errorf("messaging: current inquiries: %w", db.ErrMissingOrgScope)
	}
	var out []Inquiry
	for _, t := range []struct {
		key, where string
		ids        []uuid.UUID
	}{
		{`event_id`, ``, eventIDs},
		{`host_org_id`, ` AND event_id IS NULL AND event_title_snapshot IS NULL`, hostIDs},
	} {
		if len(t.ids) == 0 {
			continue
		}
		rows, err := s.inquiries(ctx, "current inquiries", `SELECT DISTINCT ON (`+t.key+`) `+inquiryCols+` FROM club_inquiries
			WHERE org_id = @org_id AND `+t.key+` = ANY(CAST( @ids AS uuid[]))`+t.where+`
			ORDER BY `+t.key+`, (closed_at IS NULL) DESC, last_activity_at DESC, id DESC`,
			map[string]any{"org_id": orgID, "ids": db.UUIDArray(t.ids)})
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	return out, nil
}

// DueInquiries implements Store: SKIP LOCKED, so two workers never expire
// the same inquiry (and one a host is answering waits for the next run).
//
// cross-org: the expiry job of every company.
func (s gormStore) DueInquiries(ctx context.Context, now time.Time, limit int) ([]Inquiry, error) {
	return s.inquiries(ctx, "inquiries due for expiry", `SELECT `+inquiryCols+` FROM club_inquiries
		WHERE status IN ('sent','seen') AND expires_at <= @now ORDER BY expires_at, id LIMIT @limit FOR UPDATE SKIP LOCKED`,
		map[string]any{"now": now, "limit": limit})
}

// InsertInquiryMessage implements Store.
//
// cross-org: a message of an inquiry the caller locked through its scope.
func (s gormStore) InsertInquiryMessage(ctx context.Context, m InquiryMessage) (InquiryMessage, error) {
	return s.inquiryMessage(ctx, "insert inquiry message", `INSERT INTO club_inquiry_messages
		(id, inquiry_id, sender_side, sender_user_id, body, created_at)
		VALUES ( @id, @inquiry, @side, @sender, @body, @at) RETURNING `+inquiryMessageCols, map[string]any{
		"id": m.ID, "inquiry": m.InquiryID, "side": string(m.SenderSide), "sender": m.SenderUserID, "body": m.Body, "at": m.CreatedAt,
	})
}

// inquiryMessage runs a message query expecting one row (ErrNotFound
// without).
//
// cross-org: an executor; every caller scopes sql by inquiry.
func (s gormStore) inquiryMessage(ctx context.Context, op, sql string, args map[string]any) (InquiryMessage, error) {
	rows, err := s.inquiryMessages(ctx, op, sql, args)
	switch {
	case err != nil:
		return InquiryMessage{}, err
	case len(rows) == 0:
		return InquiryMessage{}, ErrNotFound
	}
	return rows[0], nil
}

// InquiryMessageIn implements Store.
//
// cross-org: a message of an inquiry the caller read through its scope.
func (s gormStore) InquiryMessageIn(ctx context.Context, inquiryID, id uuid.UUID) (InquiryMessage, error) {
	return s.inquiryMessage(ctx, "inquiry message", `SELECT `+inquiryMessageCols+` FROM club_inquiry_messages
		WHERE id = @id AND inquiry_id = @inquiry`, map[string]any{"id": id, "inquiry": inquiryID})
}

// LatestInquiryMessage implements Store.
//
// cross-org: a message of an inquiry the caller read through its scope.
func (s gormStore) LatestInquiryMessage(ctx context.Context, inquiryID uuid.UUID, side InquirySide) (InquiryMessage, error) {
	return s.inquiryMessage(ctx, "latest inquiry message", `SELECT `+inquiryMessageCols+` FROM club_inquiry_messages
		WHERE inquiry_id = @inquiry AND sender_side = @side ORDER BY id DESC LIMIT 1`,
		map[string]any{"inquiry": inquiryID, "side": string(side)})
}

// InquiryMessages implements Store.
//
// cross-org: the messages of an inquiry the caller read through its scope.
func (s gormStore) InquiryMessages(ctx context.Context, inquiryID uuid.UUID, before *uuid.UUID, limit int) ([]InquiryMessage, error) {
	args := map[string]any{"inquiry": inquiryID, "limit": limit}
	where := ""
	if before != nil {
		where, args["before"] = ` AND id < @before`, *before
	}
	return s.inquiryMessages(ctx, "inquiry messages", `SELECT `+inquiryMessageCols+` FROM club_inquiry_messages
		WHERE inquiry_id = @inquiry`+where+` ORDER BY id DESC LIMIT @limit`, args)
}

// InquiriesOfUser implements Store.
//
// cross-org: the data subject's inquiries for any organization (KVKK
// export).
func (s gormStore) InquiriesOfUser(ctx context.Context, userID uuid.UUID) ([]Inquiry, error) {
	return s.inquiries(ctx, "inquiries of user", `SELECT `+inquiryCols+` FROM club_inquiries
		WHERE sender_user_id = @user OR responded_by_user_id = @user ORDER BY id`, map[string]any{"user": userID})
}

// InquiryMessagesBy implements Store.
//
// cross-org: the data subject's messages for any organization (KVKK
// export).
func (s gormStore) InquiryMessagesBy(ctx context.Context, userID uuid.UUID) ([]InquiryMessage, error) {
	return s.inquiryMessages(ctx, "inquiry messages of user", `SELECT `+inquiryMessageCols+` FROM club_inquiry_messages
		WHERE sender_user_id = @user ORDER BY id`, map[string]any{"user": userID})
}

// DeleteHostMessagesBy implements Store.
//
// cross-org: the data subject's messages for any club or university
// (account erasure).
func (s gormStore) DeleteHostMessagesBy(ctx context.Context, userID uuid.UUID) (int, error) {
	res := db.Conn(ctx, s.orm).Exec(`DELETE FROM club_inquiry_messages WHERE sender_user_id = @user AND sender_side = 'host'`,
		map[string]any{"user": userID})
	if res.Error != nil {
		return 0, wrap("delete host messages", res.Error)
	}
	return int(res.RowsAffected), nil
}

// ClearInquiryUser implements Store.
//
// cross-org: the data subject's references in every organization's
// inquiries (account erasure).
func (s gormStore) ClearInquiryUser(ctx context.Context, userID uuid.UUID) (int, error) {
	n := 0
	for _, sql := range []string{
		`UPDATE club_inquiries SET sender_user_id = NULLIF(sender_user_id, @user),
		   responded_by_user_id = NULLIF(responded_by_user_id, @user)
		 WHERE sender_user_id = @user OR responded_by_user_id = @user`,
		`UPDATE club_inquiry_messages SET sender_user_id = NULL WHERE sender_user_id = @user`,
	} {
		res := db.Conn(ctx, s.orm).Exec(sql, map[string]any{"user": userID})
		if res.Error != nil {
			return 0, wrap("clear inquiry user", res.Error)
		}
		n += int(res.RowsAffected)
	}
	return n, nil
}

// CountInquiriesInactiveBefore implements Store.
//
// cross-org: the retention sweep of every company (club_inquiry_closed).
func (s gormStore) CountInquiriesInactiveBefore(ctx context.Context, cutoff time.Time) (int, error) {
	var n int64
	err := db.Conn(ctx, s.orm).Raw(`SELECT count(*) FROM club_inquiries WHERE last_activity_at < @cutoff`,
		map[string]any{"cutoff": cutoff}).Scan(&n).Error
	if err != nil {
		return 0, wrap("count inactive inquiries", err)
	}
	return int(n), nil
}

// PurgeInquiriesInactive implements Store (the messages go by ON DELETE
// CASCADE).
//
// cross-org: the retention sweep of every company (club_inquiry_closed).
func (s gormStore) PurgeInquiriesInactive(ctx context.Context, cutoff time.Time, limit int) (int, error) {
	res := db.Conn(ctx, s.orm).Exec(`DELETE FROM club_inquiries WHERE id IN (
		SELECT id FROM club_inquiries WHERE last_activity_at < @cutoff
		ORDER BY last_activity_at, id LIMIT @limit FOR UPDATE SKIP LOCKED)`, map[string]any{"cutoff": cutoff, "limit": limit})
	if res.Error != nil {
		return 0, wrap("purge inactive inquiries", res.Error)
	}
	return int(res.RowsAffected), nil
}
