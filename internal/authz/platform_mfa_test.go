package authz_test

import (
	"testing"

	"koro/internal/authz"
	"koro/internal/authz/authztest"
)

// platformMFAOff turns AUTHZ_PLATFORM_MFA_REQUIRED off for one sequential
// test and restores the default after it. Go resumes the package's
// parallel tests only after every sequential top-level test has finished,
// so none of them sees the change.
func platformMFAOff(t *testing.T) {
	t.Helper()
	authz.SetPlatformMFARequired(false)
	t.Cleanup(func() { authz.SetPlatformMFARequired(true) })
}

func TestPlatformMFARequired_DefaultOn(t *testing.T) {
	t.Parallel()
	if !authz.PlatformMFARequired() {
		t.Fatal("PlatformMFARequired() = false by default")
	}
	a := platform(authz.PlatformAdmin)
	if authz.MFAWaived(a) {
		t.Fatal("MFAWaived() = true while the setting is on")
	}
}

// TestCan_PlatformMFAOptional (BE-236, Q-94): with the setting off, the
// platform staff paths (role-level k-mfa and their M cells) allow an
// MFA-less session; the org MFA roles, the M cells of other paths, four
// eyes, break-glass and the bans stay.
func TestCan_PlatformMFAOptional(t *testing.T) { //nolint:paralleltest // toggles the process-wide setting; see platformMFAOff
	platformMFAOff(t)
	ctx := t.Context()
	clubA := authztest.ID("club_a")
	surface := authz.Resource{Type: authz.TypeAdminSurface, OrgID: &clubA}

	cases := []struct {
		role authz.Role
		mfa  bool // still needs an MFA-verified session
		a    authz.Actor
	}{
		{authz.RoleModerator, false, platform(authz.PlatformModerator)},
		{authz.RoleSupport, false, platform(authz.PlatformSupport)},
		{authz.RoleDPO, false, platform(authz.PlatformDPO)},
		{authz.RolePlatformAdmin, false, platform(authz.PlatformAdmin)},
		{authz.RoleFinanceAdmin, false, platform(authz.PlatformFinanceAdmin)},
		{authz.RoleTalentAuditor, false, platform(authz.PlatformTalentAuditor)},
		{authz.RoleUniversityRep, true, member(authz.OrgUniversity, authz.MemberUniversityRep)},
		{authz.RoleCompanyAdmin, true, member(authz.OrgCompany, authz.MemberCompanyAdmin)},
		{authz.RoleCompanyOwner, true, member(authz.OrgCompany, authz.MemberCompanyOwner)},
	}
	for _, c := range cases {
		one := authz.CanWith(map[string]authz.Policy{"orgs": grantOnly(authz.Grant{Role: c.role})})
		err := one(ctx, c.a, authz.OrgsOrgUpdate, surface)
		if c.mfa {
			wantErr(t, err, authz.ErrMFARequired, false)
		} else {
			wantErr(t, err, nil, false)
		}
	}

	// An action-level M cell: waived on a staff path only.
	staffM := authz.CanWith(map[string]authz.Policy{"orgs": grantOnly(authz.Grant{Role: authz.RolePlatformAdmin, MFA: true})})
	wantErr(t, staffM(ctx, platform(authz.PlatformAdmin), authz.OrgsOrgVerify, adminSurface), nil, false)
	clubM := authz.CanWith(map[string]authz.Policy{"orgs": grantOnly(authz.Grant{Role: authz.RoleClubAdmin, MFA: true})})
	wantErr(t, clubM(ctx, persona(t, "club_admin"), authz.OrgsOrgUpdate, adminSurface), authz.ErrMFARequired, false)

	// Four eyes and break-glass are untouched: the next condition decides.
	order := authz.CanWith(map[string]authz.Policy{"ledger": grantOnly(authz.Grant{Role: authz.RoleFinanceAdmin})})
	fin := persona(t, "finance_admin")
	fin.MFAVerified = false
	payout := authz.Resource{Type: authz.TypePayout, Attrs: map[string]string{"status": "x", "created_by": fin.UserID.String()}}
	wantErr(t, order(ctx, fin, authz.LedgerPayoutApprove, payout), authz.ErrFourEyes, false)
	sup := persona(t, "support")
	sup.MFAVerified = false
	wantErr(t, authz.Can(ctx, sup, authz.ConsentRecordListAdmin, consentRecord("student", "too short")), authz.ErrBreakGlassReason, false)
	wantErr(t, authz.Can(ctx, sup, authz.ConsentRecordListAdmin, consentRecord("student", "Ticket 4711: unsubscribe fails")), nil, false)

	// The real policies: dpo manages notices and sees drafts without MFA.
	dpo := persona(t, "dpo")
	dpo.MFAVerified = false
	wantErr(t, authz.Can(ctx, dpo, authz.ConsentNoticeManage, authz.Resource{Type: authz.TypeNoticeVersion}), nil, false)
	wantErr(t, authz.Can(ctx, dpo, authz.ConsentNoticeRead, noticeVersion("draft")), nil, false)

	// The audit mark: platform staff without MFA only.
	if !authz.MFAWaived(dpo) {
		t.Fatal("MFAWaived(dpo without MFA) = false")
	}
	for _, a := range []authz.Actor{persona(t, "dpo"), member(authz.OrgCompany, authz.MemberCompanyAdmin), authz.Anonymous()} {
		if authz.MFAWaived(a) {
			t.Fatalf("MFAWaived(%v) = true", a)
		}
	}

	// Back on: the design's k-mfa again.
	authz.SetPlatformMFARequired(true)
	wantErr(t, authz.Can(ctx, dpo, authz.ConsentNoticeRead, noticeVersion("draft")), authz.ErrNotFound, false)
	wantErr(t, staffM(ctx, platform(authz.PlatformAdmin), authz.OrgsOrgVerify, adminSurface), authz.ErrMFARequired, false)
}
