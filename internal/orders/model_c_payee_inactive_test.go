package orders_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"koro/internal/authz"
	"koro/internal/orders"
	"koro/internal/parties"
	"koro/internal/platform/problem/problemtest"
)

// TestModelC_InactivePayeeHasNoInstructions (BE-323): a payee that may not
// be paid now (suspended, closed or outside its validity) gets no direct
// transfer, although its bank account is still approved. getOrder answers
// unavailable, the payment instructions 409 catalog.payee_not_active, and
// neither discloses nor audits an account. The transfers stay all or
// nothing: the order's other payee is not shown alone.
func TestModelC_InactivePayeeHasNoInstructions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		mut  func(*parties.Payee)
	}{
		{"suspended", func(p *parties.Payee) { p.Status = parties.PayeeSuspended }},
		{"closed", func(p *parties.Payee) { p.Status = parties.PayeeClosed }},
		{"never verified", func(p *parties.Payee) { p.Status = parties.PayeePendingVerification }},
		{"validity elapsed", func(p *parties.Payee) { p.ValidTo = ptr(t0) }},
		{"validity not started", func(p *parties.Payee) { p.ValidFrom = t0.Add(time.Hour) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			o, b := e.directOrder(t)
			active := e.payees.m[b]
			py := active
			tc.mut(&py)
			e.payees.m[b] = py
			buyer := actor(t, "company_admin")
			v, err := e.svc.GetOrder(ctxOf(t, buyer), buyer, o.ID)
			if err != nil || v.DirectStatus != orders.DirectUnavailable || len(v.Lines) != 2 {
				t.Fatalf("GetOrder: status=%q lines=%d err=%v, want the whole order, unavailable", v.DirectStatus, len(v.Lines), err)
			}
			ins, err := e.svc.PaymentInstructions(ctxOf(t, buyer), buyer, o.ID)
			problemtest.WantProblem(t, err, http.StatusConflict, "catalog.payee_not_active")
			if len(ins.DirectPayments) != 0 || ins.IBAN != "" {
				t.Fatalf("a refused read carries instructions: %d direct", len(ins.DirectPayments))
			}
			if n := len(e.audit.Of(authz.OrdersOrderPaymentInstructions)); n != 0 {
				t.Fatalf("a refused read was audited as an account access: %d", n)
			}
			// Active again: the instructions come back, audited once.
			e.payees.m[b] = active
			ins, err = e.svc.PaymentInstructions(ctxOf(t, buyer), buyer, o.ID)
			if err != nil || len(ins.DirectPayments) != 2 {
				t.Fatalf("active again: direct=%d err=%v", len(ins.DirectPayments), err)
			}
			if n := len(e.audit.Of(authz.OrdersOrderPaymentInstructions)); n != 1 {
				t.Fatalf("access audit=%d, want 1", n)
			}
		})
	}
}

// TestModelC_InactivePayeeHTTP (BE-323): the same over HTTP: no response
// of the buyer's order reads carries a payee account while a payee is
// suspended.
func TestModelC_InactivePayeeHTTP(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	o, b := e.directOrder(t)
	e.payees.set(b, parties.PayeeSuspended)
	app := newHTTP(t, e)
	path := "/api/v1/orders/" + o.ID.String()
	rec, body := call(t, app, "company_admin", http.MethodGet, path, nil, nil)
	if rec.Code != http.StatusOK || body["direct_payments_status"] != "unavailable" || body["order_no"] != o.OrderNo {
		t.Fatalf("getOrder: %d %s", rec.Code, rec.Body)
	}
	rec, body = call(t, app, "company_admin", http.MethodGet, path+"/payment-instructions", nil, nil)
	if rec.Code != http.StatusConflict || body["code"] != "catalog.payee_not_active" {
		t.Fatalf("instructions: %d %s", rec.Code, rec.Body)
	}
	orgPath := "/api/v1/orgs/" + o.OrgID.String()
	for _, p := range []string{path, path + "/payment-instructions", orgPath + "/orders", orgPath + "/purchase-lines?status=pending"} {
		for _, who := range []string{"company_admin", "company_member"} {
			if rec, _ := call(t, app, who, http.MethodGet, p, nil, nil); strings.Contains(rec.Body.String(), payeeIBAN1) {
				t.Errorf("%s %s carries the payee's account", who, p)
			}
		}
	}
}
