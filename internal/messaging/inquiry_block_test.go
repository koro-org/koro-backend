package messaging_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/messaging"
	"koro/internal/orgs"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/problem/problemtest"
)

// The pause after a decline and a host's blocks of companies (BE-292).

// tryWrite sends in for company_a and returns the refusal.
func (e *inquiryEnv) tryWrite(t *testing.T, in messaging.InquiryInput) error {
	t.Helper()
	_, err := e.svc.CreateInquiry(t.Context(), actor(t, "company_member"), e.companyA, in)
	return err
}

func (e *inquiryEnv) block(t *testing.T, company uuid.UUID) {
	t.Helper()
	if err := e.svc.BlockInquiryCompany(t.Context(), actor(t, "club_admin"), e.clubA, company); err != nil {
		t.Fatalf("BlockInquiryCompany: %v", err)
	}
}

// TestInquiry_PauseAfterDecline: for 90 days after a host declined an inquiry
// without an event the company sends it no other one without an event (409
// messaging.inquiry_not_taken). An inquiry about an event, another host and
// another company are not concerned, nor does the decline of an inquiry
// about an event, a withdrawal, an expiry or an end start a pause.
func TestInquiry_PauseAfterDecline(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx, a := t.Context(), actor(t, "company_member")
	aboutA := e.write(t, aboutEvent(e.eventA)).Inquiry.ID
	e.answer(t, aboutA, messaging.DecisionDeclined)
	withdrawn := e.write(t, toHost(e.clubA)).Inquiry.ID // no pause after an event's decline
	if _, err := e.svc.WithdrawInquiry(ctx, a, e.companyA, withdrawn); err != nil {
		t.Fatal(err)
	}
	e.write(t, toHost(e.clubA))
	e.clk.Advance(messaging.InquiryTTL)
	ended := e.write(t, toHost(e.clubA)).Inquiry.ID // nor after a withdrawal or an expiry
	e.answer(t, ended, messaging.DecisionAccepted)
	if _, err := e.end(t, "club_admin", e.to(), ended); err != nil {
		t.Fatal(err)
	}
	declined := e.write(t, toHost(e.clubA)).Inquiry.ID // nor after an end
	e.answer(t, declined, messaging.DecisionDeclined)

	events, audits := len(e.outbox.events), len(e.audit.of(authz.MessagingClubInquiryCreate))
	problemtest.WantProblem(t, e.tryWrite(t, toHost(e.clubA)), 409, "messaging.inquiry_not_taken")
	e.clk.Advance(messaging.InquiryDeclineCooldown - time.Second)
	problemtest.WantErr(t, e.tryWrite(t, toHost(e.clubA)), messaging.ErrInquiryNotTaken)
	if len(e.outbox.events) != events || len(e.audit.of(authz.MessagingClubInquiryCreate)) != audits {
		t.Fatal("a refused inquiry left something behind")
	}
	e.write(t, aboutEvent(e.eventA))
	e.write(t, toHost(e.clubB))
	if _, err := e.svc.CreateInquiry(ctx, actor(t, "other_company_member"), e.companyB, toHost(e.clubA)); err != nil {
		t.Fatalf("another company: %v", err)
	}
	e.clk.Advance(time.Second)
	e.write(t, toHost(e.clubA))
}

// TestInquiry_BlockClosesAndRefuses: a block declines the company's waiting
// inquiries, ends its correspondences, expires one past its 30 days and
// refuses every new one, about an event too; closed ones stay as they were
// and other companies and hosts are not concerned. Blocking again writes
// nothing; unblocking opens the host for new inquiries only.
func TestInquiry_BlockClosesAndRefuses(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx := t.Context()
	second := uuid.NewV7()
	ev := e.events.rows[e.eventA]
	ev.ID, ev.Title = second, "İkinci Etkinlik"
	e.events.rows[second] = ev
	late := e.write(t, aboutEvent(second)).Inquiry.ID
	e.clk.Advance(messaging.InquiryTTL)
	accepted := e.write(t, aboutEvent(e.eventA)).Inquiry.ID
	e.answer(t, accepted, messaging.DecisionAccepted)
	waiting := e.write(t, toHost(e.clubA)).Inquiry.ID
	elsewhere := e.write(t, toHost(e.clubB)).Inquiry.ID
	theirs, err := e.svc.CreateInquiry(ctx, actor(t, "other_company_member"), e.companyB, toHost(e.clubA))
	if err != nil {
		t.Fatal(err)
	}
	answers := len(e.outbox.of(domainevent.TopicClubInquiryAnswered))

	for range 2 {
		e.block(t, e.companyA)
	}
	for id, want := range map[uuid.UUID]struct {
		st    messaging.InquiryStatus
		ended bool
	}{
		late: {messaging.InquiryExpired, false}, accepted: {messaging.InquiryAccepted, true}, waiting: {messaging.InquiryDeclined, false},
		elsewhere: {messaging.InquirySent, false}, theirs.Inquiry.ID: {messaging.InquirySent, false},
	} {
		q, err := e.store.InquiryByID(ctx, id)
		if err != nil || q.Status != want.st || (q.EndedBySide != nil) != want.ended || want.ended && *q.EndedBySide != messaging.InquiryHost {
			t.Errorf("after the block %+v, %v; want %+v", q, err, want)
		}
	}
	// The company hears an ordinary decline.
	if n := len(e.outbox.of(domainevent.TopicClubInquiryAnswered)); n != answers+1 {
		t.Fatalf("%d answers from the block, want 1", n-answers)
	}
	logs := e.audit.of(authz.MessagingClubInquiryBlockManage)
	if len(logs) != 1 || *logs[0].ev.OrgID != e.clubA || logs[0].ev.Metadata["company_org_id"] != e.companyA.String() ||
		logs[0].ev.Metadata["blocked"] != true || logs[0].ev.Metadata["declined_inquiries"] != 1 || logs[0].ev.Metadata["ended_inquiries"] != 1 {
		t.Fatalf("block audit %+v", logs)
	}
	problemtest.WantErr(t, e.tryWrite(t, toHost(e.clubA)), messaging.ErrInquiryNotTaken)
	problemtest.WantErr(t, e.tryWrite(t, aboutEvent(e.eventA)), messaging.ErrInquiryNotTaken)
	problemtest.WantErr(t, e.say(t, "company_member", e.from(), accepted, "Yine de"), messaging.ErrConversationClosed)
	problemtest.WantErr(t, e.say(t, "company_member", e.from(), waiting, "Yine de"), messaging.ErrConversationClosed)

	admin := actor(t, "club_admin")
	page, err := e.svc.ListInquiryBlocks(ctx, admin, e.clubA, nil, 0)
	if err != nil || len(page.Items) != 1 || page.Items[0].Company.ID != e.companyA || page.Items[0].Company.Name != "Şirket A" ||
		page.Items[0].Company.LogoURL == "" || page.Next != nil {
		t.Fatalf("blocks %+v, %v", page, err)
	}
	for range 2 {
		if err := e.svc.UnblockInquiryCompany(ctx, admin, e.clubA, e.companyA); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(e.audit.of(authz.MessagingClubInquiryBlockManage)); n != 2 {
		t.Fatalf("%d block audits, want 2", n)
	}
	if q, _ := e.store.InquiryByID(ctx, accepted); q.ClosedAt == nil {
		t.Fatal("unblocking opened an ended correspondence")
	}
	e.write(t, aboutEvent(e.eventA))
	problemtest.WantErr(t, e.tryWrite(t, toHost(e.clubA)), messaging.ErrInquiryNotTaken) // the pause of the decline goes on
}

// TestInquiry_BlockIsNeverTold: what the company receives after a block is
// what it receives after an ordinary decline: the same refusal of a new
// inquiry (status, code and text), the same views but for who closed them,
// the same notice; nothing speaks of a block. The host's view does.
func TestInquiry_BlockIsNeverTold(t *testing.T) {
	t.Parallel()
	declined, blocked := newInquiryEnv(t), newInquiryEnv(t)
	first := map[*inquiryEnv]uuid.UUID{}
	for _, e := range []*inquiryEnv{declined, blocked} {
		first[e] = e.write(t, toHost(e.clubA)).Inquiry.ID
	}
	declined.answer(t, first[declined], messaging.DecisionDeclined)
	blocked.block(t, blocked.companyA)
	var texts []string
	for _, e := range []*inquiryEnv{declined, blocked} {
		err := e.tryWrite(t, toHost(e.clubA))
		problemtest.WantProblem(t, err, 409, "messaging.inquiry_not_taken")
		v := e.read(t, "company_member", e.from(), first[e])
		dto := messaging.ToClubInquiryDTO(v.InquiryView)
		dto.ClubInquiryID, dto.CreatedAt = "", time.Time{}
		raw, jerr := json.Marshal(dto)
		if jerr != nil {
			t.Fatal(jerr)
		}
		e.deliverAll(t, domainevent.TopicClubInquiryAnswered)
		var notices []string
		for _, m := range e.sender.all() {
			notices = append(notices, m.Template+" "+string(m.Channel))
		}
		texts = append(texts, err.Error()+"\n"+string(raw)+"\n"+strings.Join(notices, "\n"))
		if strings.Contains(string(raw), "block") {
			t.Errorf("the company's view: %s", raw)
		}
	}
	if texts[0] != texts[1] {
		t.Errorf("a decline and a block differ to the company:\n%s\n---\n%s", texts[0], texts[1])
	}
	// The events and the company's own trail say nothing either.
	for _, ev := range blocked.outbox.events {
		if raw, _ := json.Marshal(ev.env.Payload); strings.Contains(string(raw), "block") {
			t.Errorf("event %s: %s", ev.env.Topic, raw)
		}
	}
	for _, l := range blocked.audit.events {
		if l.ev.OrgID != nil && *l.ev.OrgID == blocked.companyA && strings.Contains(l.ev.Action, "block") {
			t.Errorf("the company's trail has %s", l.ev.Action)
		}
	}
	for e, want := range map[*inquiryEnv]bool{declined: false, blocked: true} {
		dto := messaging.ToClubInquiryDTO(e.read(t, "club_admin", e.to(), first[e]).InquiryView)
		if dto.CompanyBlocked == nil || *dto.CompanyBlocked != want {
			t.Errorf("the host's view %+v, want company_blocked %v", dto, want)
		}
	}
}

// TestInquiry_BlockAccess: the host's admins (a university's representative
// and career staff) manage and list its blocks, of companies only; a plain
// member and platform staff are refused (403), everyone else finds nothing
// (404), the company included; a suspended host lists but changes nothing.
func TestInquiry_BlockAccess(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx := t.Context()
	for persona, want := range map[string]error{"club_admin": nil, "club_member": authz.ErrForbidden, "platform_admin": authz.ErrForbidden,
		"moderator": authz.ErrForbidden, "company_admin": authz.ErrNotFound, "other_club_admin": authz.ErrNotFound, "student": authz.ErrNotFound} {
		a := actor(t, persona)
		_, list := e.svc.ListInquiryBlocks(ctx, a, e.clubA, nil, 0)
		for name, err := range map[string]error{"block": e.svc.BlockInquiryCompany(ctx, a, e.clubA, e.companyB),
			"unblock": e.svc.UnblockInquiryCompany(ctx, a, e.clubA, e.companyB), "list": list} {
			if want == nil && err != nil {
				t.Errorf("%s by %s: %v", name, persona, err)
			} else if want != nil {
				problemtest.WantErr(t, err, want)
			}
		}
	}
	for _, a := range []authz.Actor{actor(t, "university_rep"), careerStaff(e.uniA)} {
		if err := e.svc.BlockInquiryCompany(ctx, a, e.uniA, e.companyA); err != nil {
			t.Errorf("the university: %v", err)
		}
	}
	admin := actor(t, "club_admin")
	for name, id := range map[string]uuid.UUID{"a club": e.clubB, "an unknown org": uuid.NewV7()} {
		problemtest.WantErr(t, e.svc.BlockInquiryCompany(ctx, admin, e.clubA, id), messaging.ErrNotFound)
		if err := e.svc.UnblockInquiryCompany(ctx, admin, e.clubA, id); err == nil {
			t.Errorf("unblocked %s", name)
		}
	}
	// A company's own path is no host.
	problemtest.WantErr(t, e.svc.BlockInquiryCompany(ctx, actor(t, "company_admin"), e.companyA, e.companyB), authz.ErrForbidden)
	e.orgs.status(e.companyA, orgs.StatusSuspended) // a suspended company is still blocked
	if err := e.svc.BlockInquiryCompany(ctx, admin, e.clubA, e.companyA); err != nil {
		t.Fatal(err)
	}
	e.orgs.status(e.clubA, orgs.StatusSuspended)
	problemtest.WantErr(t, e.svc.UnblockInquiryCompany(ctx, admin, e.clubA, e.companyA), orgs.ErrOrgSuspended)
	if p, err := e.svc.ListInquiryBlocks(ctx, admin, e.clubA, nil, 0); err != nil || len(p.Items) != 1 {
		t.Fatalf("a suspended club's list %+v, %v", p, err)
	}
}

// TestInquiry_BlockListPages: newest first, by cursor.
func TestInquiry_BlockListPages(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx, admin := t.Context(), actor(t, "club_admin")
	var want []uuid.UUID
	for range 3 {
		id := uuid.NewV7()
		e.orgs.orgs[id] = orgs.OrgSummary{ID: id, Kind: orgs.KindCompany, Name: "Şirket", Status: orgs.StatusActive}
		e.block(t, id)
		want = append([]uuid.UUID{id}, want...)
		e.clk.Advance(time.Minute)
	}
	var got []uuid.UUID
	for after := (*messaging.BlockKey)(nil); ; {
		p, err := e.svc.ListInquiryBlocks(ctx, admin, e.clubA, after, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range p.Items {
			got = append(got, b.Company.ID)
		}
		if after = p.Next; after == nil {
			break
		}
	}
	if len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("blocks %v, want %v", got, want)
	}
}
