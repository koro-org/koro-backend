package directory_test

import (
	"context"
	"errors"
	"testing"
	"uuid"

	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/orgs"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/problem"
)

func (e *env) setStatus(t *testing.T, org uuid.UUID, st orgs.Status) {
	t.Helper()
	o, err := e.orgsMem.GetOrg(t.Context(), org)
	if err != nil {
		t.Fatal(err)
	}
	o.Status = st
	if _, err := e.orgsMem.UpdateOrg(t.Context(), o); err != nil {
		t.Fatal(err)
	}
}

// claimCalls are what a reviewer does with a claim.
func (w claimWorld) claimCalls(ctx context.Context, a authz.Actor, id uuid.UUID) map[string]error {
	_, list := w.svc.AdminListClubClaims(ctx, a, directory.AdminClaimQuery{})
	_, get := w.svc.AdminGetClubClaim(ctx, a, id)
	_, decide := w.svc.AdminDecideClubClaim(ctx, a, id, directory.ClaimDecision{Decision: directory.ClaimRejected})
	return map[string]error{"list": list, "get": get, "decide": decide}
}

// TestSuspendedUniversity_SeesNoClaimant (BE-251, Q-110): a claim names the
// student who made it. While the platform has suspended a university its
// representative neither lists, reads nor decides the claims of its clubs
// (403 orgs.org_suspended, the same for an unknown claim) and nothing is
// audited as read. Platform staff and the claimant go on as before; the
// reactivation alone gives the queue back.
func TestSuspendedUniversity_SeesNoClaimant(t *testing.T) {
	t.Parallel()
	w := newClaimWorld(t)
	ctx := t.Context()
	rep, student := w.rep(t, w.uni), w.student(t, w.uni, false)
	c := w.claim(t, student, w.club.Club.OrgID)
	reads := len(w.audit.Of(authz.DirectoryClubClaimList))

	w.setStatus(t, w.uni.OrgID, orgs.StatusSuspended)
	for which, id := range map[string]uuid.UUID{"the claim": c.ID, "an unknown claim": uuid.NewV7()} {
		for what, err := range w.claimCalls(ctx, rep, id) {
			if !errors.Is(err, orgs.ErrOrgSuspended) {
				t.Errorf("%s: %s %v, want 403 orgs.org_suspended", which, what, err)
			}
		}
	}
	if _, err := w.svc.AdminListClubClaims(ctx, rep, directory.AdminClaimQuery{UniversityOrg: &w.uni.OrgID}); !errors.Is(err, orgs.ErrOrgSuspended) {
		t.Errorf("the university's own panel: %v, want 403 orgs.org_suspended", err)
	}
	if n := len(w.audit.Of(authz.DirectoryClubClaimList)); n != reads {
		t.Errorf("%d audit records of refused reads", n-reads)
	}
	for what, err := range w.claimCalls(ctx, student, c.ID) {
		if !errors.Is(err, authz.ErrForbidden) {
			t.Errorf("a student: %s %v, want 403 forbidden", what, err)
		}
	}
	if v, err := w.svc.AdminGetClubClaim(ctx, pad(t), c.ID); err != nil || v.Claimant == nil {
		t.Errorf("platform staff = %+v, %v", v, err)
	}
	if p, err := w.svc.ListMyClubClaims(ctx, student, nil, 10); err != nil || len(p.Items) != 1 {
		t.Errorf("my claims = %+v, %v", p.Items, err)
	}

	w.setStatus(t, w.uni.OrgID, orgs.StatusActive)
	for what, err := range w.claimCalls(ctx, rep, c.ID) {
		if err != nil {
			t.Errorf("reactivated: %s %v, want it open", what, err)
		}
	}
}

// TestSuspendedUniversity_RepOfTwo (BE-251): the representative of two
// universities keeps the queue of the active one; a claim of the suspended
// one is refused, also when a decision made before is replayed.
func TestSuspendedUniversity_RepOfTwo(t *testing.T) {
	t.Parallel()
	w := newClaimWorld(t)
	ctx := t.Context()
	rep, second := w.rep(t, w.uni), w.rep(t, w.other)
	rep.Memberships = append(rep.Memberships, second.Memberships...)
	otherClub := w.env.club(t, w.other, "Öteki Kulüp", directory.CategoryHobby).Club.OrgID
	here := w.claim(t, w.student(t, w.uni, false), w.club.Club.OrgID)
	decided := w.claim(t, w.student(t, w.uni, false), w.club.Club.OrgID)
	there := w.claim(t, w.student(t, w.other, false), otherClub)
	key := idempotency.WithKey(ctx, idempotency.Key{Scope: rep.UserID.String() + ":karar", Value: "karar", Status: 200})
	reject := func() error {
		_, err := w.svc.AdminDecideClubClaim(key, rep, decided.ID, directory.ClaimDecision{Decision: directory.ClaimRejected})
		return err
	}
	for range 2 { // the decision and its replay
		if err := reject(); err != nil {
			t.Fatal(err)
		}
	}
	if p, err := w.svc.AdminListClubClaims(ctx, rep, directory.AdminClaimQuery{}); err != nil || len(p.Items) != 2 {
		t.Fatalf("both queues = %+v, %v", p.Items, err)
	}

	w.setStatus(t, w.uni.OrgID, orgs.StatusSuspended)
	p, err := w.svc.AdminListClubClaims(ctx, rep, directory.AdminClaimQuery{})
	if err != nil || len(p.Items) != 1 || p.Items[0].Claim.ID != there.ID {
		t.Errorf("queue = %+v, %v; want only the active university's claim", p.Items, err)
	}
	if _, err := w.svc.AdminGetClubClaim(ctx, rep, there.ID); err != nil {
		t.Errorf("the active university's claim: %v", err)
	}
	if _, err := w.svc.AdminGetClubClaim(ctx, rep, here.ID); !errors.Is(err, orgs.ErrOrgSuspended) {
		t.Errorf("the suspended university's claim: %v, want 403 orgs.org_suspended", err)
	}
	if _, err := w.svc.AdminDecideClubClaim(ctx, rep, here.ID, approveIn()); !errors.Is(err, orgs.ErrOrgSuspended) {
		t.Errorf("a decision for the suspended university: %v, want 403 orgs.org_suspended", err)
	}
	if err := reject(); !errors.Is(err, orgs.ErrOrgSuspended) {
		t.Errorf("a replayed decision: %v, want 403 orgs.org_suspended", err)
	}
	if got, err := w.mem.GetClaim(ctx, here.ID); err != nil || got.Status != directory.ClaimPending {
		t.Errorf("the refused claim = %+v, %v", got, err)
	}
	if _, err := w.svc.AdminGetClubClaim(ctx, rep, uuid.NewV7()); !errors.Is(err, problem.ErrNotFound) {
		t.Errorf("an unknown claim: %v, want 404", err)
	}
}
