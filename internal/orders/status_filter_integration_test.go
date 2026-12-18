//go:build integration

package orders_test

import (
	"context"
	"strings"
	"testing"
	"uuid"

	"gorm.io/gorm"

	"koro/internal/orders"
	"koro/internal/platform/testutil"
)

// TestListOrgOrders_StatusesReadTheOrgIndex_Postgres (BE-243): several
// statuses are a filter on the rows orders_org_idx gives in list order, as
// one status is, on the first page and after a cursor.
func TestListOrgOrders_StatusesReadTheOrgIndex_Postgres(t *testing.T) {
	t.Parallel()
	d := testutil.NewDB(t)
	for _, after := range []*orders.TimeKey{nil, {At: t0, ID: uuid.NewV7()}} {
		plan := testutil.Plan(t, d, func(ctx context.Context, orm *gorm.DB) error {
			_, err := orders.NewGormStore(orm).ListOrgOrders(ctx, uuid.NewV7(), orders.OrderFilter{
				Statuses: []orders.Status{orders.StatusRefunded, orders.StatusPartiallyRefunded, orders.StatusDisputed}}, after, 26)
			return err
		})
		if !strings.Contains(plan, "orders_org_idx") || strings.Contains(plan, "Seq Scan") {
			t.Fatalf("cursor %v: the plan does not read orders_org_idx:\n%s", after != nil, plan)
		}
	}
}

// TestListOrders_ReadsThePlacedIndex_Postgres (BE-255): the admin list reads
// every org's orders from orders_placed_idx. The first page takes them in
// list order, with statuses too: no sort.
func TestListOrders_ReadsThePlacedIndex_Postgres(t *testing.T) {
	t.Parallel()
	d := testutil.NewDB(t)
	closed := []orders.Status{orders.StatusRefunded, orders.StatusDisputed}
	for _, c := range []struct {
		name  string
		f     orders.OrderFilter
		after *orders.TimeKey
	}{
		{name: "first page"},
		{name: "first page of statuses", f: orders.OrderFilter{Statuses: closed}},
		{name: "after a cursor", after: &orders.TimeKey{At: t0, ID: uuid.NewV7()}},
	} {
		plan := testutil.Plan(t, d, func(ctx context.Context, orm *gorm.DB) error {
			_, err := orders.NewGormStore(orm).ListOrders(ctx, c.f, c.after, 26)
			return err
		})
		if !strings.Contains(plan, "orders_placed_idx") || strings.Contains(plan, "Seq Scan") {
			t.Errorf("%s: the plan does not read orders_placed_idx:\n%s", c.name, plan)
		}
		// After a cursor the planner may sort the few rows of an empty table.
		if c.after == nil && strings.Contains(plan, "Sort") {
			t.Errorf("%s: the plan sorts:\n%s", c.name, plan)
		}
	}
}
