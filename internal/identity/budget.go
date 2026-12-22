package identity

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"koro/internal/platform/ratelimit"
)

// Budget is a ceiling of the messages of the whole platform per rolling
// hour and per rolling day: the SMS codes (BE-181) and the e-mails an
// anonymous sign-up causes (BE-265). It sits above the adapters and is
// counted by the shared rate limiter (Deps.Limiter: Redis across the API
// and worker processes) as GCRA rules, so a spent budget reopens gradually
// instead of at a window's edge (a fixed window would let whoever spends
// it shut everyone out until the next window). A value left at zero takes
// the default's: a budget is never unlimited.
type Budget struct {
	PerHour int
	PerDay  int
}

// or fills the values b leaves at zero from def.
func (b Budget) or(def Budget) Budget {
	if b.PerHour <= 0 {
		b.PerHour = def.PerHour
	}
	if b.PerDay <= 0 {
		b.PerDay = def.PerDay
	}
	return b
}

// rules are the limiter rules of b, <name>_hour and <name>_day, in the
// order a message spends them: the hour first, so a message the hour
// refuses takes nothing from the scarcer day.
func (b Budget) rules(name string) []ratelimit.Rule {
	return []ratelimit.Rule{
		{Name: name + "_hour", Rate: b.PerHour, Per: time.Hour, Strict: true},
		{Name: name + "_day", Rate: b.PerDay, Per: 24 * time.Hour, Strict: true},
	}
}

// spendBudget spends one unit of each of rules under key, in order, and
// stops at the first that refuses: its name and its wait (refused == "":
// spent). An unavailable limiter is an error (problem.ErrUnavailable: 503
// in a request, a retry in the worker).
func (s *service) spendBudget(ctx context.Context, rules []ratelimit.Rule, key string) (refused string, wait time.Duration, err error) {
	for _, rule := range rules {
		res, err := s.limiterAllow(ctx, rule, key)
		if err != nil {
			return "", 0, err
		}
		if !res.Allowed {
			return rule.Name, res.RetryAfter, nil
		}
	}
	return "", 0, nil
}

// CounterSample is one value of an identity counter with two labels
// (koro_sms_codes_total, koro_signups_total, koro_signup_emails_total,
// koro_signin_failed_total).
type CounterSample struct {
	Labels [2]string
	Value  uint64
}

// labelCounters are the in-process totals behind an identity counter with
// two labels, both from fixed sets (read at scrape time; monotonic for the
// life of the process). No label ever carries an address, a number or an
// ID.
type labelCounters struct {
	mu sync.Mutex
	m  map[[2]string]uint64
}

// newLabelCounters returns counters that hold the zeros series from the
// start: a series born with its first event hides that event from increase().
func newLabelCounters(zeros ...[2]string) *labelCounters {
	c := &labelCounters{m: make(map[[2]string]uint64, len(zeros))}
	for _, k := range zeros {
		c.m[k] = 0
	}
	return c
}

func (c *labelCounters) inc(a, b string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[[2]string{a, b}]++
}

// snapshot returns the totals ordered by their labels.
func (c *labelCounters) snapshot() []CounterSample {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]CounterSample, 0, len(c.m))
	for k, v := range c.m {
		out = append(out, CounterSample{Labels: k, Value: v})
	}
	slices.SortFunc(out, func(a, b CounterSample) int {
		return cmp.Or(cmp.Compare(a.Labels[0], b.Labels[0]), cmp.Compare(a.Labels[1], b.Labels[1]))
	})
	return out
}
