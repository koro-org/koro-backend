package messaging_test

import (
	"testing"
	"time"
	"uuid"

	"koro/internal/messaging"
	"koro/internal/orgs"
	"koro/internal/platform/db/dbtest"
)

// TestInquiryStore_GormBindsAndScans (BE-292; BE-291's trap): GORM binds
// every parameter of the inquiry statements and can map every type they are
// scanned into. What the statements mean is the contract's on PostgreSQL.
func TestInquiryStore_GormBindsAndScans(t *testing.T) {
	t.Parallel()
	s, ctx := messaging.NewGormStore(dbtest.OneRowORM(t)), t.Context()
	id, other, at := uuid.NewV7(), uuid.NewV7(), time.Now()
	ids, event := []uuid.UUID{id}, uuid.NewV7()
	q := newInquiry(id, other, id, &event, at)
	check := func(name string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	_, err := s.InsertInquiry(ctx, q, at, 20)
	check("InsertInquiry", err)
	q.EndedBySide = new(messaging.InquiryHost)
	_, err = s.SaveInquiry(ctx, q)
	check("SaveInquiry", err)
	_, err = s.LockOpenInquiry(ctx, messaging.InquiryTarget{OrgID: id, HostOrgID: other})
	check("LockOpenInquiry", err)
	_, err = s.LockOpenInquiries(ctx, id, other)
	check("LockOpenInquiries", err)
	if declined, err := s.DeclinedInquirySince(ctx, id, other, at); err != nil || !declined {
		t.Errorf("DeclinedInquirySince = %v, %v", declined, err)
	}
	for _, g := range []messaging.InquiryGroup{"", messaging.InquiriesOpen, messaging.InquiriesWaiting, messaging.InquiriesClosed} {
		_, err = s.ListInquiries(ctx, messaging.InquiryQuery{Side: messaging.InquiryHost, OrgID: id, Status: messaging.InquirySent, Group: g, Now: at,
			EventID: &event, HostOrgID: &other, After: &messaging.InquiryKey{At: at, ID: id}, Limit: 5})
		check("ListInquiries "+string(g), err)
	}
	for _, side := range []messaging.InquirySide{messaging.InquiryCompany, messaging.InquiryHost} {
		_, err = s.CountInquiries(ctx, side, id, at)
		check("CountInquiries", err)
	}
	if rows, err := s.CurrentInquiries(ctx, id, ids, ids); err != nil || len(rows) != 2 {
		t.Errorf("CurrentInquiries = %d rows, %v", len(rows), err)
	}
	_, err = s.LatestInquiryMessage(ctx, id, messaging.InquiryHost)
	check("LatestInquiryMessage", err)

	check("LockInquiryParties", s.LockInquiryParties(ctx, id, other))
	ok, err := s.InsertInquiryBlock(ctx, messaging.InquiryBlock{HostOrgID: id, HostOrgKind: orgs.KindClub, CompanyOrgID: other})
	if check("InsertInquiryBlock", err); !ok {
		t.Error("InsertInquiryBlock recorded nothing")
	}
	_, err = s.DeleteInquiryBlock(ctx, id, other)
	check("DeleteInquiryBlock", err)
	_, err = s.InquiryBlocksOf(ctx, id, ids)
	check("InquiryBlocksOf", err)
	_, err = s.InquiryBlocks(ctx, id, &messaging.BlockKey{CreatedAt: at, OrgID: other}, 5)
	check("InquiryBlocks", err)

	check("InsertInquiryReport", s.InsertInquiryReport(ctx, messaging.InquiryReport{ReportID: id, MessageID: id, InquiryID: id, OrgID: id, HostOrgID: other,
		ReportedSide: messaging.InquiryHost, Subject: "Stant", TakenAt: at},
		[]messaging.ReportedInquiryMessage{{MessageID: id, SenderSide: messaging.InquiryHost, SenderUserID: &id, Body: "x", SentAt: at}}))
	if _, msgs, err := s.InquiryReport(ctx, id); err != nil || len(msgs) != 1 {
		t.Errorf("InquiryReport = %d messages, %v", len(msgs), err)
	}
	if rows, err := s.InquiryReportParties(ctx, ids); err != nil || len(rows) != 1 {
		t.Errorf("InquiryReportParties = %d rows, %v", len(rows), err)
	}
	if n, err := s.CountReportedInquiryMessagesBy(ctx, id); err != nil || n != 1 {
		t.Errorf("CountReportedInquiryMessagesBy = %d, %v", n, err)
	}
}
