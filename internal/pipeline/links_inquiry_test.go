package pipeline_test

import (
	"net/http"
	"slices"
	"testing"
	"uuid"

	"koro/internal/authz"
	"koro/internal/messaging"
	"koro/internal/orgs"
	"koro/internal/pipeline"
	"koro/internal/platform/domainevent"
)

// inquiry stores an inquiry of company_a about event (nil: to host itself).
func (e *env) inquiry(event *uuid.UUID, host uuid.UUID, by *uuid.UUID, st messaging.InquiryStatus) messaging.InquiryFacts {
	q := messaging.InquiryFacts{ID: uuid.NewV7(), OrgID: companyA, HostOrgID: host, EventID: event, SenderUserID: by, Status: st}
	e.inquiries.put(q)
	return q
}

func created(q messaging.InquiryFacts) domainevent.ClubInquiryCreated {
	return domainevent.ClubInquiryCreated{ClubInquiryID: q.ID, OrgID: q.OrgID, HostOrgID: q.HostOrgID}
}

// answered stores q's answer and returns its event.
func (e *env) answered(q messaging.InquiryFacts, st messaging.InquiryStatus) domainevent.ClubInquiryAnswered {
	q.Status = st
	e.inquiries.put(q)
	return domainevent.ClubInquiryAnswered{ClubInquiryID: q.ID, OrgID: q.OrgID, HostOrgID: q.HostOrgID, Outcome: string(st)}
}

// TestLinks_InquirySentOpensRecordAtContacted (BE-289, design §4.4): without
// a record the company's inquiry opens one at contacted, about its event
// or, without one, the host, created by the sender and assigned to them
// while they sit on the panel; the timeline names the inquiry.
func TestLinks_InquirySentOpensRecordAtContacted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	q := e.inquiry(&eventA, clubA, &recruiter.UserID, messaging.InquirySent)
	env := e.deliver(t, created(q))
	if err := e.run(t, env); err != nil {
		t.Fatal(err)
	}
	it, ok := e.record(t, companyA, &eventA, clubA)
	if !ok || it.Stage != pipeline.StageContacted || it.HostOrgID != clubA || it.CreatedBy == nil || *it.CreatedBy != recruiter.UserID ||
		it.AssigneeUserID == nil || *it.AssigneeUserID != recruiter.UserID || it.EventTitleSnapshot == nil {
		t.Fatalf("record %+v (%v)", it, ok)
	}
	tl := e.timeline(t, owner, companyA, it.ID)
	if got := systemKinds(tl); !slices.Equal(got, []string{"inquiry_sent", "assigned", "created"}) {
		t.Fatalf("timeline %v", got)
	}
	if ref := tl[0].RefID; ref == nil || *ref != q.ID {
		t.Fatalf("inquiry_sent ref %v, want the inquiry", ref)
	}
	rows := e.audit.Of(authz.PipelineItemCreate)
	if len(rows) != 1 || rows[0].SystemJob != pipeline.LinkInquirySentTaskName || rows[0].Metadata["club_inquiry_id"] != q.ID.String() {
		t.Fatalf("audit %+v", rows)
	}

	// To the club itself, by a sender erased meanwhile: nobody's record.
	e.deliver(t, created(e.inquiry(nil, clubB, nil, messaging.InquirySent)))
	club, ok := e.record(t, companyA, nil, clubB)
	if !ok || club.Stage != pipeline.StageContacted || club.CreatedBy != nil || club.AssigneeUserID != nil {
		t.Fatalf("club-level record %+v (%v)", club, ok)
	}

	app := newHTTP(t, e)
	res, body := call(t, app, "company_admin", http.MethodGet, itemsPath(companyA)+"/"+it.ID.String()+"/timeline", nil, nil)
	items, _ := body["items"].([]any)
	first, _ := items[0].(map[string]any)
	ref, _ := first["ref"].(map[string]any)
	if res.Code != http.StatusOK || first["kind"] != "inquiry_sent" || ref["kind"] != "inquiry" || ref["id"] != q.ID.String() {
		t.Fatalf("timeline over HTTP %d %v", res.Code, body)
	}
}

// TestLinks_InquiriesMoveStageOnlyForwards (design §4.4): a sent inquiry
// moves interested to contacted, an accepted one interested and contacted
// to negotiating, a declined one nothing; later stages stay; each event
// writes its line once.
func TestLinks_InquiriesMoveStageOnlyForwards(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ from, sent, accepted, declined pipeline.Stage }{
		{pipeline.StageInterested, pipeline.StageContacted, pipeline.StageNegotiating, pipeline.StageInterested},
		{pipeline.StageContacted, pipeline.StageContacted, pipeline.StageNegotiating, pipeline.StageContacted},
		{pipeline.StageNegotiating, pipeline.StageNegotiating, pipeline.StageNegotiating, pipeline.StageNegotiating},
		{pipeline.StageWon, pipeline.StageWon, pipeline.StageWon, pipeline.StageWon},
		{pipeline.StageLost, pipeline.StageLost, pipeline.StageLost, pipeline.StageLost},
	} {
		for name, step := range map[string]struct {
			st   messaging.InquiryStatus
			want pipeline.Stage
			line string
		}{
			"sent":     {messaging.InquirySent, tc.sent, "inquiry_sent"},
			"accepted": {messaging.InquiryAccepted, tc.accepted, "inquiry_answered"},
			"declined": {messaging.InquiryDeclined, tc.declined, "inquiry_answered"},
		} {
			t.Run(string(tc.from)+"/"+name, func(t *testing.T) {
				t.Parallel()
				e := newEnv(t)
				v := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: &eventA, Stage: tc.from})
				q := e.inquiry(&eventA, clubA, &admin.UserID, messaging.InquirySent)
				var p domainevent.Payload = created(q)
				if step.st != messaging.InquirySent {
					p = e.answered(q, step.st)
				}
				if err := e.run(t, e.deliver(t, p)); err != nil {
					t.Fatal(err)
				}
				it, _ := e.record(t, companyA, &eventA, clubA)
				if it.Stage != step.want || (it.ClosedAt != nil) != step.want.Closed() || *it.CreatedBy != recruiter.UserID {
					t.Fatalf("record %+v, want stage %s", it, step.want)
				}
				tl := e.timeline(t, owner, companyA, v.Item.ID)
				if ks := systemKinds(tl); count(ks, step.line) != 1 {
					t.Fatalf("timeline %v: want one %s", ks, step.line)
				}
				for _, en := range tl {
					if en.Kind == "inquiry_answered" && (en.ToValue == nil || *en.ToValue != string(step.st)) {
						t.Fatalf("answer line %+v", en)
					}
				}
			})
		}
	}
}

// TestLinks_InquiryEventsWithoutEffect: an answer opens no record; a stale
// answered event of an unanswered inquiry, an unknown inquiry, a closed
// company and the closed feature (messaging knows no inquiry then) change
// nothing.
func TestLinks_InquiryEventsWithoutEffect(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	q := e.inquiry(&eventA, clubA, &recruiter.UserID, messaging.InquirySent)
	e.deliver(t, e.answered(q, messaging.InquiryAccepted))
	if _, ok := e.record(t, companyA, &eventA, clubA); ok {
		t.Fatal("an answer opened a record")
	}
	v := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: &eventA})
	unchanged := func(why string) {
		t.Helper()
		it, _ := e.record(t, companyA, &eventA, clubA)
		if ks := systemKinds(e.timeline(t, owner, companyA, v.Item.ID)); it.Stage != pipeline.StageInterested || len(ks) != 0 {
			t.Fatalf("%s: stage %s, timeline %v", why, it.Stage, ks)
		}
	}
	e.deliver(t, e.answered(q, messaging.InquiryWithdrawn))
	unchanged("a withdrawn inquiry")
	e.deliver(t, domainevent.ClubInquiryCreated{ClubInquiryID: uuid.NewV7(), OrgID: companyA, HostOrgID: clubA})
	unchanged("an unknown inquiry")
	e.inquiries.closed = true
	e.deliver(t, created(q))
	e.deliver(t, e.answered(q, messaging.InquiryAccepted))
	unchanged("a closed feature")
	e.inquiries.closed = false
	e.orgs.set(companyA, orgs.KindCompany, orgs.StatusClosed)
	e.deliver(t, created(q))
	e.orgs.set(companyA, orgs.KindCompany, orgs.StatusActive)
	unchanged("a closed company")
}
