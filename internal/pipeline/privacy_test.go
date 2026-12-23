package pipeline_test

import (
	"maps"
	"slices"
	"testing"
	"time"

	"koro/internal/pipeline"
	"koro/internal/platform/civil"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/privacy"
)

// TestPrivacy_ExportAndErase (design §4.6, K10): the export holds the
// member's notes with their text, the records they opened or hold and their
// own history rows; the erasure deletes the notes they wrote (each leaves a
// note_deleted line by Koro), clears them from every record and history
// row, keeps the company's records and is idempotent.
func TestPrivacy_ExportAndErase(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	mine := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: ptr(eventA), NextStep: ptr("Teklif gönder")})
	theirs := e.follow(t, admin, companyA, pipeline.CreateInput{EventID: ptr(eventB), AssigneeID: ptr(recruiter.UserID)})
	if _, err := e.svc.AddNote(ctx, recruiter, companyA, theirs.Item.ID, pipeline.NoteInput{Kind: pipeline.NoteMeeting, Body: "Kulüple toplantı"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AddNote(ctx, admin, companyA, theirs.Item.ID, pipeline.NoteInput{Kind: pipeline.NoteNote, Body: "Yöneticinin notu"}); err != nil {
		t.Fatal(err)
	}

	if e.mod.Privacy.Name() != "pipeline" {
		t.Fatalf("provider name %q", e.mod.Privacy.Name())
	}
	sec, err := e.mod.Privacy.Export(ctx, recruiter.UserID)
	if err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	for _, it := range sec.Items {
		count[it["record"].(string)]++
		if it["record"] == "pipeline_note" && it["body"] != "Kulüple toplantı" {
			t.Fatalf("exported note = %v", it)
		}
		if it["record"] == "pipeline_item" && it["id"] == mine.Item.ID.String() && (it["created_by_you"] != true || it["stage"] != "interested") {
			t.Fatalf("exported record = %v", it)
		}
	}
	if sec.Module != "pipeline" || count["pipeline_item"] != 2 || count["pipeline_note"] != 1 || count["pipeline_activity"] < 3 {
		t.Fatalf("export = %v", count)
	}

	res, err := e.mod.Privacy.Erase(ctx, recruiter.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Module != "pipeline" || res.Deleted != 1 || res.Retained != 2 || res.Anonymized == 0 || res.RetainedReason == "" {
		t.Fatalf("erase = %+v", res)
	}
	if notes, _ := e.store.NotesBy(ctx, recruiter.UserID); len(notes) != 0 {
		t.Fatalf("notes left: %v", notes)
	}
	if items, _ := e.store.ItemsOf(ctx, recruiter.UserID); len(items) != 0 {
		t.Fatalf("records still name the member: %v", items)
	}
	if acts, _ := e.store.ActivitiesBy(ctx, recruiter.UserID); len(acts) != 0 {
		t.Fatalf("history still names the member: %v", acts)
	}
	tl := e.timeline(t, admin, companyA, theirs.Item.ID)
	var deletedBySystem, adminNote bool
	for _, en := range tl {
		deletedBySystem = deletedBySystem || (en.Kind == "note_deleted" && en.ActorUserID == nil)
		adminNote = adminNote || (en.Type == pipeline.EntryNote && en.Body == "Yöneticinin notu")
		if en.Body == "Kulüple toplantı" {
			t.Fatal("the erased member's note is still on the timeline")
		}
	}
	if !deletedBySystem || !adminNote {
		t.Fatalf("timeline after the erasure = %v", kinds(tl))
	}
	if got, err := e.svc.GetItem(ctx, admin, companyA, mine.Item.ID); err != nil || got.Item.CreatedBy != nil || got.CreatedBy != nil {
		t.Fatalf("the member's record after the erasure = %+v, %v", got.Item, err)
	}

	again, err := e.mod.Privacy.Erase(ctx, recruiter.UserID)
	if err != nil || again.Deleted != 0 || again.Anonymized != 0 || again.Retained != 0 {
		t.Fatalf("second erase = %+v, %v", again, err)
	}
}

// TestPrivacy_ExportSummarisesRecords: a record in the export is its IDs,
// its opening and the user's part in it, never the company's next step; its
// present stage only while the user sits on the company's panel. What the
// user did themself stays theirs after they left.
func TestPrivacy_ExportSummarisesRecords(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	v := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: ptr(eventA)})
	id := v.Item.ID
	if _, err := e.svc.UpdateItem(ctx, recruiter, companyA, id, v.ETag, pipeline.Patch{Stage: ptr(pipeline.StageContacted)}); err != nil {
		t.Fatal(err)
	}
	export := func() (items, acts []map[string]any) {
		t.Helper()
		sec, err := e.mod.Privacy.Export(ctx, recruiter.UserID)
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range sec.Items {
			switch it["record"] {
			case "pipeline_item":
				items = append(items, it)
			case "pipeline_activity":
				acts = append(acts, it)
			}
		}
		return items, acts
	}
	want := map[string]any{
		"record": "pipeline_item", "id": id.String(), "company_org_id": companyA.String(), "host_org_id": clubA.String(),
		"event_id": eventA.String(), "created_by_you": true, "assigned_to_you": true,
		"created_at": v.Item.CreatedAt.UTC().Format(time.RFC3339), "stage": "contacted",
	}
	items, before := export()
	if len(items) != 1 || !maps.Equal(items[0], want) {
		t.Fatalf("a member's record = %v\nwant %v", items, want)
	}

	e.orgs.leave(companyA, recruiter.UserID)
	e.deliver(t, domainevent.MembershipEnded{OrgID: companyA, OrgKind: "company", UserID: recruiter.UserID, Role: "recruiter"})
	cur, err := e.svc.GetItem(ctx, admin, companyA, id)
	if err != nil {
		t.Fatal(err)
	}
	day := civil.Today(e.clk.Now()).AddDays(5)
	e.clk.Advance(time.Hour)
	if _, err := e.svc.UpdateItem(ctx, admin, companyA, id, cur.ETag, pipeline.Patch{
		Stage: ptr(pipeline.StageNegotiating), NextStep: ptr("Sonradan yazılan adım"), NextStepOn: &day,
	}); err != nil {
		t.Fatal(err)
	}
	delete(want, "stage")
	want["assigned_to_you"] = false
	items, after := export()
	if len(items) != 1 || !maps.Equal(items[0], want) {
		t.Fatalf("a former member's record = %v\nwant %v", items, want)
	}
	if len(before) < 2 || !slices.EqualFunc(before, after, maps.Equal[map[string]any, map[string]any]) {
		t.Fatalf("the user's own history changed: %v, before %v", after, before)
	}
}

// TestRetention_SweepsClosedAndStale (design §4.5, K8): an unapproved policy
// counts, an approved one deletes; closed records 24 months after their
// closing, open ones 24 months after their last activity; the policy codes
// are the sweeper's.
func TestRetention_SweepsClosedAndStale(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	if got := e.mod.Sweeper.PolicyCodes(); !slices.Equal(got, []string{pipeline.PolicyItemClosed, pipeline.PolicyItemStale}) {
		t.Fatalf("PolicyCodes = %v", got)
	}
	closed := e.follow(t, admin, companyA, pipeline.CreateInput{EventID: ptr(eventA), Stage: pipeline.StageWon})
	open := e.follow(t, admin, companyA, pipeline.CreateInput{EventID: ptr(eventB)})
	period := 24 * 30 * 24 * time.Hour
	later := t0.Add(period + 48*time.Hour)
	for _, code := range []string{pipeline.PolicyItemClosed, pipeline.PolicyItemStale} {
		res, err := e.mod.Sweeper.Sweep(ctx, privacy.RetentionPolicy{Code: code, Retention: period}, later)
		if err != nil || res.Count != 1 || res.Table != "pipeline_items" || res.Method != privacy.MethodHardDelete {
			t.Fatalf("dry run %s = %+v, %v", code, res, err)
		}
	}
	if _, err := e.store.GetItem(ctx, companyA, closed.Item.ID); err != nil {
		t.Fatal("a dry run deleted")
	}
	for _, code := range []string{pipeline.PolicyItemClosed, pipeline.PolicyItemStale} {
		res, err := e.mod.Sweeper.Sweep(ctx, privacy.RetentionPolicy{Code: code, Retention: period, LegalApproved: true}, later)
		if err != nil || res.Count != 1 {
			t.Fatalf("sweep %s = %+v, %v", code, res, err)
		}
	}
	for _, id := range []pipeline.Item{closed.Item, open.Item} {
		if _, err := e.store.GetItem(ctx, companyA, id.ID); err == nil {
			t.Fatalf("%s survived", id.ID)
		}
	}
	if _, err := e.mod.Sweeper.Sweep(ctx, privacy.RetentionPolicy{Code: "conversation_closed"}, later); err == nil {
		t.Fatal("a foreign policy was swept")
	}
}
