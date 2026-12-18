//go:build integration

package payments_test

import (
	"context"
	"strings"
	"testing"
	"uuid"

	"gorm.io/gorm"

	"koro/internal/payments"
	"koro/internal/platform/testutil"
)

// TestListRefundRequests_StatusesReadTheOrgIndexes_Postgres (BE-243): the
// buyer's and the seller's lists with several statuses read their index.
func TestListRefundRequests_StatusesReadTheOrgIndexes_Postgres(t *testing.T) {
	t.Parallel()
	d := testutil.NewDB(t)
	org := uuid.NewV7()
	decided := []payments.RefundRequestStatus{payments.RequestAccepted, payments.RequestRejected, payments.RequestWithdrawn}
	for idx, f := range map[string]payments.RefundRequestFilter{
		"refund_requests_org_idx":    {OrgID: &org, Statuses: decided},
		"refund_requests_seller_idx": {SellerOrgID: &org, Statuses: decided},
	} {
		plan := testutil.Plan(t, d, func(ctx context.Context, orm *gorm.DB) error {
			_, err := payments.NewGormStore(orm).ListRefundRequests(ctx, f, nil, 26)
			return err
		})
		if !strings.Contains(plan, idx) || strings.Contains(plan, "Seq Scan") {
			t.Fatalf("the plan does not read %s:\n%s", idx, plan)
		}
	}
}

// TestListRefundRequests_AdminReadsTheCreatedIndex_Postgres (BE-255): the
// admin list reads every org's requests from refund_requests_created_idx.
// The first page takes them in list order, with decided statuses too: no
// sort.
func TestListRefundRequests_AdminReadsTheCreatedIndex_Postgres(t *testing.T) {
	t.Parallel()
	d := testutil.NewDB(t)
	decided := []payments.RefundRequestStatus{payments.RequestAccepted, payments.RequestRejected}
	for _, c := range []struct {
		name  string
		f     payments.RefundRequestFilter
		after *payments.TimeCursor
	}{
		{name: "first page", f: payments.RefundRequestFilter{Oldest: true}},
		{name: "first page of statuses", f: payments.RefundRequestFilter{Oldest: true, Statuses: decided}},
		{name: "after a cursor", f: payments.RefundRequestFilter{Oldest: true}, after: &payments.TimeCursor{CreatedAt: t0, ID: uuid.NewV7()}},
	} {
		plan := testutil.Plan(t, d, func(ctx context.Context, orm *gorm.DB) error {
			_, err := payments.NewGormStore(orm).ListRefundRequests(ctx, c.f, c.after, 26)
			return err
		})
		if !strings.Contains(plan, "refund_requests_created_idx") || strings.Contains(plan, "Seq Scan") {
			t.Errorf("%s: the plan does not read refund_requests_created_idx:\n%s", c.name, plan)
		}
		// After a cursor the planner may sort the few rows of an empty table.
		if c.after == nil && strings.Contains(plan, "Sort") {
			t.Errorf("%s: the plan sorts:\n%s", c.name, plan)
		}
	}
}
