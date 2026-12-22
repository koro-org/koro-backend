package feed_test

import (
	"encoding/json"
	"strings"
	"testing"
	"uuid"

	"koro/internal/authz"
	"koro/internal/feed"
	"koro/internal/orgs"
)

// queueRow is report id in a's queue: the DTO and its JSON.
func (e *env) queueRow(t *testing.T, a authz.Actor, id uuid.UUID) (feed.AdminReportDTO, string) {
	t.Helper()
	page, err := e.svc.ListReports(t.Context(), a, feed.ReportQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range page.Items {
		if v.Report.ID == id {
			d := feed.ToReportDTO(v)
			b, err := json.Marshal(d)
			if err != nil {
				t.Fatal(err)
			}
			return d, string(b)
		}
	}
	t.Fatalf("report %s is not in the queue", id)
	return feed.AdminReportDTO{}, ""
}

// titled is a text post with the title ("": none).
func titled(title string) feed.PostInput {
	in := textInput("Duyuru metni")
	in.Title = title
	return in
}

// TestReport_QueueNamesPostsAndOrgs (BE-300): the queue names the reported
// post by its title and the reported org by its name, the name
// adminGetReport shows, with one read of the orgs for the page and none
// without an org report. Neither the summary, the text nor the author is
// in the row, and a post without a title has no name.
func TestReport_QueueNamesPostsAndOrgs(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	mod := persona(t, "moderator")
	post := e.published(t, "club_admin", "club_a", titled("Bahar şenliği")).Post
	named := e.report(t, "student", post.ID)
	untitled := e.report(t, "student", e.published(t, "club_admin", "club_a", titled("")).Post.ID)

	reads := e.orgs.getMany
	d, raw := e.queueRow(t, mod, named.ID)
	if d.TargetName != "Bahar şenliği" || d.Target != nil {
		t.Fatalf("post row = %+v", d)
	}
	for _, leak := range []string{"Duyuru metni", post.AuthorUserID.String()} {
		if strings.Contains(raw, leak) {
			t.Fatalf("the row carries %q: %s", leak, raw)
		}
	}
	if d, raw := e.queueRow(t, mod, untitled.ID); d.TargetName != "" || strings.Contains(raw, "target_name") {
		t.Fatalf("untitled post row = %s", raw)
	}
	if n := e.orgs.getMany - reads; n != 0 {
		t.Fatalf("%d org reads without an org report", n)
	}

	club, company := e.orgReport(t, "student", orgID("club_b")), e.orgReport(t, "student", orgID("company_a"))
	reads = e.orgs.getMany
	page, err := e.svc.ListReports(ctx, mod, feed.ReportQuery{})
	if err != nil || len(page.Items) != 4 {
		t.Fatalf("queue = %+v, %v", page.Items, err)
	}
	if n := e.orgs.getMany - reads; n != 1 {
		t.Fatalf("%d org reads for one page, want 1", n)
	}
	for id, want := range map[uuid.UUID]string{club.ID: "Org club_b", company.ID: "Org company_a"} {
		if d, _ := e.queueRow(t, mod, id); d.TargetName != want || d.Target != nil {
			t.Fatalf("org row = %+v, want %q", d, want)
		}
	}
	for _, v := range page.Items {
		one, err := e.svc.GetReport(ctx, mod, v.Report.ID)
		if err != nil || one.TargetName != v.TargetName {
			t.Fatalf("adminGetReport names %q, the queue %q, %v", one.TargetName, v.TargetName, err)
		}
	}
}

// TestReport_QueueNameOfHiddenAndGoneTargets (BE-300): the name is the
// target's as it is now, whatever its status, like in adminGetReport; a post
// that is gone has none, and the title its report kept (BE-160) stays out of
// the queue.
func TestReport_QueueNameOfHiddenAndGoneTargets(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	mod := persona(t, "moderator")
	post := e.published(t, "club_admin", "club_a", titled("Bahar şenliği")).Post.ID
	r := e.report(t, "student", post)
	e.moderate(t, "moderator", post, feed.ModRemove, "spam")
	if d, _ := e.queueRow(t, mod, r.ID); d.TargetName != "Bahar şenliği" {
		t.Fatalf("removed post row = %+v", d)
	}
	or := e.orgReport(t, "student", orgID("company_a"))
	for _, st := range []orgs.Status{orgs.StatusSuspended, orgs.StatusClosed} {
		e.orgs.setStatus(orgID("company_a"), st)
		if d, _ := e.queueRow(t, mod, or.ID); d.TargetName != "Org company_a" {
			t.Fatalf("%s org row = %+v", st, d)
		}
	}

	gone, kept := uuid.NewV7(), "Silinen duyuru"
	at := t0
	if err := e.mem.PutReport(feed.Report{ID: gone, ReporterUserID: persona(t, "student").UserID, TargetType: feed.TargetPost,
		TargetID: uuid.NewV7(), Reason: feed.ReasonSpam, Status: feed.ReportOpen, CreatedAt: t0, UpdatedAt: t0,
		PostSnapshot: feed.PostSnapshot{SnapshotTitle: &kept, SnapshotAt: &at}}); err != nil {
		t.Fatal(err)
	}
	goneOrg := uuid.NewV7()
	if err := e.mem.PutReport(feed.Report{ID: goneOrg, ReporterUserID: persona(t, "student").UserID, TargetType: feed.TargetOrg,
		TargetID: uuid.NewV7(), Reason: feed.ReasonSpam, Status: feed.ReportOpen, CreatedAt: t0, UpdatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []uuid.UUID{gone, goneOrg} {
		if _, raw := e.queueRow(t, mod, id); strings.Contains(raw, "target_name") || strings.Contains(raw, kept) {
			t.Fatalf("row of a target that is gone = %s", raw)
		}
	}
}

// TestReport_QueueNeverNamesMessages (BE-300, Q-43): a report on a
// conversation or inquiry message names nothing in the queue nor in
// adminGetReport, neither an organization, a person nor the content: that is
// read with a justification only.
func TestReport_QueueNeverNamesMessages(t *testing.T) {
	t.Parallel()
	for _, target := range []feed.TargetType{feed.TargetMessage, feed.TargetInquiryMessage} {
		t.Run(string(target), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			ctx := t.Context()
			mod := persona(t, "moderator")
			r, err := e.svc.FileMessageReport(ctx, persona(t, "student"), feed.MessageReportInput{Target: target,
				MessageID: uuid.NewV7(), Reason: feed.ReasonHarassment})
			if err != nil {
				t.Fatal(err)
			}
			party := feed.MessageReportParty{OrgID: orgID("company_a"), StudentUserID: uuid.NewV7()}
			if target == feed.TargetInquiryMessage {
				party = feed.MessageReportParty{OrgID: orgID("company_a"), HostOrgID: orgID("club_a"), WriterUserID: uuid.NewV7()}
			}
			e.parties.set(r.ID, party)
			reads := e.orgs.getMany
			_, raw := e.queueRow(t, mod, r.ID)
			for _, leak := range []string{"target_name", "Org ", party.OrgID.String(), orgID("club_a").String(),
				party.StudentUserID.String(), party.WriterUserID.String()} {
				if leak != uuid.Nil().String() && strings.Contains(raw, leak) {
					t.Fatalf("the row carries %q: %s", leak, raw)
				}
			}
			if n := e.orgs.getMany - reads; n != 0 {
				t.Fatalf("%d org reads for a message report", n)
			}
			v, err := e.svc.GetReport(ctx, mod, r.ID)
			if err != nil || v.TargetName != "" || v.Target != nil {
				t.Fatalf("GetReport = %+v, %v", v, err)
			}
		})
	}
}
