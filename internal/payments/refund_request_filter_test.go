package payments_test

import (
	"net/http"
	"testing"
	"time"
	"uuid"

	"koro/internal/payments"
)

// TestRefundRequestLists_ByStatuses (BE-243): status may be repeated on the
// refund request lists; the same set in any order keeps its cursor and the
// cursor of one filter is refused on another.
func TestRefundRequestLists_ByStatuses(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	po := e.paid(t, e.activeAccount(t, ibanKoro, true), orderSpec{platformLine: true}, 0)
	cma := actor(t, "company_admin")
	ask := func(line uuid.UUID) uuid.UUID {
		t.Helper()
		v, err := e.askRefund(t, "company_admin", po.order.ID, line, 1_000, nil)
		if err != nil {
			t.Fatal(err)
		}
		e.clk.Advance(time.Second)
		return v.Request.ID
	}
	withdrawn := ask(po.lines[0].ID)
	if _, err := e.svc.WithdrawRefundRequest(ctxOf(t, cma), cma, withdrawn); err != nil {
		t.Fatal(err)
	}
	open, other := ask(po.lines[0].ID), ask(po.lines[1].ID)
	app := newHTTP(t, e)
	base := "/api/v1/orgs/" + id("company_a").String() + "/refund-requests?"
	page := func(query string) ([]string, string) {
		t.Helper()
		rec, body := get(t, app, "company_admin", base+query, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %v", query, rec.Code, body)
		}
		var got []string
		items, _ := body["items"].([]any)
		for _, it := range items {
			m, _ := it.(map[string]any)
			rid, _ := m["refund_request_id"].(string)
			got = append(got, rid)
		}
		next, _ := body["next_cursor"].(string)
		return got, next
	}
	want := func(query string, want ...uuid.UUID) string {
		t.Helper()
		got, next := page(query)
		if len(got) != len(want) {
			t.Fatalf("%s = %v, want %v", query, got, want)
		}
		for i := range want {
			if got[i] != want[i].String() {
				t.Fatalf("%s = %v, want %v", query, got, want)
			}
		}
		return next
	}
	want("status="+string(payments.RequestWithdrawn), withdrawn)
	want("status=open", other, open)
	want("status=accepted&status=rejected")
	want("status=open&status=withdrawn&pending=true", other, open)
	next := want("status=withdrawn&status=open&limit=2", other, open)
	want("status=open&status=withdrawn&limit=2&cursor="+next, withdrawn)
	for q, code := range map[string]string{"status=open&cursor=" + next: "page.invalid_cursor", "status=open&status=lost": "validation_failed"} {
		if rec, body := get(t, app, "company_admin", base+q, nil); rec.Code != http.StatusUnprocessableEntity || body["code"] != code {
			t.Errorf("%s = %d %v, want 422 %s", q, rec.Code, body, code)
		}
	}
}
