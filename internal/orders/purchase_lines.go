package orders

import (
	"context"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/platform/civil"
	"koro/internal/platform/clock"
	"koro/internal/platform/page"
	"koro/internal/platform/problem"
)

// PurchaseLine is the buyer's delivery list row. The order and the line
// have separate states: an unpaid order may contain several pending lines.
type PurchaseLine struct {
	LineID            uuid.UUID
	OrderID           uuid.UUID
	OrderNo           string
	OrderStatus       Status
	PlacedAt          time.Time
	TitleSnapshot     string
	FulfillmentStatus Fulfillment
}

// PurchaseLinePage is one page of lines in a single fulfilment state.
type PurchaseLinePage struct {
	Items []PurchaseLine
	Next  *TimeKey
}

// PurchaseLineQuery selects either the home to-do window (no dates) or
// a company report period, inclusive Istanbul dates.
type PurchaseLineQuery struct {
	Fulfillment Fulfillment
	From, To    string
	Limit       int
	After       *TimeKey
}

// openDelivery keeps pending lines of unpaid orders and applies the same
// paid-order and refund rules as the seller's mark and buyer's confirmation.
// The SQL list and counters use openDeliverySQL within deliveryScope.
func openDelivery(o Order, l Line) bool {
	if l.Dropped() || l.PayeeID == nil || fullyRefundedService(o, l) {
		return false
	}
	return l.FulfillmentStatus == FulfillPending && o.Status.Open() ||
		l.FulfillmentStatus == FulfillMarked && deliverable(o.Status)
}

func (q PurchaseLineQuery) bounds(now time.Time) (time.Time, time.Time, error) {
	loc := clock.Istanbul()
	if q.From == "" && q.To == "" {
		return TodoSince(), civil.Today(now).AddDays(1).In(loc).UTC(), nil
	}
	from, err := civil.Parse(q.From)
	if err != nil {
		return time.Time{}, time.Time{}, problem.Field("query.from", "must be a date (YYYY-MM-DD)")
	}
	to, err := civil.Parse(q.To)
	if err != nil {
		return time.Time{}, time.Time{}, problem.Field("query.to", "must be a date (YYYY-MM-DD)")
	}
	if from.After(to) || from.AddDays(365).Before(to) {
		return time.Time{}, time.Time{}, problem.Field("query.from", "must start a range of 1 to 366 days")
	}
	return from.In(loc).UTC(), to.AddDays(1).In(loc).UTC(), nil
}

// ListOrgPurchaseLines implements Service (orders.order.list). Pagination
// is by line, even when several results belong to the same order.
func (s *service) ListOrgPurchaseLines(ctx context.Context, a authz.Actor, orgID uuid.UUID, q PurchaseLineQuery) (PurchaseLinePage, error) {
	buyer, err := s.listBuyer(ctx, a, orgID)
	if err != nil {
		return PurchaseLinePage{}, err
	}
	if q.Fulfillment != FulfillPending && q.Fulfillment != FulfillMarked {
		return PurchaseLinePage{}, problem.Field("query.fulfillment_status", "must be pending or marked")
	}
	from, to, err := q.bounds(s.now())
	if err != nil {
		return PurchaseLinePage{}, err
	}
	limit := page.ClampLimit(q.Limit)
	rows, err := s.d.Store.ListPurchaseLines(ctx, buyer, q.Fulfillment, from, to, q.After, limit+1)
	if err != nil {
		return PurchaseLinePage{}, err
	}
	rows, more := page.Cut(rows, limit)
	out := PurchaseLinePage{Items: rows}
	if more {
		last := rows[len(rows)-1]
		out.Next = &TimeKey{At: last.PlacedAt, ID: last.LineID}
	}
	return out, nil
}
