package pipeline_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/orgs"
	"koro/internal/pipeline"
	"koro/internal/platform/civil"
	"koro/internal/platform/problem"
	"koro/internal/platform/problem/problemtest"
)

// TestPipeline_CreateTakesTheCounterpartFromTheEvent (06 H-38, kP1): a record
// of an event takes the event's organiser as its counterpart and keeps the
// title and start; the caller is the default assignee; the history starts
// with created and assigned; the audit record holds codes only. A second
// record of the event is 409; a club-level record of the same club is
// another record.
func TestPipeline_CreateTakesTheCounterpartFromTheEvent(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	v := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: ptr(eventA), NextStep: ptr("  Kulübe   yaz "),
		NextStepOn: ptr(civil.Date{Year: 2026, Month: time.December, Day: 28})})
	it := v.Item
	if it.HostOrgID != clubA || it.HostOrgKind != pipeline.HostClub || it.OrgID != companyA || it.Stage != pipeline.StageInterested {
		t.Fatalf("item = %+v", it)
	}
	if it.EventTitleSnapshot == nil || *it.EventTitleSnapshot != "Kariyer Günü" || it.EventStartsAtSnapshot == nil {
		t.Fatalf("snapshot = %v %v", it.EventTitleSnapshot, it.EventStartsAtSnapshot)
	}
	if it.AssigneeUserID == nil || *it.AssigneeUserID != recruiter.UserID || it.CreatedBy == nil || *it.CreatedBy != recruiter.UserID {
		t.Fatalf("assignee %v created_by %v", it.AssigneeUserID, it.CreatedBy)
	}
	if it.NextStep == nil || *it.NextStep != "Kulübe yaz" {
		t.Fatalf("next step %v (normalised)", it.NextStep)
	}
	if v.Event == nil || !v.Event.Live || v.Event.City != "İstanbul" || v.Event.CoverURL == "" || v.Host.Claimed == nil || !*v.Host.Claimed ||
		v.Host.University == nil || v.Host.LogoURL == "" || v.Assignee == nil || v.Assignee.DisplayName != "Ayşe K." || v.ETag == "" {
		t.Fatalf("view = %+v event %+v host %+v", v, v.Event, v.Host)
	}
	if got := kinds(e.timeline(t, recruiter, companyA, it.ID)); !slices.Equal(sorted(got), []string{"assigned", "created", "next_step_set"}) {
		t.Fatalf("history = %v", got)
	}
	rows := e.audit.Of(authz.PipelineItemCreate)
	if len(rows) != 1 || rows[0].OrgID == nil || *rows[0].OrgID != companyA || rows[0].ActorUserID == nil {
		t.Fatalf("audit = %+v", rows)
	}
	if s := fmt.Sprint(rows[0].Metadata); strings.Contains(s, "Kulübe") {
		t.Fatalf("audit holds the next step's text: %s", s)
	}

	_, err := e.svc.CreateItem(ctx, admin, companyA, pipeline.CreateInput{EventID: ptr(eventA)})
	problemtest.WantProblem(t, err, http.StatusConflict, "pipeline.item_exists")
	club := e.follow(t, admin, companyA, pipeline.CreateInput{HostOrgID: ptr(clubA), AssigneeNone: true})
	if club.Item.EventID != nil || club.Item.AssigneeUserID != nil || club.Event != nil {
		t.Fatalf("club-level record = %+v", club.Item)
	}
	_, err = e.svc.CreateItem(ctx, recruiter, companyA, pipeline.CreateInput{HostOrgID: ptr(clubA)})
	problemtest.WantProblem(t, err, http.StatusConflict, "pipeline.item_exists")
	// Another company follows the same event on its own.
	e.follow(t, otherCo, companyB, pipeline.CreateInput{EventID: ptr(eventA)})
	// A university's event: the university is the counterpart.
	uni := e.follow(t, owner, companyA, pipeline.CreateInput{EventID: ptr(eventUni), Stage: pipeline.StageLost,
		LostReason: ptr(pipeline.LostBudget), Note: ptr("Bütçe yok")})
	if uni.Item.HostOrgKind != pipeline.HostUniversity || uni.Item.ClosedAt == nil || uni.Item.LostReason == nil {
		t.Fatalf("university record = %+v", uni.Item)
	}
	if got := kinds(e.timeline(t, owner, companyA, uni.Item.ID)); !slices.Contains(got, "note") || slices.Contains(got, "note_added") {
		t.Fatalf("timeline with the first note = %v (note_added stays out)", got)
	}
}

func sorted(s []string) []string {
	out := slices.Clone(s)
	slices.Sort(out)
	return out
}

// TestPipeline_CreateRefusesWhatCannotBeFollowed (kP1): an event the caller
// cannot read is 404; a cancelled or non-public one, or one whose organiser
// is no club or university, is 422 event_not_trackable; a counterpart that
// is not an active club or university is 422 host_not_trackable; the body
// rules are 422.
func TestPipeline_CreateRefusesWhatCannotBeFollowed(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	for _, tc := range []struct {
		name   string
		in     pipeline.CreateInput
		status int
		code   string
	}{
		{"draft", pipeline.CreateInput{EventID: ptr(eventDraft)}, 404, "not_found"},
		{"members only", pipeline.CreateInput{EventID: ptr(eventMembers)}, 404, "not_found"},
		{"unknown event", pipeline.CreateInput{EventID: ptr(uuid.NewV7())}, 404, "not_found"},
		{"cancelled", pipeline.CreateInput{EventID: ptr(eventCancel)}, 422, "pipeline.event_not_trackable"},
		{"company's event", pipeline.CreateInput{EventID: ptr(eventCompany)}, 422, "pipeline.event_not_trackable"},
		{"company host", pipeline.CreateInput{HostOrgID: ptr(companyB)}, 422, "pipeline.host_not_trackable"},
		{"platform host", pipeline.CreateInput{HostOrgID: ptr(platformID)}, 422, "pipeline.host_not_trackable"},
		{"suspended club", pipeline.CreateInput{HostOrgID: ptr(clubSusp)}, 422, "pipeline.host_not_trackable"},
		{"unknown host", pipeline.CreateInput{HostOrgID: ptr(uuid.NewV7())}, 422, "pipeline.host_not_trackable"},
		{"no target", pipeline.CreateInput{}, 422, "validation_failed"},
		{"two targets", pipeline.CreateInput{EventID: ptr(eventA), HostOrgID: ptr(clubA)}, 422, "validation_failed"},
		{"bad stage", pipeline.CreateInput{EventID: ptr(eventA), Stage: "maybe"}, 422, "validation_failed"},
		{"reason without lost", pipeline.CreateInput{EventID: ptr(eventA), LostReason: ptr(pipeline.LostTiming)}, 422, "pipeline.lost_reason_stage"},
		{"assignee outside", pipeline.CreateInput{EventID: ptr(eventA), AssigneeID: ptr(otherCo.UserID)}, 422, "pipeline.assignee_not_member"},
		{"empty next step", pipeline.CreateInput{EventID: ptr(eventA), NextStep: ptr("   ")}, 422, "validation_failed"},
		{"long next step", pipeline.CreateInput{EventID: ptr(eventA), NextStep: ptr(strings.Repeat("a", 201))}, 422, "validation_failed"},
		{"long note", pipeline.CreateInput{EventID: ptr(eventA), Note: ptr(strings.Repeat("ş", 2001))}, 422, "validation_failed"},
	} {
		_, err := e.svc.CreateItem(ctx, recruiter, companyA, tc.in)
		if s, c := problemtest.StatusCode(err); s != tc.status || c != tc.code {
			t.Errorf("%s: %v (%d %s), want %d %s", tc.name, err, s, c, tc.status, tc.code)
		}
	}
	// A completed event and another member as assignee are fine.
	v := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: ptr(eventPast), AssigneeID: ptr(admin.UserID)})
	if *v.Item.AssigneeUserID != admin.UserID {
		t.Fatalf("assignee = %v", v.Item.AssigneeUserID)
	}
	if n := len(e.audit.Of(authz.PipelineItemCreate)); n != 1 {
		t.Fatalf("%d create audit rows, want 1 (refusals write nothing)", n)
	}
}

// TestPipeline_CompanyStatus (03 §2.3, kP1): a suspended company reads its
// records and writes none (403 orgs.org_suspended); one pending review may
// prepare its records; a closed one is not found for a write.
func TestPipeline_CompanyStatus(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	v := e.follow(t, admin, companyA, pipeline.CreateInput{EventID: ptr(eventA)})

	e.orgs.set(companyA, orgs.KindCompany, orgs.StatusSuspended)
	if _, err := e.svc.GetItem(ctx, admin, companyA, v.Item.ID); err != nil {
		t.Fatalf("suspended read: %v", err)
	}
	if _, err := e.svc.ListItems(ctx, admin, companyA, pipeline.ListQuery{}); err != nil {
		t.Fatalf("suspended list: %v", err)
	}
	_, err := e.svc.CreateItem(ctx, admin, companyA, pipeline.CreateInput{EventID: ptr(eventB)})
	problemtest.WantErr(t, err, orgs.ErrOrgSuspended)
	_, err = e.svc.UpdateItem(ctx, admin, companyA, v.Item.ID, v.ETag, pipeline.Patch{Stage: ptr(pipeline.StageContacted)})
	problemtest.WantErr(t, err, orgs.ErrOrgSuspended)
	_, err = e.svc.AddNote(ctx, admin, companyA, v.Item.ID, pipeline.NoteInput{Kind: pipeline.NoteNote, Body: "x"})
	problemtest.WantErr(t, err, orgs.ErrOrgSuspended)
	problemtest.WantErr(t, e.svc.DeleteItem(ctx, admin, companyA, v.Item.ID), orgs.ErrOrgSuspended)

	e.orgs.set(companyA, orgs.KindCompany, orgs.StatusPendingReview)
	e.follow(t, admin, companyA, pipeline.CreateInput{EventID: ptr(eventB)})

	e.orgs.set(companyA, orgs.KindCompany, orgs.StatusClosed)
	_, err = e.svc.CreateItem(ctx, admin, companyA, pipeline.CreateInput{EventID: ptr(eventUni)})
	problemtest.WantErr(t, err, problem.ErrNotFound)
}

// TestPipeline_UpdateIfMatchStagesAndHistory (04 §1.13): If-Match is
// required and must be current; won and lost close the record, an open
// stage reopens it; a lost reason needs lost and goes when lost is left;
// an empty string clears; a patch that changes nothing writes nothing; the
// history holds codes and days, never the next step's text.
func TestPipeline_UpdateIfMatchStagesAndHistory(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	v := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: ptr(eventA)})
	id := v.Item.ID

	_, err := e.svc.UpdateItem(ctx, recruiter, companyA, id, "", pipeline.Patch{Stage: ptr(pipeline.StageContacted)})
	problemtest.WantErr(t, err, problem.ErrPreconditionRequired)
	_, err = e.svc.UpdateItem(ctx, recruiter, companyA, id, `"stale"`, pipeline.Patch{Stage: ptr(pipeline.StageContacted)})
	problemtest.WantErr(t, err, problem.ErrPreconditionFailed)
	_, err = e.svc.UpdateItem(ctx, recruiter, companyA, id, v.ETag, pipeline.Patch{})
	problemtest.WantProblem(t, err, 422, "pipeline.empty_patch")
	_, err = e.svc.UpdateItem(ctx, recruiter, companyA, id, v.ETag, pipeline.Patch{LostReason: ptr(pipeline.LostBudget)})
	problemtest.WantProblem(t, err, 422, "pipeline.lost_reason_stage")
	_, err = e.svc.UpdateItem(ctx, recruiter, companyA, id, v.ETag, pipeline.Patch{AssigneeID: ptr(otherCo.UserID)})
	problemtest.WantProblem(t, err, 422, "pipeline.assignee_not_member")

	e.clk.Advance(time.Minute)
	won, err := e.svc.UpdateItem(ctx, recruiter, companyA, id, v.ETag, pipeline.Patch{Stage: ptr(pipeline.StageWon),
		NextStep: ptr("Sözleşme gizli metni"), NextStepOn: ptr(civil.Date{Year: 2027, Month: time.January, Day: 5})})
	if err != nil {
		t.Fatal(err)
	}
	if won.Item.ClosedAt == nil || won.ETag == v.ETag || won.Item.LastActivityAt.Equal(v.Item.LastActivityAt) {
		t.Fatalf("won = %+v etag %s", won.Item, won.ETag)
	}
	e.clk.Advance(time.Minute)
	lost, err := e.svc.UpdateItem(ctx, admin, companyA, id, won.ETag, pipeline.Patch{Stage: ptr(pipeline.StageLost),
		LostReason: ptr(pipeline.LostNoResponse), ClearNextStep: true, ClearNextOn: true, ClearAssignee: true})
	if err != nil {
		t.Fatal(err)
	}
	if lost.Item.LostReason == nil || *lost.Item.LostReason != pipeline.LostNoResponse || lost.Item.NextStep != nil ||
		lost.Item.NextStepOn != nil || lost.Item.AssigneeUserID != nil || lost.Item.ClosedAt == nil {
		t.Fatalf("lost = %+v", lost.Item)
	}
	same, err := e.svc.UpdateItem(ctx, admin, companyA, id, lost.ETag, pipeline.Patch{Stage: ptr(pipeline.StageLost)})
	if err != nil || same.ETag != lost.ETag {
		t.Fatalf("no-change patch: %v, etag %s → %s", err, lost.ETag, same.ETag)
	}
	e.clk.Advance(time.Minute)
	reopened, err := e.svc.UpdateItem(ctx, admin, companyA, id, lost.ETag, pipeline.Patch{Stage: ptr(pipeline.StageNegotiating),
		AssigneeID: ptr(recruiter.UserID)})
	if err != nil {
		t.Fatal(err)
	}
	if reopened.Item.ClosedAt != nil || reopened.Item.LostReason != nil || *reopened.Item.AssigneeUserID != recruiter.UserID {
		t.Fatalf("reopened = %+v", reopened.Item)
	}
	got := kinds(e.timeline(t, admin, companyA, id))
	want := []string{"reopened", "assigned", "stage_changed", "unassigned", "next_step_set", "stage_changed", "next_step_set"}
	for _, k := range want {
		if !slices.Contains(got, k) {
			t.Fatalf("history %v lacks %s", got, k)
		}
	}
	for _, en := range e.timeline(t, admin, companyA, id) {
		for _, val := range []*string{en.FromValue, en.ToValue} {
			if val != nil && strings.Contains(*val, "gizli") {
				t.Fatalf("history holds the next step's text: %+v", en)
			}
		}
	}
	for _, row := range e.audit.Of(authz.PipelineItemUpdate) {
		if s := fmt.Sprint(row.Metadata); strings.Contains(s, "gizli") {
			t.Fatalf("audit holds the next step's text: %s", s)
		}
	}
	if n := len(e.audit.Of(authz.PipelineItemUpdate)); n != 3 {
		t.Fatalf("%d update audit rows, want 3 (the no-change patch writes nothing)", n)
	}
}

// TestPipeline_NoteKeepsTheETag: a note moves last_activity_at, never the
// ETag (an open edit stays valid); its day is not in the future; the
// timeline lists it with its author and whether the caller may delete it;
// the audit record holds its kind, never its text.
func TestPipeline_NoteKeepsTheETag(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	v := e.follow(t, admin, companyA, pipeline.CreateInput{EventID: ptr(eventA)})
	e.clk.Advance(time.Hour)
	n, err := e.svc.AddNote(ctx, recruiter, companyA, v.Item.ID, pipeline.NoteInput{Kind: pipeline.NoteCall,
		Body: "  Başkanla görüştük.\nMart için bütçe istiyorlar.  ", OccurredOn: ptr(civil.Today(t0))})
	if err != nil {
		t.Fatal(err)
	}
	if n.Body != "Başkanla görüştük.\nMart için bütçe istiyorlar." || n.Kind != "call" || !n.CanDelete || n.Actor == nil {
		t.Fatalf("note = %+v", n)
	}
	got, err := e.svc.GetItem(ctx, admin, companyA, v.Item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ETag != v.ETag || !got.Item.LastActivityAt.After(v.Item.LastActivityAt) {
		t.Fatalf("after a note: etag %s → %s, last activity %v → %v", v.ETag, got.ETag, v.Item.LastActivityAt, got.Item.LastActivityAt)
	}
	if _, err := e.svc.UpdateItem(ctx, admin, companyA, v.Item.ID, v.ETag, pipeline.Patch{Stage: ptr(pipeline.StageContacted)}); err != nil {
		t.Fatalf("the ETag read before the note: %v", err)
	}
	_, err = e.svc.AddNote(ctx, recruiter, companyA, v.Item.ID, pipeline.NoteInput{Kind: pipeline.NoteMeeting, Body: "x",
		OccurredOn: ptr(civil.Today(t0).AddDays(1))})
	problemtest.WantProblem(t, err, 422, "validation_failed")
	_, err = e.svc.AddNote(ctx, recruiter, companyA, v.Item.ID, pipeline.NoteInput{Kind: "sms", Body: "x"})
	problemtest.WantProblem(t, err, 422, "validation_failed")
	_, err = e.svc.AddNote(ctx, recruiter, companyA, v.Item.ID, pipeline.NoteInput{Kind: pipeline.NoteNote, Body: " \n "})
	problemtest.WantProblem(t, err, 422, "validation_failed")
	_, err = e.svc.AddNote(ctx, recruiter, companyA, v.Item.ID, pipeline.NoteInput{Kind: pipeline.NoteNote, Body: "a\u202eb"})
	problemtest.WantProblem(t, err, 422, "validation_failed")

	for _, en := range e.timeline(t, admin, companyA, v.Item.ID) {
		if en.Type == pipeline.EntryNote && (!en.CanDelete || en.Actor == nil) {
			t.Fatalf("admin's view of the note: %+v", en)
		}
	}
	for _, row := range e.audit.Of(authz.PipelineNoteCreate) {
		if s := fmt.Sprint(row.Metadata); strings.Contains(s, "bütçe") || row.Metadata["kind"] != "call" {
			t.Fatalf("note audit = %s", s)
		}
	}
}

// TestPipeline_RecruiterDeletesItsOwnOnly (03 §5.26 O cells): a recruiter
// deletes the records it opened and the notes it wrote; an admin any; a
// deleted note leaves a note_deleted line; a deleted record takes its notes
// and history.
func TestPipeline_RecruiterDeletesItsOwnOnly(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	adminItem := e.follow(t, admin, companyA, pipeline.CreateInput{EventID: ptr(eventA)})
	ownItem := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: ptr(eventB)})
	adminNote, err := e.svc.AddNote(ctx, admin, companyA, adminItem.Item.ID, pipeline.NoteInput{Kind: pipeline.NoteNote, Body: "a"})
	if err != nil {
		t.Fatal(err)
	}
	ownNote, err := e.svc.AddNote(ctx, recruiter, companyA, adminItem.Item.ID, pipeline.NoteInput{Kind: pipeline.NoteEmail, Body: "b"})
	if err != nil {
		t.Fatal(err)
	}
	for _, en := range e.timeline(t, recruiter, companyA, adminItem.Item.ID) {
		if en.Type == pipeline.EntryNote && en.CanDelete != (en.ID == ownNote.ID) {
			t.Fatalf("recruiter's can_delete on %s = %v", en.ID, en.CanDelete)
		}
	}
	problemtest.WantErr(t, e.svc.DeleteNote(ctx, recruiter, companyA, adminItem.Item.ID, adminNote.ID), problem.ErrForbidden)
	if err := e.svc.DeleteNote(ctx, recruiter, companyA, adminItem.Item.ID, ownNote.ID); err != nil {
		t.Fatal(err)
	}
	problemtest.WantErr(t, e.svc.DeleteNote(ctx, recruiter, companyA, adminItem.Item.ID, ownNote.ID), problem.ErrNotFound)
	problemtest.WantErr(t, e.svc.DeleteNote(ctx, admin, companyA, ownItem.Item.ID, adminNote.ID), problem.ErrNotFound)
	got := kinds(e.timeline(t, admin, companyA, adminItem.Item.ID))
	if !slices.Contains(got, "note_deleted") || len(e.audit.Of(authz.PipelineNoteDelete)) != 1 {
		t.Fatalf("after deleting a note: %v", got)
	}

	problemtest.WantErr(t, e.svc.DeleteItem(ctx, recruiter, companyA, adminItem.Item.ID), problem.ErrForbidden)
	if err := e.svc.DeleteItem(ctx, recruiter, companyA, ownItem.Item.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteItem(ctx, admin, companyA, adminItem.Item.ID); err != nil {
		t.Fatal(err)
	}
	_, err = e.svc.GetItem(ctx, admin, companyA, adminItem.Item.ID)
	problemtest.WantErr(t, err, problem.ErrNotFound)
	if _, err := e.store.GetNote(ctx, companyA, adminItem.Item.ID, adminNote.ID); err == nil {
		t.Fatal("the record's note outlived it")
	}
	if n := len(e.audit.Of(authz.PipelineItemDelete)); n != 2 {
		t.Fatalf("%d delete audit rows", n)
	}
}

// TestPipeline_OnlyTheCompanySees (03 §5.26, §7.6, IDOR): another company's
// admin, the counterpart club's admin and everyone outside get 404; the
// platform admin sees the surface and gets 403; a record ID of another
// company on one's own path is 404.
func TestPipeline_OnlyTheCompanySees(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	a := e.follow(t, admin, companyA, pipeline.CreateInput{EventID: ptr(eventA)})
	b := e.follow(t, otherCo, companyB, pipeline.CreateInput{EventID: ptr(eventB)})
	for _, tc := range []struct {
		who  authz.Actor
		org  uuid.UUID
		id   uuid.UUID
		want error
	}{
		{otherCo, companyA, a.Item.ID, problem.ErrNotFound},
		{clubAdmin, companyA, a.Item.ID, problem.ErrNotFound},
		{actor("student"), companyA, a.Item.ID, problem.ErrNotFound},
		{padmin, companyA, a.Item.ID, problem.ErrForbidden},
		{actor("support"), companyA, a.Item.ID, problem.ErrForbidden},
		{actor("dpo"), companyA, a.Item.ID, problem.ErrForbidden},
		{admin, companyA, b.Item.ID, problem.ErrNotFound},
		{clubAdmin, clubA, a.Item.ID, problem.ErrForbidden}, // the club's own path: a member without a company role
	} {
		_, err := e.svc.GetItem(ctx, tc.who, tc.org, tc.id)
		problemtest.WantErr(t, err, tc.want)
		_, err = e.svc.ListItems(ctx, tc.who, tc.org, pipeline.ListQuery{})
		if tc.org == companyA && tc.who.UserID == admin.UserID {
			continue
		}
		problemtest.WantErr(t, err, tc.want)
	}
	p, err := e.svc.ListItems(ctx, admin, companyA, pipeline.ListQuery{})
	if err != nil || len(p.Items) != 1 || p.Items[0].Item.ID != a.Item.ID {
		t.Fatalf("company_a's list = %+v, %v", p.Items, err)
	}
}

// TestPipeline_ListFiltersSortsAndCounts: stage, assignee (me / none),
// counterpart, event and due filters; the three sorts page without loss or
// repetition; counts_by_stage ignores the stage filter.
func TestPipeline_ListFiltersSortsAndCounts(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	today := civil.Today(t0)
	mk := func(a authz.Actor, in pipeline.CreateInput) pipeline.Item {
		e.clk.Advance(time.Minute)
		return e.follow(t, a, companyA, in).Item
	}
	overdue := mk(recruiter, pipeline.CreateInput{EventID: ptr(eventA), NextStepOn: ptr(today.AddDays(-2))})
	dueToday := mk(admin, pipeline.CreateInput{EventID: ptr(eventB), NextStepOn: ptr(today), Stage: pipeline.StageContacted})
	nextWeek := mk(recruiter, pipeline.CreateInput{EventID: ptr(eventUni), NextStepOn: ptr(today.AddDays(5)), AssigneeNone: true})
	won := mk(admin, pipeline.CreateInput{EventID: ptr(eventPast), Stage: pipeline.StageWon, NextStepOn: ptr(today.AddDays(-9))})
	club := mk(admin, pipeline.CreateInput{HostOrgID: ptr(clubB), AssigneeNone: true})

	ids := func(q pipeline.ListQuery, a authz.Actor) []uuid.UUID {
		t.Helper()
		p, err := e.svc.ListItems(ctx, a, companyA, q)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]uuid.UUID, len(p.Items))
		for i, v := range p.Items {
			out[i] = v.Item.ID
		}
		return out
	}
	for _, tc := range []struct {
		name string
		q    pipeline.ListQuery
		as   authz.Actor
		want []uuid.UUID
	}{
		{"all, newest activity first", pipeline.ListQuery{}, admin, []uuid.UUID{club.ID, won.ID, nextWeek.ID, dueToday.ID, overdue.ID}},
		{"stage", pipeline.ListQuery{Stages: []pipeline.Stage{pipeline.StageContacted, pipeline.StageWon}}, admin, []uuid.UUID{won.ID, dueToday.ID}},
		{"mine", pipeline.ListQuery{AssigneeMe: true}, recruiter, []uuid.UUID{overdue.ID}},
		{"nobody's", pipeline.ListQuery{AssigneeNone: true}, admin, []uuid.UUID{club.ID, nextWeek.ID}},
		{"counterpart", pipeline.ListQuery{HostOrgID: ptr(clubB)}, admin, []uuid.UUID{club.ID, won.ID, dueToday.ID}},
		{"event", pipeline.ListQuery{EventID: ptr(eventUni)}, admin, []uuid.UUID{nextWeek.ID}},
		{"overdue", pipeline.ListQuery{Due: pipeline.DueOverdue}, admin, []uuid.UUID{overdue.ID}},
		{"today", pipeline.ListQuery{Due: pipeline.DueToday}, admin, []uuid.UUID{dueToday.ID, overdue.ID}},
		{"week", pipeline.ListQuery{Due: pipeline.DueWeek}, admin, []uuid.UUID{nextWeek.ID, dueToday.ID, overdue.ID}},
		{"next step first", pipeline.ListQuery{Sort: pipeline.SortNextStepOn}, admin, []uuid.UUID{won.ID, overdue.ID, dueToday.ID, nextWeek.ID, club.ID}},
	} {
		if got := ids(tc.q, tc.as); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
	_, err := e.svc.ListItems(ctx, admin, companyA, pipeline.ListQuery{AssigneeMe: true, AssigneeNone: true})
	problemtest.WantProblem(t, err, 422, "validation_failed")
	_, err = e.svc.ListItems(ctx, admin, companyA, pipeline.ListQuery{Due: "soon"})
	problemtest.WantProblem(t, err, 422, "validation_failed")

	for _, sort := range []pipeline.Sort{pipeline.SortLastActivity, pipeline.SortNextStepOn, pipeline.SortEventStartsAt} {
		var seen []uuid.UUID
		var after *pipeline.ItemKey
		for range 10 {
			p, err := e.svc.ListItems(ctx, admin, companyA, pipeline.ListQuery{Sort: sort, Limit: 2, After: after})
			if err != nil {
				t.Fatal(err)
			}
			for _, v := range p.Items {
				seen = append(seen, v.Item.ID)
			}
			if p.Next == nil {
				break
			}
			after = p.Next
		}
		if len(seen) != 5 || len(slices.Compact(sortedIDs(seen))) != 5 {
			t.Errorf("sort %s paged %v", sort, seen)
		}
	}
	p, err := e.svc.ListItems(ctx, admin, companyA, pipeline.ListQuery{Stages: []pipeline.Stage{pipeline.StageWon}, Counts: true,
		AssigneeNone: false})
	if err != nil {
		t.Fatal(err)
	}
	if p.Counts[pipeline.StageInterested] != 3 || p.Counts[pipeline.StageContacted] != 1 || p.Counts[pipeline.StageWon] != 1 || len(p.Items) != 1 {
		t.Fatalf("counts = %v items %d", p.Counts, len(p.Items))
	}
	if p.Items[0].Overdue || !mustList(t, e, pipeline.ListQuery{Due: pipeline.DueOverdue})[0].Overdue {
		t.Fatal("overdue flags")
	}
}

func sortedIDs(ids []uuid.UUID) []uuid.UUID {
	out := slices.Clone(ids)
	slices.SortFunc(out, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	return out
}

func mustList(t *testing.T, e *env, q pipeline.ListQuery) []pipeline.ItemView {
	t.Helper()
	p, err := e.svc.ListItems(t.Context(), admin, companyA, q)
	if err != nil {
		t.Fatal(err)
	}
	return p.Items
}

// TestPipeline_EventCardLiveOrSnapshot: a list shows the event as it is now
// while it is public; an event that left public view shows the snapshot
// taken when the record was opened; an event gone shows the snapshot,
// deleted.
func TestPipeline_EventCardLiveOrSnapshot(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	v := e.follow(t, admin, companyA, pipeline.CreateInput{EventID: ptr(eventA)})
	ev, _ := e.events.get(eventA)
	ev.Title = "Kariyer Günü 2027"
	e.events.put(ev)
	card := mustList(t, e, pipeline.ListQuery{})[0].Event
	if !card.Live || card.Title != "Kariyer Günü 2027" || card.Slug == "" {
		t.Fatalf("live card = %+v", card)
	}
	ev.Visibility = "members"
	e.events.put(ev)
	card = mustList(t, e, pipeline.ListQuery{})[0].Event
	if card.Live || card.Title != "Kariyer Günü" || card.Slug != "" || card.Deleted {
		t.Fatalf("snapshot card = %+v", card)
	}
	got, err := e.svc.GetItem(ctx, admin, companyA, v.Item.ID)
	if err != nil || got.Event.Live || got.Event.Title != "Kariyer Günü" {
		t.Fatalf("detail of a hidden event = %+v, %v", got.Event, err)
	}
}

// TestPipeline_IdempotentCreate (06 H-5): the same Idempotency-Key opens one
// record; the replay answers it.
func TestPipeline_IdempotentCreate(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	app := newHTTP(t, e)
	hdr := map[string]string{"Idempotency-Key": "takibe-al-1"}
	body := map[string]any{"event_id": eventA.String()}
	r1, b1 := call(t, app, "company_member", http.MethodPost, itemsPath(companyA), body, hdr)
	r2, b2 := call(t, app, "company_member", http.MethodPost, itemsPath(companyA), body, hdr)
	if r1.Code != http.StatusCreated || r2.Code != http.StatusCreated || b1["item_id"] != b2["item_id"] {
		t.Fatalf("create twice = %d %v / %d %v", r1.Code, b1, r2.Code, b2)
	}
	if n := len(e.audit.Of(authz.PipelineItemCreate)); n != 1 {
		t.Fatalf("%d create audit rows", n)
	}
}
