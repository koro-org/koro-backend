package orders_test

import (
	"net/http"
	"slices"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/catalog"
	"koro/internal/orders"
	"koro/internal/platform/problem/problemtest"
)

// checkDeliveries compares both counters with the lines actually reachable
// from each link, independently of their parent order's status.
func checkDeliveries(t *testing.T, e *env, pending, marked []uuid.UUID) orders.PurchaseStats {
	t.Helper()
	a, buyer := actor(t, "company_admin"), org("company_a")
	st, err := e.store.PurchaseStats(t.Context(), buyer, orders.TodoSince(), t0.Add(12*time.Hour), 10)
	if err != nil {
		t.Fatal(err)
	}
	for status, want := range map[orders.Fulfillment][]uuid.UUID{orders.FulfillPending: pending, orders.FulfillMarked: marked} {
		p, err := e.svc.ListOrgPurchaseLines(ctxOf(t, a), a, buyer, orders.PurchaseLineQuery{Fulfillment: status})
		if err != nil || len(p.Items) != len(want) || st.OpenDeliveries[status] != len(want) {
			t.Fatalf("%s count %d, rows %+v, err %v, want %v", status, st.OpenDeliveries[status], p.Items, err, want)
		}
		for _, id := range want {
			if !slices.ContainsFunc(p.Items, func(l orders.PurchaseLine) bool {
				return l.LineID == id && l.FulfillmentStatus == status
			}) {
				t.Fatalf("%s missing %s in %+v", status, id, p.Items)
			}
		}
	}
	return st
}

func TestPurchaseLines_TwoPendingOneMarked(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	one, two := e.offering(t, nil), e.offering(t, nil)
	v := e.place(t, line(one, 2), line(two, 1), line(e.platformOffering(t), 1))[0]
	first, second := lineOf(t, v, one).ID, lineOf(t, v, two).ID
	a := actor(t, "company_admin")
	cancelled := e.placeOne(t)
	if _, err := e.svc.CancelOrder(ctxOf(t, a), a, cancelled.Order.ID, "Cancelled"); err != nil {
		t.Fatal(err)
	}
	// Two lines (three units) in one unpaid order. No platform rights.
	checkDeliveries(t, e, []uuid.UUID{first, second}, nil)
	e.pay(t, v.Order.ID)
	e.mark(t, first)
	checkDeliveries(t, e, []uuid.UUID{second}, []uuid.UUID{first})
	member := actor(t, "company_member")
	_, err := e.svc.ConfirmLine(ctxOf(t, member), member, first)
	problemtest.WantErr(t, err, authz.ErrForbidden)
	if _, err := e.svc.ConfirmLine(ctxOf(t, a), a, first); err != nil {
		t.Fatal(err)
	}
	checkDeliveries(t, e, []uuid.UUID{second}, nil)
}

func TestPurchaseLines_RefundsKeepHistory(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	v := e.place(t, line(e.offering(t, nil), 1), line(e.offering(t, nil), 1))[0]
	e.pay(t, v.Order.ID)
	first, second := v.Lines[0], v.Lines[1]
	e.mark(t, first.ID)
	refund := func(l orders.Line, amount int64) {
		t.Helper()
		if err := e.mod.Orders.ApplyRefund(t.Context(), v.Order.ID, &l.ID, amount); err != nil {
			t.Fatal(err)
		}
	}
	refund(first, 1)
	checkDeliveries(t, e, []uuid.UUID{second.ID}, []uuid.UUID{first.ID})
	refund(first, first.PayableAmount-1)
	checkDeliveries(t, e, []uuid.UUID{second.ID}, nil)
	refund(second, second.PayableAmount)
	st := checkDeliveries(t, e, nil, nil)
	if st.Lines != 2 || st.Orders != 1 || st.ByStatus[orders.StatusRefunded] != 1 ||
		st.ByFulfillment[orders.FulfillPending] != 1 || st.ByFulfillment[orders.FulfillMarked] != 1 {
		t.Fatalf("refund changed the report: %+v", st)
	}
}

// Two marked lines share one partially refunded order. Only the live one
// may appear in the confirmation list and on the order detail as a task.
func TestPurchaseLines_OrderDetail(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	v := e.place(t, line(e.offering(t, nil), 1), line(e.offering(t, nil), 1))[0]
	e.pay(t, v.Order.ID)
	first, second := v.Lines[0], v.Lines[1]
	e.mark(t, first.ID)
	e.mark(t, second.ID)
	if err := e.mod.Orders.ApplyRefund(t.Context(), v.Order.ID, &first.ID, first.PayableAmount); err != nil {
		t.Fatal(err)
	}
	checkDeliveries(t, e, nil, []uuid.UUID{second.ID})
	app := newHTTP(t, e)
	for _, reader := range []string{"company_admin", "company_member", "club_admin"} {
		rec, body := call(t, app, reader, http.MethodGet, "/api/v1/orders/"+v.Order.ID.String(), nil, nil)
		lines, _ := body["lines"].([]any)
		if rec.Code != http.StatusOK || len(lines) != 2 {
			t.Fatalf("%s detail = %d %v", reader, rec.Code, body)
		}
		for _, item := range lines {
			row, _ := item.(map[string]any)
			flag, present := row["awaiting_confirmation"]
			if reader == "club_admin" {
				if present {
					t.Fatalf("seller received buyer flag: %v", row)
				}
				continue
			}
			if row["fulfillment_status"] != "marked" || flag != (row["line_id"] == second.ID.String()) {
				t.Fatalf("%s line = %v", reader, row)
			}
		}
	}
}

// A model C fee refund alone says nothing about the service paid to the
// seller. Once the order itself closes, neither line can progress.
func TestPurchaseLines_DirectPaymentRefund(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	one, two := e.offering(t, nil), e.offering(t, nil)
	e.addPolicy(t, catalog.ScopeOffering, &one, modelCPolicy)
	e.addPolicy(t, catalog.ScopeOffering, &two, modelCPolicy)
	v := e.place(t, line(one, 1), line(two, 1))[0]
	e.pay(t, v.Order.ID)
	if _, err := e.mod.Orders.ConfirmDirectPayment(t.Context(), v.Order.ID, uuid.NewV7()); err != nil {
		t.Fatal(err)
	}
	first, second := v.Lines[0], v.Lines[1]
	e.mark(t, first.ID)
	if err := e.mod.Orders.ApplyRefund(t.Context(), v.Order.ID, &first.ID, first.BuyerFeeAmount); err != nil {
		t.Fatal(err)
	}
	checkDeliveries(t, e, []uuid.UUID{second.ID}, []uuid.UUID{first.ID})
	if err := e.mod.Orders.ApplyRefund(t.Context(), v.Order.ID, &second.ID, second.BuyerFeeAmount); err != nil {
		t.Fatal(err)
	}
	checkDeliveries(t, e, nil, nil)
}

func TestPurchaseLines_Period(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	// 21:00 UTC is midnight in Istanbul. An older marked line belongs
	// to the home to-do list, but falls outside the report period.
	old := e.paidLine(t)
	start := time.Date(2026, time.November, 8, 21, 0, 0, 0, time.UTC)
	e.clk.Set(start.Add(-time.Microsecond))
	e.placeOne(t)
	e.clk.Set(start)
	first := e.placeOne(t)
	e.clk.Set(start.Add(24*time.Hour - time.Microsecond))
	last := e.placeOne(t)
	e.clk.Advance(time.Microsecond)
	e.placeOne(t)
	e.mark(t, old.ID)
	a := actor(t, "company_member")
	list := func(q orders.PurchaseLineQuery) []orders.PurchaseLine {
		t.Helper()
		p, err := e.svc.ListOrgPurchaseLines(ctxOf(t, a), a, org("company_a"), q)
		if err != nil {
			t.Fatal(err)
		}
		return p.Items
	}
	q := orders.PurchaseLineQuery{From: "2026-11-09", To: "2026-11-09", Fulfillment: orders.FulfillPending}
	if got := list(q); len(got) != 2 || got[0].OrderID != last.Order.ID || got[1].OrderID != first.Order.ID {
		t.Fatalf("period = %+v", got)
	}
	q.Fulfillment = orders.FulfillMarked
	if got := list(q); len(got) != 0 {
		t.Fatalf("marked in period = %+v", got)
	}
	if got := list(orders.PurchaseLineQuery{Fulfillment: orders.FulfillMarked}); len(got) != 1 || got[0].LineID != old.ID {
		t.Fatalf("home = %+v", got)
	}
}

func TestPurchaseLines_HTTP(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	v := e.place(t, line(e.offering(t, nil), 1), line(e.offering(t, nil), 1))[0]
	app := newHTTP(t, e)
	path := "/api/v1/orgs/" + org("company_a").String() + "/purchase-lines"
	get := func(persona, query string, status int) map[string]any {
		t.Helper()
		rec, body := call(t, app, persona, http.MethodGet, path+query, nil, nil)
		if rec.Code != status {
			t.Fatalf("%s %s = %d %v, want %d", persona, query, rec.Code, body, status)
		}
		return body
	}
	const pending = "?fulfillment_status=pending"
	const marked = "?fulfillment_status=marked"
	const period = "&from=2026-10-05&to=2026-10-05"
	for persona, code := range map[string]int{
		"anonymous": 401, "club_admin": 404, "other_company_member": 404, "platform_admin": 403, "finance_admin": 403,
	} {
		get(persona, pending, code)
	}
	a := actor(t, "company_admin")
	a.MFAVerified = false
	_, err := e.svc.ListOrgPurchaseLines(ctxOf(t, a), a, org("company_a"), orders.PurchaseLineQuery{Fulfillment: orders.FulfillPending})
	problemtest.WantProblem(t, err, 403, "authz.mfa_required")
	for _, query := range []string{"", "?fulfillment_status=fulfilled", pending + "&from=2026-10-05",
		pending + "&to=2026-10-05", pending + "&from=2026-02-29&to=2026-03-03", pending + "&from=2026-10-06&to=2026-10-05",
		pending + "&from=2025-10-04&to=2026-10-05"} {
		get("company_admin", query, 422)
	}
	if items, ok := get("company_admin", marked, 200)["items"].([]any); !ok || len(items) != 0 {
		t.Fatalf("empty marked page = %v", items)
	}
	pageLine := func(body map[string]any) string {
		t.Helper()
		items, _ := body["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("page = %v", body)
		}
		row, _ := items[0].(map[string]any)
		if len(row) != 7 || row["order_id"] != v.Order.ID.String() || row["order_no"] != v.Order.OrderNo ||
			row["order_status"] != "awaiting_payment" || row["fulfillment_status"] != "pending" ||
			row["title_snapshot"] != v.Lines[0].TitleSnapshot || row["placed_at"] != t0.Format(time.RFC3339) {
			t.Fatalf("unexpected line projection = %v", row)
		}
		id, _ := row["line_id"].(string)
		return id
	}
	first := get("company_member", pending+period+"&limit=1", 200)
	next, _ := first["next_cursor"].(string)
	if next == "" {
		t.Fatal("missing cursor")
	}
	second := get("company_member", pending+period+"&cursor="+next, 200)
	ids := []string{v.Lines[0].ID.String(), v.Lines[1].ID.String()}
	slices.Sort(ids)
	if pageLine(first) != ids[1] || pageLine(second) != ids[0] || second["next_cursor"] != nil {
		t.Fatalf("line pagination = %v, %v", first, second)
	}
	for _, query := range []string{pending, marked + period, pending + "&from=2026-10-04&to=2026-10-05"} {
		if body := get("company_admin", query+"&cursor="+next, 422); body["code"] != "page.invalid_cursor" {
			t.Fatalf("foreign cursor = %v", body)
		}
	}
}
