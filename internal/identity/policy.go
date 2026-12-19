package identity

import (
	"slices"
	"time"

	"koro/internal/authz"
	"koro/internal/platform/httpx/op"
	"koro/internal/platform/ratelimit"
)

// sessionPolicy is the idle and absolute lifetime of a session (02 §5.1,
// 03 §2.2-4, §6.4).
type sessionPolicy struct {
	Idle     time.Duration
	Absolute time.Duration
}

// Session lifetimes. The privileged policy applies to every user who holds
// an MFA role (03 §6.4: every platform role, university_rep, company_admin,
// company_owner), whatever the client.
var (
	policyWeb        = sessionPolicy{Idle: 7 * 24 * time.Hour, Absolute: 30 * 24 * time.Hour}
	policyMobile     = sessionPolicy{Idle: 30 * 24 * time.Hour, Absolute: 90 * 24 * time.Hour}
	policyPrivileged = sessionPolicy{Idle: 30 * time.Minute, Absolute: 12 * time.Hour}
)

// touchEvery bounds the writes of the sliding window: last_seen_at moves at
// most once a minute (02 §5.2).
const touchEvery = time.Minute

func policyFor(kind ClientKind, privileged bool) sessionPolicy {
	switch {
	case privileged:
		return policyPrivileged
	case kind == ClientMobile:
		return policyMobile
	default:
		return policyWeb
	}
}

// privileged reports whether a user holds an MFA role (03 §6.4, k-mfa):
// any platform role in effect, or a university_rep, company_admin or
// company_owner membership (career_staff and recruiter are not).
func privileged(roles []authz.PlatformRole, ms []authz.Membership) bool {
	if len(roles) > 0 {
		return true
	}
	for _, m := range ms {
		switch m.Role {
		case authz.MemberUniversityRep, authz.MemberCompanyAdmin, authz.MemberCompanyOwner:
			return true
		default:
		}
	}
	return false
}

// mfaRoleHeld reports whether a user's roles require MFA of the account
// itself (03 §6.4: k1 keeps TOTP on, k-sms refuses SMS as the second
// factor): privileged, except that the platform roles count only while
// AUTHZ_PLATFORM_MFA_REQUIRED is on (BE-236). The session lifetime keeps
// privileged whatever the setting.
func mfaRoleHeld(roles []authz.PlatformRole, ms []authz.Membership) bool {
	if !authz.PlatformMFARequired() {
		roles = nil
	}
	return privileged(roles, ms)
}

// smsResetBarred reports whether a user's roles refuse the password reset by
// SMS (BE-186): any platform role in effect, or any org role beyond plain
// club membership. A role added later is barred until it is allowed here.
func smsResetBarred(roles []authz.PlatformRole, ms []authz.Membership) bool {
	if len(roles) > 0 {
		return true
	}
	return slices.ContainsFunc(ms, func(m authz.Membership) bool { return m.Role != authz.MemberMember })
}

// E-mail token lifetimes (02 §5.3).
const (
	ttlAccountEmail  = 24 * time.Hour
	ttlEmailChange   = 24 * time.Hour
	ttlPasswordReset = 30 * time.Minute
)

// linkTTL is the lifetime of a token of purpose p; signup says whether it
// is a sign-up's (signupLink): the link that finishes a sign-up by setting the password lives as long as the
// verification link (BE-268), which it stands in for and whose e-mail
// budget it shares (the wait in the queue, BE-265, may outlast a reset
// link's lifetime).
func linkTTL(p TokenPurpose, signup bool) time.Duration {
	if signup {
		return ttlAccountEmail
	}
	return tokenTTL(p)
}

func tokenTTL(p TokenPurpose) time.Duration {
	if p == PurposePasswordReset {
		return ttlPasswordReset
	}
	return ttlAccountEmail // account_email, email_change (= ttlEmailChange), edu_email
}

// Account lockout (05 §14.1): from the lockoutThreshold-th consecutive
// failure (login or re-authentication) the account is locked for
// lockoutBase, doubling with every further failure up to lockoutMax. A
// success resets the counter. The lock is read before a comparison and
// again under the row's lock before its success takes effect (lockProven,
// resetFailures), so attempts sent together stop at the threshold too. The
// lock is per account, never per IP; the IP limits (auth_login,
// auth_login_fail: sign_in_limit.go) come on top.
const (
	lockoutThreshold = 5
	lockoutBase      = time.Minute
	lockoutMax       = time.Hour
	maxFailedLogins  = 10000 // users_failed_login_count_chk
)

// lockFor returns how long the account is locked after its n-th
// consecutive failure (0 below the threshold).
func lockFor(n int) time.Duration {
	if n < lockoutThreshold {
		return 0
	}
	d := lockoutBase
	for i := lockoutThreshold; i < n && d < lockoutMax; i++ {
		d *= 2
	}
	return min(d, lockoutMax)
}

// Rate limit rules the service applies itself (04 §1.9, 06 H-6). They reuse
// the class limits; the keys differ from the middleware's, so they count
// separately.
var (
	ruleAuthEmail     = ratelimit.Rules()[op.RateAuthEmail]         // 3/h per (ip, address) and per address
	ruleAuthRegister  = ratelimit.Rules()[op.RateAuthRegister]      // 5/h per (ip, address) and per address (BE-263)
	rulePasswordReset = ratelimit.Rules()[op.RateAuthPasswordReset] // 5/h per address
	ruleReauth        = ratelimit.Rules()[op.RateReauth]            // 5 failures / 15 min per user
)
