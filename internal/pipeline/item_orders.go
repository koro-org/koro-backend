package pipeline

import (
	"context"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/orders"
)

// OrderRef is an order linked to a record, as its card shows it (design
// §5.1 getPipelineItem: the company's admins only).
type OrderRef struct {
	ID          uuid.UUID
	OrderNo     string
	Status      string
	TotalAmount int64
	Currency    string
	PlacedAt    time.Time
}

func orderRef(o orders.Order) OrderRef {
	return OrderRef{ID: o.ID, OrderNo: o.OrderNo, Status: string(o.Status), TotalAmount: o.TotalAmount, Currency: o.Currency,
		PlacedAt: o.PlacedAt.UTC()}
}

// linkedOrders returns the orders of a record for the company's admins,
// nil for anyone else (the field is left out, k40). The gate is
// orders.order.create (k25: cma), as the calendar's sponsored mark
// (BE-287): design K1 keeps the order facts to the admins, while
// orders.order.list also grants the recruiter. The orders are the
// company's orders at the record's event (listOrgOrders event_id), or
// those its order_placed lines name for a record without an event (a
// club-level one, a deleted event), each read with the caller's own read
// (orders' authz).
func (s *service) linkedOrders(ctx context.Context, a authz.Actor, it Item) (*[]OrderRef, error) {
	co, err := s.d.Orgs.Get(ctx, it.OrgID)
	if err != nil {
		return nil, err
	}
	admin := authz.Can(ctx, a, authz.OrdersOrderCreate, authz.OrgResource(co.ID, string(co.Kind), string(co.Status))) == nil
	if !admin {
		return nil, nil
	}
	out := []OrderRef{}
	if it.EventID != nil {
		p, err := s.d.Orders.ListOrgOrders(ctx, a, it.OrgID, orders.ListQuery{EventID: it.EventID, Limit: maxLinkedOrders})
		switch {
		case hidden(err):
			return nil, nil
		case err != nil:
			return nil, err
		}
		for _, o := range p.Items {
			out = append(out, orderRef(o))
		}
		return &out, nil
	}
	ids, err := s.links().ActivityRefs(ctx, it.OrgID, it.ID, ActivityOrderPlaced, maxLinkedOrders)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		v, err := s.d.Orders.GetOrder(ctx, a, id)
		switch {
		case hidden(err):
			continue
		case err != nil:
			return nil, err
		case v.Order.OrgID != it.OrgID:
			continue
		}
		out = append(out, orderRef(v.Order))
	}
	return &out, nil
}
