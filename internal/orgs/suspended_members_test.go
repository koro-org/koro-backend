package orgs_test

import (
	"context"
	"errors"
	"testing"
	"uuid"

	"koro/internal/authz"
	"koro/internal/orgs"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/problem"
)

// setStatus writes an org's status as the platform's suspension or
// reactivation does.
func (e *env) setStatus(t *testing.T, id uuid.UUID, st orgs.Status) {
	t.Helper()
	o, err := e.store.GetOrg(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	o.Status = st
	if _, err := e.store.UpdateOrg(t.Context(), o); err != nil {
		t.Fatal(err)
	}
}

// memberReads are an org's reads of its people.
func (e *env) memberReads(ctx context.Context, a authz.Actor, org, membership uuid.UUID, access orgs.Access) map[string]error {
	_, list := e.svc.ListMembers(ctx, a, org, orgs.MemberQuery{}, access)
	_, one := e.svc.GetMember(ctx, a, org, membership, access)
	return map[string]error{"members": list, "member": one}
}

// TestSuspendedClub_SeesNoMember (BE-251, Q-110): while the platform has
// suspended a club its admin reads no member, join request or invitation:
// 403 orgs.org_suspended, the same for a membership that does not exist (a
// student who left meanwhile is not told apart); nothing is audited as read.
// The path still decides first, platform staff review by break-glass as
// before, and the member's own list and leaving do not change. The
// reactivation alone opens the reads again.
func TestSuspendedClub_SeesNoMember(t *testing.T) {
	t.Parallel()
	for name, sensitive := range map[string]bool{"plain": false, "sensitive": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			ctx := t.Context()
			club := e.club(t, "Askıdaki Kulüp", orgs.JoinOpen, sensitive)
			admin := e.clubAdmin(t, club)
			student := e.student(false)
			m, member := e.join(t, club, student)
			if _, err := e.svc.CreateInvitation(ctx, admin, club, "davetli@ogr.example.edu.tr", authz.MemberMember); err != nil {
				t.Fatal(err)
			}
			reads := func(a authz.Actor, id uuid.UUID) map[string]error {
				out := e.memberReads(ctx, a, club, id, orgs.Access{})
				_, out["invitations"] = e.svc.ListInvitations(ctx, a, club, orgs.InvitationQuery{})
				return out
			}
			open := func(step string) {
				t.Helper()
				for what, err := range reads(admin, m.ID) {
					if err != nil {
						t.Errorf("%s: %s %v, want it open", step, what, err)
					}
				}
			}
			open("active")
			audits := func() int { return len(e.audit.Of(authz.OrgsMemberList)) + len(e.audit.Of(authz.OrgsMemberRead)) }
			audited := audits()

			e.setStatus(t, club, orgs.StatusSuspended)
			for which, id := range map[string]uuid.UUID{"a member": m.ID, "an unknown membership": uuid.NewV7()} {
				for what, err := range reads(admin, id) {
					if !errors.Is(err, orgs.ErrOrgSuspended) {
						t.Errorf("%s: %s %v, want 403 orgs.org_suspended", which, what, err)
					}
				}
			}
			if n := audits(); n != audited {
				t.Errorf("%d audit records of refused reads", n-audited)
			}
			for what, err := range reads(member, m.ID) {
				if !errors.Is(err, authz.ErrForbidden) {
					t.Errorf("a plain member: %s %v, want 403 forbidden", what, err)
				}
			}
			for what, err := range reads(e.student(false), m.ID) {
				if !errors.Is(err, problem.ErrNotFound) {
					t.Errorf("an outsider: %s %v, want 404", what, err)
				}
			}
			for what, err := range e.memberReads(ctx, pad(t), club, m.ID, orgs.Access{Reason: "Askı incelemesi 4711"}) {
				if want := map[bool]error{false: nil, true: problem.ErrNotFound}[sensitive]; !errors.Is(err, want) {
					t.Errorf("platform staff: %s %v, want %v", what, err, want)
				}
			}
			p, err := e.svc.ListMyMemberships(ctx, member, orgs.MyMembershipQuery{})
			if err != nil || len(p.Items) != 1 || p.Items[0].Membership.ID != m.ID {
				t.Errorf("my memberships = %+v, %v", p.Items, err)
			}

			e.setStatus(t, club, orgs.StatusActive)
			open("reactivated")

			// The member leaves during another suspension, as before.
			e.setStatus(t, club, orgs.StatusSuspended)
			if err := e.svc.LeaveMembership(ctx, member, m.ID); err != nil {
				t.Errorf("leaving a suspended club: %v", err)
			}
		})
	}
}

// TestSuspendedUniversityAndCompany_Members (BE-251): a suspended
// university reads no member either (Q-110); a suspended company still
// reads its own staff and invitations (BE-245: its members are no
// students).
func TestSuspendedUniversityAndCompany_Members(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	uni, err := e.svc.Create(ctx, orgs.CreateOrg{Kind: orgs.KindUniversity, Name: "Askı Üniversitesi"})
	if err != nil {
		t.Fatal(err)
	}
	company, owner := e.activeCompany(t, "Askıdaki Şirket")
	for _, c := range []struct {
		org  uuid.UUID
		who  authz.Actor
		want error
	}{
		{uni, e.member(t, uni, authz.MemberUniversityRep), orgs.ErrOrgSuspended},
		{company.Org.ID, owner, nil},
	} {
		m, err := e.store.LockActiveMember(ctx, c.org, c.who.UserID)
		if err != nil {
			t.Fatal(err)
		}
		for _, st := range []orgs.Status{orgs.StatusActive, orgs.StatusSuspended} {
			e.setStatus(t, c.org, st)
			want := c.want
			if st == orgs.StatusActive {
				want = nil
			}
			for what, err := range e.memberReads(ctx, c.who, c.org, m.ID, orgs.Access{}) {
				if !errors.Is(err, want) {
					t.Errorf("%s %s: %s %v, want %v", st, m.OrgKind, what, err, want)
				}
			}
		}
	}
	if _, err := e.svc.ListInvitations(ctx, owner, company.Org.ID, orgs.InvitationQuery{}); err != nil {
		t.Errorf("a suspended company's invitations: %v", err)
	}
}

// TestSuspendedClub_ReplayedWriteShowsNobody (BE-251): the answer of an
// approval or a role change names the member and its replay reads the name
// again: a replay during the suspension is refused as the write itself
// would be.
func TestSuspendedClub_ReplayedWriteShowsNobody(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	club := e.club(t, "Tekrar Kulübü", orgs.JoinApproval, false)
	admin := e.clubAdmin(t, club)
	asked, err := e.svc.JoinClub(t.Context(), e.student(false), club, "")
	if err != nil {
		t.Fatal(err)
	}
	promoted := e.student(false)
	pm, err := e.svc.JoinClub(t.Context(), promoted, club, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.ApproveJoinRequest(t.Context(), admin, club, pm.ID); err != nil {
		t.Fatal(err)
	}
	key := func(v string) context.Context {
		return idempotency.WithKey(t.Context(), idempotency.Key{Scope: admin.UserID.String() + ":" + v, Value: v, Status: 200})
	}
	for _, step := range []struct {
		status orgs.Status
		want   error
	}{{orgs.StatusActive, nil}, {orgs.StatusActive, nil}, {orgs.StatusSuspended, orgs.ErrOrgSuspended}, {orgs.StatusActive, nil}} {
		e.setStatus(t, club, step.status)
		if _, err := e.svc.ApproveJoinRequest(key("onay"), admin, club, asked.ID); !errors.Is(err, step.want) {
			t.Errorf("%s: approval %v, want %v", step.status, err, step.want)
		}
		if _, err := e.svc.ChangeMemberRole(key("rol"), admin, club, pm.ID, authz.MemberClubAdmin); !errors.Is(err, step.want) {
			t.Errorf("%s: role change %v, want %v", step.status, err, step.want)
		}
	}
}
