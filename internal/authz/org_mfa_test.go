package authz_test

import (
	"errors"
	"fmt"
	"testing"

	"koro/internal/authz"
	"koro/internal/authz/authztest"
)

// mfaSettings sets AUTHZ_PLATFORM_MFA_REQUIRED and AUTHZ_ORG_MFA_REQUIRED
// for one sequential test and restores the defaults after it (see
// platformMFAOff for why no parallel test sees the change).
func mfaSettings(t *testing.T, platformRequired, orgRequired bool) {
	t.Helper()
	authz.SetPlatformMFARequired(platformRequired)
	authz.SetOrgMFARequired(orgRequired)
	t.Cleanup(func() {
		authz.SetPlatformMFARequired(true)
		authz.SetOrgMFARequired(true)
	})
}

func TestOrgMFARequired_DefaultOn(t *testing.T) {
	t.Parallel()
	if !authz.OrgMFARequired() {
		t.Fatal("OrgMFARequired() = false by default")
	}
	for _, a := range []authz.Actor{
		member(authz.OrgUniversity, authz.MemberUniversityRep), member(authz.OrgCompany, authz.MemberCompanyAdmin),
		member(authz.OrgCompany, authz.MemberCompanyOwner),
	} {
		if authz.MFAWaived(a) {
			t.Fatalf("MFAWaived(%v) = true while the setting is on", a.Memberships)
		}
	}
}

// TestCan_MFASettings_EveryRolePath (BE-290): over every role path, without
// and with an action-level M cell, and the four combinations of the two
// settings, an MFA-less session passes the MFA condition exactly when the
// path has none or its own setting is off. AUTHZ_ORG_MFA_REQUIRED=false
// opens university_rep, company_admin and company_owner and nothing else;
// neither setting moves the other's paths.
func TestCan_MFASettings_EveryRolePath(t *testing.T) { //nolint:paralleltest // toggles the process-wide settings; see mfaSettings
	const (
		none     = "" // no k-mfa; its M cells follow no setting
		staff    = "platform"
		orgAdmin = "org"
	)
	student := func(minor bool) authz.Actor {
		a := persona(t, "student")
		a.IsMinor = minor
		return a
	}
	paths := []struct {
		role    authz.Role
		setting string
		a       authz.Actor
	}{
		{authz.RoleSelf, none, persona(t, "user_unverified")},
		{authz.RoleUserUnverified, none, persona(t, "user_unverified")},
		{authz.RoleStudent, none, student(false)},
		{authz.RoleStudentMinor, none, student(true)},
		{authz.RoleClubMember, none, member(authz.OrgClub, authz.MemberMember)},
		{authz.RoleClubAdmin, none, member(authz.OrgClub, authz.MemberClubAdmin)},
		{authz.RoleEventStaff, none, persona(t, "event_staff")},
		{authz.RoleCareerStaff, none, member(authz.OrgUniversity, authz.MemberCareerStaff)},
		{authz.RoleCompanyMember, none, member(authz.OrgCompany, authz.MemberRecruiter)},
		{authz.RoleUniversityRep, orgAdmin, member(authz.OrgUniversity, authz.MemberUniversityRep)},
		{authz.RoleCompanyAdmin, orgAdmin, member(authz.OrgCompany, authz.MemberCompanyAdmin)},
		{authz.RoleCompanyOwner, orgAdmin, member(authz.OrgCompany, authz.MemberCompanyOwner)},
		{authz.RoleModerator, staff, platform(authz.PlatformModerator)},
		{authz.RoleSupport, staff, platform(authz.PlatformSupport)},
		{authz.RoleDPO, staff, platform(authz.PlatformDPO)},
		{authz.RolePlatformAdmin, staff, platform(authz.PlatformAdmin)},
		{authz.RoleFinanceAdmin, staff, platform(authz.PlatformFinanceAdmin)},
		{authz.RoleTalentAuditor, staff, platform(authz.PlatformTalentAuditor)},
	}
	for _, platformRequired := range []bool{true, false} {
		for _, orgRequired := range []bool{true, false} {
			mfaSettings(t, platformRequired, orgRequired)
			waived := map[string]bool{staff: !platformRequired, orgAdmin: !orgRequired}
			for _, p := range paths {
				for _, cell := range []bool{false, true} {
					name := fmt.Sprintf("platform=%v org=%v %s M=%v", platformRequired, orgRequired, p.role, cell)
					res := authz.Resource{Type: authz.TypeAdminSurface, OwnerUserID: ptr(p.a.UserID),
						Attrs: map[string]string{authz.AttrEventStaffRole: "scanner"}}
					can := authz.CanWith(map[string]authz.Policy{"orgs": grantOnly(authz.Grant{Role: p.role, MFA: cell})})
					var want error
					if (p.setting != none || cell) && !waived[p.setting] {
						want = authz.ErrMFARequired
					}
					if err := can(t.Context(), p.a, authz.OrgsOrgUpdate, res); !errors.Is(err, want) {
						t.Errorf("%s without MFA: Can() = %v, want %v", name, err, want)
					}
					verified := p.a
					verified.MFAVerified = true
					if err := can(t.Context(), verified, authz.OrgsOrgUpdate, res); err != nil {
						t.Errorf("%s with MFA: Can() = %v, want nil", name, err)
					}
				}
			}
		}
	}
}

// TestCan_OrgMFAOptional_RestStays (BE-290): with the setting off, the
// conditions after MFA, the bans and the org scope still decide on the real
// policies, and a user holding both kinds of role gets each path by its own
// setting.
func TestCan_OrgMFAOptional_RestStays(t *testing.T) { //nolint:paralleltest // toggles the process-wide settings; see mfaSettings
	ctx := t.Context()
	noMFA := func(name string) authz.Actor {
		a := persona(t, name)
		a.MFAVerified = false
		return a
	}
	members := func(org string) authz.Resource {
		r := authz.OrgResource(authztest.ID(org), string(authz.OrgCompany), "active")
		r.Attrs[authz.AttrSensitive] = "false"
		return r
	}
	owner := noMFA("company_owner_a")
	both := noMFA("company_owner_a")
	both.PlatformRoles = []authz.PlatformRole{authz.PlatformAdmin}

	// Default: the owner's own surface asks for MFA.
	wantErr(t, authz.Can(ctx, owner, authz.OrgsMemberList, members("company_a")), authz.ErrMFARequired, false)

	mfaSettings(t, true, false)
	wantErr(t, authz.Can(ctx, owner, authz.OrgsMemberList, members("company_a")), nil, false)
	wantErr(t, authz.Can(ctx, owner, authz.OrgsMemberList, members("company_b")), authz.ErrNotFound, false) // org scope
	wantErr(t, authz.Can(ctx, owner, authz.OrgsOrgListAdmin, adminSurface), authz.ErrForbidden, false)      // no platform role
	wantErr(t, authz.Can(ctx, both, authz.OrgsMemberList, members("company_a")), nil, false)
	wantErr(t, authz.Can(ctx, both, authz.OrgsOrgListAdmin, adminSurface), authz.ErrMFARequired, false)

	// Four eyes come next, and Y5 still hides student data without level 3.
	eyes := authz.CanWith(map[string]authz.Policy{"orgs": grantOnly(authz.Grant{Role: authz.RoleCompanyOwner, FourEyes: []string{authz.AttrRequestedBy}})})
	wantErr(t, eyes(ctx, owner, authz.OrgsOrgUpdate, authz.Resource{Type: authz.TypeAdminSurface,
		Attrs: map[string]string{authz.AttrRequestedBy: owner.UserID.String()}}), authz.ErrFourEyes, false)
	y5 := authz.CanWith(map[string]authz.Policy{"students": grantOnly(authz.Grant{Role: authz.RoleCompanyAdmin})})
	err := y5(ctx, owner, authz.StudentsProfileReadCompany, authz.Resource{Type: authz.TypeStudentProfile,
		OwnerUserID: ptr(authztest.ID("student")), Attrs: map[string]string{authz.AttrAccessGrant: "none", "discoverable": "true", "minor": "false"}})
	wantErr(t, err, authz.ErrNotFound, false)

	mfaSettings(t, false, true)
	wantErr(t, authz.Can(ctx, both, authz.OrgsMemberList, members("company_a")), authz.ErrMFARequired, false)
	wantErr(t, authz.Can(ctx, both, authz.OrgsOrgListAdmin, adminSurface), nil, false)
}

// TestMFAWaived_BySetting (BE-290): the audit mark follows the setting of
// the MFA role held; a verified session, a role without k-mfa, the system
// and a visitor never carry it.
func TestMFAWaived_BySetting(t *testing.T) { //nolint:paralleltest // toggles the process-wide settings; see mfaSettings
	verified := member(authz.OrgCompany, authz.MemberCompanyOwner)
	verified.MFAVerified = true
	cases := []struct {
		name          string
		a             authz.Actor
		platform, org bool // marked while only that setting is off
	}{
		{"platform_admin", platform(authz.PlatformAdmin), true, false},
		{"university_rep", member(authz.OrgUniversity, authz.MemberUniversityRep), false, true},
		{"company_admin", member(authz.OrgCompany, authz.MemberCompanyAdmin), false, true},
		{"company_owner", member(authz.OrgCompany, authz.MemberCompanyOwner), false, true},
		{"company_owner with MFA", verified, false, false},
		{"career_staff", member(authz.OrgUniversity, authz.MemberCareerStaff), false, false},
		{"recruiter", member(authz.OrgCompany, authz.MemberRecruiter), false, false},
		{"club_admin", member(authz.OrgClub, authz.MemberClubAdmin), false, false},
		{"system", authz.SystemActor("job"), false, false},
		{"anonymous", authz.Anonymous(), false, false},
	}
	for _, s := range []struct{ platformRequired, orgRequired bool }{{true, true}, {false, true}, {true, false}, {false, false}} {
		mfaSettings(t, s.platformRequired, s.orgRequired)
		for _, c := range cases {
			want := (c.platform && !s.platformRequired) || (c.org && !s.orgRequired)
			if got := authz.MFAWaived(c.a); got != want {
				t.Errorf("%+v: MFAWaived(%s) = %v, want %v", s, c.name, got, want)
			}
		}
	}
}
