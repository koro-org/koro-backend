package ratelimit

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"koro/internal/platform/httpx"
	"koro/internal/platform/httpx/op"
)

// Requests that carry a credential (BE-264, T-463, Q-115).
//
// GlobalIP runs before authentication, so global_ip used to count every
// request per client IP, signed in or not. A campus network reaches the
// API from one address: its signed-in students shared one bucket of 300 a
// minute, full with ~25 of them at the load test's browsing rate (one
// request every 3–7 s, about 12 a minute each; loadtest/README.md).
//
// A request that carries a credential — an Authorization header or the
// session cookie, valid or not — is therefore counted in two steps:
//
//   - before authentication, by GlobalIP, per IP in SessionIPRule
//     (session_ip) instead of global_ip: a wide bound on what one address
//     sends with credentials. It caps what a forged credential costs — one
//     SHA-256 and one indexed read of sessions.token_hash (a malformed one
//     costs no read) — before anything is known about it;
//   - after authentication, by Middleware, in global_ip itself
//     (accountGlobal): per account when the credential resolved to a user,
//     per IP — the very bucket GlobalIP counts anonymous requests in — when
//     it did not. A forged, stale or revoked credential buys nothing: on a
//     public operation the request runs anonymously and counts where an
//     anonymous one counts.
//
// A credentialed request that Middleware never sees — a protected
// operation answers 401 to a rejected credential before Middleware runs; an
// unknown route answers 404; a panic before Middleware — is counted in the
// IP's global_ip bucket once it has been answered (GlobalIP, deferred). So
// every request that does not count against an account counts against its
// IP: an address gets no more than global_ip's 300 a minute of operations
// run for it anonymously, whatever headers it sends.
//
// What a forged credential does buy is answers that refuse it: up to
// session_ip's 6000 a minute of 401s on protected operations and 404s on
// unknown routes, each a SHA-256 and one read of sessions.token_hash
// (none for the 404). That is about 20 times the requests an address could
// send before (global_ip, 300 a minute), at the cost of one indexed read
// each: the price of letting a campus's signed-in students share one
// address. session_ip's refusals are logged and counted (refused) to tune
// it.
//
// A WebSocket handshake (Upgrade: websocket) keeps the old rule: counted in
// global_ip per IP before any work, credential or not. Its route
// authenticates itself, opens the subscription and admits the connection
// outside Middleware (realtime.Register), so nothing would count it per
// account before that work; handshakes are rare next to requests.
//
// The operation classes are unchanged: they already count signed-in
// callers per account (KeyActor) and strict ones per IP.

// sessionIPName is SessionIPRule's name (rule label of logs and metrics).
const sessionIPName = "session_ip"

// SessionIPRule is the pre-authentication bucket of requests that carry a
// credential, per client IP. It is not an operation class (04 §1.9): only
// GlobalIP applies it, in place of global_ip; it fails open like global_ip.
//
// 6000 a minute (100 a second, 20 × global_ip): the pilot's whole peak —
// 500 concurrent users (Teknik Rapor §8.5) at the load test's ~12 requests
// a minute each — fits behind a single address. A forged credential costs
// one indexed read, far less than the public list read an anonymous
// request may cost 300 times a minute. Sized from the load test's model,
// not from production traffic; tuned by measurement like the classes
// (05 §18.2-10).
func SessionIPRule() Rule {
	return Rule{Name: sessionIPName, Rate: 6000, Per: time.Minute, Key: KeyIP}
}

// accountGlobal is global_ip as Middleware applies it to a credentialed
// request: KeyActor counts the resolved user, an anonymous caller by IP
// (the same Redis key as GlobalIP's anonymous bucket).
func accountGlobal() Rule {
	r := Rules()[op.RateGlobalIP]
	r.Key = KeyActor
	return r
}

// carriesCredential reports whether r presents a credential the way the
// auth middleware reads one (httpx): any Authorization header, or a
// non-empty session cookie. A misjudgement costs nothing: Middleware counts
// by the resolved actor, not by this guess.
func carriesCredential(r *http.Request) bool {
	if r.Header.Get("Authorization") != "" {
		return true
	}
	c, err := r.Cookie(httpx.SessionCookieName)
	return err == nil && c.Value != ""
}

// isWebSocket reports a WebSocket handshake (as httpx's request timeout
// recognises one).
func isWebSocket(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// credentialed is the global_ip count of a credentialed request that
// GlobalIP leaves to Middleware; counted is set by whichever counts it.
type credentialed struct{ counted atomic.Bool }

type credentialedKey struct{}

func withCredentialed(ctx context.Context, c *credentialed) context.Context {
	return context.WithValue(ctx, credentialedKey{}, c)
}

// takeCredentialed returns the pending global_ip count of the request and
// marks it counted; false when there is none (no credential, no GlobalIP,
// or already counted).
func takeCredentialed(ctx context.Context) bool {
	c, _ := ctx.Value(credentialedKey{}).(*credentialed)
	return c != nil && c.counted.CompareAndSwap(false, true)
}
