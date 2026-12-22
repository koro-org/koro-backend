package identity

// koro_signin_failed_total{step, reason} counts the sign-ins refused with
// 401 (BE-305): createSession (step password) and completeMfaLogin (step
// second_factor), the only operations that open a session. Not counted: an
// attempt refused by a rate limit (koro_ratelimit_rejected_total), one that
// ends in a server error before its verdict, and sendMfaLoginSms, which
// checks no secret.
//
// The reason is for the operator alone: the caller gets one 401 per step
// whatever it is, and counting is one map increment on every path, inside
// the AnswerFloor of createSession. Both labels come from the sets below;
// no address, user or IP is counted, logged or kept with them.

// Steps of koro_signin_failed_total.
const (
	signInPassword     = "password"
	signInSecondFactor = "second_factor"
)

// reasonUnknownChallenge: the challenge of a second step does not exist,
// has expired or was used up. The other reasons of a second step are
// reasonInvalidMFACode, reasonLocked and reasonChanged (the account or its
// factors changed since the password step).
const reasonUnknownChallenge = "unknown_challenge"

// signInFailures are all the series of koro_signin_failed_total. They exist
// from the start of the process (newLabelCounters).
var signInFailures = [][2]string{
	{signInPassword, reasonUnknownAccount},
	{signInPassword, reasonInvalidCredentials},
	{signInPassword, reasonLocked},
	{signInPassword, reasonNotVerified},
	{signInPassword, reasonSuspended},
	{signInPassword, reasonChanged},
	{signInSecondFactor, reasonUnknownChallenge},
	{signInSecondFactor, reasonInvalidMFACode},
	{signInSecondFactor, reasonLocked},
	{signInSecondFactor, reasonChanged},
}

// refuseSecondStep counts a second step refused for reason and returns its
// one answer.
func (s *service) refuseSecondStep(reason string) error {
	s.signInFails.inc(signInSecondFactor, reason)
	return ErrMFALoginFailed
}

// SignInFailureCounters returns koro_signin_failed_total by step and reason
// (Labels) of this process.
func (m Module) SignInFailureCounters() []CounterSample { return m.svc.signInFails.snapshot() }
