package identity_test

import (
	"testing"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/problem/problemtest"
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

// TestDisableTotp_PlatformMFAOptional (BE-236): with the setting off a
// platform role no longer keeps TOTP on (k1), but the proof (R) is still
// required, the org MFA roles still get 409 and the audit marks the act
// of the MFA-less staff member.
func TestDisableTotp_PlatformMFAOptional(t *testing.T) { //nolint:paralleltest // toggles the process-wide setting; see platformMFAOff
	platformMFAOff(t)
	e := newEnv(t)
	ctx := t.Context()

	_, a, secret, _ := e.mfaUser(t, "staff@example.com")
	staff := a
	staff.PlatformRoles = []authz.PlatformRole{authz.PlatformSupport}
	staff.MFAVerified = false
	problemtest.WantErr(t, e.svc.DisableTOTP(ctx, staff, identity.ReauthProof{Password: goodPassword}), identity.ErrReauthRequired)
	if err := e.svc.DisableTOTP(ctx, staff, identity.ReauthProof{TOTPCode: e.nextCode(t, secret)}); err != nil {
		t.Fatalf("disable: %v", err)
	}
	ev := e.audit.of(string(authz.IdentityMfaDisable))
	if len(ev) != 2 || ev[0].Outcome != audit.Denied || ev[1].Outcome != audit.Success ||
		ev[0].Metadata[audit.MetaMFAWaived] != true || ev[1].Metadata[audit.MetaMFAWaived] != true {
		t.Fatalf("audit %+v", ev)
	}

	u2, a2, secret2, _ := e.mfaUser(t, "companyadmin@example.com")
	e.members[u2.ID] = []authz.Membership{{OrgID: uuid.NewV7(), OrgKind: authz.OrgCompany, Role: authz.MemberCompanyAdmin}}
	problemtest.WantErr(t, e.svc.DisableTOTP(ctx, a2, identity.ReauthProof{TOTPCode: e.nextCode(t, secret2)}), identity.ErrMFARequiredByRole)
}

// TestSMSMFA_PlatformMFAOptional (BE-236): k-sms refuses the SMS second
// step to a platform role only while the setting is on.
func TestSMSMFA_PlatformMFAOptional(t *testing.T) { //nolint:paralleltest // toggles the process-wide setting; see platformMFAOff
	e, f := smsEnv(t)
	ctx := t.Context()
	e.activeUser(t, "staff@example.com")
	_, a := e.login(t, "staff@example.com", identity.ClientWeb)
	a.PlatformRoles = []authz.PlatformRole{authz.PlatformSupport}
	e.verifiedPhone(t, f, a, testPhone)
	problemtest.WantErr(t, e.svc.EnableSMSMFA(ctx, a, pwProof), identity.ErrSMSMFANotAllowed)

	platformMFAOff(t)
	problemtest.WantErr(t, e.svc.EnableSMSMFA(ctx, a, identity.ReauthProof{}), identity.ErrReauthRequired)
	if err := e.svc.EnableSMSMFA(ctx, a, pwProof); err != nil {
		t.Fatalf("enable: %v", err)
	}
}
