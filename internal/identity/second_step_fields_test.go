package identity_test

import (
	"errors"
	"fmt"
	"testing"
	"uuid"

	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/httpx"
	"koro/internal/platform/token"
)

// TestAdminSearchUsers_SMSStep (BE-315): each row of the search says which
// second step is on, as the account summary does, and never shows a number.
func TestAdminSearchUsers_SMSStep(t *testing.T) {
	t.Parallel()
	e, _ := smsEnv(t)
	s := &staffEnv{env: e}
	admin := s.admin(t, "admin-a@koro.test")
	totpUser, _, _, _ := e.mfaUser(t, "totp@example.com")
	want := map[uuid.UUID][2]bool{ // TOTP, SMS
		e.seededPhone(t, "sms@example.com", testPhone, true).ID:      {false, true},
		e.seededPhone(t, "number@example.com", testPhone2, false).ID: {false, false}, // a verified number alone is no second step
		totpUser.ID:                            {true, false},
		e.activeUser(t, "none@example.com").ID: {false, false},
	}
	p, err := e.svc.SearchUsers(t.Context(), admin, identity.AdminUserQuery{})
	if err != nil {
		t.Fatal(err)
	}
	hasNoSecret(t, "the search", fmt.Sprintf("%+v", p), testPhone, testPhone2)
	seen := 0
	for _, r := range p.Items {
		w, ok := want[r.ID]
		if !ok {
			continue
		}
		seen++
		if got := [2]bool{r.MFAEnabled, r.SMSMFAEnabled}; got != w {
			t.Errorf("%s: totp, sms = %v, want %v", r.Email, got, w)
		}
		v, err := e.svc.AdminUser(t.Context(), admin, r.ID)
		if err != nil || v.SMSMFAEnabled != r.SMSMFAEnabled {
			t.Errorf("%s: search %v, summary %v (%v)", r.Email, r.SMSMFAEnabled, v.SMSMFAEnabled, err)
		}
	}
	if seen != len(want) {
		t.Fatalf("found %d of %d accounts", seen, len(want))
	}
}

// wantRoleRule signs a TOTP user in with the given roles, resolves the actor
// as a request does and checks that getMe's mfa_required_by_role is want and
// that disableTotp refuses for the role exactly then.
func wantRoleRule(t *testing.T, want bool, ms []authz.Membership, roles ...identity.RoleAssignment) {
	t.Helper()
	e := newEnv(t)
	ctx := t.Context()
	u, _, _, codes := e.mfaUser(t, "me@example.com")
	now := e.clk.Now()
	for _, r := range roles {
		r.ID, r.UserID, r.Reason, r.RequestedAt = uuid.NewV7(), u.ID, "bootstrap", now
		if r.Status.InEffect() {
			r.GrantedAt = &now
		}
		if err := e.store.InsertRoleAssignment(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	e.members[u.ID] = ms
	res, _ := e.loginMFA(t, "me@example.com", codes[0])
	p, err := e.svc.Authenticate(ctx, httpx.Credential{Transport: httpx.TransportBearer, TokenHash: [32]byte(token.Hash(res.Token))})
	if err != nil {
		t.Fatal(err)
	}
	a := authz.Actor{Kind: authz.KindUser, UserID: p.UserID, SessionID: p.SessionID, PlatformRoles: p.PlatformRoles,
		Memberships: p.Memberships, StudentStatus: authz.StudentNone, MFAVerified: p.MFAVerified}
	me, err := e.svc.Me(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if got := identity.ToMeDTO(me).MFARequiredByRole; got != want {
		t.Errorf("mfa_required_by_role = %v, want %v", got, want)
	}
	// Without a proof: the role is checked first, so nothing changes.
	if err := renewErr(e.svc.DisableTOTP(ctx, a, identity.ReauthProof{})); err == nil || errors.Is(err, identity.ErrMFARequiredByRole) != want {
		t.Errorf("disableTotp = %v, refused for the role: want %v", err, want)
	}
}

func member(kind authz.OrgKind, role authz.MemberRole) []authz.Membership {
	return []authz.Membership{{OrgID: uuid.NewV7(), OrgKind: kind, Role: role}}
}

// TestGetMe_MFARequiredByRole (BE-315): the hint and the 409 of disableTotp
// are one rule.
func TestGetMe_MFARequiredByRole(t *testing.T) {
	t.Parallel()
	by := uuid.NewV7()
	for name, c := range map[string]struct {
		want    bool
		members []authz.Membership
		roles   []identity.RoleAssignment
	}{
		"no role":        {},
		"club admin":     {members: member(authz.OrgClub, authz.MemberClubAdmin)},
		"career staff":   {members: member(authz.OrgUniversity, authz.MemberCareerStaff)},
		"recruiter":      {members: member(authz.OrgCompany, authz.MemberRecruiter)},
		"company admin":  {want: true, members: member(authz.OrgCompany, authz.MemberCompanyAdmin)},
		"company owner":  {want: true, members: member(authz.OrgCompany, authz.MemberCompanyOwner)},
		"university rep": {want: true, members: member(authz.OrgUniversity, authz.MemberUniversityRep)},
		"platform role":  {want: true, roles: []identity.RoleAssignment{{Role: authz.PlatformSupport, Status: identity.RoleActive}}},
		"requested role": {roles: []identity.RoleAssignment{{Role: authz.PlatformSupport, Status: identity.RolePending, RequestedBy: &by}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wantRoleRule(t, c.want, c.members, c.roles...)
		})
	}
}

// TestGetMe_MFARequiredByRole_PlatformMFAOptional: with
// AUTHZ_PLATFORM_MFA_REQUIRED off (BE-236) a platform role requires nothing;
// the org roles still do.
func TestGetMe_MFARequiredByRole_PlatformMFAOptional(t *testing.T) { //nolint:paralleltest // toggles the process-wide setting; see platformMFAOff
	platformMFAOff(t)
	wantRoleRule(t, false, nil, identity.RoleAssignment{Role: authz.PlatformSupport, Status: identity.RoleActive})
	wantRoleRule(t, true, member(authz.OrgCompany, authz.MemberCompanyAdmin))
}
