package ratelimit_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"koro/internal/platform/clock"
	"koro/internal/platform/httpx"
	"koro/internal/platform/obs"
	"koro/internal/platform/ratelimit"
)

// TestIPKey_IPv6CountsPerSlash64 (BE-264): an IPv6 subscriber holds a whole
// /64 and may pick any address in it, so every per-IP key is the /64; an
// IPv4 address (also written IPv4-mapped) is itself.
func TestIPKey_IPv6CountsPerSlash64(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"203.0.113.7":                    "ip:203.0.113.7",
		"::ffff:203.0.113.7":             "ip:203.0.113.7",
		"2001:db8:1:2::1":                "ip:2001:db8:1:2::/64",
		"2001:db8:1:2:aaaa:bbbb:cccc:dd": "ip:2001:db8:1:2::/64",
		"2001:DB8:1:2::FFFF":             "ip:2001:db8:1:2::/64",
		"2001:db8:1:3::1":                "ip:2001:db8:1:3::/64",
		"fe80::1%eth0":                   "ip:fe80::/64",
		"":                               "ip:unknown",
		"not-an-ip":                      "ip:not-an-ip",
	} {
		if got := ratelimit.IPKey(in); got != want {
			t.Errorf("IPKey(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestGlobalIP_IPv6Slash64SharesBucket: requests from 300 addresses of one
// /64 fill one global_ip bucket; another address of that /64 is refused,
// an address of the next /64 is not.
func TestGlobalIP_IPv6Slash64SharesBucket(t *testing.T) {
	t.Parallel()
	mem := ratelimit.NewMem(clock.NewFake(time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)))
	app, err := httpx.New(httpx.Deps{Log: obs.Discard(),
		Middleware: []gin.HandlerFunc{ratelimit.GlobalIP(mem, obs.Discard(), "urn:koro:problem:", ratelimit.WebKeys{})}})
	if err != nil {
		t.Fatal(err)
	}
	h := app.Handler()
	from := func(addr string) int {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/nothing", nil)
		req.RemoteAddr = "[" + addr + "]:40000"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for i := range 300 {
		if code := from(fmt.Sprintf("2001:db8:1:2::%x", i+1)); code != http.StatusNotFound {
			t.Fatalf("request %d = %d", i+1, code)
		}
	}
	if code := from("2001:db8:1:2:ffff::1"); code != http.StatusTooManyRequests {
		t.Fatalf("another address of the /64 = %d, want 429", code)
	}
	if code := from("2001:db8:1:3::1"); code != http.StatusNotFound {
		t.Fatalf("the next /64 = %d", code)
	}
}
