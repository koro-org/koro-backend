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
