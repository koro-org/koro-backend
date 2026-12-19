package identity

import (
	"context"
	"log/slog"
	"time"

	"koro/internal/authz"
	"koro/internal/platform/problem"
	"koro/internal/platform/ratelimit"
)

// Failed sign-ins per client IP (BE-272; T-464, Q-115).
//
// The lockout (policy.go) bounds the guesses at one account. What bounds
// one address trying many accounts is a count per IP, and a campus network
// is one IP: a count of every sign-in (auth_login) has to be low against
// the guessing and high for the campus. So the two are apart: auth_login is
// a wide ceiling on the work, auth_login_fail counts failures only. The
// right passwords of a lecture hall spend none of it.
//
// A unit is taken before the account is looked up and given back when the
// sign-in succeeds, or ends before the credentials were judged (limitSignIn). Reading the count first and
// adding the failure afterwards would let every attempt in flight pass on
// the same free bucket: an address would be held to auth_login's ceiling,
// not to this one. The price is that sign-ins in flight occupy units: the
// bucket holds 30, far above what one address has in flight at the load
// test's peak (one a second, each well under two).
//
// Nothing about an account shows:
//
//   - the bucket is the address's, looked at before the account; a 429 says
//     how often this address failed, whoever it tried;
//   - every refusal costs the same one unit: unknown address, wrong
//     password, the right one of a locked, suspended or unverified account,
//     an unknown or expired challenge, a wrong second-factor code;
//   - a refusal makes no further call to the limiter.
//
// A sign-in that succeeds gives back its own unit only: signing in to one's
// own account between guesses does not empty the bucket. The password step
// of an account with a second factor succeeds when it opens the challenge;
// the second step (TOTP, recovery or SMS code) takes a unit of its own.
// sendMfaLoginSms checks no secret and takes none (auth_login and the SMS
// limits bound it). A step that ends before its comparison (an overloaded
// hasher, a failed read) gives the unit back, as it counts nothing towards
// the lockout (BE-070). After the comparison only success does: a client
// that hangs up, or a write that fails, keeps the unit taken whether the
// password was right or wrong, so the bucket does not tell which it was.

// ruleSignInFailed: 30 failed sign-ins a minute per client IP (an IPv6 /64
// counts as one), what auth_login allowed of any sign-in until BE-272, so
// one address guesses no faster than before. At the load test's peak of 60
// sign-ins a minute behind one IP every second one may fail, at auth_login's
// ceiling of 120 every fourth. A lower number would slow the guessing at the
// campus's expense: the mistyped passwords of everybody behind its address
// share the one bucket. Strict like auth_login: without the limiter a
// sign-in answers 503.
var ruleSignInFailed = ratelimit.Rule{Name: "auth_login_fail", Rate: 30, Per: time.Minute, Strict: true, Key: ratelimit.KeyIP}

// signInRefundTimeout bounds the refund, which outlives the request: a
// client that leaves does not turn its successful sign-in into a failure.
const signInRefundTimeout = 2 * time.Second

// signInTry is what a step of a sign-in tells limitSignIn.
type signInTry struct {
	judged bool // the password or the code was compared
}

// limitSignIn runs one step of a sign-in (the password, the second factor)
// against ruleSignInFailed: with the bucket spent it answers 429 without
// running step; otherwise step's own answer. The unit comes back after a
// success, and after an error that is neither a refusal
// (problem.IsClientError) nor later than the comparison.
func (s *service) limitSignIn(ctx context.Context, step func(try *signInTry) (LoginResult, error)) (LoginResult, error) {
	key := ratelimit.ClientKey(ctx)
	unit, err := s.limiterAllow(ctx, ruleSignInFailed, key)
	if err != nil {
		return LoginResult{}, err
	}
	if !unit.Allowed {
		ratelimit.Refused(ctx, s.d.Log, ruleSignInFailed, string(authz.IdentitySessionCreate))
		return LoginResult{}, problem.ErrRateLimited.WithRetryAfter(unit.RetryAfter)
	}
	var try signInTry
	res, err := step(&try)
	if err == nil || (!try.judged && !problem.IsClientError(err)) {
		s.refundSignIn(ctx, key)
	}
	return res, err
}

// refundSignIn gives the unit of key back. Best effort: a unit that stays
// taken comes back by itself within the rule's period.
func (s *service) refundSignIn(ctx context.Context, key string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), signInRefundTimeout)
	defer cancel()
	if err := s.d.Limiter.Refund(ctx, ruleSignInFailed, key); err != nil {
		s.d.Log.LogAttrs(ctx, slog.LevelWarn, "sign-in counted as failed: limiter unavailable",
			slog.String("rule", ruleSignInFailed.Name), slog.String("err", err.Error()))
	}
}
