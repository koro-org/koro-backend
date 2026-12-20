package pipeline_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestHTTP_PipelineContract pins the JSON of slice 1 for the web (design
// §5.1): 201 with the ETag on create, the item's shape, If-Match on PATCH
// (428/412), the empty string that clears, the list's filters, cursor and
// counts_by_stage, the timeline and 204 on deletes.
func TestHTTP_PipelineContract(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	app := newHTTP(t, e)
	rec, item := call(t, app, "company_member", http.MethodPost, itemsPath(companyA), map[string]any{
		"event_id": eventA.String(), "next_step": "Kulübe e-posta at", "next_step_on": "2026-12-20",
		"note": "Etkinlik sayfasını gördük",
	}, nil)
	if rec.Code != http.StatusCreated || rec.Header().Get("ETag") == "" {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	id, _ := item["item_id"].(string)
	host, _ := item["host"].(map[string]any)
	ev, _ := item["event"].(map[string]any)
	assignee, _ := item["assignee"].(map[string]any)
	if id == "" || item["stage"] != "interested" || item["overdue"] != true || item["next_step_on"] != "2026-12-20" ||
		host["kind"] != "club" || host["claimed"] != true || ev["live"] != true || ev["title"] != "Kariyer Günü" ||
		assignee["display_name"] != "Ayşe K." {
		t.Fatalf("created item = %v", item)
	}
	if _, ok := item["lost_reason"]; ok {
		t.Fatalf("lost_reason must be absent: %v", item)
	}
	path := itemsPath(companyA) + "/" + id

	rec, _ = call(t, app, "company_member", http.MethodPatch, path, map[string]any{"stage": "contacted"}, nil)
	if rec.Code != http.StatusPreconditionRequired {
		t.Fatalf("PATCH without If-Match = %d %s", rec.Code, rec.Body)
	}
	rec, _ = call(t, app, "company_member", http.MethodPatch, path, map[string]any{"stage": "contacted"}, map[string]string{"If-Match": `"x"`})
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("PATCH with a stale If-Match = %d", rec.Code)
	}
	rec, got := call(t, app, "company_member", http.MethodGet, path, nil, nil)
	etag := rec.Header().Get("ETag")
	if rec.Code != http.StatusOK || got["item_id"] != id {
		t.Fatalf("get = %d %v", rec.Code, got)
	}
	e.clk.Advance(time.Minute)
	rec, got = call(t, app, "company_member", http.MethodPatch, path, map[string]any{
		"stage": "lost", "lost_reason": "budget", "assignee_user_id": "", "next_step": "", "next_step_on": "",
	}, map[string]string{"If-Match": etag})
	if rec.Code != http.StatusOK || got["stage"] != "lost" || got["lost_reason"] != "budget" || got["assignee"] != nil ||
		got["next_step"] != nil || got["closed_at"] == nil || rec.Header().Get("ETag") == etag {
		t.Fatalf("patch = %d %v", rec.Code, got)
	}
	rec, _ = call(t, app, "company_member", http.MethodPatch, path, map[string]any{}, map[string]string{"If-Match": rec.Header().Get("ETag")})
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "pipeline.empty_patch") {
		t.Fatalf("empty patch = %d %s", rec.Code, rec.Body)
	}

	// A second record of the event: 409; the list finds the first.
	rec, _ = call(t, app, "company_admin", http.MethodPost, itemsPath(companyA), map[string]any{"event_id": eventA.String()}, nil)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "pipeline.item_exists") {
		t.Fatalf("second create = %d %s", rec.Code, rec.Body)
	}
	rec, list := call(t, app, "company_admin", http.MethodGet, itemsPath(companyA)+"?event_id="+eventA.String(), nil, nil)
	items, _ := list["items"].([]any)
	if rec.Code != http.StatusOK || len(items) != 1 || items[0].(map[string]any)["item_id"] != id {
		t.Fatalf("find by event = %d %v", rec.Code, list)
	}

	for _, ev := range []string{eventB.String(), eventUni.String()} {
		if rec, b := call(t, app, "company_admin", http.MethodPost, itemsPath(companyA), map[string]any{"event_id": ev}, nil); rec.Code != http.StatusCreated {
			t.Fatalf("create %s = %d %v", ev, rec.Code, b)
		}
	}
	rec, list = call(t, app, "company_admin", http.MethodGet, itemsPath(companyA)+"?limit=2&counts=true&stage=interested&stage=lost", nil, nil)
	counts, _ := list["counts_by_stage"].(map[string]any)
	cursor, _ := list["next_cursor"].(string)
	if rec.Code != http.StatusOK || len(list["items"].([]any)) != 2 || cursor == "" || counts["interested"] != float64(2) || counts["lost"] != float64(1) {
		t.Fatalf("page 1 = %d %v", rec.Code, list)
	}
	rec, list = call(t, app, "company_admin", http.MethodGet, itemsPath(companyA)+"?limit=2&stage=lost&stage=interested&cursor="+url.QueryEscape(cursor), nil, nil)
	if rec.Code != http.StatusOK || len(list["items"].([]any)) != 1 || list["counts_by_stage"] != nil {
		t.Fatalf("page 2 (same set, other order) = %d %v", rec.Code, list)
	}
	rec, _ = call(t, app, "company_admin", http.MethodGet, itemsPath(companyA)+"?limit=2&stage=won&cursor="+url.QueryEscape(cursor), nil, nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a cursor of other filters = %d", rec.Code)
	}
	rec, list = call(t, app, "company_member", http.MethodGet, itemsPath(companyA)+"?assignee=none&sort=next_step_on", nil, nil)
	if rec.Code != http.StatusOK || len(list["items"].([]any)) != 1 {
		t.Fatalf("assignee=none = %d %v", rec.Code, list)
	}

	rec, note := call(t, app, "company_admin", http.MethodPost, path+"/notes", map[string]any{"kind": "meeting", "body": "Toplantı yapıldı",
		"occurred_on": "2026-12-20"}, nil)
	if rec.Code != http.StatusCreated || note["type"] != "note" || note["kind"] != "meeting" || note["can_delete"] != true ||
		note["system"] != false || note["occurred_on"] != "2026-12-20" {
		t.Fatalf("add note = %d %v", rec.Code, note)
	}
	rec, tl := call(t, app, "company_member", http.MethodGet, path+"/timeline?limit=3", nil, nil)
	entries, _ := tl["items"].([]any)
	if rec.Code != http.StatusOK || len(entries) != 3 || tl["next_cursor"] == nil {
		t.Fatalf("timeline = %d %v", rec.Code, tl)
	}
	first := entries[0].(map[string]any)
	if first["entry_id"] != note["entry_id"] || first["can_delete"] != false {
		t.Fatalf("the recruiter's view of the admin's note = %v", first)
	}
	rec, tl2 := call(t, app, "company_member", http.MethodGet, path+"/timeline?limit=50&cursor="+url.QueryEscape(tl["next_cursor"].(string)), nil, nil)
	if rec.Code != http.StatusOK || len(tl2["items"].([]any)) == 0 {
		t.Fatalf("timeline page 2 = %d %v", rec.Code, tl2)
	}

	rec, _ = call(t, app, "company_member", http.MethodDelete, path+"/notes/"+note["entry_id"].(string), nil, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("recruiter deletes the admin's note = %d", rec.Code)
	}
	rec, _ = call(t, app, "company_admin", http.MethodDelete, path+"/notes/"+note["entry_id"].(string), nil, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("admin deletes the note = %d %s", rec.Code, rec.Body)
	}
	rec, _ = call(t, app, "other_company_member", http.MethodGet, path, nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("another company's admin = %d", rec.Code)
	}
	rec, _ = call(t, app, "platform_admin", http.MethodGet, path, nil, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("platform admin = %d", rec.Code)
	}
	rec, _ = call(t, app, "company_member", http.MethodDelete, path, nil, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("the recruiter deletes its record = %d %s", rec.Code, rec.Body)
	}
	if _, err := e.store.GetItem(t.Context(), companyA, mustID(t, id)); err == nil {
		t.Fatal("the record is still there")
	}
}
