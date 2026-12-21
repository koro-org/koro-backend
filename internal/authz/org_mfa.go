package authz

import (
	"slices"
	"sync/atomic"
)

// orgMFAOptional is AUTHZ_ORG_MFA_REQUIRED=false (BE-290): the org MFA role
// paths (orgMFAPaths) no longer need an MFA-verified session. Like
// platformMFAOptional the zero value keeps the design (03 §6.4, k-mfa),
// config refuses false with APP_ENV=prod and koro api sets it once at
// start. The two settings are independent: every role path asks its own.
var orgMFAOptional atomic.Bool

// orgMFAPaths are the org role paths that k-mfa binds (03 §6.4): mfaRoles
// without the platform staff paths.
var orgMFAPaths = map[Role]bool{RoleUniversityRep: true, RoleCompanyAdmin: true, RoleCompanyOwner: true}

// SetOrgMFARequired applies AUTHZ_ORG_MFA_REQUIRED. false waives only the
// MFA condition of orgMFAPaths (role-level k-mfa and their action-level M
// cells); the platform staff paths, the M cells of every other path,
// re-authentication (R), four eyes, break-glass, the absolute bans, the
// session lifetimes and the audit stay as they are.
func SetOrgMFARequired(required bool) { orgMFAOptional.Store(!required) }

// OrgMFARequired reports AUTHZ_ORG_MFA_REQUIRED (true unless
// SetOrgMFARequired(false) was called).
func OrgMFARequired() bool { return !orgMFAOptional.Load() }

// holdsOrgMFARole reports whether a has a membership whose role path is one
// of orgMFAPaths, in any org.
func holdsOrgMFARole(a Actor) bool {
	return slices.ContainsFunc(a.Memberships, func(m Membership) bool {
		return m.Role == MemberUniversityRep || m.Role == MemberCompanyAdmin || m.Role == MemberCompanyOwner
	})
}
