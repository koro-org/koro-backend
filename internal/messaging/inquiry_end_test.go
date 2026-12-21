package messaging_test

import (
	"errors"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/messaging"
	"koro/internal/orgs"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/privacy"
	"koro/internal/platform/problem"
	"koro/internal/platform/problem/problemtest"
)

// The end of a correspondence, the filters and counts of the lists and the
// links of the pipeline (BE-292).

func (e *inquiryEnv) end(t *testing.T, persona string, p messaging.InquiryParty, id uuid.UUID) (messaging.InquiryView, error) {
	t.Helper()
	return e.svc.EndInquiry(t.Context(), actor(t, persona), p, id)
}

// TestInquiry_EitherSideEndsTheCorrespondence: an accepted inquiry is ended
// by the company or the host, once; nobody writes in it then, both read it,
// each knows which side ended it, its place is free and nothing is emitted.
func TestInquiry_EitherSideEndsTheCorrespondence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		persona string
		side    messaging.InquirySide
		party   func(*inquiryEnv) messaging.InquiryParty
	}{
		{"company_member", messaging.InquiryCompany, (*inquiryEnv).from},
		{"club_admin", messaging.InquiryHost, (*inquiryEnv).to},
	} {
		t.Run(string(tc.side), func(t *testing.T) {
			t.Parallel()
			e := newInquiryEnv(t)
			id := e.write(t, toHost(e.clubA)).Inquiry.ID
			e.answer(t, id, messaging.DecisionAccepted)
			if err := e.say(t, "club_admin", e.to(), id, "Merhaba"); err != nil {
				t.Fatal(err)
			}
			events := len(e.outbox.events)
			e.clk.Advance(time.Hour)
			v, err := e.end(t, tc.persona, tc.party(e), id)
			if err != nil || v.Status != messaging.InquiryAccepted || v.CanSend || v.Inquiry.EndedAt() == nil ||
				!v.Inquiry.EndedAt().Equal(t0.Add(time.Hour)) || *v.Inquiry.EndedBySide != tc.side ||
				!v.Inquiry.LastActivityAt.Equal(t0.Add(time.Hour)) {
				t.Fatalf("ended %+v, %v", v, err)
			}
			// Again, by either side: the first end stays.
			e.clk.Advance(time.Hour)
			for persona, p := range map[string]messaging.InquiryParty{"company_admin": e.from(), "club_admin": e.to()} {
				if v, err := e.end(t, persona, p, id); err != nil || *v.Inquiry.EndedBySide != tc.side || !v.Inquiry.EndedAt().Equal(t0.Add(time.Hour)) {
					t.Fatalf("ended again by %s: %+v, %v", persona, v, err)
				}
			}
			problemtest.WantErr(t, e.say(t, "company_member", e.from(), id, "Bir şey daha"), messaging.ErrConversationClosed)
			problemtest.WantErr(t, e.say(t, "club_admin", e.to(), id, "Bir şey daha"), messaging.ErrConversationClosed)
			_, err = e.svc.WithdrawInquiry(t.Context(), actor(t, "company_member"), e.companyA, id)
			problemtest.WantErr(t, err, messaging.ErrInvalidState)
			_, err = e.svc.RespondInquiry(t.Context(), actor(t, "club_admin"), e.clubA, id, messaging.InquiryAnswer{Decision: messaging.DecisionDeclined})
			problemtest.WantErr(t, err, messaging.ErrInvalidState)
			if th := e.read(t, "company_member", e.from(), id); len(th.Messages) != 2 || th.Inquiry.CompanyUnread != 0 {
				t.Fatalf("the ended thread %+v", th)
			}
			if logs := e.audit.of(authz.MessagingClubInquiryEnd); len(logs) != 1 || *logs[0].ev.OrgID != tc.party(e).OrgID {
				t.Fatalf("audit of the end %+v", logs)
			}
			if n := len(e.outbox.events); n != events {
				t.Fatalf("the end emitted %d events", n-events)
			}
			e.write(t, toHost(e.clubA)) // the place is free, without a pause: nobody declined
		})
	}
}

// TestInquiry_EndNeedsAnOpenCorrespondence: a waiting, declined, withdrawn or
// expired inquiry is not ended (409); a suspended organization ends nothing
// (403), the other one may end next to it; another organization finds
// nothing (404) and a plain member is refused (403).
func TestInquiry_EndNeedsAnOpenCorrespondence(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	refuse := func(why string, id uuid.UUID) {
		t.Helper()
		for persona, p := range map[string]messaging.InquiryParty{"company_member": e.from(), "club_admin": e.to()} {
			if _, err := e.end(t, persona, p, id); !errors.Is(err, messaging.ErrInvalidState) {
				t.Errorf("%s ended by %s: %v", why, persona, err)
			}
		}
	}
	waiting := e.write(t, toHost(e.clubA)).Inquiry.ID
	refuse("sent", waiting)
	e.read(t, "club_admin", e.to(), waiting)
	refuse("seen", waiting)
	e.answer(t, waiting, messaging.DecisionDeclined)
	refuse("declined", waiting)
	withdrawn := e.write(t, aboutEvent(e.eventA)).Inquiry.ID
	if _, err := e.svc.WithdrawInquiry(t.Context(), actor(t, "company_member"), e.companyA, withdrawn); err != nil {
		t.Fatal(err)
	}
	refuse("withdrawn", withdrawn)
	late := e.write(t, aboutEvent(e.eventA)).Inquiry.ID
	e.clk.Advance(messaging.InquiryTTL)
	refuse("expired by the clock", late)

	id := e.write(t, aboutEvent(e.eventA)).Inquiry.ID
	e.answer(t, id, messaging.DecisionAccepted)
	for persona, want := range map[string]error{"club_member": authz.ErrForbidden, "platform_admin": authz.ErrForbidden,
		"other_club_admin": authz.ErrNotFound, "company_member": authz.ErrNotFound} {
		_, err := e.end(t, persona, e.to(), id)
		problemtest.WantErr(t, err, want)
	}
	_, err := e.end(t, "other_company_member", messaging.InquiryFrom(e.companyB), id)
	problemtest.WantErr(t, err, messaging.ErrNotFound)
	e.orgs.status(e.companyA, orgs.StatusSuspended)
	_, err = e.end(t, "company_member", e.from(), id)
	problemtest.WantErr(t, err, orgs.ErrOrgSuspended)
	if v, err := e.end(t, "club_admin", e.to(), id); err != nil || v.Inquiry.EndedAt() == nil {
		t.Fatalf("the club next to a suspended company: %+v, %v", v, err)
	}
}

// TestInquiry_EndedRetention: an ended correspondence goes 12 months after
// its end; the export says when it ended.
func TestInquiry_EndedRetention(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx := t.Context()
	id := e.write(t, toHost(e.clubA)).Inquiry.ID
	e.answer(t, id, messaging.DecisionAccepted)
	e.clk.Advance(100 * 24 * time.Hour)
	if _, err := e.end(t, "club_admin", e.to(), id); err != nil {
		t.Fatal(err)
	}
	sec, err := e.mod.Privacy.Export(ctx, actor(t, "company_member").UserID)
	if err != nil || sec.Items[0]["ended_at"] != e.clk.Now().UTC().Format(time.RFC3339) {
		t.Fatalf("export %+v, %v", sec, err)
	}
	p := privacy.RetentionPolicy{Code: messaging.PolicyClubInquiryClosed, Retention: 365 * 24 * time.Hour, LegalApproved: true}
	e.clk.Advance(365 * 24 * time.Hour)
	if r, err := e.mod.Sweeper.Sweep(ctx, p, e.clk.Now()); err != nil || r.Count != 0 {
		t.Fatalf("swept a year after the end: %+v, %v", r, err)
	}
	if r, err := e.mod.Sweeper.Sweep(ctx, p, e.clk.Now().Add(time.Hour)); err != nil || r.Count != 1 {
		t.Fatalf("sweep = %+v, %v", r, err)
	}
}

// ---- lists and counts

// TestInquiry_GroupsAndCounts: the lists' groups split every inquiry, waiting
// is the unanswered part of the open ones, and each side counts what asks
// for a look: the host its unanswered and unread ones once each, the
// company its unread ones.
func TestInquiry_GroupsAndCounts(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx := t.Context()
	expired := e.write(t, aboutEvent(e.eventA)).Inquiry.ID
	e.clk.Advance(messaging.InquiryTTL)
	ended := e.write(t, toHost(e.clubA)).Inquiry.ID
	e.answer(t, ended, messaging.DecisionAccepted)
	if _, err := e.end(t, "company_member", e.from(), ended); err != nil {
		t.Fatal(err)
	}
	accepted := e.write(t, toHost(e.clubA)).Inquiry.ID
	e.answer(t, accepted, messaging.DecisionAccepted)
	if err := e.say(t, "club_admin", e.to(), accepted, "Merhaba"); err != nil {
		t.Fatal(err)
	}
	waiting := e.write(t, aboutEvent(e.eventA)).Inquiry.ID // expires the first one on the spot
	e.read(t, "club_admin", e.to(), waiting)

	list := func(p messaging.InquiryParty, persona string, g messaging.InquiryGroup, st messaging.InquiryStatus) map[uuid.UUID]bool {
		t.Helper()
		page, err := e.svc.ListInquiries(ctx, actor(t, persona), p, messaging.InquiryListQuery{Group: g, Status: st})
		if err != nil {
			t.Fatal(err)
		}
		out := map[uuid.UUID]bool{}
		for _, v := range page.Items {
			out[v.Inquiry.ID] = true
		}
		return out
	}
	for persona, p := range map[string]messaging.InquiryParty{"company_member": e.from(), "club_admin": e.to()} {
		for _, tc := range []struct {
			g    messaging.InquiryGroup
			st   messaging.InquiryStatus
			want []uuid.UUID
		}{
			{"", "", []uuid.UUID{expired, ended, accepted, waiting}},
			{messaging.InquiriesOpen, "", []uuid.UUID{accepted, waiting}},
			{messaging.InquiriesWaiting, "", []uuid.UUID{waiting}},
			{messaging.InquiriesClosed, "", []uuid.UUID{expired, ended}},
			{"", messaging.InquiryAccepted, []uuid.UUID{ended, accepted}},
			{messaging.InquiriesClosed, messaging.InquiryAccepted, []uuid.UUID{ended}},
			{messaging.InquiriesOpen, messaging.InquiryDeclined, nil},
		} {
			got := list(p, persona, tc.g, tc.st)
			ok := len(got) == len(tc.want)
			for _, id := range tc.want {
				ok = ok && got[id]
			}
			if !ok {
				t.Errorf("%s's %q %q: %d inquiries, want %d", persona, tc.g, tc.st, len(got), len(tc.want))
			}
		}
	}
	_, err := e.svc.ListInquiries(ctx, actor(t, "club_admin"), e.to(), messaging.InquiryListQuery{Group: "all"})
	problemtest.WantErr(t, err, problem.ErrValidation)

	count := func(persona string, org uuid.UUID) messaging.InquiryCounts {
		t.Helper()
		c, err := e.svc.CountInquiries(ctx, actor(t, persona), org)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	// The host never opened the expired one; the waiting one it did.
	if got := count("club_admin", e.clubA); got != (messaging.InquiryCounts{Unread: 1, Waiting: 1, Attention: 2}) {
		t.Errorf("the club's counts %+v", got)
	}
	if got := count("company_admin", e.companyA); got != (messaging.InquiryCounts{Unread: 1, Waiting: 1, Attention: 1}) {
		t.Errorf("the company's counts %+v", got)
	}
	if err := e.say(t, "company_member", e.from(), waiting, "Ek bilgi"); err != nil {
		t.Fatal(err)
	}
	if got := count("club_admin", e.clubA); got != (messaging.InquiryCounts{Unread: 2, Waiting: 1, Attention: 2}) {
		t.Errorf("an unread waiting one counts once: %+v", got)
	}
	if got := count("other_club_admin", e.clubB); got != (messaging.InquiryCounts{}) {
		t.Errorf("another club's counts %+v", got)
	}
	e.orgs.status(e.clubA, orgs.StatusSuspended)
	if got := count("club_admin", e.clubA); got.Attention != 2 {
		t.Errorf("a suspended club reads its counts: %+v", got)
	}
	for persona, want := range map[string]error{"club_member": authz.ErrForbidden, "support": authz.ErrForbidden, "company_member": authz.ErrNotFound} {
		_, err := e.svc.CountInquiries(ctx, actor(t, persona), e.clubA)
		problemtest.WantErr(t, err, want)
	}
}

// ---- the pipeline's records

// TestInquiry_CurrentInquiries: a record's target has the company's open
// inquiry, otherwise the latest; an event's and the host's own are apart;
// another company's is never seen.
func TestInquiry_CurrentInquiries(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx := t.Context()
	links := func() map[bool]messaging.InquiryLink { // by "about the event"
		t.Helper()
		rows, err := e.svc.CurrentInquiries(ctx, e.companyA, []uuid.UUID{e.eventA, e.eventB}, []uuid.UUID{e.clubA, e.clubB})
		if err != nil {
			t.Fatal(err)
		}
		out := map[bool]messaging.InquiryLink{}
		for _, l := range rows {
			out[l.EventID != nil] = l
		}
		if len(out) != len(rows) {
			t.Fatalf("links %+v", rows)
		}
		return out
	}
	if _, err := e.svc.CreateInquiry(ctx, actor(t, "other_company_member"), e.companyB, aboutEvent(e.eventA)); err != nil {
		t.Fatal(err)
	}
	if got := links(); len(got) != 0 {
		t.Fatalf("another company's inquiry: %+v", got)
	}
	first := e.write(t, aboutEvent(e.eventA)).Inquiry.ID
	e.answer(t, first, messaging.DecisionAccepted)
	if err := e.say(t, "club_admin", e.to(), first, "Merhaba"); err != nil {
		t.Fatal(err)
	}
	if l := links()[true]; l.ID != first || l.Status != messaging.InquiryAccepted || l.RespondedAt == nil || l.EndedAt != nil || l.Unread != 1 {
		t.Fatalf("the accepted one %+v", l)
	}
	if _, err := e.end(t, "club_admin", e.to(), first); err != nil {
		t.Fatal(err)
	}
	if l := links()[true]; l.ID != first || l.EndedAt == nil {
		t.Fatalf("the ended one %+v", l)
	}
	second := e.write(t, aboutEvent(e.eventA)).Inquiry.ID
	host := e.write(t, toHost(e.clubB)).Inquiry.ID
	got := links()
	if got[true].ID != second || got[true].Status != messaging.InquirySent || got[false].ID != host || got[false].HostOrgID != e.clubB {
		t.Fatalf("links %+v", got)
	}
	e.clk.Advance(messaging.InquiryTTL)
	if l := links()[true]; l.ID != second || l.Status != messaging.InquiryExpired {
		t.Fatalf("past its 30 days %+v", l)
	}
	if n := len(e.outbox.of(domainevent.TopicClubInquiryAnswered)); n != 1 {
		t.Fatalf("%d answered events", n)
	}
}
