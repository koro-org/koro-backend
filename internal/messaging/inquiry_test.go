package messaging_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/directory"
	"koro/internal/events"
	"koro/internal/feed"
	"koro/internal/messaging"
	"koro/internal/notify"
	"koro/internal/orgs"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/outbox"
	"koro/internal/platform/privacy"
	"koro/internal/platform/problem"
	"koro/internal/platform/problem/problemtest"
)

// ---- environment (BE-289)

// eventsFake is events' GetEvent: an event outside visible is the module's
// 404.
type eventsFake struct {
	mu   sync.Mutex
	rows map[uuid.UUID]events.Event
}

func (f *eventsFake) GetEvent(_ context.Context, _ authz.Actor, id uuid.UUID) (events.EventView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.rows[id]
	if !ok || e.Status == events.StatusDraft {
		return events.EventView{}, events.ErrNotFound
	}
	return events.EventView{Event: e}, nil
}

// clubsFake is directory's catalog: the claimed clubs.
type clubsFake struct{ claimed map[uuid.UUID]bool }

func (f clubsFake) GetClub(_ context.Context, id uuid.UUID) (directory.Club, error) {
	claimed, ok := f.claimed[id]
	switch {
	case !ok:
		return directory.Club{}, directory.ErrNotFound
	case claimed:
		return directory.Club{OrgID: id, ClaimStatus: directory.ClaimClaimed}, nil
	}
	return directory.Club{OrgID: id, ClaimStatus: directory.ClaimUnclaimed}, nil
}

type inquiryEnv struct {
	*env
	events                             *eventsFake
	clubB, unclaimed, orphan, uniA     uuid.UUID
	eventA, eventB, eventMembers       uuid.UUID
	eventCompany, eventDraft, eventEnd uuid.UUID
}

const (
	inquirySubject = "Kariyer Günü sponsorluğu"
	inquiryText    = "Merhaba, etkinliğinize stant ve sponsorluk desteği vermek isteriz."
)

// careerStaff is uni_a's career center (no persona holds the role).
func careerStaff(uni uuid.UUID) authz.Actor {
	return authz.Actor{Kind: authz.KindUser, UserID: authztest.ID("career_staff_a"), StudentStatus: authz.StudentNone,
		Memberships: []authz.Membership{{OrgID: uni, OrgKind: authz.OrgUniversity, Role: authz.MemberCareerStaff}}}
}

// newInquiryEnv is newEnv with the inquiries open (closed = false):
// club_a and club_b are claimed and run by club_admin and other_club_admin
// (club_member is a plain member of club_a), uni_a by its representative
// and its career staff; "unclaimed" is an unclaimed club, "orphan" a claimed
// one without an admin.
func newInquiryEnv(t *testing.T, opts ...func(*messaging.Deps)) *inquiryEnv {
	t.Helper()
	e := &inquiryEnv{clubB: authztest.ID("club_b"), unclaimed: authztest.ID("club_unclaimed"), orphan: authztest.ID("club_orphan"),
		uniA: authztest.ID("uni_a"), eventA: authztest.ID("event_a"), eventB: authztest.ID("event_b"),
		eventMembers: authztest.ID("event_a_members"), eventCompany: authztest.ID("event_company"),
		eventDraft: authztest.ID("event_a_draft"), eventEnd: authztest.ID("event_a_cancelled")}
	clubA := authztest.ID("club_a")
	e.events = &eventsFake{rows: map[uuid.UUID]events.Event{}}
	for _, ev := range []struct {
		id, org uuid.UUID
		title   string
		st      events.Status
		vis     events.Visibility
	}{
		{e.eventA, clubA, "Kariyer Günü", events.StatusPublished, events.VisibilityPublic},
		{e.eventB, e.clubB, "Mezunlar Buluşması", events.StatusCompleted, events.VisibilityPublic},
		{e.eventMembers, clubA, "Üye Toplantısı", events.StatusPublished, events.VisibilityMembers},
		{e.eventCompany, authztest.ID("company_b"), "Şirket Etkinliği", events.StatusPublished, events.VisibilityPublic},
		{e.eventDraft, clubA, "Taslak", events.StatusDraft, events.VisibilityPublic},
		{e.eventEnd, clubA, "İptal", events.StatusCancelled, events.VisibilityPublic},
	} {
		e.events.rows[ev.id] = events.Event{ID: ev.id, OrgID: ev.org, Title: ev.title, Status: ev.st, Visibility: ev.vis}
	}
	e.env = newEnv(t, append([]func(*messaging.Deps){func(d *messaging.Deps) {
		d.ClubInquiries, d.Events = true, e.events
		d.Clubs = clubsFake{claimed: map[uuid.UUID]bool{clubA: true, e.clubB: true, e.orphan: true, e.unclaimed: false}}
	}}, opts...)...)
	for id, o := range map[uuid.UUID]orgs.OrgSummary{
		e.clubB:     {Kind: orgs.KindClub, Name: "Kulüp B", Slug: "kulup-b"},
		e.unclaimed: {Kind: orgs.KindClub, Name: "Sahipsiz Kulüp", Slug: "sahipsiz"},
		e.orphan:    {Kind: orgs.KindClub, Name: "Yöneticisiz Kulüp", Slug: "yoneticisiz"},
		e.uniA:      {Kind: orgs.KindUniversity, Name: "Matris Üniversitesi", Slug: "matris"},
	} {
		o.ID, o.Status = id, orgs.StatusActive
		e.orgs.orgs[id] = o
	}
	e.orgs.members[e.clubA] = map[uuid.UUID]authz.MemberRole{authztest.ID("club_admin"): authz.MemberClubAdmin,
		authztest.ID("club_member"): authz.MemberMember}
	e.orgs.members[e.clubB] = map[uuid.UUID]authz.MemberRole{authztest.ID("other_club_admin"): authz.MemberClubAdmin}
	e.orgs.members[e.orphan] = map[uuid.UUID]authz.MemberRole{authztest.ID("student"): authz.MemberMember}
	e.orgs.members[e.uniA] = map[uuid.UUID]authz.MemberRole{authztest.ID("university_rep"): authz.MemberUniversityRep,
		authztest.ID("career_staff_a"): authz.MemberCareerStaff}
	return e
}

func toHost(id uuid.UUID) messaging.InquiryInput {
	return messaging.InquiryInput{HostOrgID: &id, Topic: messaging.TopicSponsorship, Subject: inquirySubject, Message: inquiryText}
}

func aboutEvent(id uuid.UUID) messaging.InquiryInput {
	return messaging.InquiryInput{EventID: &id, Topic: messaging.TopicBooth, Subject: inquirySubject, Message: inquiryText}
}

// write sends in for company_a as its recruiter.
func (e *inquiryEnv) write(t *testing.T, in messaging.InquiryInput) messaging.InquiryView {
	t.Helper()
	v, err := e.svc.CreateInquiry(t.Context(), actor(t, "company_member"), e.companyA, in)
	if err != nil {
		t.Fatalf("CreateInquiry: %v", err)
	}
	return v
}

func (e *inquiryEnv) from() messaging.InquiryParty { return messaging.InquiryFrom(e.companyA) }
func (e *inquiryEnv) to() messaging.InquiryParty   { return messaging.InquiryTo(e.clubA) }

// answer responds to id for club_a as its admin.
func (e *inquiryEnv) answer(t *testing.T, id uuid.UUID, d messaging.Decision) messaging.InquiryView {
	t.Helper()
	v, err := e.svc.RespondInquiry(t.Context(), actor(t, "club_admin"), e.clubA, id, messaging.InquiryAnswer{Decision: d})
	if err != nil {
		t.Fatalf("RespondInquiry: %v", err)
	}
	return v
}

func (e *inquiryEnv) say(t *testing.T, persona string, p messaging.InquiryParty, id uuid.UUID, text string) error {
	t.Helper()
	_, err := e.svc.SendInquiryMessage(t.Context(), actor(t, persona), p, id, text)
	return err
}

func (e *inquiryEnv) read(t *testing.T, persona string, p messaging.InquiryParty, id uuid.UUID) messaging.InquiryThread {
	t.Helper()
	th, err := e.svc.GetInquiry(t.Context(), actor(t, persona), p, id, nil, 0)
	if err != nil {
		t.Fatalf("GetInquiry(%s): %v", persona, err)
	}
	return th
}

// deliverAll runs messaging's subscriptions of every event of topic
// recorded so far.
func (e *inquiryEnv) deliverAll(t *testing.T, topic string) {
	t.Helper()
	r := outbox.NewRegistry()
	e.mod.Subscribe(r)
	subs := r.For(topic)
	if len(subs) == 0 {
		t.Fatalf("messaging does not subscribe to %s", topic)
	}
	for _, ev := range e.outbox.of(topic) {
		for _, s := range subs {
			if err := s.Handle(t.Context(), ev.env); err != nil {
				t.Fatalf("%s: %v", topic, err)
			}
		}
	}
}

// ---- createClubInquiry

// TestInquiry_CreateTakesTheHostFromTheEvent (design §5.3; 06 H-38): with an
// event the host is its organiser and the title stays as a snapshot;
// without one the host is the club or university named. The first message
// opens the thread; the event and the audit record carry IDs and codes
// only.
func TestInquiry_CreateTakesTheHostFromTheEvent(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	v := e.write(t, aboutEvent(e.eventA))
	q := v.Inquiry
	if v.Status != messaging.InquirySent || q.HostOrgID != e.clubA || q.HostOrgKind != orgs.KindClub || q.EventID == nil ||
		*q.EventID != e.eventA || q.EventTitleSnapshot == nil || *q.EventTitleSnapshot != "Kariyer Günü" ||
		!q.ExpiresAt.Equal(t0.Add(30*24*time.Hour)) || v.Company.Name != "Şirket A" || v.Host.Name != "Kulüp A" ||
		v.Host.LogoURL == "" || !v.CanSend || q.CompanyRemaining() != 2 {
		t.Fatalf("inquiry %+v", v)
	}
	th := e.read(t, "company_admin", e.from(), q.ID)
	if len(th.Messages) != 1 || th.Messages[0].Body != inquiryText || th.Messages[0].SenderSide != messaging.InquiryCompany {
		t.Fatalf("messages %+v", th.Messages)
	}
	if u := e.write(t, toHost(e.uniA)); u.Inquiry.HostOrgKind != orgs.KindUniversity || u.Inquiry.EventID != nil ||
		u.Inquiry.EventTitleSnapshot != nil {
		t.Fatalf("university inquiry %+v", u.Inquiry)
	}
	evs := e.outbox.of(domainevent.TopicClubInquiryCreated)
	logs := e.audit.of(authz.MessagingClubInquiryCreate)
	if len(evs) != 2 || len(logs) != 2 || evs[0].tx != logs[0].tx {
		t.Fatalf("%d events, %d audit records", len(evs), len(logs))
	}
	if ev := logs[0].ev; ev.OrgID == nil || *ev.OrgID != e.companyA || ev.Metadata["host_org_id"] != e.clubA.String() ||
		ev.Metadata["event_id"] != e.eventA.String() || ev.Metadata["topic"] != "booth" {
		t.Fatalf("audit %+v", ev)
	}
}

// TestInquiry_TargetRefused: exactly one target; an event the caller cannot
// read is 404, one that is not public, was cancelled or has no club or
// university as organiser 422; a host nobody answers for is the same 422
// whatever the reason.
func TestInquiry_TargetRefused(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx, a := t.Context(), actor(t, "company_member")
	both := toHost(e.clubA)
	both.EventID = &e.eventA
	missing := uuid.NewV7()
	e.orgs.orgs[missing] = orgs.OrgSummary{ID: missing, Kind: orgs.KindClub, Status: orgs.StatusActive} // no catalog row
	suspended := e.clubB
	e.orgs.status(suspended, orgs.StatusSuspended)
	for name, tc := range map[string]struct {
		in   messaging.InquiryInput
		want error
	}{
		"no target":          {messaging.InquiryInput{Topic: messaging.TopicOther, Subject: inquirySubject, Message: inquiryText}, problem.ErrValidation},
		"two targets":        {both, problem.ErrValidation},
		"draft event":        {aboutEvent(e.eventDraft), events.ErrNotFound},
		"members only event": {aboutEvent(e.eventMembers), messaging.ErrInquiryEvent},
		"cancelled event":    {aboutEvent(e.eventEnd), messaging.ErrInquiryEvent},
		"a company's event":  {aboutEvent(e.eventCompany), messaging.ErrInquiryEvent},
		"unclaimed club":     {toHost(e.unclaimed), messaging.ErrInquiryHostUnmanaged},
		"club without admin": {toHost(e.orphan), messaging.ErrInquiryHostUnmanaged},
		"suspended club":     {toHost(suspended), messaging.ErrInquiryHostUnmanaged},
		"its own event":      {aboutEvent(e.eventB), messaging.ErrInquiryHostUnmanaged}, // organised by the suspended club
		"club off catalog":   {toHost(missing), messaging.ErrInquiryHostUnmanaged},
		"a company":          {toHost(e.companyB), messaging.ErrInquiryHostUnmanaged},
		"unknown org":        {toHost(uuid.NewV7()), messaging.ErrInquiryHostUnmanaged},
	} {
		if _, err := e.svc.CreateInquiry(ctx, a, e.companyA, tc.in); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	for name, mutate := range map[string]func(*messaging.InquiryInput){
		"topic":         func(in *messaging.InquiryInput) { in.Topic = "chat" },
		"short subject": func(in *messaging.InquiryInput) { in.Subject = "x" },
		"short message": func(in *messaging.InquiryInput) { in.Message = "selam" },
		"long message":  func(in *messaging.InquiryInput) { in.Message = strings.Repeat("a", 2001) },
	} {
		in := toHost(e.clubA)
		mutate(&in)
		if _, err := e.svc.CreateInquiry(ctx, a, e.companyA, in); !errors.Is(err, problem.ErrValidation) {
			t.Errorf("%s: %v, want a validation error", name, err)
		}
	}
	if n := len(e.outbox.of(domainevent.TopicClubInquiryCreated)); n != 0 {
		t.Fatalf("%d events of refused inquiries", n)
	}
}

// TestInquiry_CompanyStatus: only an active company writes; a suspended one
// still reads what it wrote.
func TestInquiry_CompanyStatus(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	v := e.write(t, toHost(e.clubB))
	ctx, a := t.Context(), actor(t, "company_member")
	for st, want := range map[orgs.Status]error{
		orgs.StatusPendingReview: orgs.ErrOrgNotVerified, orgs.StatusSuspended: orgs.ErrOrgSuspended, orgs.StatusClosed: messaging.ErrNotFound,
	} {
		e.orgs.status(e.companyA, st)
		_, err := e.svc.CreateInquiry(ctx, a, e.companyA, toHost(e.clubA))
		problemtest.WantErr(t, err, want)
	}
	e.orgs.status(e.companyA, orgs.StatusSuspended)
	problemtest.WantErr(t, e.say(t, "company_member", e.from(), v.Inquiry.ID, "Merhaba"), orgs.ErrOrgSuspended)
	_, err := e.svc.WithdrawInquiry(ctx, a, e.companyA, v.Inquiry.ID)
	problemtest.WantErr(t, err, orgs.ErrOrgSuspended)
	if th := e.read(t, "company_member", e.from(), v.Inquiry.ID); th.CanSend || th.Status != messaging.InquirySent {
		t.Fatalf("a suspended company's view %+v", th.InquiryView)
	}
}

// TestInquiry_OneOpenPerTarget: one open inquiry per event and one per host
// without an event; an accepted one is still open (the company goes on in
// it); a declined, withdrawn or expired one is not.
func TestInquiry_OneOpenPerTarget(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx, a := t.Context(), actor(t, "company_admin")
	again := func(in messaging.InquiryInput) error {
		_, err := e.svc.CreateInquiry(ctx, a, e.companyA, in)
		return err
	}
	byEvent, byHost := e.write(t, aboutEvent(e.eventA)), e.write(t, toHost(e.clubA))
	problemtest.WantErr(t, again(aboutEvent(e.eventA)), messaging.ErrInquiryOpen)
	problemtest.WantErr(t, again(toHost(e.clubA)), messaging.ErrInquiryOpen)
	if _, err := e.svc.CreateInquiry(ctx, actor(t, "other_company_member"), e.companyB, aboutEvent(e.eventA)); err != nil {
		t.Fatalf("another company: %v", err)
	}

	e.answer(t, byEvent.Inquiry.ID, messaging.DecisionAccepted)
	problemtest.WantErr(t, again(aboutEvent(e.eventA)), messaging.ErrInquiryOpen)
	e.answer(t, byHost.Inquiry.ID, messaging.DecisionDeclined)
	e.clk.Advance(messaging.InquiryDeclineCooldown) // the pause after a decline (TestInquiry_PauseAfterDecline)
	third := e.write(t, toHost(e.clubA))            // the declined one is closed
	if _, err := e.svc.WithdrawInquiry(ctx, a, e.companyA, third.Inquiry.ID); err != nil {
		t.Fatal(err)
	}
	fourth := e.write(t, toHost(e.clubA))

	// Past its 30 days the inquiry no longer holds the place, even before
	// the job closes it.
	e.clk.Advance(30*24*time.Hour + time.Minute)
	e.write(t, toHost(e.clubA))
	if q, err := e.store.InquiryByID(ctx, fourth.Inquiry.ID); err != nil || q.Status != messaging.InquiryExpired || q.ClosedAt == nil {
		t.Fatalf("the expired inquiry %+v, %v", q, err)
	}
	if n := len(e.audit.of(authz.MessagingClubInquiryExpire)); n != 1 {
		t.Fatalf("%d expiry audits", n)
	}
}

// TestInquiry_DailyLimit: a company writes at most 20 inquiries per calendar
// day of Istanbul, whatever became of them; the 429 says when the next day
// starts. Another company has its own day.
func TestInquiry_DailyLimit(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx, a := t.Context(), actor(t, "company_member")
	for range messaging.MaxInquiriesPerDay {
		v := e.write(t, toHost(e.clubA))
		if _, err := e.svc.WithdrawInquiry(ctx, a, e.companyA, v.Inquiry.ID); err != nil {
			t.Fatal(err)
		}
	}
	_, err := e.svc.CreateInquiry(ctx, a, e.companyA, toHost(e.clubB))
	problemtest.WantErr(t, err, messaging.ErrInquiryDailyLimit)
	var pe *problem.Error
	if !errors.As(err, &pe) || pe.RetryAfter() != 12*time.Hour { // 12:00 in Istanbul
		t.Fatalf("Retry-After %v", pe.RetryAfter())
	}
	if _, err := e.svc.CreateInquiry(ctx, actor(t, "other_company_member"), e.companyB, toHost(e.clubB)); err != nil {
		t.Fatalf("another company: %v", err)
	}
	e.clk.Advance(12 * time.Hour) // midnight
	e.write(t, toHost(e.clubB))
}

// TestInquiry_IdempotentCreate: a replay of the Idempotency-Key returns the
// first inquiry and writes nothing.
func TestInquiry_IdempotentCreate(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	a := actor(t, "company_member")
	ctx := withKey(t.Context(), a, "inquiry-0001")
	first, err := e.svc.CreateInquiry(ctx, a, e.companyA, toHost(e.clubA))
	if err != nil {
		t.Fatal(err)
	}
	again, err := e.svc.CreateInquiry(ctx, a, e.companyA, toHost(e.clubA))
	if err != nil || again.Inquiry.ID != first.Inquiry.ID {
		t.Fatalf("replay = %+v, %v", again, err)
	}
	if n := len(e.outbox.of(domainevent.TopicClubInquiryCreated)); n != 1 {
		t.Fatalf("%d events", n)
	}
}

// ---- the correspondence

// TestInquiry_SeenAnsweredAndCorrespondence: the host's first look turns the
// inquiry seen (once, audited); its acceptance opens the correspondence;
// each side reads the other's messages under the side alone and its own
// unread count.
func TestInquiry_SeenAnsweredAndCorrespondence(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx := t.Context()
	id := e.write(t, aboutEvent(e.eventA)).Inquiry.ID
	list, err := e.svc.ListInquiries(ctx, actor(t, "club_admin"), e.to(), messaging.InquiryListQuery{})
	if err != nil || len(list.Items) != 1 || list.Items[0].Status != messaging.InquirySent || list.Items[0].Inquiry.HostUnread != 1 ||
		list.Items[0].CanSend {
		t.Fatalf("received list %+v, %v", list, err)
	}
	for range 2 {
		if th := e.read(t, "club_admin", e.to(), id); th.Status != messaging.InquirySeen || th.Inquiry.HostUnread != 0 || len(th.Messages) != 1 {
			t.Fatalf("host view %+v", th)
		}
	}
	if n := len(e.audit.of(authz.MessagingClubInquiryRead)); n != 1 {
		t.Fatalf("%d audits of the first look, want 1", n)
	}
	if th := e.read(t, "company_member", e.from(), id); th.Status != messaging.InquirySeen {
		t.Fatalf("the company sees %s", th.Status)
	}

	// The host answers before it writes.
	problemtest.WantErr(t, e.say(t, "club_admin", e.to(), id, "Merhaba"), messaging.ErrInvalidState)
	reason := "Memnuniyetle, detayları konuşalım."
	v, err := e.svc.RespondInquiry(ctx, actor(t, "club_admin"), e.clubA, id, messaging.InquiryAnswer{Decision: messaging.DecisionAccepted,
		Message: &reason})
	if err != nil || v.Status != messaging.InquiryAccepted || !v.CanSend || v.Inquiry.RespondedAt == nil {
		t.Fatalf("accept = %+v, %v", v, err)
	}
	if err := e.say(t, "company_admin", e.from(), id, "Harika, stant için ölçü alabilir miyiz?"); err != nil {
		t.Fatal(err)
	}
	if err := e.say(t, "club_admin", e.to(), id, "3x2 metre uygun."); err != nil {
		t.Fatal(err)
	}
	sent, err := e.svc.ListInquiries(ctx, actor(t, "company_member"), e.from(), messaging.InquiryListQuery{Status: messaging.InquiryAccepted})
	if err != nil || len(sent.Items) != 1 || sent.Items[0].Inquiry.CompanyUnread != 1 { // writing read the answer
		t.Fatalf("sent list %+v, %v", sent, err)
	}
	th := e.read(t, "company_member", e.from(), id)
	var sides []string
	for _, m := range th.Messages {
		sides = append(sides, string(m.SenderSide))
	}
	if !slices.Equal(sides, []string{"host", "company", "host", "company"}) || th.Inquiry.CompanyUnread != 0 {
		t.Fatalf("thread %v, unread %d", sides, th.Inquiry.CompanyUnread)
	}
	page1, err := e.svc.GetInquiry(ctx, actor(t, "company_member"), e.from(), id, nil, 3)
	if err != nil || len(page1.Messages) != 3 || page1.Next == nil {
		t.Fatalf("first page %+v, %v", page1, err)
	}
	page2, err := e.svc.GetInquiry(ctx, actor(t, "company_member"), e.from(), id, page1.Next, 3)
	if err != nil || len(page2.Messages) != 1 || page2.Next != nil || page2.Messages[0].Body != inquiryText {
		t.Fatalf("second page %+v, %v", page2, err)
	}
}

// TestInquiry_ThreeMessagesUntilTheHostAnswers (K3): the company sends at
// most 3 messages, the first one included, before the host answers or
// writes; the answer starts a new run.
func TestInquiry_ThreeMessagesUntilTheHostAnswers(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	id := e.write(t, toHost(e.clubA)).Inquiry.ID
	run := func(n int) {
		t.Helper()
		for range n {
			if err := e.say(t, "company_member", e.from(), id, "Ek bilgi"); err != nil {
				t.Fatal(err)
			}
		}
		problemtest.WantErr(t, e.say(t, "company_admin", e.from(), id, "Bir şey daha"), messaging.ErrInquiryAwaitingReply)
		if th := e.read(t, "company_member", e.from(), id); th.CanSend || th.Inquiry.CompanyRemaining() != 0 {
			t.Fatalf("view at the limit %+v", th.InquiryView)
		}
	}
	run(2)
	e.answer(t, id, messaging.DecisionAccepted)
	run(3)
	if err := e.say(t, "club_admin", e.to(), id, "Teşekkürler"); err != nil {
		t.Fatal(err)
	}
	run(3)
}

// TestInquiry_AnswerRules: an answer is given once; the same one again
// changes nothing, another is 409, and so is one to a withdrawn or expired
// inquiry; nothing is written in a closed inquiry; a company that cannot
// write is not accepted, but may be declined.
func TestInquiry_AnswerRules(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx, club := t.Context(), actor(t, "club_admin")
	respond := func(id uuid.UUID, d messaging.Decision) error {
		_, err := e.svc.RespondInquiry(ctx, club, e.clubA, id, messaging.InquiryAnswer{Decision: d})
		return err
	}
	declined := e.write(t, toHost(e.clubA)).Inquiry.ID
	problemtest.WantErr(t, respond(declined, "maybe"), problem.ErrValidation)
	e.answer(t, declined, messaging.DecisionDeclined)
	e.answer(t, declined, messaging.DecisionDeclined)
	problemtest.WantErr(t, respond(declined, messaging.DecisionAccepted), messaging.ErrInvalidState)
	if n := len(e.outbox.of(domainevent.TopicClubInquiryAnswered)); n != 1 {
		t.Fatalf("%d answered events, want 1", n)
	}
	problemtest.WantErr(t, e.say(t, "company_member", e.from(), declined, "Yine de"), messaging.ErrConversationClosed)
	problemtest.WantErr(t, e.say(t, "club_admin", e.to(), declined, "Yine de"), messaging.ErrConversationClosed)
	_, err := e.svc.WithdrawInquiry(ctx, actor(t, "company_member"), e.companyA, declined)
	problemtest.WantErr(t, err, messaging.ErrInvalidState)

	withdrawn := e.write(t, aboutEvent(e.eventA)).Inquiry.ID
	for range 2 {
		if v, err := e.svc.WithdrawInquiry(ctx, actor(t, "company_admin"), e.companyA, withdrawn); err != nil || v.Status != messaging.InquiryWithdrawn {
			t.Fatalf("withdraw = %+v, %v", v, err)
		}
	}
	problemtest.WantErr(t, respond(withdrawn, messaging.DecisionAccepted), messaging.ErrInvalidState)

	suspended := e.write(t, aboutEvent(e.eventA)).Inquiry.ID
	e.orgs.status(e.companyA, orgs.StatusSuspended)
	problemtest.WantErr(t, respond(suspended, messaging.DecisionAccepted), messaging.ErrConversationClosed)
	e.answer(t, suspended, messaging.DecisionDeclined)
	e.orgs.status(e.companyA, orgs.StatusActive)

	accepted := e.write(t, aboutEvent(e.eventA)).Inquiry.ID
	e.answer(t, accepted, messaging.DecisionAccepted)
	e.orgs.status(e.clubA, orgs.StatusSuspended)
	problemtest.WantErr(t, e.say(t, "club_admin", e.to(), accepted, "Merhaba"), orgs.ErrOrgSuspended)
	problemtest.WantErr(t, e.say(t, "company_member", e.from(), accepted, "Merhaba"), messaging.ErrConversationClosed)
	e.orgs.status(e.clubA, orgs.StatusActive)

	e.clk.Advance(messaging.InquiryDeclineCooldown)
	late := e.write(t, toHost(e.clubA)).Inquiry.ID
	e.clk.Advance(30 * 24 * time.Hour)
	problemtest.WantErr(t, respond(late, messaging.DecisionAccepted), messaging.ErrInvalidState)
	if th := e.read(t, "club_admin", e.to(), late); th.Status != messaging.InquiryExpired || th.CanSend {
		t.Fatalf("past its 30 days %+v", th.InquiryView)
	}
	if q, err := e.store.InquiryByID(ctx, late); err != nil || q.Status != messaging.InquirySent {
		t.Fatalf("an expired inquiry turned %s, %v", q.Status, err)
	}
}

// ---- who

// TestInquiry_Access (design §5.3): the company's recruiter and admin on its
// path, the club's admin and the university's representative and career
// staff on theirs; the club's plain member and every platform role 403;
// another company, another club and everyone else 404 (IDOR).
func TestInquiry_Access(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx := t.Context()
	id := e.write(t, toHost(e.clubA)).Inquiry.ID
	uni := e.write(t, toHost(e.uniA)).Inquiry.ID
	forbidden, notFound := authz.ErrForbidden, authz.ErrNotFound
	get := func(a authz.Actor, p messaging.InquiryParty, id uuid.UUID) error {
		_, err := e.svc.GetInquiry(ctx, a, p, id, nil, 0)
		return err
	}
	for _, tc := range []struct {
		persona string
		p       messaging.InquiryParty
		id      uuid.UUID
		want    error
	}{
		{"company_member", e.from(), id, nil}, {"company_admin", e.from(), id, nil},
		{"club_admin", e.to(), id, nil}, {"university_rep", messaging.InquiryTo(e.uniA), uni, nil},
		{"club_member", e.to(), id, forbidden}, {"platform_admin", e.to(), id, forbidden}, {"support", e.from(), id, forbidden},
		{"dpo", e.from(), id, forbidden}, {"moderator", e.to(), id, forbidden},
		{"other_company_member", e.from(), id, notFound}, {"other_club_admin", e.to(), id, notFound},
		{"club_admin", e.from(), id, notFound}, {"company_member", e.to(), id, notFound}, {"student", e.to(), id, notFound},
		// Another organization's inquiry on one's own path.
		{"other_company_member", messaging.InquiryFrom(e.companyB), id, notFound},
		{"other_club_admin", messaging.InquiryTo(e.clubB), id, notFound},
		{"club_admin", e.to(), uni, notFound}, {"university_rep", messaging.InquiryTo(e.uniA), id, notFound},
		// The other side's path of one's own organization.
		{"company_member", messaging.InquiryTo(e.companyA), id, forbidden}, {"club_admin", messaging.InquiryFrom(e.clubA), id, forbidden},
	} {
		if err := get(actor(t, tc.persona), tc.p, tc.id); !errors.Is(err, tc.want) || tc.want == nil && err != nil {
			t.Errorf("%s on %v: %v, want %v", tc.persona, tc.p.Side, err, tc.want)
		}
	}
	if err := get(careerStaff(e.uniA), messaging.InquiryTo(e.uniA), uni); err != nil {
		t.Errorf("career staff: %v", err)
	}
	// Every write is refused to another organization the same way.
	other, otherClub := actor(t, "other_company_member"), actor(t, "other_club_admin")
	_, err := e.svc.WithdrawInquiry(ctx, other, e.companyB, id)
	problemtest.WantErr(t, err, notFound)
	_, err = e.svc.RespondInquiry(ctx, otherClub, e.clubB, id, messaging.InquiryAnswer{Decision: messaging.DecisionAccepted})
	problemtest.WantErr(t, err, notFound)
	_, err = e.svc.SendInquiryMessage(ctx, other, messaging.InquiryFrom(e.companyB), id, "Merhaba")
	problemtest.WantErr(t, err, notFound)
	_, err = e.svc.SendInquiryMessage(ctx, otherClub, messaging.InquiryTo(e.clubB), id, "Merhaba")
	problemtest.WantErr(t, err, notFound)
	_, err = e.svc.RespondInquiry(ctx, actor(t, "club_member"), e.clubA, id, messaging.InquiryAnswer{Decision: messaging.DecisionAccepted})
	problemtest.WantErr(t, err, forbidden)
	for persona, want := range map[string]error{"company_member": nil, "company_admin": nil, "club_member": notFound, "other_company_member": notFound,
		"platform_admin": forbidden} {
		_, err := e.svc.InquiriesEnabled(ctx, actor(t, persona), e.companyA)
		if !errors.Is(err, want) {
			t.Errorf("status for %s: %v, want %v", persona, err, want)
		}
	}
	if on, err := e.svc.InquiriesEnabled(ctx, actor(t, "club_admin"), e.clubA); err != nil || on != (messaging.InquiryAccess{Enabled: true}) {
		t.Errorf("status for club_a's admin = %+v, %v", on, err)
	}
	if _, err := e.svc.InquiriesEnabled(ctx, actor(t, "club_member"), e.clubA); !errors.Is(err, forbidden) {
		t.Errorf("status for club_a's plain member: %v", err)
	}
}

// ---- the gate

// TestInquiry_ClosedFeature: with the setting off (the default) every use
// case is 404 for every persona before any authorisation, the status says
// so, and the events, notices and pipeline facts of inquiries written
// before are dropped. The KVKK provider, the expiry and the retention go
// on: what is there can still be exported, erased and deleted.
func TestInquiry_ClosedFeature(t *testing.T) {
	t.Parallel()
	open := newInquiryEnv(t)
	ctx := t.Context()
	waiting := open.write(t, toHost(open.clubA)).Inquiry.ID
	accepted := open.write(t, aboutEvent(open.eventA)).Inquiry.ID
	open.answer(t, accepted, messaging.DecisionAccepted)
	if err := open.say(t, "club_admin", open.to(), accepted, "Kulübün yazdığı mesaj"); err != nil {
		t.Fatal(err)
	}

	filed, err := open.svc.ReportInquiry(ctx, actor(t, "company_member"), open.from(), accepted, messaging.InquiryReportInput{Reason: feed.ReasonSpam})
	if err != nil {
		t.Fatal(err)
	}
	if err := open.svc.BlockInquiryCompany(ctx, actor(t, "club_admin"), open.clubA, open.companyB); err != nil {
		t.Fatal(err)
	}

	// The same rows behind a closed gate.
	e := newInquiryEnv(t, func(d *messaging.Deps) { d.ClubInquiries, d.Events, d.Clubs = false, nil, nil })
	e.store.Restore(open.store.Snapshot())
	e.outbox.events, e.reports.reports = open.outbox.events, open.reports.reports
	for _, p := range append(authztest.Personas(), authztest.Helpers()...) {
		a := p.Actor
		_, create := e.svc.CreateInquiry(ctx, a, e.companyA, toHost(e.clubA))
		_, sent := e.svc.ListInquiries(ctx, a, e.from(), messaging.InquiryListQuery{})
		_, received := e.svc.ListInquiries(ctx, a, e.to(), messaging.InquiryListQuery{})
		_, get := e.svc.GetInquiry(ctx, a, e.from(), waiting, nil, 0)
		_, look := e.svc.GetInquiry(ctx, a, e.to(), waiting, nil, 0)
		_, withdraw := e.svc.WithdrawInquiry(ctx, a, e.companyA, waiting)
		_, respond := e.svc.RespondInquiry(ctx, a, e.clubA, waiting, messaging.InquiryAnswer{Decision: messaging.DecisionAccepted})
		_, write := e.svc.SendInquiryMessage(ctx, a, e.from(), accepted, "Merhaba")
		_, reply := e.svc.SendInquiryMessage(ctx, a, e.to(), accepted, "Merhaba")
		_, end := e.svc.EndInquiry(ctx, a, e.from(), accepted)
		_, endHost := e.svc.EndInquiry(ctx, a, e.to(), accepted)
		_, counts := e.svc.CountInquiries(ctx, a, e.companyA)
		_, report := e.svc.ReportInquiry(ctx, a, e.to(), accepted, messaging.InquiryReportInput{Reason: feed.ReasonSpam})
		_, reported := e.svc.ReportedInquiry(ctx, a, filed.ID, moderatorReason)
		_, blocks := e.svc.ListInquiryBlocks(ctx, a, e.clubA, nil, 0)
		for name, err := range map[string]error{"create": create, "sent": sent, "received": received, "get": get, "look": look,
			"withdraw": withdraw, "respond": respond, "write": write, "reply": reply, "end": end, "end host": endHost, "counts": counts,
			"report": report, "reported": reported, "blocks": blocks, "block": e.svc.BlockInquiryCompany(ctx, a, e.clubA, e.companyA),
			"unblock": e.svc.UnblockInquiryCompany(ctx, a, e.clubA, e.companyB)} {
			if status, code := problemtest.StatusCode(err); status != 404 || code != "not_found" {
				t.Errorf("%s by %s: %v, want 404", name, p.Name, err)
			}
		}
	}
	for persona, org := range map[string]uuid.UUID{"company_member": e.companyA, "club_admin": e.clubA, "university_rep": e.uniA} {
		if on, err := e.svc.InquiriesEnabled(ctx, actor(t, persona), org); err != nil || on != (messaging.InquiryAccess{}) {
			t.Errorf("status for %s = %+v, %v; want closed", persona, on, err)
		}
	}
	if _, err := e.svc.InquiryFacts(ctx, accepted); !errors.Is(err, messaging.ErrNotFound) {
		t.Errorf("the pipeline's facts: %v", err)
	}
	if links, err := e.svc.CurrentInquiries(ctx, e.companyA, []uuid.UUID{e.eventA}, []uuid.UUID{e.clubA}); err != nil || len(links) != 0 {
		t.Errorf("the pipeline's links: %+v, %v", links, err)
	}
	// The moderation queue still knows who has a stake in a report.
	if p, err := e.svc.PartiesOfMessageReports(ctx, []uuid.UUID{filed.ID}); err != nil || p[filed.ID].HostOrgID != e.clubA {
		t.Errorf("the report's parties: %+v, %v", p, err)
	}
	for _, topic := range []string{domainevent.TopicClubInquiryCreated, domainevent.TopicClubInquiryAnswered, domainevent.TopicClubInquiryMessageSent} {
		if len(e.outbox.of(topic)) == 0 {
			t.Fatalf("no %s to deliver", topic)
		}
		e.deliverAll(t, topic)
	}
	if n := len(e.sender.all()); n != 0 {
		t.Errorf("%d notices from a closed feature", n)
	}

	// The personal data stays within reach.
	admin := authztest.ID("club_admin")
	sec, err := e.mod.Privacy.Export(ctx, admin)
	if err != nil || len(sec.Items) != 2 {
		t.Fatalf("export = %+v, %v", sec, err)
	}
	if res, err := e.mod.Privacy.Erase(ctx, admin); err != nil || res.Deleted != 1 || res.Anonymized != 1 || res.Retained != 2 {
		t.Fatalf("erase = %+v, %v", res, err) // retained: the answered inquiry and the reported message's copy
	}
	e.clk.Advance(31 * 24 * time.Hour)
	if err := e.mod.ExpireInquiries(ctx); err != nil {
		t.Fatal(err)
	}
	if q, err := e.store.InquiryByID(ctx, waiting); err != nil || q.Status != messaging.InquiryExpired {
		t.Fatalf("expiry behind a closed gate: %+v, %v", q, err)
	}
	r, err := e.mod.Sweeper.Sweep(ctx, privacy.RetentionPolicy{Code: messaging.PolicyClubInquiryClosed, Retention: 365 * 24 * time.Hour,
		LegalApproved: true}, e.clk.Now().Add(400*24*time.Hour))
	if err != nil || r.Count != 2 || r.Table != "club_inquiries" {
		t.Fatalf("sweep = %+v, %v", r, err)
	}
	if n := len(e.outbox.events); n != len(open.outbox.events) {
		t.Errorf("a closed feature emitted %d events", n-len(open.outbox.events))
	}
}

// ---- data minimisation

// TestInquiry_NobodyAndNoTextLeaves: whatever leaves the thread names the
// organizations only. The events, the audit records and the notices of a
// whole correspondence carry neither the subject nor a message, and the
// other organization's records and notices never a person of this one.
func TestInquiry_NobodyAndNoTextLeaves(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	id := e.write(t, aboutEvent(e.eventA)).Inquiry.ID
	e.read(t, "club_admin", e.to(), id)
	reason := "Gizli kalmalı: 0555 000 00 00"
	if _, err := e.svc.RespondInquiry(t.Context(), actor(t, "club_admin"), e.clubA, id,
		messaging.InquiryAnswer{Decision: messaging.DecisionAccepted, Message: &reason}); err != nil {
		t.Fatal(err)
	}
	if err := e.say(t, "company_member", e.from(), id, "Gizli kalmalı: ikinci"); err != nil {
		t.Fatal(err)
	}
	e.report(t, "club_admin", e.to(), id, nil)
	e.report(t, "company_member", e.from(), id, nil)
	if _, err := e.end(t, "company_member", e.from(), id); err != nil {
		t.Fatal(err)
	}
	e.write(t, toHost(e.clubA))
	e.block(t, e.companyA)
	for _, topic := range []string{domainevent.TopicClubInquiryCreated, domainevent.TopicClubInquiryAnswered, domainevent.TopicClubInquiryMessageSent} {
		e.deliverAll(t, topic)
	}
	company, club := authztest.ID("company_member").String(), authztest.ID("club_admin").String()
	texts := []string{inquirySubject, inquiryText, "Gizli kalmalı", "Kariyer Günü", inquiryReport(nil).Details}
	leak := func(where string, v any, banned ...string) {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range banned {
			if strings.Contains(string(raw), b) {
				t.Errorf("%s carries %q: %s", where, b, raw)
			}
		}
	}
	for _, ev := range e.outbox.events {
		leak("event "+ev.env.Topic, ev.env.Payload, append(texts, company, club)...)
	}
	if len(e.audit.events) < 10 {
		t.Fatalf("%d audit records", len(e.audit.events))
	}
	for _, l := range e.audit.events {
		leak("audit "+l.ev.Action, l.ev.Metadata, append(texts, company, club)...)
		// An organization's trail holds its own acts alone.
		if l.ev.OrgID == nil || l.ev.ActorUserID == nil ||
			(*l.ev.OrgID == e.companyA) != (*l.ev.ActorUserID == authztest.ID("company_member")) {
			t.Errorf("audit %s of %v is in the trail of %v", l.ev.Action, l.ev.ActorUserID, l.ev.OrgID)
		}
	}
	msgs := e.sender.all()
	if len(msgs) == 0 {
		t.Fatal("no notices")
	}
	for _, m := range msgs {
		leak("notice "+m.Template, map[string]any{"data": m.Data, "link": m.LinkPath.String()}, append(texts, company, club)...)
	}
}

// ---- notices

// TestInquiry_Notices: a new inquiry tells the host's members in-app, by push
// and by e-mail; the answer tells the sender (once gone, the company's
// admins); a message tells the other side once per unread run, in-app and
// by push. The link opens the recipient's own panel.
func TestInquiry_Notices(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	type sent struct {
		tmpl string
		ch   notify.Channel
		to   uuid.UUID
	}
	// take delivers the topic's events and returns the new notices.
	take := func(topic string) []sent {
		t.Helper()
		before := len(e.sender.all())
		e.deliverAll(t, topic)
		var out []sent
		for _, m := range e.sender.all()[before:] {
			out = append(out, sent{m.Template, m.Channel, *m.UserID})
		}
		return out
	}
	id := e.write(t, toHost(e.clubA)).Inquiry.ID
	club, sender := authztest.ID("club_admin"), authztest.ID("company_member")
	got := take(domainevent.TopicClubInquiryCreated)
	want := []sent{{"messaging.club_inquiry_received", notify.ChannelInApp, club}, {"messaging.club_inquiry_received", notify.ChannelPush, club},
		{"messaging.club_inquiry_received", notify.ChannelEmail, club}}
	if !slices.Equal(got, want) {
		t.Fatalf("created: %v, want %v", got, want)
	}
	inApp, mail := e.sender.on(notify.ChannelInApp)[0], e.sender.on(notify.ChannelEmail)[0]
	if inApp.LinkPath != notify.OrgLink(e.clubA) || inApp.SourceOrgID == nil || *inApp.SourceOrgID != e.companyA ||
		inApp.Data["club_inquiry_id"] != id.String() || len(inApp.Data) != 1 {
		t.Fatalf("in-app notice %+v", inApp)
	}
	if mail.Data["org_name"] != "Şirket A" || mail.Data["url"] != linkBase+"/orgs/"+e.clubA.String() {
		t.Fatalf("e-mail %+v", mail.Data)
	}
	if again := take(domainevent.TopicClubInquiryCreated); len(again) != 0 {
		t.Fatalf("a repeated task sent %v", again)
	}

	// The company's second and third messages belong to the same unread run.
	for range 2 {
		if err := e.say(t, "company_member", e.from(), id, "Ek bilgi"); err != nil {
			t.Fatal(err)
		}
	}
	if got := take(domainevent.TopicClubInquiryMessageSent); len(got) != 0 {
		t.Fatalf("messages of an unread run: %v", got)
	}
	e.answer(t, id, messaging.DecisionAccepted)
	got = take(domainevent.TopicClubInquiryAnswered)
	if len(got) != 3 || got[0] != (sent{"messaging.club_inquiry_accepted", notify.ChannelInApp, sender}) {
		t.Fatalf("answered: %v", got)
	}
	e.read(t, "company_member", e.from(), id)
	for range 2 {
		if err := e.say(t, "club_admin", e.to(), id, "Merhaba"); err != nil {
			t.Fatal(err)
		}
	}
	got = take(domainevent.TopicClubInquiryMessageSent)
	want = []sent{{"messaging.club_inquiry_message", notify.ChannelInApp, sender}, {"messaging.club_inquiry_message", notify.ChannelPush, sender}}
	if !slices.Equal(got, want) {
		t.Fatalf("message: %v, want %v", got, want)
	}

	// The sender left: the company's admins hear.
	uni := e.write(t, toHost(e.uniA)).Inquiry.ID
	if got := take(domainevent.TopicClubInquiryCreated); len(got) != 6 { // the representative and the career staff
		t.Fatalf("the university's notices %v", got)
	}
	e.orgs.leave(e.companyA, sender)
	if _, err := e.svc.RespondInquiry(t.Context(), careerStaff(e.uniA), e.uniA, uni,
		messaging.InquiryAnswer{Decision: messaging.DecisionDeclined}); err != nil {
		t.Fatal(err)
	}
	to := map[uuid.UUID]bool{}
	for _, s := range take(domainevent.TopicClubInquiryAnswered) {
		if s.tmpl == "messaging.club_inquiry_declined" { // take repeats the first answer's task too
			to[s.to] = true
		}
	}
	if len(to) != 2 || !to[authztest.ID("company_admin")] || !to[authztest.ID("company_owner_a")] {
		t.Fatalf("recipients without the sender %v", to)
	}
}

// ---- expiry, KVKK, retention

// TestInquiry_ExpireJob: the hourly job closes the unanswered inquiries past
// their 30 days, as the system in the company's trail; it emits nothing.
func TestInquiry_ExpireJob(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx := t.Context()
	old := e.write(t, toHost(e.clubA)).Inquiry.ID
	accepted := e.write(t, aboutEvent(e.eventA)).Inquiry.ID
	e.answer(t, accepted, messaging.DecisionAccepted)
	e.clk.Advance(29 * 24 * time.Hour)
	fresh := e.write(t, toHost(e.clubB)).Inquiry.ID
	e.clk.Advance(24 * time.Hour)
	events := len(e.outbox.events)
	for range 2 {
		if err := e.mod.ExpireInquiries(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for id, want := range map[uuid.UUID]messaging.InquiryStatus{old: messaging.InquiryExpired, accepted: messaging.InquiryAccepted,
		fresh: messaging.InquirySent} {
		if q, err := e.store.InquiryByID(ctx, id); err != nil || q.Status != want {
			t.Errorf("status %s, %v; want %s", q.Status, err, want)
		}
	}
	logs := e.audit.of(authz.MessagingClubInquiryExpire)
	if len(logs) != 1 || logs[0].ev.SystemJob != messaging.ExpireInquiriesJobName || *logs[0].ev.OrgID != e.companyA {
		t.Fatalf("expiry audit %+v", logs)
	}
	if n := len(e.outbox.events); n != events {
		t.Fatalf("the expiry emitted %d events", n-events)
	}
}

// TestInquiry_ExportAndErase (design §7-10): the export holds what the user
// sent, answered and wrote, never the other side's messages nor another
// person; the erasure deletes a club admin's (a student's) messages,
// clears every reference and keeps the correspondence of the two
// organizations; a second run finds nothing.
func TestInquiry_ExportAndErase(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx := t.Context()
	id := e.write(t, aboutEvent(e.eventA)).Inquiry.ID
	e.answer(t, id, messaging.DecisionAccepted)
	if err := e.say(t, "club_admin", e.to(), id, "Kulübün mesajı"); err != nil {
		t.Fatal(err)
	}
	sender, admin := authztest.ID("company_member"), authztest.ID("club_admin")
	for user, tc := range map[uuid.UUID]struct {
		text, sent, answered string
		other                uuid.UUID
	}{
		admin:  {text: "Kulübün mesajı", sent: "false", answered: "true", other: sender},
		sender: {text: inquiryText, sent: "true", answered: "false", other: admin},
	} {
		sec, err := e.mod.Privacy.Export(ctx, user)
		if err != nil || len(sec.Items) != 2 {
			t.Fatalf("export = %+v, %v", sec, err)
		}
		q, m := sec.Items[0], sec.Items[1]
		if q["record"] != "club_inquiry" || q["subject"] != inquirySubject || fmt.Sprint(q["sent_by_me"]) != tc.sent ||
			fmt.Sprint(q["answered_by_me"]) != tc.answered || m["record"] != "club_inquiry_message" || m["text"] != tc.text {
			t.Fatalf("export items %+v", sec.Items)
		}
		if raw := fmt.Sprint(sec.Items); strings.Contains(raw, tc.other.String()) {
			t.Fatalf("the export names another person: %s", raw)
		}
	}

	res, err := e.mod.Privacy.Erase(ctx, admin)
	if err != nil || res.Deleted != 1 || res.Anonymized != 1 || res.Retained != 1 || res.RetainedReason == "" {
		t.Fatalf("club admin erase = %+v, %v", res, err)
	}
	if again, err := e.mod.Privacy.Erase(ctx, admin); err != nil || again.Deleted+again.Anonymized+again.Retained != 0 {
		t.Fatalf("erase again = %+v, %v", again, err)
	}
	th := e.read(t, "company_member", e.from(), id)
	if len(th.Messages) != 1 || th.Messages[0].SenderSide != messaging.InquiryCompany || th.Status != messaging.InquiryAccepted ||
		th.Inquiry.RespondedByUserID != nil {
		t.Fatalf("the company's thread after the erasure %+v", th)
	}
	res, err = e.mod.Privacy.Erase(ctx, sender)
	if err != nil || res.Deleted != 0 || res.Anonymized != 2 || res.Retained != 2 {
		t.Fatalf("sender erase = %+v, %v", res, err)
	}
	q, err := e.store.InquiryByID(ctx, id)
	if err != nil || q.SenderUserID != nil {
		t.Fatalf("the inquiry after the erasures %+v, %v", q, err)
	}
	if msgs, err := e.store.InquiryMessages(ctx, id, nil, 10); err != nil || len(msgs) != 1 || msgs[0].SenderUserID != nil || msgs[0].Body != inquiryText {
		t.Fatalf("the company's message %+v, %v", msgs, err)
	}
}

// TestInquiry_ExportOfAFormerMember: an inquiry's present status, its answer
// and its end are in the export of the member who sent or answered it only
// while they act for their organization; the texts they wrote and, for who
// answered, when they did stay theirs. One side's change leaves the other
// side's export as it was.
func TestInquiry_ExportOfAFormerMember(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx := t.Context()
	id := e.write(t, aboutEvent(e.eventA)).Inquiry.ID
	e.answer(t, id, messaging.DecisionAccepted)
	if _, err := e.svc.EndInquiry(ctx, actor(t, "club_admin"), e.to(), id); err != nil {
		t.Fatal(err)
	}
	sender, admin := authztest.ID("company_member"), authztest.ID("club_admin")
	check := func(when string, user uuid.UUID, want ...string) {
		t.Helper()
		sec, err := e.mod.Privacy.Export(ctx, user)
		if err != nil || len(sec.Items) == 0 || sec.Items[0]["record"] != "club_inquiry" {
			t.Fatalf("%s: export = %+v, %v", when, sec, err)
		}
		q := sec.Items[0]
		for _, k := range []string{"status", "responded_at", "ended_at"} {
			if _, has := q[k]; has != slices.Contains(want, k) {
				t.Errorf("%s: %s present %v, want %v", when, k, has, !has)
			}
		}
		if q["subject"] != inquirySubject || q["created_at"] == nil || q["event_id"] != e.eventA.String() {
			t.Errorf("%s: inquiry %v", when, q)
		}
		if user == sender && (len(sec.Items) != 2 || sec.Items[1]["text"] != inquiryText) {
			t.Errorf("%s: the sender's own message is missing: %v", when, sec.Items)
		}
	}
	all := []string{"status", "responded_at", "ended_at"}
	check("sender, a member", sender, all...)
	check("answerer, a member", admin, all...)
	e.orgs.leave(e.companyA, sender)
	check("sender, left", sender)
	check("answerer, the sender left", admin, all...)
	e.orgs.leave(e.clubA, admin)
	check("answerer, left", admin, "responded_at")
}

// TestInquiry_Retention (club_inquiry_closed): an inquiry goes with its
// messages 12 months after its last activity: the closing of a closed one,
// the last message of an accepted one. An unapproved policy counts only.
func TestInquiry_Retention(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx := t.Context()
	declined := e.write(t, toHost(e.clubA)).Inquiry.ID
	e.answer(t, declined, messaging.DecisionDeclined)
	silent := e.write(t, aboutEvent(e.eventA)).Inquiry.ID
	e.answer(t, silent, messaging.DecisionAccepted)
	alive := e.write(t, toHost(e.uniA)).Inquiry.ID
	if _, err := e.svc.RespondInquiry(ctx, actor(t, "university_rep"), e.uniA, alive, messaging.InquiryAnswer{Decision: messaging.DecisionAccepted}); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(300 * 24 * time.Hour)
	if err := e.say(t, "company_member", e.from(), alive, "Bu yıl da görüşelim"); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(100 * 24 * time.Hour)
	p := privacy.RetentionPolicy{Code: messaging.PolicyClubInquiryClosed, Retention: 365 * 24 * time.Hour}
	r, err := e.mod.Sweeper.Sweep(ctx, p, e.clk.Now())
	if err != nil || r.Count != 2 || r.Method != privacy.MethodHardDelete {
		t.Fatalf("dry run = %+v, %v", r, err)
	}
	p.LegalApproved = true
	if r, err = e.mod.Sweeper.Sweep(ctx, p, e.clk.Now()); err != nil || r.Count != 2 {
		t.Fatalf("sweep = %+v, %v", r, err)
	}
	for _, id := range []uuid.UUID{declined, silent} {
		if _, err := e.store.InquiryByID(ctx, id); !errors.Is(err, messaging.ErrNotFound) {
			t.Errorf("a swept inquiry: %v", err)
		}
		if msgs, _ := e.store.InquiryMessages(ctx, id, nil, 10); len(msgs) != 0 {
			t.Errorf("%d messages outlived their inquiry", len(msgs))
		}
	}
	if _, err := e.store.InquiryByID(ctx, alive); err != nil {
		t.Errorf("a living correspondence was swept: %v", err)
	}
}
