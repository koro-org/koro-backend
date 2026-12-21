package messaging_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/messaging"
	"koro/internal/orgs"
)

func TestInquiryManageStore_Contract_Mem(t *testing.T) {
	t.Parallel()
	inquiryManageContract(t, memInquiryWorld)
}

// inquiryManageContract is the contract of what BE-292 added to the inquiry
// view: the end, the groups, the counts, the current inquiries, the pause
// after a decline, the blocks and the reports. Both stores pass it.
func inquiryManageContract(t *testing.T, newStore func(t *testing.T) (messaging.Store, inquiryWorld)) {
	t.Helper()
	now := func() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }
	insert := func(t *testing.T, s messaging.Store, q messaging.Inquiry) messaging.Inquiry {
		t.Helper()
		got, err := s.InsertInquiry(t.Context(), q, now().Add(-24*time.Hour), 1000)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	// answer saves q accepted or declined at at.
	answer := func(t *testing.T, s messaging.Store, q messaging.Inquiry, st messaging.InquiryStatus, at time.Time) messaging.Inquiry {
		t.Helper()
		q.Status, q.RespondedAt, q.LastActivityAt, q.CompanyUnanswered = st, &at, at, 0
		if st == messaging.InquiryDeclined {
			q.ClosedAt = &at
		}
		got, err := s.SaveInquiry(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	end := func(t *testing.T, s messaging.Store, q messaging.Inquiry, at time.Time) messaging.Inquiry {
		t.Helper()
		q.ClosedAt, q.EndedBySide, q.LastActivityAt = &at, new(messaging.InquiryHost), at
		got, err := s.SaveInquiry(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	t.Run("the end frees the place", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx, at := t.Context(), now()
		co, club, user := w.company(t), w.club(t), w.user(t)
		q := answer(t, s, insert(t, s, newInquiry(co, club, user, nil, at)), messaging.InquiryAccepted, at)
		if open, err := s.LockOpenInquiries(ctx, co, club); err != nil || len(open) != 1 || open[0].ID != q.ID {
			t.Fatalf("LockOpenInquiries = %+v, %v", open, err)
		}
		half := q
		half.ClosedAt = &at
		if _, err := s.SaveInquiry(ctx, half); err == nil {
			t.Fatal("closed an accepted inquiry without its side")
		}
		half = q
		half.EndedBySide = new(messaging.InquiryCompany)
		if _, err := s.SaveInquiry(ctx, half); err == nil {
			t.Fatal("ended an inquiry without a time")
		}
		got := end(t, s, q, at.Add(time.Minute))
		if got.Status != messaging.InquiryAccepted || got.EndedAt() == nil || !got.EndedAt().Equal(at.Add(time.Minute)) || *got.EndedBySide != messaging.InquiryHost {
			t.Fatalf("ended %+v", got)
		}
		if _, err := s.LockOpenInquiry(ctx, messaging.InquiryTarget{OrgID: co, HostOrgID: club}); !errors.Is(err, messaging.ErrNotFound) {
			t.Fatalf("open after the end = %v", err)
		}
		insert(t, s, newInquiry(co, club, user, nil, at))
		event := w.event(t, club)
		about := insert(t, s, newInquiry(co, club, user, &event, at))
		insert(t, s, newInquiry(co, w.club(t), user, nil, at))
		insert(t, s, newInquiry(w.company(t), club, user, nil, at))
		if open, err := s.LockOpenInquiries(ctx, co, club); err != nil || len(open) != 2 || !slices.ContainsFunc(open, func(q messaging.Inquiry) bool { return q.ID == about.ID }) {
			t.Fatalf("LockOpenInquiries = %d, %v; want the pair's two", len(open), err)
		}
		if open, err := s.LockOpenInquiries(ctx, w.company(t), club); err != nil || len(open) != 0 {
			t.Fatalf("another company's = %+v, %v", open, err)
		}
	})

	t.Run("a decline since", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx, at := t.Context(), now()
		co, club, user := w.company(t), w.club(t), w.user(t)
		event := w.event(t, club)
		since := func(company, host uuid.UUID, t0 time.Time) bool {
			t.Helper()
			ok, err := s.DeclinedInquirySince(ctx, company, host, t0)
			if err != nil {
				t.Fatal(err)
			}
			return ok
		}
		answer(t, s, insert(t, s, newInquiry(co, club, user, &event, at)), messaging.InquiryDeclined, at)
		if since(co, club, at.Add(-time.Hour)) {
			t.Fatal("the decline of an inquiry about an event counts")
		}
		answer(t, s, insert(t, s, newInquiry(co, club, user, nil, at)), messaging.InquiryDeclined, at)
		if !since(co, club, at.Add(-time.Second)) || since(co, club, at) {
			t.Fatal("the decline counts after since only")
		}
		if since(w.company(t), club, at.Add(-time.Hour)) || since(co, w.club(t), at.Add(-time.Hour)) {
			t.Fatal("another pair's decline")
		}
	})

	t.Run("groups, counts and the current ones", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx, at := t.Context(), now()
		co, clubA, clubB, user := w.company(t), w.club(t), w.club(t), w.user(t)
		event, quiet := w.event(t, clubA), w.event(t, clubB)
		ended := answer(t, s, insert(t, s, newInquiry(co, clubA, user, &event, at.Add(-3*time.Hour))), messaging.InquiryAccepted, at.Add(-3*time.Hour))
		ended.CompanyUnread, ended.HostUnread = 2, 0
		ended = end(t, s, ended, at.Add(-2*time.Hour))
		accepted := insert(t, s, newInquiry(co, clubA, user, nil, at.Add(-time.Hour)))
		accepted.HostUnread = 0
		accepted = answer(t, s, accepted, messaging.InquiryAccepted, at.Add(-time.Hour))
		waiting := insert(t, s, newInquiry(co, clubA, user, &event, at.Add(-30*time.Minute))) // the latest activity is not what makes it current
		late := newInquiry(co, clubB, user, nil, at)
		late.ExpiresAt = at.Add(-time.Minute)
		late = insert(t, s, late)

		list := func(side messaging.InquirySide, org uuid.UUID, g messaging.InquiryGroup, st messaging.InquiryStatus) []uuid.UUID {
			t.Helper()
			rows, err := s.ListInquiries(ctx, messaging.InquiryQuery{Side: side, OrgID: org, Group: g, Status: st, Now: at, Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			ids := make([]uuid.UUID, len(rows))
			for i, r := range rows {
				ids[i] = r.ID
			}
			return ids
		}
		for name, tc := range map[string]struct{ got, want []uuid.UUID }{
			"open":            {list(messaging.InquiryCompany, co, messaging.InquiriesOpen, ""), []uuid.UUID{waiting.ID, accepted.ID}},
			"waiting":         {list(messaging.InquiryCompany, co, messaging.InquiriesWaiting, ""), []uuid.UUID{waiting.ID}},
			"closed":          {list(messaging.InquiryCompany, co, messaging.InquiriesClosed, ""), []uuid.UUID{late.ID, ended.ID}},
			"closed accepted": {list(messaging.InquiryCompany, co, messaging.InquiriesClosed, messaging.InquiryAccepted), []uuid.UUID{ended.ID}},
			"the host's open": {list(messaging.InquiryHost, clubA, messaging.InquiriesOpen, ""), []uuid.UUID{waiting.ID, accepted.ID}},
		} {
			if !slices.Equal(tc.got, tc.want) {
				t.Errorf("%s = %v, want %v", name, tc.got, tc.want)
			}
		}
		for name, tc := range map[string]struct {
			side messaging.InquirySide
			org  uuid.UUID
			want messaging.InquiryCounts
		}{
			"the company": {messaging.InquiryCompany, co, messaging.InquiryCounts{Unread: 1, Waiting: 1, Attention: 1}},
			"club A":      {messaging.InquiryHost, clubA, messaging.InquiryCounts{Unread: 1, Waiting: 1, Attention: 1}},
			"club B":      {messaging.InquiryHost, clubB, messaging.InquiryCounts{Unread: 1, Attention: 1}}, // expired, never opened
			"nobody":      {messaging.InquiryHost, w.club(t), messaging.InquiryCounts{}},
		} {
			if got, err := s.CountInquiries(ctx, tc.side, tc.org, at); err != nil || got != tc.want {
				t.Errorf("%s: CountInquiries = %+v, %v; want %+v", name, got, err, tc.want)
			}
		}
		if _, err := s.CountInquiries(ctx, messaging.InquiryHost, uuid.Nil(), at); err == nil {
			t.Error("counts without an organization")
		}

		current := func(company uuid.UUID) map[uuid.UUID]bool {
			t.Helper()
			rows, err := s.CurrentInquiries(ctx, company, []uuid.UUID{event, quiet}, []uuid.UUID{clubA, clubB, w.club(t)})
			if err != nil {
				t.Fatal(err)
			}
			out := map[uuid.UUID]bool{}
			for _, r := range rows {
				out[r.ID] = true
			}
			if len(out) != len(rows) {
				t.Fatalf("CurrentInquiries repeats: %+v", rows)
			}
			return out
		}
		if got := current(co); len(got) != 3 || !got[waiting.ID] || !got[accepted.ID] || !got[late.ID] {
			t.Errorf("the current ones %v", got)
		}
		if got := current(w.company(t)); len(got) != 0 {
			t.Errorf("another company's %v", got)
		}
		// Closed, the event's latest activity is current.
		answer(t, s, waiting, messaging.InquiryDeclined, at)
		if got := current(co); len(got) != 3 || !got[waiting.ID] {
			t.Errorf("the current ones after the decline %v", got)
		}
		if rows, err := s.CurrentInquiries(ctx, co, nil, nil); err != nil || len(rows) != 0 {
			t.Errorf("no targets: %+v, %v", rows, err)
		}
	})

	t.Run("blocks", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		coA, coB, club, other := w.company(t), w.company(t), w.club(t), w.club(t)
		if err := s.LockInquiryParties(ctx, coA, club); err != nil {
			t.Fatal(err)
		}
		block := func(host, company uuid.UUID) bool {
			t.Helper()
			ok, err := s.InsertInquiryBlock(ctx, messaging.InquiryBlock{HostOrgID: host, HostOrgKind: orgs.KindClub, CompanyOrgID: company})
			if err != nil {
				t.Fatal(err)
			}
			return ok
		}
		if !block(club, coA) || block(club, coA) || !block(club, coB) || !block(other, coA) {
			t.Fatal("a block is recorded once per pair")
		}
		got, err := s.InquiryBlocksOf(ctx, club, []uuid.UUID{coA, w.company(t)})
		if err != nil || len(got) != 1 || got[0].CompanyOrgID != coA || got[0].HostOrgID != club || got[0].CreatedAt.IsZero() || got[0].HostOrgKind != orgs.KindClub {
			t.Fatalf("InquiryBlocksOf = %+v, %v", got, err)
		}
		if got, err := s.InquiryBlocksOf(ctx, club, nil); err != nil || len(got) != 0 {
			t.Fatalf("InquiryBlocksOf(none) = %+v, %v", got, err)
		}
		first, err := s.InquiryBlocks(ctx, club, nil, 1)
		if err != nil || len(first) != 1 {
			t.Fatalf("InquiryBlocks = %+v, %v", first, err)
		}
		next, err := s.InquiryBlocks(ctx, club, &messaging.BlockKey{CreatedAt: first[0].CreatedAt, OrgID: first[0].CompanyOrgID}, 5)
		if err != nil || len(next) != 1 || next[0].CompanyOrgID == first[0].CompanyOrgID || next[0].CreatedAt.After(first[0].CreatedAt) {
			t.Fatalf("the next page %+v, %v", next, err)
		}
		for _, want := range []bool{true, false} {
			if ok, err := s.DeleteInquiryBlock(ctx, club, coA); err != nil || ok != want {
				t.Fatalf("DeleteInquiryBlock = %v, %v; want %v", ok, err, want)
			}
		}
		if left, err := s.InquiryBlocksOf(ctx, other, []uuid.UUID{coA}); err != nil || len(left) != 1 {
			t.Fatalf("the other club's block %+v, %v", left, err)
		}
	})

	t.Run("reports", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx, at := t.Context(), now()
		co, club, sender, admin := w.company(t), w.club(t), w.user(t), w.user(t)
		q := insert(t, s, newInquiry(co, club, sender, nil, at))
		if _, err := s.LatestInquiryMessage(ctx, q.ID, messaging.InquiryHost); !errors.Is(err, messaging.ErrNotFound) {
			t.Fatalf("the host's newest of none = %v", err)
		}
		var msgs []messaging.InquiryMessage
		for i, side := range []messaging.InquirySide{messaging.InquiryCompany, messaging.InquiryHost, messaging.InquiryCompany} {
			by := &sender
			if side == messaging.InquiryHost {
				by = &admin
			}
			m, err := s.InsertInquiryMessage(ctx, messaging.InquiryMessage{ID: uuid.NewV7(), InquiryID: q.ID, SenderSide: side, SenderUserID: by,
				Body: `"ş" \ ` + strings.Repeat("a", i+1), CreatedAt: at})
			if err != nil {
				t.Fatal(err)
			}
			msgs = append(msgs, m)
		}
		if m, err := s.LatestInquiryMessage(ctx, q.ID, messaging.InquiryCompany); err != nil || m.ID != msgs[2].ID {
			t.Fatalf("the company's newest = %+v, %v", m, err)
		}
		report := w.report(t, admin, msgs[2].ID)
		row := messaging.InquiryReport{ReportID: report, MessageID: msgs[2].ID, InquiryID: q.ID, OrgID: co, HostOrgID: club,
			ReportedSide: messaging.InquiryCompany, Subject: q.Subject, TakenAt: at}
		var kept []messaging.ReportedInquiryMessage
		for i := len(msgs) - 1; i >= 0; i-- { // newest first: the store keeps message order
			m := msgs[i]
			kept = append(kept, messaging.ReportedInquiryMessage{MessageID: m.ID, SenderSide: m.SenderSide, SenderUserID: m.SenderUserID, Body: m.Body, SentAt: m.CreatedAt})
		}
		kept[2].SenderUserID = nil // erased before the report
		if err := s.InsertInquiryReport(ctx, row, nil); err == nil {
			t.Fatal("a copy without messages")
		}
		if err := s.InsertInquiryReport(ctx, row, kept); err != nil {
			t.Fatal(err)
		}
		if err := s.InsertInquiryReport(ctx, row, kept[:1]); err == nil {
			t.Fatal("a second copy of the same report")
		}
		if _, err := s.PurgeInquiriesInactive(ctx, at.Add(time.Hour), 10); err != nil {
			t.Fatal(err)
		}
		got, rows, err := s.InquiryReport(ctx, report)
		if err != nil || got.ReportID != report || got.MessageID != msgs[2].ID || got.InquiryID != q.ID || got.OrgID != co || got.HostOrgID != club ||
			got.ReportedSide != messaging.InquiryCompany || got.Subject != q.Subject || !got.TakenAt.Equal(at) || len(rows) != 3 {
			t.Fatalf("InquiryReport = %+v %+v, %v", got, rows, err)
		}
		for i, r := range rows {
			if r.MessageID != msgs[i].ID || r.Body != msgs[i].Body || r.SenderSide != msgs[i].SenderSide || !r.SentAt.Equal(msgs[i].CreatedAt) ||
				(r.SenderUserID == nil) != (i == 0) {
				t.Fatalf("rows[%d] = %+v, want %+v", i, r, msgs[i])
			}
		}
		for user, want := range map[uuid.UUID]int{sender: 1, admin: 1, w.user(t): 0} {
			if n, err := s.CountReportedInquiryMessagesBy(ctx, user); err != nil || n != want {
				t.Fatalf("CountReportedInquiryMessagesBy = %d, %v; want %d", n, err, want)
			}
		}
		parties, err := s.InquiryReportParties(ctx, []uuid.UUID{report, uuid.NewV7()})
		if err != nil || len(parties) != 1 || parties[0].ReportID != report || parties[0].OrgID != co || parties[0].HostOrgID != club ||
			parties[0].WriterUserID == nil || *parties[0].WriterUserID != sender {
			t.Fatalf("InquiryReportParties = %+v, %v", parties, err)
		}
		if parties, err := s.InquiryReportParties(ctx, nil); err != nil || len(parties) != 0 {
			t.Fatalf("InquiryReportParties(none) = %+v, %v", parties, err)
		}
		if _, _, err := s.InquiryReport(ctx, uuid.NewV7()); !errors.Is(err, messaging.ErrNotFound) {
			t.Fatalf("an unknown report = %v", err)
		}
	})
}
