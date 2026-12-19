// Package ratelimit limits request rates (05 §10.5, 04 §1.9): the Limiter
// interface with a Redis implementation (go-redis/redis_rate, GCRA) and an
// in-memory fake, the class table of 04 §1.9, the huma middleware that
// applies an operation's x-koro-rate-limit class and the gin middleware of
// the global per-IP limit, which also recognises koro-web's cookie-free
// server calls and counts them in a bucket of their own (web.go, BE-119)
// and leaves the count of a request with a credential to the class
// middleware, per account (session.go, BE-264).
//
// Failure policy: a Strict class fails closed (limiter unavailable → 503
// unavailable); the others fail open with a warning. A rejected request is
// 429 rate_limited with Retry-After (seconds).
//
// Account-level protection (failed login counter, back-off) is identity's
// database logic (05 §14.1); the IP limit does not replace it. Classes whose
// key includes request data the middleware cannot see — auth_email's e-mail
// digest, reauth's "failed attempts only" — are additionally applied by the
// owning service through Limiter.Allow (BE-014, BE-016, BE-018).
//
// A rule that counts an outcome (identity's auth_login_fail: failed
// sign-ins only, BE-272) takes its unit before the work with Allow and gives
// it back with Refund when the outcome does not count. Looking first and
// counting afterwards would not bound anything: every request in flight
// would see the same free bucket.
package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/go-redis/redis_rate/v10"
	"github.com/redis/go-redis/v9"

	"koro/internal/platform/clock"
	"koro/internal/platform/httpx/op"
)

// KeyKind selects what a rule counts per (04 §1.9 "Anahtar").
type KeyKind string

// Key kinds.
const (
	KeyIP       KeyKind = "ip"       // client IP from a trusted proxy (httpx.ClientIPFrom); IPv6 per /64 (IPKey)
	KeyActor    KeyKind = "actor"    // authenticated user; anonymous callers by IP
	KeyOrg      KeyKind = "org"      // path parameter org_id; actor without it
	KeyProvider KeyKind = "provider" // path parameter provider (webhooks); IP without it
	KeyWeb      KeyKind = "web"      // koro-web's cookie-free calls as one caller (WebRule, BE-119)
)

// Rule is one rate limit class.
type Rule struct {
	Name   string
	Rate   int           // requests per Per
	Per    time.Duration //
	Burst  int           // 0 → Rate
	Strict bool          // fail closed when the limiter is unavailable
	Key    KeyKind
}

func (r Rule) burst() int {
	if r.Burst > 0 {
		return r.Burst
	}
	return r.Rate
}

// Result is the outcome of one Allow.
type Result struct {
	Allowed    bool
	Remaining  int
	RetryAfter time.Duration // when not allowed
}

// Limiter counts requests of a key under a rule.
type Limiter interface {
	// Allow takes one unit of key under rule; a refused request takes
	// nothing.
	Allow(ctx context.Context, rule Rule, key string) (Result, error)
	// Refund gives back one unit that Allow took for the same rule and key,
	// soon after it (within the request). It never gives a key more than a
	// full, unused allowance, and may keep the unit when it is the only one
	// taken: that one comes back by itself after Per/Rate.
	Refund(ctx context.Context, rule Rule, key string) error
}

// Rules returns every class of 04 §1.9 (initial values; tuned by
// measurement, 05 §18.2-10).
func Rules() map[op.RateLimit]Rule {
	const minute, hour = time.Minute, time.Hour
	rs := []struct {
		class  op.RateLimit
		rate   int
		per    time.Duration
		key    KeyKind
		strict bool
	}{
		// BE-264: per IP for anonymous requests; a request with a
		// credential counts per account once resolved (session.go).
		{op.RateGlobalIP, 300, minute, KeyIP, false},
		// BE-272 (Q-115, T-464): every sign-in request of an address, the
		// successful ones included. It bounds the argon2id work and the
		// sessions one address can ask for, not the guessing: failed
		// sign-ins have identity's auth_login_fail (30 a minute per IP,
		// what this class allowed until then) and the account lockout.
		// 120 is twice the load test's peak of one sign-in a second
		// (loadtest/README.md). More would change nothing for a campus
		// signing up at a stand: register, confirm and sign in are three
		// anonymous requests, so global_ip stops at 100 students a minute.
		{op.RateAuthLogin, 120, minute, KeyIP, true},
		// BE-263 (Q-115): no operation carries auth_register any more and
		// the sign-up e-mail operations left token_confirm and auth_email:
		// a campus network shares one IP. identity applies auth_register
		// and auth_email per e-mail address; KeyIP is what an operation
		// carrying the class again would count.
		{op.RateAuthRegister, 5, hour, KeyIP, true},
		{op.RateAuthPasswordReset, 5, hour, KeyIP, true},
		{op.RateAuthEmail, 3, hour, KeyIP, true},
		{op.RateTokenConfirm, 20, hour, KeyIP, true},
		{op.RateReauth, 5, 15 * minute, KeyActor, true},
		{op.RateReadDefault, 600, minute, KeyActor, false},
		{op.RateWriteDefault, 120, minute, KeyActor, false},
		{op.RateSearch, 60, minute, KeyActor, false},
		{op.RateAudienceCount, 30, minute, KeyOrg, false},
		{op.RateContactRequest, 20, hour, KeyOrg, false},
		{op.RateQRScan, 120, minute, KeyActor, false},
		{op.RateTicketResend, 3, hour, KeyActor, false},
		{op.RateExport, 5, hour, KeyActor, true},
		{op.RateBreakGlass, 30, hour, KeyActor, true},
		{op.RateUpload, 60, hour, KeyActor, false},
		{op.RateWebhook, 600, minute, KeyProvider, false},
		{op.RateMessageSend, 30, minute, KeyActor, false}, // BE-162: sendMyConversationMessage, sendOrgConversationMessage
		// BE-259: both need a session, so they count per account, not in
		// token_confirm's per-IP bucket, which a campus network shares with
		// the anonymous token operations; two classes, so that looking at an
		// invitation never uses up the right to accept it.
		{op.RateInvitationPreview, 20, hour, KeyActor, true},
		{op.RateInvitationAccept, 20, hour, KeyActor, true},
	}
	out := make(map[op.RateLimit]Rule, len(rs))
	for _, r := range rs {
		out[r.class] = Rule{Name: string(r.class), Rate: r.rate, Per: r.per, Strict: r.strict, Key: r.key}
	}
	return out
}

// NewRedis returns the Redis (GCRA) limiter on the shared pool.
func NewRedis(rdb redis.UniversalClient) Limiter { return redisLimiter{l: redis_rate.NewLimiter(rdb)} }

type redisLimiter struct{ l *redis_rate.Limiter }

func (r redisLimiter) Allow(ctx context.Context, rule Rule, key string) (Result, error) {
	res, err := r.take(ctx, rule, key, 1)
	if err != nil {
		return Result{}, err
	}
	return Result{Allowed: res.Allowed > 0, Remaining: res.Remaining, RetryAfter: res.RetryAfter}, nil
}

// Refund implements Limiter. GCRA keeps one time per key, the moment the
// bucket is empty again; a unit taken moves it Per/Rate later and a cost of
// -1 moves it back. The script starts from now at the earliest and writes
// only a time still ahead, so a refund never makes credit out of an empty
// bucket and leaves a last unit to drain. A refund that comes more than
// Per/Rate after its Allow may return a unit that had drained already, and
// so hide one taken since: at most one per late refund.
func (r redisLimiter) Refund(ctx context.Context, rule Rule, key string) error {
	_, err := r.take(ctx, rule, key, -1)
	return err
}

func (r redisLimiter) take(ctx context.Context, rule Rule, key string, n int) (*redis_rate.Result, error) {
	res, err := r.l.AllowN(ctx, "rl:"+rule.Name+":"+key, redis_rate.Limit{Rate: rule.Rate, Burst: rule.burst(), Period: rule.Per}, n)
	if err != nil {
		return nil, fmt.Errorf("ratelimit: %w", err)
	}
	return res, nil
}

// Mem is the in-memory limiter of tests and of the wiring without Redis: a
// fixed window per (rule, key). Fail simulates an unavailable Redis.
type Mem struct {
	clock clock.Clock
	mu    sync.Mutex
	win   map[string]*window
	fail  error
	calls []string // "rule|key"
}

type window struct {
	start time.Time
	n     int
}

// NewMem returns an empty in-memory limiter.
func NewMem(clk clock.Clock) *Mem { return &Mem{clock: clk, win: map[string]*window{}} }

// Fail makes Allow and Refund return err (nil restores them).
func (m *Mem) Fail(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fail = err
}

// Calls returns "rule|key" of every Allow call in order.
func (m *Mem) Calls() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.calls...)
}

// Allow implements Limiter.
func (m *Mem) Allow(_ context.Context, rule Rule, key string) (Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, rule.Name+"|"+key)
	if m.fail != nil {
		return Result{}, m.fail
	}
	now := m.clock.Now()
	w := m.current(rule, key)
	if w == nil {
		w = &window{start: now}
		m.win[rule.Name+"|"+key] = w
	}
	if w.n >= rule.burst() {
		return Result{RetryAfter: w.start.Add(rule.Per).Sub(now)}, nil
	}
	w.n++
	return Result{Allowed: true, Remaining: rule.burst() - w.n}, nil
}

// Refund implements Limiter.
func (m *Mem) Refund(_ context.Context, rule Rule, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return m.fail
	}
	if w := m.current(rule, key); w != nil && w.n > 0 {
		w.n--
	}
	return nil
}

// Taken returns how many units of key under rule are taken now.
func (m *Mem) Taken(rule Rule, key string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if w := m.current(rule, key); w != nil {
		return w.n
	}
	return 0
}

// current returns the running window of (rule, key), nil when there is
// none. The caller holds the lock.
func (m *Mem) current(rule Rule, key string) *window {
	w := m.win[rule.Name+"|"+key]
	if w == nil || !m.clock.Now().Before(w.start.Add(rule.Per)) {
		return nil
	}
	return w
}

// ErrUnavailable is what a test limiter returns to simulate a Redis outage.
var ErrUnavailable = errors.New("ratelimit: limiter unavailable")
