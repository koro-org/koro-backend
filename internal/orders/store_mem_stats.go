package orders

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"
	"uuid"
)

// SalesStats implements StatsStore.
func (m *MemStore) SalesStats(_ context.Context, sellerOrgID uuid.UUID, from, to time.Time) (SalesStats, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sold := map[uuid.UUID]bool{}
	for _, l := range m.lines {
		if l.SellerOrgID == sellerOrgID {
			sold[l.OrderID] = true
		}
	}
	st := SalesStats{ByStatus: map[Status]int{}}
	for id := range sold {
		o, ok := m.orders[id]
		if !ok || o.PlacedAt.Before(from) || !o.PlacedAt.Before(to) {
			continue
		}
		st.ByStatus[o.Status]++
		st.Orders++
	}
	return st, nil
}

// purchaseOrders is the placement scope shared by the counters and the list.
// The caller holds m.mu.
func (m *MemStore) purchaseOrders(orgID uuid.UUID, from, to time.Time) map[uuid.UUID]Order {
	in := map[uuid.UUID]Order{}
	for id, o := range m.orders {
		if o.OrgID == orgID && !o.PlacedAt.Before(from) && o.PlacedAt.Before(to) {
			in[id] = o
		}
	}
	return in
}

// ListPurchaseLines implements Store.
func (m *MemStore) ListPurchaseLines(_ context.Context, orgID uuid.UUID, status Fulfillment, from, to time.Time, after *TimeKey, limit int) ([]PurchaseLine, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	in := m.purchaseOrders(orgID, from, to)
	var rows []PurchaseLine
	for _, l := range m.lines {
		o, ok := in[l.OrderID]
		if !ok || l.OrgID != orgID ||
			l.FulfillmentStatus != status || !openDelivery(o, l) || !before(o.PlacedAt, l.ID, after) {
			continue
		}
		rows = append(rows, PurchaseLine{LineID: l.ID, OrderID: o.ID, OrderNo: o.OrderNo, OrderStatus: o.Status,
			PlacedAt: o.PlacedAt, TitleSnapshot: l.TitleSnapshot, FulfillmentStatus: l.FulfillmentStatus})
	}
	slices.SortFunc(rows, func(a, b PurchaseLine) int {
		return cmp.Or(b.PlacedAt.Compare(a.PlacedAt), compareUUID(b.LineID, a.LineID))
	})
	return rows[:min(limit, len(rows))], nil
}

// PurchaseStats implements StatsStore.
func (m *MemStore) PurchaseStats(_ context.Context, buyerOrgID uuid.UUID, from, to time.Time, limit int) (PurchaseStats, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := PurchaseStats{ByStatus: map[Status]int{}, ByFulfillment: map[Fulfillment]int{}, Events: []EventPurchases{}}
	st.OpenDeliveries = map[Fulfillment]int{}
	in := m.purchaseOrders(buyerOrgID, from, to)
	for _, o := range in {
		st.ByStatus[o.Status]++
		st.Orders++
	}
	type key struct{ event, seller uuid.UUID }
	byEvent := map[key]*EventPurchases{}
	orderSeen := map[key]map[uuid.UUID]bool{}
	for _, l := range m.lines {
		o, ok := in[l.OrderID]
		if !ok || l.OrgID != buyerOrgID || l.Dropped() {
			continue
		}
		if l.PayeeID != nil {
			st.ByFulfillment[l.FulfillmentStatus]++
			if openDelivery(o, l) {
				st.OpenDeliveries[l.FulfillmentStatus]++
			}
			st.Lines++
		}
		if l.EventID == nil {
			continue
		}
		k := key{*l.EventID, l.SellerOrgID}
		e := byEvent[k]
		if e == nil {
			e = &EventPurchases{EventID: k.event, SellerOrgID: k.seller, ByStatus: map[Status]int{},
				ByFulfillment: map[Fulfillment]int{}, EvidenceFileIDs: []uuid.UUID{}}
			byEvent[k], orderSeen[k] = e, map[uuid.UUID]bool{}
		}
		if !orderSeen[k][o.ID] {
			orderSeen[k][o.ID] = true
			e.Orders++
			e.ByStatus[o.Status]++
		}
		e.Lines++
		e.ByFulfillment[l.FulfillmentStatus]++
		if l.FulfillmentEvidenceFileID != nil {
			e.EvidenceFileIDs = append(e.EvidenceFileIDs, *l.FulfillmentEvidenceFileID)
		}
		if o.PlacedAt.After(e.LastPlacedAt) {
			e.LastPlacedAt = o.PlacedAt
		}
	}
	for _, e := range byEvent {
		slices.SortFunc(e.EvidenceFileIDs, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		st.Events = append(st.Events, *e)
	}
	slices.SortFunc(st.Events, func(a, b EventPurchases) int {
		return cmp.Or(b.LastPlacedAt.Compare(a.LastPlacedAt), strings.Compare(a.EventID.String(), b.EventID.String()),
			strings.Compare(a.SellerOrgID.String(), b.SellerOrgID.String()))
	})
	st.EventCount = len(st.Events)
	if len(st.Events) > limit {
		st.Events = st.Events[:limit]
	}
	return st, nil
}

// SponsoredEvents implements StatsStore.
func (m *MemStore) SponsoredEvents(_ context.Context, buyerOrgID uuid.UUID, eventIDs []uuid.UUID) ([]uuid.UUID, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []uuid.UUID
	for _, l := range m.lines {
		o, ok := m.orders[l.OrderID]
		if !ok || o.OrgID != buyerOrgID || l.OrgID != buyerOrgID || l.EventID == nil || !slices.Contains(eventIDs, *l.EventID) ||
			l.Dropped() || l.FulfillmentStatus == FulfillCancelled ||
			o.Status == StatusCancelled || o.Status == StatusExpired || o.Status == StatusRefunded {
			continue
		}
		if !slices.Contains(out, *l.EventID) {
			out = append(out, *l.EventID)
		}
	}
	return out, nil
}
