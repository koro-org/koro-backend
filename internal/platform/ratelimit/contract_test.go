package ratelimit_test

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"koro/internal/platform/clock"
	"koro/internal/platform/ratelimit"
)

// testLimiterContract runs what every ratelimit.Limiter promises against
// the limiter open returns. The rules last an hour, so nothing comes back
// by itself while it runs on a real clock.
func testLimiterContract(t *testing.T, open func(t *testing.T) ratelimit.Limiter) {
	t.Helper()
	rule := ratelimit.Rule{Name: "contract", Rate: 5, Per: time.Hour}
	const key = "ip:203.0.113.7"
	allow := func(t *testing.T, l ratelimit.Limiter, r ratelimit.Rule, k string, want bool) {
		t.Helper()
		res, err := l.Allow(t.Context(), r, k)
		if err != nil || res.Allowed != want {
			t.Fatalf("Allow(%s, %s) = %+v, %v; want allowed=%v", r.Name, k, res, err, want)
		}
		if !want && (res.RetryAfter <= 0 || res.RetryAfter > r.Per) {
			t.Fatalf("refused with RetryAfter %v, want within (0, %v]", res.RetryAfter, r.Per)
		}
	}
	refund := func(t *testing.T, l ratelimit.Limiter, r ratelimit.Rule, k string) {
		t.Helper()
		if err := l.Refund(t.Context(), r, k); err != nil {
			t.Fatalf("Refund(%s, %s) = %v", r.Name, k, err)
		}
	}

	t.Run("the burst, then a wait", func(t *testing.T) {
		t.Parallel()
		l := open(t)
		for range rule.Rate {
			allow(t, l, rule, key, true)
		}
		allow(t, l, rule, key, false)
	})

	t.Run("a refund gives back one unit", func(t *testing.T) {
		t.Parallel()
		l := open(t)
		for range rule.Rate {
			allow(t, l, rule, key, true)
		}
		allow(t, l, rule, key, false) // takes nothing
		refund(t, l, rule, key)
		allow(t, l, rule, key, true)
		allow(t, l, rule, key, false)
	})

	t.Run("refunds make no credit", func(t *testing.T) {
		t.Parallel()
		l := open(t)
		for range 3 {
			refund(t, l, rule, key)
		}
		for range rule.Rate {
			allow(t, l, rule, key, true)
		}
		allow(t, l, rule, key, false)
	})

	t.Run("returned units never add up", func(t *testing.T) {
		t.Parallel()
		l := open(t)
		for range 10 * rule.Rate {
			allow(t, l, rule, key, true)
			refund(t, l, rule, key)
		}
	})

	t.Run("returning a unit leaves the others taken", func(t *testing.T) {
		t.Parallel()
		l := open(t)
		for range rule.Rate - 1 {
			allow(t, l, rule, key, true)
		}
		for range 10 {
			allow(t, l, rule, key, true)
			refund(t, l, rule, key)
		}
		allow(t, l, rule, key, true)
		allow(t, l, rule, key, false)
	})

	t.Run("keys and rules are apart", func(t *testing.T) {
		t.Parallel()
		l := open(t)
		other := rule
		other.Name = "contract_other"
		for range rule.Rate {
			allow(t, l, rule, key, true)
		}
		allow(t, l, rule, "ip:203.0.113.8", true)
		allow(t, l, other, key, true)
		refund(t, l, rule, "ip:203.0.113.8")
		refund(t, l, other, key)
		allow(t, l, rule, key, false)
	})

	t.Run("at once, no more than the burst", func(t *testing.T) {
		t.Parallel()
		l := open(t)
		var allowed atomic.Int64
		var wg sync.WaitGroup
		for range 8 * rule.Rate {
			wg.Go(func() {
				res, err := l.Allow(t.Context(), rule, key)
				if err != nil {
					t.Errorf("Allow = %v", err)
				}
				if res.Allowed {
					allowed.Add(1)
				}
			})
		}
		wg.Wait()
		if n := allowed.Load(); n != int64(rule.Rate) {
			t.Fatalf("%d allowed at once, want %d", n, rule.Rate)
		}
	})
}

func TestMem_Contract(t *testing.T) {
	t.Parallel()
	testLimiterContract(t, func(*testing.T) ratelimit.Limiter {
		return ratelimit.NewMem(clock.NewFake(time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)))
	})
}

// TestMem_RefundAfterTheWindow: a unit of a window that is over came back by
// itself; returning it late gives the next window nothing. Taken counts the
// running window.
func TestMem_RefundAfterTheWindow(t *testing.T) {
	t.Parallel()
	clk := clock.NewFake(time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC))
	m := ratelimit.NewMem(clk)
	rule := ratelimit.Rule{Name: "late", Rate: 2, Per: time.Minute}
	if _, err := m.Allow(t.Context(), rule, "k"); err != nil {
		t.Fatal(err)
	}
	if n := m.Taken(rule, "k"); n != 1 {
		t.Fatalf("%d taken, want 1", n)
	}
	clk.Advance(time.Minute)
	if n := m.Taken(rule, "k"); n != 0 {
		t.Fatalf("%d taken in the next window, want 0", n)
	}
	if err := m.Refund(t.Context(), rule, "k"); err != nil {
		t.Fatal(err)
	}
	for i, want := range []bool{true, true, false} {
		if res, err := m.Allow(t.Context(), rule, "k"); err != nil || res.Allowed != want {
			t.Fatalf("request %d of the next window = %+v, %v; want allowed=%v", i+1, res, err, want)
		}
	}
	m.Fail(ratelimit.ErrUnavailable)
	if err := m.Refund(t.Context(), rule, "k"); err == nil {
		t.Fatal("a failing limiter took a refund")
	}
}
