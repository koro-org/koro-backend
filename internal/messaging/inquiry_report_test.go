package messaging_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/feed"
	"koro/internal/messaging"
	"koro/internal/orgs"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/privacy"
	"koro/internal/platform/problem"
	"koro/internal/platform/problem/problemtest"
)

// The reports on an inquiry (BE-292).

func inquiryReport(message *uuid.UUID) messaging.InquiryReportInput {
	return messaging.InquiryReportInput{MessageID: message, Reason: feed.ReasonHarassment, Details: "Uygunsuz mesaj, ayrıntısı bende"}
}

// report reports id on p's path as persona.
func (e *inquiryEnv) report(t *testing.T, persona string, p messaging.InquiryParty, id uuid.UUID, message *uuid.UUID) feed.ReportResult {
	t.Helper()
	res, err := e.svc.ReportInquiry(t.Context(), actor(t, persona), p, id, inquiryReport(message))
	if err != nil {
		t.Fatalf("ReportInquiry(%s): %v", persona, err)
	}
	return res
}

// newestOf is the newest message side wrote in id.
func (e *inquiryEnv) newestOf(t *testing.T, id uuid.UUID, side messaging.InquirySide) messaging.InquiryMessage {
	t.Helper()
	m, err := e.store.LatestInquiryMessage(t.Context(), id, side)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// TestInquiryReport_BothSides: the host reports a received inquiry as it
// stands (the company's newest message), the company a message of the host;
// the report is filed once under the new target, and the copy holds the
// subject, the reported message and at most five before it, no more.
func TestInquiryReport_BothSides(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx := t.Context()
	id := e.write(t, aboutEvent(e.eventA)).Inquiry.ID
	res := e.report(t, "club_admin", e.to(), id, nil)
	first := e.newestOf(t, id, messaging.InquiryCompany)
	r, kept, err := e.store.InquiryReport(ctx, res.ID)
	if err != nil || r.MessageID != first.ID || r.InquiryID != id || r.OrgID != e.companyA || r.HostOrgID != e.clubA ||
		r.ReportedSide != messaging.InquiryCompany || r.Subject != inquirySubject || !r.TakenAt.Equal(t0) || len(kept) != 1 || kept[0].Body != inquiryText {
		t.Fatalf("the host's report %+v %+v, %v", r, kept, err)
	}
	filed := e.reports.all()
	if len(filed) != 1 || filed[0].in.Target != feed.TargetInquiryMessage || filed[0].in.MessageID != first.ID ||
		filed[0].in.Reason != feed.ReasonHarassment || filed[0].in.Details == "" {
		t.Fatalf("filed %+v", filed)
	}
	// Reporting it again returns the open report and keeps its first copy.
	if again := e.report(t, "club_admin", e.to(), id, &first.ID); again.Created || again.ID != res.ID {
		t.Fatalf("again %+v", again)
	}

	e.answer(t, id, messaging.DecisionAccepted)
	for i := range 7 {
		if err := e.say(t, "club_admin", e.to(), id, "k"+strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	reported := e.newestOf(t, id, messaging.InquiryHost)
	if err := e.say(t, "company_member", e.from(), id, "Sonrası kopyaya girmez"); err != nil {
		t.Fatal(err)
	}
	mine := e.report(t, "company_member", e.from(), id, &reported.ID)
	_, kept, err = e.store.InquiryReport(ctx, mine.ID)
	var bodies []string
	for _, m := range kept {
		bodies = append(bodies, m.Body)
	}
	if err != nil || !slices.Equal(bodies, []string{"k1", "k2", "k3", "k4", "k5", "k6"}) {
		t.Fatalf("the company's copy %v, %v", bodies, err)
	}

	logs := e.audit.of(authz.MessagingClubInquiryMessageReport)
	if len(logs) != 2 || *logs[0].ev.OrgID != e.clubA || *logs[1].ev.OrgID != e.companyA || logs[0].ev.Metadata["reason"] != "harassment" ||
		logs[1].ev.Metadata["kept_messages"] != 6 || logs[1].ev.Metadata["report_id"] != mine.ID.String() {
		t.Fatalf("audit %+v", logs)
	}
}

// TestInquiryReport_OnlyTheOtherSide: one's own message, another inquiry's or
// an unknown one, and an inquiry the other side has not written in are 422;
// another organization's inquiry is 404, a plain member 403.
func TestInquiryReport_OnlyTheOtherSide(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx := t.Context()
	id := e.write(t, toHost(e.clubA)).Inquiry.ID
	other := e.write(t, aboutEvent(e.eventA)).Inquiry.ID
	own, elsewhere, unknown := e.newestOf(t, id, messaging.InquiryCompany).ID, e.newestOf(t, other, messaging.InquiryCompany).ID, uuid.NewV7()
	for name, tc := range map[string]struct {
		persona string
		p       messaging.InquiryParty
		message *uuid.UUID
	}{
		"the company's own message": {"company_member", e.from(), &own},
		"the host wrote nothing":    {"company_member", e.from(), nil},
		"another inquiry's message": {"club_admin", e.to(), &elsewhere},
		"an unknown message":        {"club_admin", e.to(), &unknown},
	} {
		_, err := e.svc.ReportInquiry(ctx, actor(t, tc.persona), tc.p, id, inquiryReport(tc.message))
		if !errors.Is(err, problem.ErrValidation) {
			t.Errorf("%s: %v, want a validation error", name, err)
		}
	}
	for _, tc := range []struct {
		persona string
		p       messaging.InquiryParty
		want    error
	}{
		{"club_member", e.to(), authz.ErrForbidden}, {"moderator", e.to(), authz.ErrForbidden}, {"company_member", e.to(), authz.ErrNotFound},
		{"other_club_admin", messaging.InquiryTo(e.clubB), messaging.ErrNotFound},
		{"other_company_member", messaging.InquiryFrom(e.companyB), messaging.ErrNotFound},
	} {
		_, err := e.svc.ReportInquiry(ctx, actor(t, tc.persona), tc.p, id, inquiryReport(nil))
		problemtest.WantErr(t, err, tc.want)
	}
	if n := len(e.reports.all()); n != 0 {
		t.Fatalf("%d reports filed", n)
	}
}

// TestInquiryReport_AnyState: a declined, withdrawn, expired or ended inquiry
// is reported too, so is one of a suspended organization on either side.
func TestInquiryReport_AnyState(t *testing.T) {
	t.Parallel()
	for name, reach := range map[string]func(t *testing.T, e *inquiryEnv, id uuid.UUID){
		"declined": func(t *testing.T, e *inquiryEnv, id uuid.UUID) { e.answer(t, id, messaging.DecisionDeclined) },
		"withdrawn": func(t *testing.T, e *inquiryEnv, id uuid.UUID) {
			if _, err := e.svc.WithdrawInquiry(t.Context(), actor(t, "company_member"), e.companyA, id); err != nil {
				t.Fatal(err)
			}
		},
		"expired": func(_ *testing.T, e *inquiryEnv, _ uuid.UUID) { e.clk.Advance(messaging.InquiryTTL) },
		"ended": func(t *testing.T, e *inquiryEnv, id uuid.UUID) {
			e.answer(t, id, messaging.DecisionAccepted)
			if _, err := e.end(t, "company_member", e.from(), id); err != nil {
				t.Fatal(err)
			}
		},
		"blocked":           func(t *testing.T, e *inquiryEnv, _ uuid.UUID) { e.block(t, e.companyA) },
		"suspended company": func(_ *testing.T, e *inquiryEnv, _ uuid.UUID) { e.orgs.status(e.companyA, orgs.StatusSuspended) },
		"suspended club":    func(_ *testing.T, e *inquiryEnv, _ uuid.UUID) { e.orgs.status(e.clubA, orgs.StatusSuspended) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newInquiryEnv(t)
			id := e.write(t, toHost(e.clubA)).Inquiry.ID
			reach(t, e, id)
			if res := e.report(t, "club_admin", e.to(), id, nil); !res.Created {
				t.Fatalf("report %+v", res)
			}
		})
	}
}

// TestInquiryReport_OneTransaction: a refused report leaves nothing; a replay
// of the Idempotency-Key returns the first report even when a newer message
// arrived.
func TestInquiryReport_OneTransaction(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	id := e.write(t, toHost(e.clubA)).Inquiry.ID
	a := actor(t, "club_admin")
	e.reports.fail = errors.New("queue down")
	if _, err := e.svc.ReportInquiry(t.Context(), a, e.to(), id, inquiryReport(nil)); err == nil {
		t.Fatal("reported without the queue")
	}
	e.reports.fail = nil
	ctx := idempotency.WithKey(t.Context(), idempotency.Key{Scope: a.UserID.String() + ":report", Value: "inquiry-report-1", Status: 201})
	first, err := e.svc.ReportInquiry(ctx, a, e.to(), id, inquiryReport(nil))
	if err != nil || !first.Created {
		t.Fatalf("report %+v, %v", first, err)
	}
	if err := e.say(t, "company_member", e.from(), id, "Ek bilgi"); err != nil {
		t.Fatal(err)
	}
	if again, err := e.svc.ReportInquiry(ctx, a, e.to(), id, inquiryReport(nil)); err != nil || again.ID != first.ID {
		t.Fatalf("replay %+v, %v", again, err)
	}
	if n := len(e.audit.of(authz.MessagingClubInquiryMessageReport)); n != 1 {
		t.Fatalf("%d audits", n)
	}
	off := newInquiryEnv(t, func(d *messaging.Deps) { d.Reports = nil })
	id = off.write(t, toHost(off.clubA)).Inquiry.ID
	_, err = off.svc.ReportInquiry(t.Context(), a, off.to(), id, inquiryReport(nil))
	problemtest.WantErr(t, err, problem.ErrUnavailable)
}

// TestInquiryReport_ModeratorSeesOrganizationsOnly: the moderator reads the
// subject, the kept messages by side and the two organizations with their
// status, with a justification recorded outside every organization's trail;
// no person's ID or name is in the answer, and later messages are not either.
func TestInquiryReport_ModeratorSeesOrganizationsOnly(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx, mod := t.Context(), actor(t, "moderator")
	id := e.write(t, toHost(e.clubA)).Inquiry.ID
	e.answer(t, id, messaging.DecisionAccepted)
	if err := e.say(t, "club_admin", e.to(), id, "Kulübün uygunsuz mesajı"); err != nil {
		t.Fatal(err)
	}
	res := e.report(t, "company_member", e.from(), id, nil)
	if err := e.say(t, "club_admin", e.to(), id, "Sonraki mesaj"); err != nil {
		t.Fatal(err)
	}
	e.orgs.status(e.clubA, orgs.StatusSuspended)
	v, err := e.svc.ReportedInquiry(ctx, mod, res.ID, moderatorReason)
	if err != nil {
		t.Fatal(err)
	}
	d := messaging.ToReportedInquiryDTO(v)
	if d.Company.Name != "Şirket A" || d.CompanyStatus != "active" || d.Host.Name != "Kulüp A" || d.Host.Kind != "club" || d.HostStatus != "suspended" ||
		d.Subject != inquirySubject || d.ReportedSide != "host" || len(d.Messages) != 2 || d.Messages[0].Text != inquiryText || d.Messages[0].Reported ||
		d.Messages[1].Text != "Kulübün uygunsuz mesajı" || !d.Messages[1].Reported || d.Messages[1].SenderSide != "host" {
		t.Fatalf("the moderator's view %+v", d)
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range append(authztest.Personas(), authztest.Helpers()...) {
		if p.Actor.UserID != uuid.Nil() && strings.Contains(string(raw), p.Actor.UserID.String()) {
			t.Errorf("the moderator's view names %s", p.Name)
		}
	}
	logs := e.audit.of(authz.MessagingMessageReportRead)
	if len(logs) != 1 || logs[0].ev.OrgID != nil || logs[0].ev.Reason != moderatorReason || logs[0].ev.Outcome != audit.Success ||
		logs[0].ev.Metadata["club_inquiry_id"] != id.String() || logs[0].ev.Metadata["messages"] != 2 {
		t.Fatalf("read audit %+v", logs)
	}
	if meta, _ := json.Marshal(logs[0].ev.Metadata); strings.Contains(string(meta), "uygunsuz") || strings.Contains(string(meta), inquirySubject) {
		t.Fatalf("the read's audit carries the text: %s", meta)
	}

	_, err = e.svc.ReportedInquiry(ctx, mod, res.ID, "kısa")
	problemtest.WantErr(t, err, problem.ErrValidation)
	_, err = e.svc.ReportedInquiry(ctx, mod, uuid.NewV7(), moderatorReason)
	problemtest.WantErr(t, err, messaging.ErrNotFound)
	for _, persona := range []string{"company_member", "club_admin", "support", "student"} {
		_, err := e.svc.ReportedInquiry(ctx, actor(t, persona), res.ID, moderatorReason)
		problemtest.WantErr(t, err, authz.ErrForbidden)
	}
	// The conversations' read does not open an inquiry's report, nor the other way round.
	_, err = e.svc.ReportedMessages(ctx, mod, res.ID, moderatorReason)
	problemtest.WantErr(t, err, messaging.ErrNotFound)
}

// TestInquiryReport_NobodyWithAStakeReadsIt (BE-183's rule): a member of
// either organization, the writer of the reported message (once gone from
// it) and the reporter are refused with a denied record, platform admins
// too; a resolved report is a platform admin's. The feed gets the same
// parties for its queue.
func TestInquiryReport_NobodyWithAStakeReadsIt(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx := t.Context()
	id := e.write(t, toHost(e.clubA)).Inquiry.ID
	res := e.report(t, "club_admin", e.to(), id, nil)
	mod, pad := actor(t, "moderator"), actor(t, "platform_admin")
	member := func(a authz.Actor, org uuid.UUID, k authz.OrgKind, r authz.MemberRole) authz.Actor {
		a.Memberships = append(slices.Clone(a.Memberships), authz.Membership{OrgID: org, OrgKind: k, Role: r})
		return a
	}
	as := func(a authz.Actor, user string) authz.Actor {
		a.UserID = authztest.ID(user)
		return a
	}
	for name, a := range map[string]authz.Actor{
		"a member of the company": member(mod, e.companyA, authz.OrgCompany, authz.MemberRecruiter),
		"a member of the club":    member(pad, e.clubA, authz.OrgClub, authz.MemberMember),
		"the writer":              as(pad, "company_member"),
		"the reporter":            as(mod, "club_admin"),
	} {
		if _, err := e.svc.ReportedInquiry(ctx, a, res.ID, moderatorReason); !errors.Is(err, authz.ErrForbidden) {
			t.Errorf("%s: %v", name, err)
		}
	}
	denied := 0
	for _, l := range e.audit.of(authz.MessagingMessageReportRead) {
		if l.ev.Outcome == audit.Denied && l.ev.OrgID == nil && *l.ev.ResourceID == res.ID {
			denied++
		}
	}
	if denied != 4 {
		t.Fatalf("%d denied records, want 4", denied)
	}
	parties, err := e.svc.PartiesOfMessageReports(ctx, []uuid.UUID{res.ID, uuid.NewV7()})
	if err != nil || len(parties) != 1 || parties[res.ID] != (feed.MessageReportParty{OrgID: e.companyA, HostOrgID: e.clubA,
		WriterUserID: authztest.ID("company_member")}) {
		t.Fatalf("parties %+v, %v", parties, err)
	}
	e.reports.setStatus(res.ID, feed.ReportDismissed)
	_, err = e.svc.ReportedInquiry(ctx, mod, res.ID, moderatorReason)
	problemtest.WantErr(t, err, authz.ErrForbidden)
	if _, err := e.svc.ReportedInquiry(ctx, pad, res.ID, moderatorReason); err != nil {
		t.Fatalf("a platform admin after the resolution: %v", err)
	}
}

// TestInquiryReport_TheReportedSideIsNeverTold: a report emits no event and
// no notice of messaging, changes nothing the other side reads and leaves no
// trace in its trail or its members' exports.
func TestInquiryReport_TheReportedSideIsNeverTold(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx := t.Context()
	id := e.write(t, toHost(e.clubA)).Inquiry.ID
	e.read(t, "club_admin", e.to(), id)
	seen := func() string {
		t.Helper()
		th := e.read(t, "company_member", e.from(), id)
		sec, err := e.mod.Privacy.Export(t.Context(), authztest.ID("company_member"))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal([]any{messaging.ToClubInquiryDTO(th.InquiryView), th.Messages, sec})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	before, events, notices := seen(), len(e.outbox.events), len(e.sender.all())
	res := e.report(t, "club_admin", e.to(), id, nil)
	if _, err := e.svc.ReportedInquiry(ctx, actor(t, "moderator"), res.ID, moderatorReason); err != nil {
		t.Fatal(err)
	}
	if after := seen(); after != before || strings.Contains(after, res.ID.String()) {
		t.Errorf("the company sees a difference:\n%s\n%s", before, after)
	}
	if len(e.outbox.events) != events || len(e.sender.all()) != notices {
		t.Error("the report was announced")
	}
	for _, l := range e.audit.events {
		if l.ev.OrgID != nil && *l.ev.OrgID == e.companyA && strings.Contains(l.ev.Action, "report") {
			t.Errorf("the company's trail has %s", l.ev.Action)
		}
	}
}

// TestInquiryReport_OutlivesTheInquiry: the copy stays when the writer's
// account is erased (counted as retained, the live message gone) and when
// the inquiry reaches its retention.
func TestInquiryReport_OutlivesTheInquiry(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	ctx := t.Context()
	id := e.write(t, toHost(e.clubA)).Inquiry.ID
	e.answer(t, id, messaging.DecisionAccepted)
	if err := e.say(t, "club_admin", e.to(), id, "Kulübün mesajı"); err != nil {
		t.Fatal(err)
	}
	res := e.report(t, "company_member", e.from(), id, nil)
	er, err := e.mod.Privacy.Erase(ctx, authztest.ID("club_admin"))
	if err != nil || er.Deleted != 1 || er.Anonymized != 1 || er.Retained != 2 || !strings.Contains(er.RetainedReason, "club_inquiry_report_messages") {
		t.Fatalf("erase %+v, %v", er, err)
	}
	e.clk.Advance(400 * 24 * time.Hour)
	p := privacy.RetentionPolicy{Code: messaging.PolicyClubInquiryClosed, Retention: 365 * 24 * time.Hour, LegalApproved: true}
	if r, err := e.mod.Sweeper.Sweep(ctx, p, e.clk.Now()); err != nil || r.Count != 1 {
		t.Fatalf("sweep %+v, %v", r, err)
	}
	v, err := e.svc.ReportedInquiry(ctx, actor(t, "moderator"), res.ID, moderatorReason)
	if err != nil || len(v.Messages) != 2 || v.Messages[1].Body != "Kulübün mesajı" {
		t.Fatalf("the copy %+v, %v", v, err)
	}
}
