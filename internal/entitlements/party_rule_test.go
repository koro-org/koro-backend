package entitlements_test

import (
	"context"
	"testing"

	"koro/internal/audit"
	"koro/internal/audit/audittest"
	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/entitlements"
)

// TestAdminRights_PartyRefused (BE-229, Q-77; T-445): a platform or finance
// admin who belongs to the company (any role) neither gives it a right nor
// takes one away: 403 forbidden, recorded as denied, nothing written; one
// of another company does both.
func TestAdminRights_PartyRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	org, in := adminGrant("company_a")
	right := e.quota(t, org, entitlements.FeatureTargetedPost, 3)
	for _, name := range []string{"platform_admin", "finance_admin"} {
		for _, role := range []authz.MemberRole{authz.MemberRecruiter, authz.MemberCompanyOwner} {
			party := authztest.Join(actor(t, name), "company_a", role)
			audittest.RefusesParty(t, e.audit, authz.EntitlementsEntitlementGrant, party, audit.Event{OrgID: &org, ResourceType: authz.TypeEntitlement},
				func(ctx context.Context, a authz.Actor) error {
					_, err := e.svc.AdminGrant(ctx, a, org, in)
					return err
				})
			audittest.RefusesParty(t, e.audit, authz.EntitlementsEntitlementRevoke, party,
				audit.Event{OrgID: &org, ResourceType: authz.TypeEntitlement, ResourceID: &right}, func(ctx context.Context, a authz.Actor) error {
					_, err := e.svc.AdminRevoke(ctx, a, right, "Yanlış paket")
					return err
				})
		}
	}
	if rows, err := e.store.List(t.Context(), org, entitlements.ListFilter{}, nil, 10); err != nil || len(rows) != 1 || rows[0].Status != entitlements.StatusActive {
		t.Fatalf("rights after the refusals = %+v, %v", rows, err)
	}
	other := authztest.Join(actor(t, "platform_admin"), "company_b", authz.MemberCompanyAdmin)
	if _, err := e.svc.AdminGrant(t.Context(), other, org, in); err != nil {
		t.Fatalf("a member of another company grants: %v", err)
	}
	if _, err := e.svc.AdminRevoke(t.Context(), other, right, "Yanlış paket"); err != nil {
		t.Fatalf("a member of another company revokes: %v", err)
	}
}
