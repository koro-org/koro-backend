package identity

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"
	"uuid"

	"koro/internal/platform/httpx"
	"koro/internal/platform/queue"
	"koro/internal/platform/ratelimit"
)

// The sign-up e-mail budget (BE-265, T-462). Since BE-263 (Q-115) a campus
// network shares no per-IP sign-up limit: one IP may register 120 times a
// minute (write_default), and every accepted registration mails an
// address: a link to an unverified account (signupLink), a sign-up attempt
// notice to an active one. Those e-mails, and only those (an anonymous
// party can cause them in bulk; resending a link is the same e-mail), are
// held to a platform budget in three steps:
//
//   - the source's share (API, when the e-mail is caused): one client IP,
//     an IPv6 address by its /64, may cause at most
//     signupSourceSharePercent of the hour's and of the day's budget; past
//     it the e-mail is dropped (no task: the account stays, a resend later
//     may go). One network, an attacker's or a campus stand's, cannot take
//     what the others need; the registration itself is not limited.
//   - the budget (worker, right before the send): when it is spent the
//     e-mail waits in the queue (queue.Defer, without spending a retry) and
//     goes once the budget refills; a link that expires while it waits is
//     not sent (identity.send_email_token skips expired tokens), a sign-up
//     attempt notice older than signupAttemptNoticeTTL neither.
//   - the waiting room (worker): the waits of an hour are at most
//     signupWaitFactor times the hourly budget; past it a waiting e-mail is
//     dropped, so the backlog and its wake-ups stay bounded, and the
//     spread of the waits grows as the room fills.
//
// The registration answers 202 and costs the same in every case. The
// per-address limits of BE-263 protect the owner of an address; this
// budget protects the platform (the provider's bill and quota, the
// sender's reputation against bounces from made-up addresses).
// koro_signups_total and koro_signup_emails_total carry the signals of the
// alerts (koro-infra koro-signup group).

// DefaultSignupEmailBudget applies when Deps.SignupEmailBudget leaves a
// value at zero (the defaults of IDENTITY_SIGNUP_EMAIL_BUDGET_PER_HOUR and
// _PER_DAY, internal/platform/config/identity.go).
var DefaultSignupEmailBudget = Budget{PerHour: 300, PerDay: 2000}

const (
	signupBudgetName = "signup_email_budget"
	signupSourceName = "signup_email_source"
	signupBudgetKey  = "all"
	// signupSourceSharePercent of the budget is the most one source may
	// cause.
	signupSourceSharePercent = 50
	// signupWaitFactor: the waits of an hour are at most this many times
	// the hourly budget.
	signupWaitFactor = 4
	// signupDeferSpread spreads the waits of the deferred e-mails, so they
	// do not all wake when one unit refills; the spread grows towards
	// signupDeferSpreadMax as the waiting room fills.
	signupDeferSpread    = 5 * time.Minute
	signupDeferSpreadMax = 30 * time.Minute
	// signupAttemptNoticeTTL: a sign-up attempt notice that waited longer
	// is not sent (a link's lifetime).
	signupAttemptNoticeTTL = ttlAccountEmail
)

// errSignupBudgetSpent is the reason of a deferred sign-up e-mail.
var errSignupBudgetSpent = errors.New("identity: sign-up e-mail budget spent")

// Kinds and outcomes of koro_signup_emails_total{kind, outcome}. Both
// labels come from fixed sets; the metric carries no address and no ID.
const (
	// SignupEmailVerify is the link of an unverified account (signupLink):
	// a registration, another registration of its address, a resend, a
	// password reset request of an account without a password, a
	// verification that opened one (BE-269).
	SignupEmailVerify = "verify"
	// SignupEmailAttempt is the notice to an active account that someone
	// registered with its address.
	SignupEmailAttempt = "signup_attempt"

	SignupEmailSent     = "sent"     // handed to notify (worker)
	SignupEmailDeferred = "deferred" // the budget was spent: one more wait in the queue (worker)
	// SignupEmailDropped: not sent; the source spent its share (API), the
	// waiting room was full or the notice waited too long (worker).
	SignupEmailDropped = "dropped"
)

// Results of koro_signups_total{persona, result} (API): accepted
// registrations, by signup persona.
const (
	SignupCreated  = "created"  // a new unverified account, in place of an unverified one too (BE-268)
	SignupExisting = "existing" // the address had an account: none was opened
)

// signupLink reports whether the e-mail of a token of purpose p for u is a
// sign-up's, held to the platform budget: the verification link, or the
// link that sets the first password of an account (finishesSignUp; BE-268,
// BE-269), whoever asked for it. A password reset of any other account is
// none.
//
// A registration, a resend and the confirmation that opens an account
// without a password spend the source's share before they issue the link. A password reset request does not: it has a limit of its own
// per network address (auth_password_reset, 5 an hour), so it adds that
// many e-mails to a source's share at most, and the owner of an address
// behind a network that spent its share still gets a link.
func (s *service) signupLink(ctx context.Context, p TokenPurpose, u User) (bool, error) {
	if p != PurposePasswordReset {
		return p == PurposeAccountEmail, nil
	}
	return s.finishesSignUp(ctx, u)
}

// signupRules are the limiter rules of the sign-up e-mail budget.
type signupRules struct {
	budget []ratelimit.Rule // the platform's (worker)
	source []ratelimit.Rule // one source's share (API)
	wait   ratelimit.Rule   // the waiting room (worker)
}

func newSignupRules(b Budget) signupRules {
	b = b.or(DefaultSignupEmailBudget)
	share := func(n int) int { return max(1, n*signupSourceSharePercent/100) }
	return signupRules{
		budget: b.rules(signupBudgetName),
		source: Budget{PerHour: share(b.PerHour), PerDay: share(b.PerDay)}.rules(signupSourceName),
		wait:   ratelimit.Rule{Name: "signup_email_wait", Rate: b.PerHour * signupWaitFactor, Per: time.Hour, Strict: true},
	}
}

// signupSourceAllows spends the request source's share of one sign-up
// e-mail of kind (API). false: the source spent its share, or the limiter
// is unavailable; the e-mail is dropped (counted) and the request answers
// as before.
func (s *service) signupSourceAllows(ctx context.Context, kind string) bool {
	refused, _, err := s.spendBudget(ctx, s.signup.source, signupSourceKey(ctx))
	if err != nil || refused != "" {
		s.signupMails.inc(kind, SignupEmailDropped)
		return false
	}
	return true
}

// signupSourceKey is the share key of the request's source: its client IP,
// an IPv6 address by its /64 (one subscriber's prefix).
func signupSourceKey(ctx context.Context) string {
	a, err := netip.ParseAddr(canonicalIP(httpx.ClientIPFrom(ctx)))
	if err != nil {
		return "src:unknown"
	}
	if a.Is6() {
		p, _ := a.Prefix(64)
		return "src:" + p.String()
	}
	return "src:" + a.String()
}

// takeSignupBudget spends the budget of one sign-up e-mail of kind in the
// worker: send=true goes now; otherwise err is the deferral of the task,
// or nil when the waiting room is full and the e-mail is dropped (the task
// is done). ref (the token or the notice ID) spreads the wait. An
// unavailable limiter is an error: the task is retried.
func (s *service) takeSignupBudget(ctx context.Context, kind string, ref uuid.UUID) (send bool, err error) {
	refused, wait, err := s.spendBudget(ctx, s.signup.budget, signupBudgetKey)
	if err != nil || refused == "" {
		return err == nil, err
	}
	room, err := s.limiterAllow(ctx, s.signup.wait, signupBudgetKey)
	if err != nil {
		return false, err
	}
	if !room.Allowed {
		s.signupMails.inc(kind, SignupEmailDropped)
		return false, nil
	}
	s.signupMails.inc(kind, SignupEmailDeferred)
	used := time.Duration(s.signup.wait.Rate - room.Remaining)
	width := signupDeferSpread + (signupDeferSpreadMax-signupDeferSpread)*used/time.Duration(s.signup.wait.Rate)
	return false, queue.Defer(wait+spread(ref, width), fmt.Errorf("%w (%s, %s)", errSignupBudgetSpent, refused, kind))
}

// spread is a share of width fixed by id (the last byte of a UUIDv7 is
// random).
func spread(id uuid.UUID, width time.Duration) time.Duration {
	return time.Duration(id[15]) * width / 256
}

// SignupCounters returns koro_signups_total by persona and result (Labels)
// of this process: the API counts the accepted registrations.
func (m Module) SignupCounters() []CounterSample { return m.svc.signups.snapshot() }

// SignupEmailCounters returns koro_signup_emails_total by kind and outcome
// (Labels) of this process: the API counts the e-mails its sources' shares
// drop, the worker the sends, the waits and the drops of the waiting room.
func (m Module) SignupEmailCounters() []CounterSample { return m.svc.signupMails.snapshot() }
