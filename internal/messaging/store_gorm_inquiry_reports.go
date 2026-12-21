package messaging

import (
	"context"
	"fmt"
	"time"
	"uuid"

	"koro/internal/platform/db"
	"koro/internal/platform/problem"
)

// The inquiry report part of the GORM store (inquiryReportStore; BE-292).

const (
	inquiryReportCols          = `report_id, message_id, inquiry_id, org_id, host_org_id, reported_side, subject, taken_at`
	reportedInquiryMessageCols = `report_id, message_id, sender_side, sender_user_id, body, sent_at`
)

// InsertInquiryReport implements Store in one statement, as
// InsertMessageReport does: the context row and its messages together, or
// nothing (the composite FK binds the row to a content report of
// target_type club_inquiry_message on the same message). An erased writer
// travels as an empty string.
//
// cross-org: a report has no org scope (moderation is the platform's); the
// row's organizations are copied from the reported inquiry.
func (s gormStore) InsertInquiryReport(ctx context.Context, r InquiryReport, msgs []ReportedInquiryMessage) error {
	if r.ReportID == uuid.Nil() || len(msgs) == 0 {
		return fmt.Errorf("messaging: insert inquiry report: %w", problem.ErrInternal)
	}
	ids, senders := make(db.UUIDArray, len(msgs)), make(db.TextArray, len(msgs))
	sides, bodies, sent := make(db.TextArray, len(msgs)), make(db.TextArray, len(msgs)), make(db.TextArray, len(msgs))
	for i, m := range msgs {
		ids[i], sides[i], bodies[i] = m.MessageID, string(m.SenderSide), m.Body
		sent[i] = m.SentAt.UTC().Format(time.RFC3339Nano)
		if m.SenderUserID != nil {
			senders[i] = m.SenderUserID.String()
		}
	}
	err := db.Conn(ctx, s.orm).Exec(`WITH r AS (
		  INSERT INTO club_inquiry_reports (`+inquiryReportCols+`)
		  VALUES ( @report, @message, @inquiry, @org_id, @host, @side, @subject, @at) RETURNING report_id)
		INSERT INTO club_inquiry_report_messages (`+reportedInquiryMessageCols+`)
		SELECT r.report_id, m.message_id, m.sender_side, CAST(NULLIF(m.sender_user_id, '') AS uuid), m.body, CAST(m.sent_at AS timestamptz)
		FROM r, unnest(CAST( @ids AS uuid[]), CAST( @sides AS text[]), CAST( @senders AS text[]), CAST( @bodies AS text[]),
		  CAST( @sent AS text[])) AS m (message_id, sender_side, sender_user_id, body, sent_at)`, map[string]any{
		"report": r.ReportID, "message": r.MessageID, "inquiry": r.InquiryID, "org_id": r.OrgID, "host": r.HostOrgID,
		"side": string(r.ReportedSide), "subject": r.Subject, "at": r.TakenAt,
		"ids": ids, "sides": sides, "senders": senders, "bodies": bodies, "sent": sent,
	}).Error
	if err != nil {
		return wrap("insert inquiry report", err)
	}
	return nil
}

// InquiryReport implements Store.
//
// cross-org: a report is addressed by its ID on the admin surface (the
// service authorises the moderator first).
func (s gormStore) InquiryReport(ctx context.Context, reportID uuid.UUID) (InquiryReport, []ReportedInquiryMessage, error) {
	conn, args := db.Conn(ctx, s.orm), map[string]any{"id": reportID}
	var rows []InquiryReport
	if err := conn.Raw(`SELECT `+inquiryReportCols+` FROM club_inquiry_reports WHERE report_id = @id`, args).
		Scan(&rows).Error; err != nil {
		return InquiryReport{}, nil, wrap("inquiry report", err)
	}
	if len(rows) == 0 {
		return InquiryReport{}, nil, ErrNotFound
	}
	var msgs []ReportedInquiryMessage
	if err := conn.Raw(`SELECT `+reportedInquiryMessageCols+` FROM club_inquiry_report_messages
		WHERE report_id = @id ORDER BY message_id`, args).Scan(&msgs).Error; err != nil {
		return InquiryReport{}, nil, wrap("reported inquiry messages", err)
	}
	return rows[0], msgs, nil
}

// InquiryReportParties implements Store.
//
// cross-org: reports are addressed by their IDs on the admin surface.
func (s gormStore) InquiryReportParties(ctx context.Context, ids []uuid.UUID) ([]InquiryReportParty, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var out []InquiryReportParty
	if err := db.Conn(ctx, s.orm).Raw(`SELECT r.report_id, r.org_id, r.host_org_id, m.sender_user_id AS writer_user_id
		FROM club_inquiry_reports r
		LEFT JOIN club_inquiry_report_messages m ON m.report_id = r.report_id AND m.message_id = r.message_id
		WHERE r.report_id = ANY(CAST( @ids AS uuid[]))`, map[string]any{"ids": db.UUIDArray(ids)}).Scan(&out).Error; err != nil {
		return nil, wrap("inquiry report parties", err)
	}
	return out, nil
}

// CountReportedInquiryMessagesBy implements Store.
//
// cross-org: the data subject's own messages (KVKK erasure).
func (s gormStore) CountReportedInquiryMessagesBy(ctx context.Context, userID uuid.UUID) (int, error) {
	var n int64
	if err := db.Conn(ctx, s.orm).Raw(`SELECT count(*) FROM club_inquiry_report_messages WHERE sender_user_id = @user`,
		map[string]any{"user": userID}).Scan(&n).Error; err != nil {
		return 0, wrap("count reported inquiry messages", err)
	}
	return int(n), nil
}
