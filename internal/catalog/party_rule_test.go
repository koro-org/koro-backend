package catalog_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/audit/audittest"
	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/catalog"
	"koro/internal/identity"
	"koro/internal/platform/problem/problemtest"
)

// TestDecideOffering_PartyRefused (BE-229, Q-77; T-445): a platform admin who
// belongs to the selling club (any role) neither approves nor rejects its
// offering: 403 forbidden, recorded as denied, the offering still waiting.
// One who belongs to the club's university (an approver, not a party) or to
// no org of it decides, unless the club is paid in the university's account
// (BE-256).
func TestDecideOffering_PartyRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.defaultPolicy(t)
	club, pad := org("club_a"), actor(t, "platform_admin")
	v := e.offering(t, "club_admin", "club_a", func(in *catalog.OfferingInput) { in.DefaultPayeeID = &e.payeeA })
	id, cla := v.Offering.ID, actor(t, "club_admin")
	if _, err := e.svc.SubmitOffering(ctxOf(t, cla), cla, id); err != nil {
		t.Fatal(err)
	}
	for _, role := range []authz.MemberRole{authz.MemberMember, authz.MemberClubAdmin} {
		party := authztest.Join(pad, "club_a", role)
		for _, d := range []catalog.Decision{{Approve: true}, {Reason: "Fiyat eksik"}} {
			audittest.RefusesParty(t, e.audit, authz.CatalogOfferingDecide, party,
				audit.Event{OrgID: &club, ResourceType: authz.TypeOffering, ResourceID: &id}, func(ctx context.Context, a authz.Actor) error {
					_, err := e.svc.AdminDecideOffering(ctx, a, id, d)
					return err
				})
		}
	}
	if o, err := e.store.GetOffering(t.Context(), id, false); err != nil || o.Status != catalog.OfferingPendingApproval {
		t.Fatalf("after the refusals = %+v, %v", o, err)
	}
	uni, uniID := authztest.Join(pad, "uni_a", authz.MemberCareerStaff), org("uni_a")
	e.payees.payInto(e.payeeA, uniID)
	for _, d := range []catalog.Decision{{Approve: true}, {Reason: "Fiyat eksik"}} {
		audittest.RefusesParty(t, e.audit, authz.CatalogOfferingDecide, uni,
			audit.Event{OrgID: &uniID, ResourceType: authz.TypeOffering, ResourceID: &id}, func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.AdminDecideOffering(ctx, a, id, d)
				return err
			})
	}
	e.payees.payInto(e.payeeA, org("club_a"))
	if got, err := e.svc.AdminDecideOffering(ctxOf(t, uni), uni, id, catalog.Decision{Approve: true}); err != nil || got.Offering.Status != catalog.OfferingActive {
		t.Fatalf("a member of the approving university decides = %+v, %v", got.Offering, err)
	}
}

// TestCommercePolicy_PartyRefused (BE-229): the commission of one club, or of
// its offering, is neither set nor ended by staff who belong to the club or to
// the university whose account it is paid in (BE-256)
// (403 before the proof, recorded as denied); the default policy, a
// service's and another club's are nobody's of them. A scope that does not
// exist is 422 and an unknown policy 404 before the proof.
func TestCommercePolicy_PartyRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	fin := actor(t, "finance_admin")
	party, paidIn := authztest.Join(fin, "club_a", authz.MemberMember), authztest.Join(fin, "uni_a", authz.MemberCareerStaff)
	e.payees.payInto(e.payeeA, org("uni_a"))
	club, other := org("club_a"), org("club_b")
	offering := e.offering(t, "club_admin", "club_a", func(in *catalog.OfferingInput) { in.DefaultPayeeID = &e.payeeA }).Offering.ID
	in := func(scope catalog.PolicyScope, id *uuid.UUID) catalog.PolicyInput {
		p := catalog.DefaultPolicy(0)
		p.Scope, p.ScopeID = scope, id
		return p
	}
	change := func(id *uuid.UUID, what string) audit.Event {
		return audit.Event{ResourceType: "commerce_policy", ResourceID: id, Metadata: map[string]any{"change": what}}
	}
	for _, s := range []struct {
		scope catalog.PolicyScope
		id    *uuid.UUID
	}{{catalog.ScopeSellerOrg, &club}, {catalog.ScopeOffering, &offering}} {
		p := e.policy(t, s.scope, s.id, 1000, t0.Add(-time.Hour), nil)
		for _, who := range []authz.Actor{party, paidIn} {
			audittest.RefusesParty(t, e.audit, authz.CatalogPolicyManage, who, change(nil, "created"), func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.AdminCreatePolicy(ctx, a, in(s.scope, s.id), identity.ReauthProof{})
				return err
			})
			audittest.RefusesParty(t, e.audit, authz.CatalogPolicyManage, who, change(&p.ID, "closed"), func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.AdminClosePolicy(ctx, a, p.ID, nil, identity.ReauthProof{})
				return err
			})
		}
	}
	if len(e.reauth.calls) != 0 {
		t.Fatal("a party was asked for a proof")
	}
	ctx := ctxOf(t, party)
	for _, open := range []catalog.PolicyInput{in(catalog.ScopeDefault, nil), in(catalog.ScopeService, &e.booth), in(catalog.ScopeSellerOrg, &other)} {
		p, err := e.svc.AdminCreatePolicy(ctx, party, open, proof())
		if err != nil {
			t.Fatalf("%s: %v", open.Scope, err)
		}
		if _, err := e.svc.AdminClosePolicy(ctx, party, p.ID, nil, proof()); err != nil {
			t.Fatalf("close %s: %v", open.Scope, err)
		}
	}
	asked, missing := len(e.reauth.calls), uuid.NewV7()
	_, err := e.svc.AdminCreatePolicy(ctx, party, in(catalog.ScopeSellerOrg, &missing), identity.ReauthProof{})
	problemtest.WantProblem(t, err, 422, "validation_failed")
	_, err = e.svc.AdminClosePolicy(ctx, party, missing, nil, identity.ReauthProof{})
	problemtest.WantErr(t, err, catalog.ErrNotFound)
	if len(e.reauth.calls) != asked {
		t.Fatal("the proof was asked for before the policy was read")
	}
}
