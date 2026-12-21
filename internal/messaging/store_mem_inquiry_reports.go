package messaging

import (
	"context"
	"slices"
	"unicode/utf8"
	"uuid"

	"koro/internal/platform/problem"
)

// The inquiry report part of MemStore (inquiryReportStore; BE-292).

// InsertInquiryReport implements Store with the CHECKs of 000224 (the
// feed's report row and the composite FK are not emulated: the in-memory
// stores are apart).
func (m *MemStore) InsertInquiryReport(_ context.Context, r InquiryReport, msgs []ReportedInquiryMessage) error {
	valid := func(s InquirySide) bool { return s == InquiryCompany || s == InquiryHost }
	if r.ReportID == uuid.Nil() || len(msgs) == 0 || !valid(r.ReportedSide) {
		return problem.ErrInternal
	}
	kept := make([]ReportedInquiryMessage, 0, len(msgs))
	for _, msg := range msgs {
		if n := utf8.RuneCountInString(msg.Body); n < MinMessageText || n > MaxMessageText || !valid(msg.SenderSide) {
			return problem.ErrInternal // club_inquiry_report_messages_body_chk, _sender_side_chk
		}
		msg.ReportID, msg.SentAt, msg.SenderUserID = r.ReportID, msg.SentAt.UTC(), cloneID(msg.SenderUserID)
		kept = append(kept, msg)
	}
	slices.SortFunc(kept, func(a, b ReportedInquiryMessage) int { return compareID(a.MessageID, b.MessageID) })
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, dup := m.inquiryReports[r.ReportID]; dup {
		return problem.ErrConflict
	}
	r.TakenAt = r.TakenAt.UTC()
	m.inquiryReports[r.ReportID], m.reportedInquiry[r.ReportID] = r, kept
	return nil
}

// InquiryReport implements Store.
func (m *MemStore) InquiryReport(_ context.Context, reportID uuid.UUID) (InquiryReport, []ReportedInquiryMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.inquiryReports[reportID]
	if !ok {
		return InquiryReport{}, nil, ErrNotFound
	}
	return r, slices.Clone(m.reportedInquiry[reportID]), nil
}

// InquiryReportParties implements Store.
func (m *MemStore) InquiryReportParties(_ context.Context, ids []uuid.UUID) ([]InquiryReportParty, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []InquiryReportParty
	for _, id := range ids {
		r, ok := m.inquiryReports[id]
		if !ok {
			continue
		}
		p := InquiryReportParty{ReportID: id, OrgID: r.OrgID, HostOrgID: r.HostOrgID}
		for _, msg := range m.reportedInquiry[id] {
			if msg.MessageID == r.MessageID {
				p.WriterUserID = cloneID(msg.SenderUserID)
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// CountReportedInquiryMessagesBy implements Store.
func (m *MemStore) CountReportedInquiryMessagesBy(_ context.Context, userID uuid.UUID) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, msgs := range m.reportedInquiry {
		for _, msg := range msgs {
			if isUser(msg.SenderUserID, userID) {
				n++
			}
		}
	}
	return n, nil
}
