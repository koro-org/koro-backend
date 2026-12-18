package orders_test

import (
	"context"
	"testing"

	"koro/internal/audit"
	"koro/internal/audit/audittest"
	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/orders"
)

// TestOrders_PartyDecidesNothing (BE-229, Q-77; T-445): staff who belong to
// the buying or to the selling org of an order, or to the one whose account
// the seller is paid in (BE-256), neither cancel it, mark its
// line delivered, replace the evidence nor resolve its dispute as staff: 403
// forbidden, recorded as denied under the org they belong to. They still
// read the order, and act with their membership where it allows them: the
// buyer's admin cancels, the seller's club_admin marks. Staff of neither
// org decide.
func TestOrders_PartyDecidesNothing(t *testing.T) {
	t.Parallel()
	pad := actor(t, "platform_admin")
	for _, side := range []struct {
		org  string
		role authz.MemberRole
	}{{"company_a", authz.MemberRecruiter}, {"club_a", authz.MemberMember}, {"uni_a", authz.MemberUniversityRep}} {
		t.Run(side.org, func(t *testing.T) {
			t.Parallel()
			e, scope, party := newEnv(t), org(side.org), authztest.Join(pad, side.org, side.role)
			e.payees.into = ptr(org("uni_a"))
			open := e.placeOne(t).Order.ID
			audittest.RefusesParty(t, e.audit, authz.OrdersOrderCancel, party,
				audit.Event{OrgID: &scope, ResourceType: authz.TypeOrder, ResourceID: &open}, func(ctx context.Context, a authz.Actor) error {
					_, err := e.svc.CancelOrder(ctx, a, open, "Vazgeçildi")
					return err
				})
			if o := e.order(t, open); o.Status != orders.StatusAwaitingPayment {
				t.Fatalf("order after the refusal = %s", o.Status)
			}
			if _, err := e.svc.GetOrder(ctxOf(t, party), party, open); err != nil {
				t.Fatalf("a party reads the order as staff: %v", err)
			}

			l := e.paidLine(t)
			onLine := func(op string) audit.Event {
				ev := audit.Event{OrgID: &scope, ResourceType: authz.TypeOrderLine, ResourceID: &l.ID,
					Metadata: map[string]any{"order_id": l.OrderID.String()}}
				if op != "" {
					ev.Metadata["operation"] = op
				}
				return ev
			}
			audittest.RefusesParty(t, e.audit, authz.OrdersLineMarkFulfilled, party, onLine("mark"), func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.MarkLineFulfilled(ctx, a, l.ID, orders.MarkInput{Note: "Teslim edildi"})
				return err
			})
			file := e.evidenceFile(t, "club_a", "club_admin", nil)
			if _, err := e.markWith(t, "club_admin", l.ID, file); err != nil {
				t.Fatal(err)
			}
			e.rejectFile(t, file)
			fresh := e.evidenceFile(t, "club_a", "club_admin", nil)
			audittest.RefusesParty(t, e.audit, authz.OrdersLineMarkFulfilled, party, onLine("replace_evidence"), func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.ReplaceLineEvidence(ctx, a, l.ID, fresh)
				return err
			})
			buyer := actor(t, "company_admin")
			if _, err := e.svc.DisputeLine(ctxOf(t, buyer), buyer, l.ID, "Stant kurulmadı"); err != nil {
				t.Fatal(err)
			}
			for _, outcome := range []string{orders.OutcomeFulfilled, orders.OutcomeRefund} {
				audittest.RefusesParty(t, e.audit, authz.OrdersLineResolveDispute, party, onLine(""), func(ctx context.Context, a authz.Actor) error {
					_, err := e.svc.AdminResolveDispute(ctx, a, l.ID, orders.ResolveInput{Outcome: outcome, Note: "Bakıldı"})
					return err
				})
			}
			if got := e.line(t, l.ID); got.FulfillmentStatus != orders.FulfillDisputed {
				t.Fatalf("line after the refusals = %s", got.FulfillmentStatus)
			}
			if _, err := e.svc.AdminResolveDispute(ctxOf(t, pad), pad, l.ID, orders.ResolveInput{Outcome: orders.OutcomeRefund, Note: "Stant yoktu"}); err != nil {
				t.Fatalf("staff of neither org resolve: %v", err)
			}
		})
	}

	e := newEnv(t)
	e.payees.into = ptr(org("uni_a"))
	open, l := e.placeOne(t).Order.ID, e.paidLine(t)
	buyer := authztest.Join(pad, "company_a", authz.MemberCompanyAdmin)
	if _, err := e.svc.CancelOrder(ctxOf(t, buyer), buyer, open, "Vazgeçtik"); err != nil {
		t.Fatalf("the buyer's admin cancels: %v", err)
	}
	if ev := e.audit.OfOutcome(authz.OrdersOrderCancel, audit.Success); len(ev) != 1 || ev[0].Metadata["cause"] != orders.CancelByBuyer {
		t.Fatalf("cancelled as = %+v, want the buyer", ev)
	}
	seller := authztest.Join(pad, "club_a", authz.MemberClubAdmin)
	if _, err := e.svc.MarkLineFulfilled(ctxOf(t, seller), seller, l.ID, orders.MarkInput{Note: "Stant kuruldu"}); err != nil {
		t.Fatalf("the seller's club_admin marks: %v", err)
	}
}

// TestOrders_PartyNeedsThePayee (BE-256): staff decide on an order only when
// the payees say whose account its money lands in (an unreadable payee is an
// error and changes nothing); the seller's and the buyer's own admins act with
// their membership, which does not depend on it.
func TestOrders_PartyNeedsThePayee(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	open, l := e.placeOne(t).Order.ID, e.paidLine(t)
	e.payees.mu.Lock()
	clear(e.payees.m)
	e.payees.mu.Unlock()
	pad := actor(t, "platform_admin")
	if _, err := e.svc.CancelOrder(ctxOf(t, pad), pad, open, "Vazgeçildi"); err == nil {
		t.Fatal("staff cancelled an order whose payee cannot be read")
	}
	if _, err := e.svc.MarkLineFulfilled(ctxOf(t, pad), pad, l.ID, orders.MarkInput{}); err == nil {
		t.Fatal("staff marked a line whose payee cannot be read")
	}
	if o := e.order(t, open); o.Status != orders.StatusAwaitingPayment {
		t.Fatalf("order after the refusal = %s", o.Status)
	}
	buyer, seller := actor(t, "company_admin"), actor(t, "club_admin")
	if _, err := e.svc.CancelOrder(ctxOf(t, buyer), buyer, open, "Vazgeçtik"); err != nil {
		t.Fatalf("the buyer's admin cancels: %v", err)
	}
	if _, err := e.svc.MarkLineFulfilled(ctxOf(t, seller), seller, l.ID, orders.MarkInput{Note: "Stant kuruldu"}); err != nil {
		t.Fatalf("the seller's admin marks: %v", err)
	}
}
