package orders_test

import (
	"net/http"
	"testing"
	"time"
	"uuid"

	"koro/internal/catalog"
)

// TestLists_ByStatuses (BE-243): status may be repeated on the buyer's and
// on the admin's list. One value works as before; a set keeps its cursor in
// any order, and the cursor of one filter is refused on another.
func TestLists_ByStatuses(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	off := e.offering(t, func(o *catalog.Offering) { o.QuantityTotal = nil })
	var ids []uuid.UUID
	for range 4 {
		ids = append(ids, e.place(t, line(off, 1))[0].Order.ID)
		e.clk.Advance(time.Minute)
	}
	e.pay(t, ids[0])
	e.pay(t, ids[2])
	buyer := actor(t, "company_admin")
	if _, err := e.svc.CancelOrder(ctxOf(t, buyer), buyer, ids[3], "Vazgeçtik"); err != nil {
		t.Fatal(err)
	}
	app := newHTTP(t, e)

	for persona, base := range map[string]string{
		"company_admin": "/api/v1/orgs/" + org("company_a").String() + "/orders?", "finance_admin": "/api/v1/admin/orders?",
	} {
		get := func(query string) (got []string, next string) {
			t.Helper()
			rec, body := call(t, app, persona, http.MethodGet, base+query, nil, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s %s = %d %v", persona, query, rec.Code, body)
			}
			items, _ := body["items"].([]any)
			for _, it := range items {
				m, _ := it.(map[string]any)
				id, _ := m["order_id"].(string)
				got = append(got, id)
			}
			next, _ = body["next_cursor"].(string)
			return got, next
		}
		want := func(query string, want ...uuid.UUID) string {
			t.Helper()
			got, next := get(query)
			if len(got) != len(want) {
				t.Fatalf("%s %s = %v, want %v", persona, query, got, want)
			}
			for i := range want {
				if got[i] != want[i].String() {
					t.Fatalf("%s %s = %v, want %v", persona, query, got, want)
				}
			}
			return next
		}
		want("", ids[3], ids[2], ids[1], ids[0])
		want("status=awaiting_payment", ids[1])
		want("status=paid&status=cancelled", ids[3], ids[2], ids[0])
		want("status=paid&status=paid", ids[2], ids[0])

		next := want("status=paid&status=cancelled&limit=2", ids[3], ids[2])
		want("status=cancelled&status=paid&limit=2&cursor="+next, ids[0])
		for _, q := range []string{"status=paid", "status=paid&status=cancelled&status=refunded", "limit=2"} {
			rec, body := call(t, app, persona, http.MethodGet, base+q+"&cursor="+next, nil, nil)
			if rec.Code != http.StatusUnprocessableEntity || body["code"] != "page.invalid_cursor" {
				t.Errorf("%s %s with a foreign cursor = %d %v", persona, q, rec.Code, body)
			}
		}
		if rec, _ := call(t, app, persona, http.MethodGet, base+"status=paid&status=lost", nil, nil); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: an unknown status = %d, want 422", persona, rec.Code)
		}
	}
}
