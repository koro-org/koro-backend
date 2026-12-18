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
