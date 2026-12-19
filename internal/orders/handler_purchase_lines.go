package orders

import (
	"context"
	"time"

	"koro/internal/authz"
	"koro/internal/platform/httpx"
	"koro/internal/platform/page"
)

type purchaseLinesInput struct {
	OrgPath
	page.Params
	FulfillmentStatus string `query:"fulfillment_status" required:"true" enum:"pending,marked" doc:"pending: awaiting delivery; marked: awaiting buyer confirmation"`
	From              string `query:"from" format:"date" doc:"First order placement day (YYYY-MM-DD, Europe/Istanbul), inclusive. Supply both dates or neither"`
	To                string `query:"to" format:"date" doc:"Last order placement day (YYYY-MM-DD, Europe/Istanbul), inclusive. At most 366 days"`
}

// PurchaseLineDTO is one seller line counted on the company dashboard.
type PurchaseLineDTO struct {
	LineID            string    `json:"line_id" format:"uuid"`
	OrderID           string    `json:"order_id" format:"uuid"`
	OrderNo           string    `json:"order_no"`
	OrderStatus       string    `json:"order_status"`
	PlacedAt          time.Time `json:"placed_at"`
	TitleSnapshot     string    `json:"title_snapshot"`
	FulfillmentStatus string    `json:"fulfillment_status" enum:"pending,marked"`
}

type purchaseLinesOutput struct {
	Body struct {
		Items      []PurchaseLineDTO `json:"items"`
		NextCursor string            `json:"next_cursor,omitempty"`
	}
}

func (h handler) purchaseLines(ctx context.Context, in *purchaseLinesInput) (*purchaseLinesOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	fp := page.Fingerprint("listOrgPurchaseLines", in.OrgID, in.FulfillmentStatus, in.From, in.To)
	after, err := timeCursor(in.Cursor, sortPlaced, fp)
	if err != nil {
		return nil, err
	}
	p, err := h.svc.ListOrgPurchaseLines(ctx, a, httpx.ParseID(in.OrgID), PurchaseLineQuery{
		Fulfillment: Fulfillment(in.FulfillmentStatus), From: in.From, To: in.To, Limit: in.Limit, After: after,
	})
	if err != nil {
		return nil, err
	}
	out := &purchaseLinesOutput{}
	out.Body.Items = make([]PurchaseLineDTO, len(p.Items))
	for i, l := range p.Items {
		out.Body.Items[i] = PurchaseLineDTO{LineID: l.LineID.String(), OrderID: l.OrderID.String(), OrderNo: l.OrderNo,
			OrderStatus: string(l.OrderStatus), PlacedAt: l.PlacedAt.UTC(), TitleSnapshot: l.TitleSnapshot, FulfillmentStatus: string(l.FulfillmentStatus)}
	}
	if k := p.Next; k != nil {
		out.Body.NextCursor = page.Next(sortPlaced, fp, page.TimeVal(k.At), page.UUIDVal(k.ID))
	}
	return out, nil
}
