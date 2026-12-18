package directory_test

import (
	"context"
	"testing"
	"uuid"

	"koro/internal/audit"
	"koro/internal/audit/audittest"
	"koro/internal/authz"
	"koro/internal/directory"
)

// TestDecideClaim_PartyRefused (BE-229, Q-77; T-445): a platform admin who
// belongs to the claimed club (any role) does not decide who runs it: 403
// forbidden for both decisions, recorded as denied without the claimant and
// without the club's scope (a sensitive club's marked), the claim still
// pending and nobody granted club_admin. They still read the claim; a
// platform admin who belongs to another club decides.
func TestDecideClaim_PartyRefused(t *testing.T) {
	t.Parallel()
	w := newClaimWorld(t)
	join := func(club uuid.UUID, role authz.MemberRole) authz.Actor {
		a := pad(t)
		a.Memberships = []authz.Membership{{OrgID: club, OrgKind: authz.OrgClub, Role: role}}
		return a
	}
	for _, club := range []directory.ClubView{w.club, w.sens} {
		org := club.Club.OrgID
		stu := w.student(t, w.uni, false)
		c := w.claim(t, stu, org)
		meta := map[string]any{"club_org_id": org.String()}
		if club.Club.IsSensitive {
			meta[audit.MetaSensitive] = true
		}
		for _, role := range []authz.MemberRole{authz.MemberMember, authz.MemberClubAdmin} {
			party := join(org, role)
			for _, d := range []directory.ClaimState{directory.ClaimApproved, directory.ClaimRejected} {
				audittest.RefusesParty(t, w.audit, authz.DirectoryClubClaimDecide, party,
					audit.Event{ResourceType: authz.TypeClubClaim, ResourceID: &c.ID, Metadata: meta}, func(ctx context.Context, a authz.Actor) error {
						_, err := w.svc.AdminDecideClubClaim(ctx, a, c.ID, directory.ClaimDecision{Decision: d})
						return err
					})
			}
			if v, err := w.svc.AdminGetClubClaim(t.Context(), party, c.ID); err != nil || v.Claim.Status != directory.ClaimPending {
				t.Fatalf("a party reads the claim = %+v, %v", v.Claim, err)
			}
		}
		if w.isAdmin(t, org, stu.UserID) {
			t.Fatal("a refused decision granted club_admin")
		}
		other := join(uuid.NewV7(), authz.MemberClubAdmin)
		if _, err := w.svc.AdminDecideClubClaim(t.Context(), other, c.ID, approveIn()); err != nil {
			t.Fatalf("a member of another club decides: %v", err)
		}
	}
}
