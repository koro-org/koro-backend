package payments

import (
	"context"
	"errors"
	"fmt"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/orders"
)

// The party rule of finance's decisions (BE-229, Q-77; T-445): a finance or
// platform admin who belongs to the buying or the selling org of the money
// decides nothing about it and sees none of its IBANs (403 forbidden,
// recorded as denied with the reason org_member). authz owns the rule (the
// policy's impartial) and audit the question with its record
// (audit.CanDecide); this file says which orgs a row names, read from the
// order and its lines (06 H-38), never from the org_id copies:
//
//	a refund, a payment, a matched transfer   the buyer and the sellers (orderOrgs)
//	a refund request                          the buyer and the line's seller (requestResource)
//	a receivable collection                   the seller whose payee owes the money
//	its transfer                              that seller, and the org whose account paid it
//	                                          (parties.StakeholderOrgs; BE-254)
//	any other transfer, Koro's own accounts   none
//
// Every decision asks it once the row is read and before any proof, and so
// do the downloads of the money's documents: a transfer's receipt and a
// refund request's evidence (BE-254). The queues and the details stay
// readable (BE-208).

// orderOrgs are the orgs on both sides of an order's money: the buyer, and
// the sellers of its lines (of line alone when it is one of them).
type orderOrgs struct {
	buyer   uuid.UUID
	sellers []uuid.UUID
}

// all returns both sides.
func (o orderOrgs) all() []uuid.UUID { return append([]uuid.UUID{o.buyer}, o.sellers...) }

// orderOrgsOf reads the parties of an order (orders.ErrNotFound without it).
func (s *service) orderOrgsOf(ctx context.Context, orderID uuid.UUID, line *uuid.UUID) (orderOrgs, error) {
	o, lines, err := s.d.Orders.ForBilling(ctx, orderID)
	if err != nil {
		return orderOrgs{}, err
	}
	out := orderOrgs{buyer: o.OrgID}
	for _, l := range lines {
		if line != nil && l.ID == *line {
			return orderOrgs{buyer: o.OrgID, sellers: []uuid.UUID{l.SellerOrgID}}, nil
		}
		out.sellers = append(out.sellers, l.SellerOrgID)
	}
	return out, nil
}

// canDecide asks the party rule of act on r (audit.CanDecide).
func (s *service) canDecide(ctx context.Context, a authz.Actor, act authz.Action, r authz.Resource, refused audit.Event) error {
	return audit.CanDecide(ctx, s.d.Audit, a, act, r, refused)
}

// decidesOrder asks the party rule of act on the money of an order (of one
// of its lines). An order that does not exist has no parties: the operation
// itself answers it.
func (s *service) decidesOrder(ctx context.Context, a authz.Actor, act authz.Action, orderID uuid.UUID, line *uuid.UUID, refused audit.Event) error {
	orgs, err := s.orderOrgsOf(ctx, orderID, line)
	switch {
	case errors.Is(err, orders.ErrNotFound):
		return nil
	case err != nil:
		return err
	}
	return s.canDecide(ctx, a, act, authz.DecisionResource(orderID, orgs.all()...), refused)
}

// refundOf reads refund id (404) and its authz view with both sides.
func (s *service) refundOf(ctx context.Context, id uuid.UUID) (Refund, orderOrgs, error) {
	r, err := s.d.Store.GetRefund(ctx, id, false)
	if err != nil {
		return Refund{}, orderOrgs{}, err
	}
	orgs, err := s.orderOrgsOf(ctx, r.OrderID, r.OrderLineID)
	return r, orgs, err
}

// decidesRefund reads a refund (404) and asks the party rule of act, an
// action of the admin surface; op names the operation of an action that has
// more than one ("" otherwise).
func (s *service) decidesRefund(ctx context.Context, a authz.Actor, act authz.Action, id uuid.UUID, op string) (Refund, error) {
	r, orgs, err := s.refundOf(ctx, id)
	if err != nil {
		return Refund{}, err
	}
	return r, s.canDecide(ctx, a, act, authz.DecisionResource(r.ID, orgs.all()...), denied(act, authz.TypeRefund, &r.ID, nil, operation(op)))
}

// decidesTransfer asks the party rule of act on a transfer: the parties of
// the order it paid, or those of the debt it was claimed for: the seller and
// the org whose account the payee paid it from, whose IBAN the transfer and
// its receipt show (BE-254). A transfer that pays nothing yet (or goes back
// to its sender) names no org.
func (s *service) decidesTransfer(ctx context.Context, a authz.Actor, act authz.Action, t IncomingTransfer, op string) error {
	ev := denied(act, authz.TypeIncomingTransfer, &t.ID, nil, operation(op))
	if t.MatchedOrderID != nil {
		return s.decidesOrder(ctx, a, act, *t.MatchedOrderID, nil, ev)
	}
	c, found, err := s.d.Store.CollectionOfTransfer(ctx, t.ID)
	if err != nil || !found {
		return err
	}
	if s.d.Payees == nil {
		return ErrUnavailable
	}
	orgs, err := s.d.Payees.StakeholderOrgs(ctx, c.PayeeID)
	if err != nil {
		return fmt.Errorf("payments: payee of receivable collection %s: %w", c.ID, err)
	}
	return s.canDecide(ctx, a, act, authz.DecisionResource(t.ID, append(orgs, c.OrgID)...), ev)
}

// operation is the metadata of a denied record that names op.
func operation(op string) map[string]any {
	if op == "" {
		return nil
	}
	return map[string]any{"operation": op}
}

// The party rule in the operation descriptions.
var (
	moneyParty = audit.PartyNote("the buying or the selling organization of the money")
	debtParty  = audit.PartyNote("the organization whose payee owes the money")
	// transferParty: the transfer that pays an order or a payee's debt.
	transferParty = audit.PartyNote("the buying or the selling organization of the money (of a payee's debt: the selling " +
		"organization, or the one whose account the payee is paid in)")
)
