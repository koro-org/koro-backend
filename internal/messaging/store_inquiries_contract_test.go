package messaging_test

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
	"uuid"

	"koro/internal/messaging"
	"koro/internal/orgs"
)

// inquiryWorld creates the parent rows of the inquiries: companies, clubs,
// users and published events of a club.
type inquiryWorld struct {
	company func(t *testing.T) uuid.UUID
	club    func(t *testing.T) uuid.UUID
	user    func(t *testing.T) uuid.UUID
	event   func(t *testing.T, club uuid.UUID) uuid.UUID
	report  func(t *testing.T, reporter, message uuid.UUID) uuid.UUID // the feed's report on an inquiry's message (BE-292)
}

func memInquiryWorld(*testing.T) (messaging.Store, inquiryWorld) {
	id := func(*testing.T) uuid.UUID { return uuid.NewV7() }
	return messaging.NewMemStore(time.Now), inquiryWorld{company: id, club: id, user: id,
		event:  func(*testing.T, uuid.UUID) uuid.UUID { return uuid.NewV7() },
		report: func(*testing.T, uuid.UUID, uuid.UUID) uuid.UUID { return uuid.NewV7() }}
}

func TestInquiryStore_Contract_Mem(t *testing.T) {
	t.Parallel()
	inquiryContract(t, memInquiryWorld)
}

// newInquiry is a waiting inquiry of company to club, about event when set.
func newInquiry(company, club, sender uuid.UUID, event *uuid.UUID, at time.Time) messaging.Inquiry {
	at = at.UTC().Truncate(time.Microsecond)
	q := messaging.Inquiry{ID: uuid.NewV7(), OrgID: company, HostOrgID: club, HostOrgKind: orgs.KindClub, EventID: event,
		Topic: messaging.TopicBooth, Subject: "Stant", Status: messaging.InquirySent, SenderUserID: &sender,
		ExpiresAt: at.Add(messaging.InquiryTTL), CompanyUnanswered: 1, HostUnread: 1, LastActivityAt: at}
	if event != nil {
		title := "Kariyer Günü"
		q.EventTitleSnapshot = &title
	}
	return q
}

// inquiryContract is the contract of the inquiry view both stores pass
// (05 §13.3; BE-289). The store clock is the wall clock.
func inquiryContract(t *testing.T, newStore func(t *testing.T) (messaging.Store, inquiryWorld)) {
	t.Helper()
	now := func() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }
	yesterday := func() time.Time { return now().Add(-24 * time.Hour) }
	const many = 1000
	insert := func(t *testing.T, s messaging.Store, q messaging.Inquiry) messaging.Inquiry {
		t.Helper()
		got, err := s.InsertInquiry(t.Context(), q, yesterday(), many)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	t.Run("insert, scope, uniqueness and the day", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		co, other, club, user := w.company(t), w.company(t), w.club(t), w.user(t)
		event := w.event(t, club)
		in := newInquiry(co, club, user, &event, now())
		got := insert(t, s, in)
		if got.ID != in.ID || got.CreatedAt.IsZero() || !got.ExpiresAt.Equal(in.ExpiresAt) || got.EventID == nil || *got.EventID != event ||
			got.EventTitleSnapshot == nil || got.SenderUserID == nil || *got.SenderUserID != user || got.RespondedByUserID != nil ||
			got.RespondedAt != nil || got.ClosedAt != nil || got.HostOrgKind != orgs.KindClub || got.CompanyUnanswered != 1 || got.HostUnread != 1 ||
			got.CompanyUnread != 0 || !got.LastActivityAt.Equal(in.LastActivityAt) || got.Topic != messaging.TopicBooth || got.Subject != "Stant" {
			t.Fatalf("InsertInquiry = %+v", got)
		}
		if _, err := s.InsertInquiry(ctx, newInquiry(co, club, user, &event, now()), yesterday(), many); !errors.Is(err, messaging.ErrInquiryOpen) {
			t.Fatalf("the event again = %v, want ErrInquiryOpen", err)
		}
		host := insert(t, s, newInquiry(co, club, user, nil, now()))
		if _, err := s.InsertInquiry(ctx, newInquiry(co, club, user, nil, now()), yesterday(), many); !errors.Is(err, messaging.ErrInquiryOpen) {
			t.Fatalf("the host again = %v, want ErrInquiryOpen", err)
		}
		insert(t, s, newInquiry(other, club, user, &event, now()))

		for side, org := range map[messaging.InquirySide]uuid.UUID{messaging.InquiryCompany: co, messaging.InquiryHost: club} {
			if q, err := s.InquiryOfOrg(ctx, side, org, in.ID); err != nil || q.ID != in.ID {
				t.Fatalf("InquiryOfOrg(%s) = %+v, %v", side, q, err)
			}
		}
		for name, scope := range map[string]struct {
			side messaging.InquirySide
			org  uuid.UUID
		}{"another company": {messaging.InquiryCompany, other}, "the club as the company": {messaging.InquiryCompany, club},
			"the company as the host": {messaging.InquiryHost, co}, "no org": {messaging.InquiryHost, uuid.Nil()}} {
			if _, err := s.InquiryOfOrg(ctx, scope.side, scope.org, in.ID); err == nil {
				t.Fatalf("%s reads the inquiry", name)
			}
		}
		if q, err := s.InquiryByID(ctx, in.ID); err != nil || q.ID != in.ID {
			t.Fatalf("InquiryByID = %+v, %v", q, err)
		}
		if _, err := s.LockInquiry(ctx, uuid.NewV7()); !errors.Is(err, messaging.ErrNotFound) {
			t.Fatalf("LockInquiry of nothing = %v", err)
		}
		if q, err := s.LockOpenInquiry(ctx, messaging.InquiryTarget{OrgID: co, HostOrgID: club, EventID: &event}); err != nil || q.ID != in.ID {
			t.Fatalf("the event's open inquiry = %+v, %v", q, err)
		}
		if q, err := s.LockOpenInquiry(ctx, messaging.InquiryTarget{OrgID: co, HostOrgID: club}); err != nil || q.ID != host.ID {
			t.Fatalf("the host's open inquiry = %+v, %v", q, err)
		}

		// Two of co's inquiries were written since yesterday: a third needs a
		// limit above two, a day that starts later counts none.
		next := newInquiry(co, w.club(t), user, nil, now())
		if _, err := s.InsertInquiry(ctx, next, yesterday(), 2); !errors.Is(err, messaging.ErrInquiryDailyLimit) {
			t.Fatalf("over the day's limit = %v", err)
		}
		if _, err := s.InsertInquiry(ctx, next, now().Add(time.Hour), 1); err != nil {
			t.Fatalf("a new day: %v", err)
		}
	})

	t.Run("save, close and write again", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		co, club, user, admin := w.company(t), w.club(t), w.user(t), w.user(t)
		q := insert(t, s, newInquiry(co, club, user, nil, now()))
		at := now().Add(time.Minute)
		q.Status, q.RespondedByUserID, q.RespondedAt, q.LastActivityAt = messaging.InquiryAccepted, &admin, &at, at
		q.CompanyUnanswered, q.CompanyUnread, q.HostUnread = 0, 2, 0
		q.Subject = "never saved"
		got, err := s.SaveInquiry(ctx, q)
		if err != nil || got.Status != messaging.InquiryAccepted || got.RespondedByUserID == nil || *got.RespondedByUserID != admin ||
			got.RespondedAt == nil || !got.RespondedAt.Equal(at) || !got.LastActivityAt.Equal(at) || got.CompanyUnanswered != 0 ||
			got.CompanyUnread != 2 || got.HostUnread != 0 || got.Subject != "Stant" {
			t.Fatalf("SaveInquiry = %+v, %v", got, err)
		}
		if _, err := s.InsertInquiry(ctx, newInquiry(co, club, user, nil, now()), yesterday(), many); !errors.Is(err, messaging.ErrInquiryOpen) {
			t.Fatalf("next to an accepted one = %v, want ErrInquiryOpen", err)
		}
		got.Status, got.ClosedAt = messaging.InquiryDeclined, &at
		if _, err := s.SaveInquiry(ctx, got); err != nil {
			t.Fatal(err)
		}
		if _, err := s.LockOpenInquiry(ctx, messaging.InquiryTarget{OrgID: co, HostOrgID: club}); !errors.Is(err, messaging.ErrNotFound) {
			t.Fatalf("open inquiry after the decline = %v", err)
		}
		insert(t, s, newInquiry(co, club, user, nil, now()))
	})

	t.Run("list", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		co, clubA, clubB, user := w.company(t), w.club(t), w.club(t), w.user(t)
		event := w.event(t, clubA)
		base := now().Add(-time.Hour)
		about := insert(t, s, newInquiry(co, clubA, user, &event, base))
		toA := insert(t, s, newInquiry(co, clubA, user, nil, base.Add(time.Minute)))
		late := newInquiry(co, clubB, user, nil, base.Add(2*time.Minute))
		late.ExpiresAt = base
		late = insert(t, s, late)
		insert(t, s, newInquiry(w.company(t), clubB, user, nil, base))
		ids := func(q messaging.InquiryQuery) []uuid.UUID {
			t.Helper()
			q.Now = now()
			if q.Limit == 0 {
				q.Limit = 10
			}
			rows, err := s.ListInquiries(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			out := make([]uuid.UUID, len(rows))
			for i, r := range rows {
				out[i] = r.ID
			}
			return out
		}
		company := messaging.InquiryQuery{Side: messaging.InquiryCompany, OrgID: co}
		with := func(f func(*messaging.InquiryQuery)) messaging.InquiryQuery {
			q := company
			f(&q)
			return q
		}
		for name, tc := range map[string]struct {
			q    messaging.InquiryQuery
			want []uuid.UUID
		}{
			"all, last activity first": {company, []uuid.UUID{late.ID, toA.ID, about.ID}},
			"the host's":               {messaging.InquiryQuery{Side: messaging.InquiryHost, OrgID: clubA}, []uuid.UUID{toA.ID, about.ID}},
			"sent":                     {with(func(q *messaging.InquiryQuery) { q.Status = messaging.InquirySent }), []uuid.UUID{toA.ID, about.ID}},
			"expired by the clock":     {with(func(q *messaging.InquiryQuery) { q.Status = messaging.InquiryExpired }), []uuid.UUID{late.ID}},
			"accepted":                 {with(func(q *messaging.InquiryQuery) { q.Status = messaging.InquiryAccepted }), []uuid.UUID{}},
			"an event":                 {with(func(q *messaging.InquiryQuery) { q.EventID = &event }), []uuid.UUID{about.ID}},
			"a host":                   {with(func(q *messaging.InquiryQuery) { q.HostOrgID = &clubB }), []uuid.UUID{late.ID}},
			"a page":                   {with(func(q *messaging.InquiryQuery) { q.Limit = 2 }), []uuid.UUID{late.ID, toA.ID}},
			"the next page": {with(func(q *messaging.InquiryQuery) {
				q.After = &messaging.InquiryKey{At: toA.LastActivityAt, ID: toA.ID}
			}), []uuid.UUID{about.ID}},
		} {
			if got := ids(tc.q); !slices.Equal(got, tc.want) {
				t.Errorf("%s = %v, want %v", name, got, tc.want)
			}
		}
		if _, err := s.ListInquiries(ctx, messaging.InquiryQuery{Side: messaging.InquiryCompany, Limit: 10}); err == nil {
			t.Error("a list without an organization")
		}
		due, err := s.DueInquiries(ctx, now(), 10)
		if err != nil || len(due) != 1 || due[0].ID != late.ID {
			t.Fatalf("DueInquiries = %+v, %v", due, err)
		}
	})

	t.Run("messages, the user's rows and the retention", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		co, club, sender, admin := w.company(t), w.club(t), w.user(t), w.user(t)
		q := insert(t, s, newInquiry(co, club, sender, nil, now()))
		var msgs []messaging.InquiryMessage
		for i, side := range []messaging.InquirySide{messaging.InquiryCompany, messaging.InquiryHost, messaging.InquiryCompany} {
			by := sender
			if side == messaging.InquiryHost {
				by = admin
			}
			m, err := s.InsertInquiryMessage(ctx, messaging.InquiryMessage{ID: uuid.NewV7(), InquiryID: q.ID, SenderSide: side, SenderUserID: &by,
				Body: "Mesaj " + string(rune('1'+i)), CreatedAt: now()})
			if err != nil {
				t.Fatal(err)
			}
			msgs = append(msgs, m)
		}
		if got, err := s.InquiryMessages(ctx, q.ID, nil, 2); err != nil || len(got) != 2 || got[0].ID != msgs[2].ID || got[1].ID != msgs[1].ID {
			t.Fatalf("newest messages = %+v, %v", got, err)
		}
		if got, err := s.InquiryMessages(ctx, q.ID, &msgs[1].ID, 5); err != nil || len(got) != 1 || got[0].Body != "Mesaj 1" {
			t.Fatalf("older messages = %+v, %v", got, err)
		}
		if m, err := s.InquiryMessageIn(ctx, q.ID, msgs[1].ID); err != nil || m.SenderSide != messaging.InquiryHost {
			t.Fatalf("InquiryMessageIn = %+v, %v", m, err)
		}
		if _, err := s.InquiryMessageIn(ctx, uuid.NewV7(), msgs[1].ID); !errors.Is(err, messaging.ErrNotFound) {
			t.Fatalf("another inquiry's message = %v", err)
		}
		if _, err := s.InsertInquiryMessage(ctx, messaging.InquiryMessage{ID: uuid.NewV7(), InquiryID: uuid.NewV7(), SenderSide: messaging.InquiryHost,
			SenderUserID: &admin, Body: "x", CreatedAt: now()}); err == nil {
			t.Fatal("a message of no inquiry")
		}

		at := now()
		q.Status, q.RespondedByUserID, q.RespondedAt = messaging.InquiryAccepted, &admin, &at
		if _, err := s.SaveInquiry(ctx, q); err != nil {
			t.Fatal(err)
		}
		for _, u := range []uuid.UUID{sender, admin} {
			if rows, err := s.InquiriesOfUser(ctx, u); err != nil || len(rows) != 1 || rows[0].ID != q.ID {
				t.Fatalf("InquiriesOfUser = %+v, %v", rows, err)
			}
		}
		if rows, err := s.InquiryMessagesBy(ctx, sender); err != nil || len(rows) != 2 || rows[0].ID != msgs[0].ID {
			t.Fatalf("InquiryMessagesBy = %+v, %v", rows, err)
		}
		if n, err := s.DeleteHostMessagesBy(ctx, sender); err != nil || n != 0 {
			t.Fatalf("the sender's host messages = %d, %v", n, err)
		}
		if n, err := s.DeleteHostMessagesBy(ctx, admin); err != nil || n != 1 {
			t.Fatalf("DeleteHostMessagesBy = %d, %v", n, err)
		}
		if n, err := s.ClearInquiryUser(ctx, admin); err != nil || n != 1 {
			t.Fatalf("ClearInquiryUser(admin) = %d, %v", n, err)
		}
		if n, err := s.ClearInquiryUser(ctx, sender); err != nil || n != 3 {
			t.Fatalf("ClearInquiryUser(sender) = %d, %v", n, err)
		}
		if got, err := s.InquiryByID(ctx, q.ID); err != nil || got.SenderUserID != nil || got.RespondedByUserID != nil || got.Status != messaging.InquiryAccepted {
			t.Fatalf("after the erasures %+v, %v", got, err)
		}
		if got, err := s.InquiryMessages(ctx, q.ID, nil, 5); err != nil || len(got) != 2 || got[0].SenderUserID != nil {
			t.Fatalf("messages after the erasures %+v, %v", got, err)
		}

		fresh := insert(t, s, newInquiry(co, w.club(t), sender, nil, now().Add(time.Hour)))
		cutoff := now().Add(time.Minute)
		if n, err := s.CountInquiriesInactiveBefore(ctx, cutoff); err != nil || n != 1 {
			t.Fatalf("CountInquiriesInactiveBefore = %d, %v", n, err)
		}
		if n, err := s.PurgeInquiriesInactive(ctx, cutoff, 10); err != nil || n != 1 {
			t.Fatalf("PurgeInquiriesInactive = %d, %v", n, err)
		}
		if got, err := s.InquiryMessages(ctx, q.ID, nil, 5); err != nil || len(got) != 0 {
			t.Fatalf("messages outlived their inquiry: %+v, %v", got, err)
		}
		if _, err := s.InquiryByID(ctx, fresh.ID); err != nil {
			t.Fatalf("an active inquiry was purged: %v", err)
		}
	})
}

// TestInquiryStore_ConcurrentInserts_Mem: the limit and the uniqueness are
// one step of the store, so inserts at the same time never pass them (the
// PostgreSQL twin, over real transactions, is
// TestInquiry_Postgres_ConcurrentCreates).
func TestInquiryStore_ConcurrentInserts_Mem(t *testing.T) {
	t.Parallel()
	s := messaging.NewMemStore(time.Now)
	co, club, user := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	run := func(n int, next func() messaging.Inquiry) (ok, open, limited int) {
		var wg sync.WaitGroup
		var mu sync.Mutex
		for range n {
			q := next()
			wg.Go(func() {
				_, err := s.InsertInquiry(t.Context(), q, time.Now().Add(-time.Hour), messaging.MaxInquiriesPerDay)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					ok++
				case errors.Is(err, messaging.ErrInquiryOpen):
					open++
				case errors.Is(err, messaging.ErrInquiryDailyLimit):
					limited++
				default:
					t.Error(err)
				}
			})
		}
		wg.Wait()
		return ok, open, limited
	}
	if ok, open, limited := run(16, func() messaging.Inquiry { return newInquiry(co, club, user, nil, time.Now()) }); ok != 1 || open != 15 || limited != 0 {
		t.Fatalf("the same host: %d written, %d refused as open, %d over the limit", ok, open, limited)
	}
	if ok, _, limited := run(40, func() messaging.Inquiry { return newInquiry(co, uuid.NewV7(), user, nil, time.Now()) }); ok != messaging.MaxInquiriesPerDay-1 ||
		limited != 40-ok {
		t.Fatalf("different hosts: %d written, %d over the limit", ok, limited)
	}
}
