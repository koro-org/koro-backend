package authz

import "sync/atomic"

// platformMFAOptional is AUTHZ_PLATFORM_MFA_REQUIRED=false (BE-236, Q-94):
// the platform staff paths (staffPaths) no longer need an MFA-verified
// session. The zero value keeps the design (03 §6.4, k-mfa): MFA is
// required. Config refuses false with APP_ENV=prod; koro api sets it once
// at start, before it serves.
var platformMFAOptional atomic.Bool

// SetPlatformMFARequired applies AUTHZ_PLATFORM_MFA_REQUIRED. false waives
// only the MFA condition of the platform staff paths (role-level k-mfa and
// their action-level M cells, the DPO's draft notices included); the
// k-mfa of university_rep, company_admin and company_owner, the M cells of
// every other path, re-authentication (R), four eyes, break-glass, the
// absolute bans and the audit stay as they are.
func SetPlatformMFARequired(required bool) { platformMFAOptional.Store(!required) }

// PlatformMFARequired reports AUTHZ_PLATFORM_MFA_REQUIRED (true unless
// SetPlatformMFARequired(false) was called).
func PlatformMFARequired() bool { return !platformMFAOptional.Load() }

// mfaMet reports whether the MFA condition of role path r holds for a: an
// MFA-verified session, or a platform staff path while the setting is off.
func mfaMet(a Actor, r Role) bool {
	return a.MFAVerified || (staffPaths[r] && !PlatformMFARequired())
}

// MFAWaived reports whether a acts as platform staff without an
// MFA-verified session because the setting is off; the audit marks such
// records (audit.MetaMFAWaived) so they stay reviewable.
func MFAWaived(a Actor) bool {
	return a.HasAnyPlatformRole() && !a.MFAVerified && !PlatformMFARequired()
}
