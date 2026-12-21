package pipeline_test

import (
	"net/http"
	"testing"
	"time"
	"uuid"

	"koro/internal/messaging"
	"koro/internal/pipeline"
)

// TestItems_ShowTheirInquiry (BE-292): the board and the card show the
// state of the company's inquiry about the record's event or, on a
// club-level record, to the club itself, each read once for the whole list;
// a record without one, another company's and the closed feature show
// none, and the CSV export does not ask.
func TestItems_ShowTheirInquiry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	app := newHTTP(t, e)
	byEvent := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: &eventA})
	byHost := e.follow(t, recruiter, companyA, pipeline.CreateInput{HostOrgID: &clubB})
	without := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: &eventUni})
	theirs := e.follow(t, otherCo, companyB, pipeline.CreateInput{EventID: &eventA})
	at := t0.Add(-time.Hour)
	answered := messaging.InquiryLink{ID: uuid.NewV7(), HostOrgID: clubA, EventID: &eventA, Status: messaging.InquiryAccepted, RespondedAt: &at, EndedAt: &t0, Unread: 2}
	waiting := messaging.InquiryLink{ID: uuid.NewV7(), HostOrgID: clubB, Status: messaging.InquirySeen}
	e.inquiries.links = []messaging.InquiryLink{answered, waiting}

	e.inquiries.asked = 0
	rec, body := call(t, app, "company_member", http.MethodGet, itemsPath(companyA), nil, nil)
	items, _ := body["items"].([]any)
	if rec.Code != http.StatusOK || len(items) != 3 || e.inquiries.asked != 1 {
		t.Fatalf("list = %d %v, %d reads", rec.Code, body, e.inquiries.asked)
	}
	got := map[string]map[string]any{}
	for _, i := range items {
		it, _ := i.(map[string]any)
		q, _ := it["inquiry"].(map[string]any)
		got[it["item_id"].(string)] = q
	}
	if q := got[byEvent.Item.ID.String()]; q["club_inquiry_id"] != answered.ID.String() || q["status"] != "accepted" ||
		q["responded_at"] != at.Format(time.RFC3339) || q["ended_at"] != t0.Format(time.RFC3339) || q["unread_count"] != float64(2) {
		t.Errorf("the event's record %v", q)
	}
	if q := got[byHost.Item.ID.String()]; q["club_inquiry_id"] != waiting.ID.String() || q["status"] != "seen" || q["responded_at"] != nil || q["ended_at"] != nil {
		t.Errorf("the club's record %v", q)
	}
	if q := got[without.Item.ID.String()]; q != nil {
		t.Errorf("a record without an inquiry %v", q)
	}

	card := func(persona string, org, id uuid.UUID) any {
		t.Helper()
		rec, body := call(t, app, persona, http.MethodGet, itemsPath(org)+"/"+id.String(), nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("get = %d %v", rec.Code, body)
		}
		return body["inquiry"]
	}
	if q, _ := card("company_member", companyA, byEvent.Item.ID).(map[string]any); q["club_inquiry_id"] != answered.ID.String() {
		t.Errorf("the card %v", q)
	}
	if theirs.Inquiry != nil {
		t.Errorf("another company's record %+v", theirs.Inquiry)
	}
	e.inquiries.asked = 0
	if _, err := e.svc.Export(t.Context(), recruiter, companyA, pipeline.ListQuery{}); err != nil || e.inquiries.asked != 0 {
		t.Errorf("the export: %v, %d reads", err, e.inquiries.asked)
	}
	e.inquiries.closed = true
	if q := card("company_member", companyA, byEvent.Item.ID); q != nil {
		t.Errorf("a closed feature shows %v", q)
	}
}

// TestItems_DeletedEventHasNoInquiry: the record of a deleted event (its
// snapshot remains) shows neither the event's nor the club's own inquiry.
func TestItems_DeletedEventHasNoInquiry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	title := "Silinen etkinlik"
	it, err := e.store.InsertItem(t.Context(), pipeline.Item{ID: uuid.NewV7(), OrgID: companyA, HostOrgID: clubA, HostOrgKind: pipeline.HostClub,
		EventTitleSnapshot: &title, EventStartsAtSnapshot: &t0, Stage: pipeline.StageContacted, LastActivityAt: t0})
	if err != nil {
		t.Fatal(err)
	}
	e.inquiries.links = []messaging.InquiryLink{{ID: uuid.NewV7(), HostOrgID: clubA, Status: messaging.InquirySent}}
	got, err := e.svc.GetItem(t.Context(), recruiter, companyA, it.ID)
	if err != nil || got.Item.EventID != nil || got.Inquiry != nil {
		t.Fatalf("a deleted event's record shows %+v, %v", got.Inquiry, err)
	}
}
