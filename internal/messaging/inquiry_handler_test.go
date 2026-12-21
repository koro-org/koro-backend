package messaging_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"uuid"

	"koro/internal/authz/authztest"
	"koro/internal/messaging"
	"koro/internal/platform/httpx"
	"koro/internal/platform/httpx/httpxtest"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/obs"
)

// inquiryHTTP serves messaging with the persona resolver and the
// Idempotency-Key middleware (as cmd/koro does).
type inquiryHTTP struct {
	app    *httpx.App
	bodies map[string][]string // persona → every answer it got
	reason string              // X-Koro-Access-Reason, when set
}

func newInquiryHTTP(t *testing.T, e *env) *inquiryHTTP {
	t.Helper()
	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: authztest.NewResolver(append(authztest.Personas(), authztest.Helpers()...)...)})
	if err != nil {
		t.Fatal(err)
	}
	app.API.UseMiddleware(idempotency.Middleware(app.API))
	messaging.Register(app.V1, e.svc)
	return &inquiryHTTP{app: app, bodies: map[string][]string{}}
}

// do sends one request as persona and returns the answer; path is under
// /orgs/ unless it starts with a slash.
func (h *inquiryHTTP) do(t *testing.T, persona, method, path, body, key string) *httptest.ResponseRecorder {
	t.Helper()
	if !strings.HasPrefix(path, "/") {
		path = "/orgs/" + path
	}
	req := httptest.NewRequestWithContext(t.Context(), method, "/api/v1"+path, bytes.NewBufferString(body))
	if h.reason != "" {
		req.Header.Set("X-Koro-Access-Reason", h.reason)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if p, _ := authztest.Get(persona); p.Token != "" {
		req.Header.Set("Authorization", "Bearer "+p.Token)
	}
	rec := httptest.NewRecorder()
	h.app.Handler().ServeHTTP(rec, req)
	h.bodies[persona] = append(h.bodies[persona], rec.Body.String())
	return rec
}

// want is do checking the status and the answer against the operation's
// schema in the served OpenAPI document.
func (h *inquiryHTTP) want(t *testing.T, op, persona, method, path, body, key string, status int) map[string]any {
	t.Helper()
	rec := h.do(t, persona, method, path, body, key)
	if rec.Code != status {
		t.Fatalf("%s: %d %s, want %d", op, rec.Code, rec.Body, status)
	}
	httpxtest.WantConforms(t, h.app.API, op, rec.Code, rec.Body.Bytes())
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestHTTP_ClubInquiryContract (BE-289): the ten operations answer as the
// OpenAPI document says, and nothing either side ever receives names a
// person: no user ID and no name, neither of the other side nor of a
// colleague; the parties are the organizations.
func TestHTTP_ClubInquiryContract(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	h := newInquiryHTTP(t, e.env)
	co, club := e.companyA.String(), e.clubA.String()
	for persona, org := range map[string]string{"company_member": co, "club_admin": club, "university_rep": e.uniA.String()} {
		if s := h.want(t, "getClubInquiryStatus", persona, "GET", org+"/club-inquiry-status", "", "", 200); s["enabled"] != true {
			t.Fatalf("status %v", s)
		}
	}
	create := `{"event_id":"` + e.eventA.String() + `","topic":"sponsorship","subject":"` + inquirySubject + `","message":"` + inquiryText + `"}`
	if rec := h.do(t, "company_member", "POST", co+"/club-inquiries", create, ""); rec.Code == http.StatusCreated {
		t.Fatal("an inquiry without an Idempotency-Key")
	}
	q := h.want(t, "createClubInquiry", "company_member", "POST", co+"/club-inquiries", create, "inquiry-key-0001", 201)
	id, _ := q["club_inquiry_id"].(string)
	host, _ := q["host"].(map[string]any)
	event, _ := q["event"].(map[string]any)
	if host["org_id"] != club || host["name"] != "Kulüp A" || host["kind"] != "club" || event["title"] != "Kariyer Günü" ||
		q["remaining_unanswered"] != float64(2) || q["status"] != "sent" {
		t.Fatalf("created %v", q)
	}
	if rec := h.do(t, "company_admin", "POST", co+"/club-inquiries", create, "inquiry-key-0002"); rec.Code != 409 ||
		!strings.Contains(rec.Body.String(), "messaging.inquiry_open") {
		t.Fatalf("a second one: %d %s", rec.Code, rec.Body)
	}
	found := h.want(t, "listSentClubInquiries", "company_admin", "GET", co+"/club-inquiries?event_id="+e.eventA.String(), "", "", 200)
	if items, _ := found["items"].([]any); len(items) != 1 {
		t.Fatalf("the open inquiry by its event %v", found)
	}
	received := h.want(t, "listReceivedClubInquiries", "club_admin", "GET", club+"/received-inquiries?status=sent&limit=1", "", "", 200)
	items, _ := received["items"].([]any)
	first, _ := items[0].(map[string]any)
	company, _ := first["company"].(map[string]any)
	if _, has := first["remaining_unanswered"]; has || company["name"] != "Şirket A" || first["unread_count"] != float64(1) {
		t.Fatalf("received %v", first)
	}
	in, out := club+"/received-inquiries/"+id, co+"/club-inquiries/"+id
	h.want(t, "getReceivedClubInquiry", "club_admin", "GET", in, "", "", 200)
	h.want(t, "respondClubInquiry", "club_admin", "POST", in+"/respond", `{"decision":"accepted","message":"Memnuniyetle"}`, "", 200)
	h.want(t, "sendClubInquiryMessage", "company_admin", "POST", out+"/messages", `{"text":"Harika"}`, "", 201)
	h.want(t, "sendReceivedClubInquiryMessage", "club_admin", "POST", in+"/messages", `{"text":"Görüşmek üzere"}`, "", 201)
	th := h.want(t, "getSentClubInquiry", "company_member", "GET", out+"?limit=3", "", "", 200)
	if next, _ := th["next_cursor"].(string); next == "" {
		t.Fatal("no cursor to the first message")
	} else if older := h.want(t, "getSentClubInquiry", "company_member", "GET", out+"?limit=3&cursor="+next, "", "", 200); len(older["messages"].([]any)) != 1 {
		t.Fatalf("older messages %v", older)
	}
	h.want(t, "getReceivedClubInquiry", "club_admin", "GET", in, "", "", 200)
	second := h.want(t, "createClubInquiry", "company_member", "POST", co+"/club-inquiries",
		strings.Replace(create, `"event_id":"`+e.eventA.String(), `"host_org_id":"`+e.uniA.String(), 1), "inquiry-key-0003", 201)
	if w := h.want(t, "withdrawClubInquiry", "company_member", "POST", co+"/club-inquiries/"+second["club_inquiry_id"].(string)+"/withdraw", "", "", 200); w["status"] != "withdrawn" {
		t.Fatalf("withdrawn %v", w)
	}
	if rec := h.do(t, "other_company_member", "GET", e.companyB.String()+"/club-inquiries/"+id, "", ""); rec.Code != 404 {
		t.Fatalf("another company's read: %d", rec.Code)
	}

	h.wantNobodyNamed(t)
}

// wantNobodyNamed checks every answer so far for a person's ID or name.
func (h *inquiryHTTP) wantNobodyNamed(t *testing.T) {
	t.Helper()
	people := []string{"Ada", "@example.test"} // the fakes' names and addresses
	for _, p := range append(authztest.Personas(), authztest.Helpers()...) {
		if p.Actor.UserID != uuid.Nil() {
			people = append(people, p.Actor.UserID.String())
		}
	}
	for persona, bodies := range h.bodies {
		for _, b := range bodies {
			for _, p := range people {
				if strings.Contains(b, p) {
					t.Errorf("an answer to %s names a person (%s): %s", persona, p, b)
				}
			}
		}
	}
}

// TestHTTP_ClubInquiryManage (BE-292): the reports, the ends, the counts, the
// group filter and the blocks answer as the OpenAPI document says; nobody is
// named to either side nor to the moderator, and the refusal of a blocked
// company carries its code alone.
func TestHTTP_ClubInquiryManage(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	h := newInquiryHTTP(t, e.env)
	co, club := e.companyA.String(), e.clubA.String()
	create := `{"host_org_id":"` + club + `","topic":"other","subject":"` + inquirySubject + `","message":"` + inquiryText + `"}`
	q := h.want(t, "createClubInquiry", "company_member", "POST", co+"/club-inquiries", create, "inquiry-key-0101", 201)
	id, _ := q["club_inquiry_id"].(string)
	in, out := club+"/received-inquiries/"+id, co+"/club-inquiries/"+id
	if _, has := q["company_blocked"]; has {
		t.Fatalf("the company's view %v", q)
	}
	c := h.want(t, "getClubInquiryCounts", "club_admin", "GET", club+"/club-inquiry-counts", "", "", 200)
	if c["unread_count"] != float64(1) || c["waiting_count"] != float64(1) || c["attention_count"] != float64(1) {
		t.Fatalf("the club's counts %v", c)
	}
	if c := h.want(t, "getClubInquiryCounts", "company_admin", "GET", co+"/club-inquiry-counts", "", "", 200); c["attention_count"] != float64(0) {
		t.Fatalf("the company's counts %v", c)
	}
	for group, n := range map[string]int{"open": 1, "waiting": 1, "closed": 0} {
		l := h.want(t, "listReceivedClubInquiries", "club_admin", "GET", club+"/received-inquiries?status_group="+group, "", "", 200)
		if items, _ := l["items"].([]any); len(items) != n {
			t.Errorf("group %s: %v", group, l)
		}
	}
	if rec := h.do(t, "company_member", "GET", co+"/club-inquiries?status_group=all", "", ""); rec.Code != 422 {
		t.Errorf("an unknown group: %d", rec.Code)
	}

	report := `{"reason":"harassment","details":"Israrlı"}`
	first := h.want(t, "reportReceivedClubInquiry", "club_admin", "POST", in+"/report", report, "inquiry-key-0102", 201)
	if again := h.want(t, "reportReceivedClubInquiry", "club_admin", "POST", in+"/report", report, "", 200); again["report_id"] != first["report_id"] {
		t.Fatalf("reported again %v", again)
	}
	if rec := h.do(t, "company_member", "POST", out+"/report", report, ""); rec.Code != 422 || !strings.Contains(rec.Body.String(), "body.message_id") {
		t.Fatalf("nothing to report: %d %s", rec.Code, rec.Body)
	}
	copyPath := "/admin/reports/" + first["report_id"].(string) + "/club-inquiry"
	if rec := h.do(t, "moderator", "GET", copyPath, "", ""); rec.Code != 422 {
		t.Fatalf("a read without a justification: %d", rec.Code)
	}
	h.reason = "Talep incelemesi (kuyruk)"
	r := h.want(t, "adminGetReportedInquiry", "moderator", "GET", copyPath, "", "", 200)
	if msgs, _ := r["messages"].([]any); r["subject"] != inquirySubject || r["reported_side"] != "company" || len(msgs) != 1 {
		t.Fatalf("the moderator's view %v", r)
	}
	h.reason = ""

	if rec := h.do(t, "club_admin", "POST", in+"/end", "", ""); rec.Code != 409 || !strings.Contains(rec.Body.String(), "messaging.invalid_state") {
		t.Fatalf("the end of a waiting inquiry: %d %s", rec.Code, rec.Body)
	}
	h.want(t, "respondClubInquiry", "club_admin", "POST", in+"/respond", `{"decision":"accepted","message":"Merhaba"}`, "", 200)
	said := h.want(t, "sendReceivedClubInquiryMessage", "club_admin", "POST", in+"/messages", `{"text":"Bir de şu var"}`, "", 201)
	h.want(t, "reportClubInquiry", "company_member", "POST", out+"/report", `{"reason":"other","message_id":"`+said["message_id"].(string)+`"}`, "", 201)
	ended := h.want(t, "endClubInquiry", "company_admin", "POST", out+"/end", "", "inquiry-key-0103", 200)
	if ended["status"] != "accepted" || ended["ended_by"] != "company" || ended["ended_at"] == nil || ended["can_send"] != false {
		t.Fatalf("ended %v", ended)
	}
	if e := h.want(t, "endReceivedClubInquiry", "club_admin", "POST", in+"/end", "", "", 200); e["ended_by"] != "company" || e["company_blocked"] != false {
		t.Fatalf("the club's view %v", e)
	}

	h.want(t, "listClubInquiryBlocks", "club_admin", "GET", club+"/club-inquiry-blocks", "", "", 200)
	for range 2 {
		if rec := h.do(t, "club_admin", "PUT", club+"/club-inquiry-blocks/"+co, "", ""); rec.Code != 204 {
			t.Fatalf("block: %d %s", rec.Code, rec.Body)
		}
	}
	if l := h.want(t, "listClubInquiryBlocks", "club_admin", "GET", club+"/club-inquiry-blocks?limit=1", "", "", 200); len(l["items"].([]any)) != 1 {
		t.Fatalf("blocks %v", l)
	}
	if v := h.want(t, "getReceivedClubInquiry", "club_admin", "GET", in, "", "", 200); v["inquiry"].(map[string]any)["company_blocked"] != true {
		t.Fatalf("the club's view of a blocked company %v", v)
	}
	rec := h.do(t, "company_member", "POST", co+"/club-inquiries", create, "inquiry-key-0104")
	var refusal map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &refusal); err != nil || rec.Code != 409 || refusal["code"] != "messaging.inquiry_not_taken" ||
		strings.Contains(strings.ToLower(rec.Body.String()), "block") || rec.Header().Get("Retry-After") != "" {
		t.Fatalf("a blocked company: %d %s", rec.Code, rec.Body)
	}
	if rec := h.do(t, "club_admin", "DELETE", club+"/club-inquiry-blocks/"+co, "", ""); rec.Code != 204 {
		t.Fatalf("unblock: %d %s", rec.Code, rec.Body)
	}
	h.want(t, "createClubInquiry", "company_member", "POST", co+"/club-inquiries", create, "inquiry-key-0105", 201)
	h.wantNobodyNamed(t)
}

// TestHTTP_ClubInquiryDailyLimit: the 429 carries its code and Retry-After.
func TestHTTP_ClubInquiryDailyLimit(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t)
	for range messaging.MaxInquiriesPerDay {
		v := e.write(t, toHost(e.clubA))
		if _, err := e.svc.WithdrawInquiry(t.Context(), actor(t, "company_member"), e.companyA, v.Inquiry.ID); err != nil {
			t.Fatal(err)
		}
	}
	h := newInquiryHTTP(t, e.env)
	rec := h.do(t, "company_member", "POST", e.companyA.String()+"/club-inquiries",
		`{"host_org_id":"`+e.clubA.String()+`","topic":"other","subject":"Merhaba","message":"`+inquiryText+`"}`, "inquiry-key-0004")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "43200" ||
		!strings.Contains(rec.Body.String(), "messaging.inquiry_daily_limit") {
		t.Fatalf("%d, Retry-After %q: %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body)
	}
}

// TestHTTP_ClubInquiryClosed: with the setting off every operation is the
// same 404 problem, for the roles that would hold it and for a platform
// admin alike, and the status answers enabled: false.
func TestHTTP_ClubInquiryClosed(t *testing.T) {
	t.Parallel()
	e := newInquiryEnv(t, func(d *messaging.Deps) { d.ClubInquiries = false })
	h := newInquiryHTTP(t, e.env)
	h.reason = "Talep incelemesi (kuyruk)"
	co, club, id := e.companyA.String(), e.clubA.String(), uuid.NewV7().String()
	for _, c := range []struct{ method, path, body, key string }{
		{"POST", co + "/club-inquiries", `{"host_org_id":"` + club + `","topic":"other","subject":"Merhaba","message":"` + inquiryText + `"}`, "inquiry-key-0005"},
		{"GET", co + "/club-inquiries", "", ""},
		{"GET", co + "/club-inquiries/" + id, "", ""},
		{"POST", co + "/club-inquiries/" + id + "/messages", `{"text":"Merhaba"}`, ""},
		{"POST", co + "/club-inquiries/" + id + "/withdraw", "", ""},
		{"GET", club + "/received-inquiries", "", ""},
		{"GET", club + "/received-inquiries/" + id, "", ""},
		{"POST", club + "/received-inquiries/" + id + "/respond", `{"decision":"accepted"}`, ""},
		{"POST", club + "/received-inquiries/" + id + "/messages", `{"text":"Merhaba"}`, ""},
		{"GET", co + "/club-inquiry-counts", "", ""},
		{"POST", co + "/club-inquiries/" + id + "/end", "", ""},
		{"POST", club + "/received-inquiries/" + id + "/end", "", ""},
		{"POST", co + "/club-inquiries/" + id + "/report", `{"reason":"spam"}`, ""},
		{"POST", club + "/received-inquiries/" + id + "/report", `{"reason":"spam"}`, ""},
		{"GET", "/admin/reports/" + id + "/club-inquiry", "", ""},
		{"GET", club + "/club-inquiry-blocks", "", ""},
		{"PUT", club + "/club-inquiry-blocks/" + co, "", ""},
		{"DELETE", club + "/club-inquiry-blocks/" + co, "", ""},
	} {
		for _, persona := range []string{"company_member", "company_admin", "club_admin", "club_member", "platform_admin", "student"} {
			rec := h.do(t, persona, c.method, c.path, c.body, c.key)
			if rec.Code != 404 || !strings.Contains(rec.Body.String(), `"code":"not_found"`) {
				t.Errorf("%s %s by %s: %d %s, want 404", c.method, c.path, persona, rec.Code, rec.Body)
			}
		}
	}
	for persona, org := range map[string]string{"company_admin": co, "club_admin": club} {
		if s := h.want(t, "getClubInquiryStatus", persona, "GET", org+"/club-inquiry-status", "", "", 200); s["enabled"] != false {
			t.Errorf("status for %s %v", persona, s)
		}
	}
	if n := len(e.outbox.events); n != 0 {
		t.Errorf("%d events", n)
	}
}
