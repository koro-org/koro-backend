package ratelimit

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"uuid"

	"github.com/danielgtaylor/huma/v2"
	"github.com/gin-gonic/gin"

	"koro/internal/authz"
	"koro/internal/platform/httpx"
	"koro/internal/platform/httpx/op"
	"koro/internal/platform/obs"
	"koro/internal/platform/problem"
)

// AccessReasonHeader carries the justification of a break-glass request
// (03 §6.3); with it, B operations also count against break_glass.
const AccessReasonHeader = httpx.HeaderAccessReason

// Middleware applies the operation's x-koro-rate-limit class (op.Koro
// always writes one). Register it on the root API after authentication,
// before the routes: actor keys need the resolved actor.
//
// A request GlobalIP saw with a credential is first counted in global_ip
// here, per account once authentication resolved it, per IP otherwise
// (session.go, BE-264).
func Middleware(api huma.API, l Limiter, log *slog.Logger) func(huma.Context, func(huma.Context)) {
	rules := Rules()
	breakGlass, global := rules[op.RateBreakGlass], accountGlobal()
	return func(ctx huma.Context, next func(huma.Context)) {
		if takeCredentialed(ctx.Context()) && !check(api, ctx, l, log, global) {
			return
		}
		o := ctx.Operation()
		class, _ := o.Extensions[op.ExtRateLimit].(string)
		rule, ok := rules[op.RateLimit(class)]
		if !ok || rule.Name == string(op.RateGlobalIP) {
			next(ctx)
			return
		}
		if !check(api, ctx, l, log, rule) {
			return
		}
		if bg, _ := o.Extensions[op.ExtBreakGlass].(bool); bg && ctx.Header(AccessReasonHeader) != "" {
			if !check(api, ctx, l, log, breakGlass) {
				return
			}
		}
		next(ctx)
	}
}

// check counts the request; false means a response was written. A
// non-strict class that would count koro-web's cookie-free call by IP is
// skipped: GlobalIP already counted it in WebRule (web.go).
func check(api huma.API, ctx huma.Context, l Limiter, log *slog.Logger, rule Rule) bool {
	c := ctx.Context()
	k, byIP := key(ctx, rule.Key)
	if byIP && !rule.Strict && isWebCall(c) {
		return true
	}
	res, err := l.Allow(c, rule, k)
	switch {
	case err != nil && rule.Strict:
		log.LogAttrs(c, slog.LevelError, "rate limiter unavailable (fail closed)", slog.String("rule", rule.Name), slog.String("err", err.Error()))
		_ = huma.WriteErr(api, ctx, http.StatusServiceUnavailable, "", problem.ErrUnavailable)
		return false
	case err != nil:
		log.LogAttrs(c, slog.LevelWarn, "rate limiter unavailable (fail open)", slog.String("rule", rule.Name), slog.String("err", err.Error()))
		return true
	case !res.Allowed:
		action, _ := ctx.Operation().Extensions[op.ExtAction].(string)
		Refused(c, log, rule, action)
		ctx.SetHeader("Retry-After", problem.RetryAfterSeconds(res.RetryAfter))
		_ = huma.WriteErr(api, ctx, http.StatusTooManyRequests, "", problem.ErrRateLimited)
		return false
	}
	return true
}

// Refused logs and counts a request refused with 429 by its operation's
// rule (class), or by a rule its service applies itself and reports here
// (identity's auth_login_fail, BE-272). The refusal comes before the work,
// so it is no verdict on the request (for the reauth class: no proof was
// looked at) and no audit record is written (T-322, BE-078): the log line
// names the rule and the action (actor_id and request_id come from the
// context), the counter koro_ratelimit_rejected_total{rule,action} (05
// §11.4) never the actor.
// The rules that fail closed (Strict: sign-in, tokens, reauth, export,
// break-glass) are the security-relevant ones and log at WARN; so do
// koro-web's bucket (WebRule, action "unknown": it is applied before the
// route's operation), whose refusals mean public pages fail (BE-119), and
// session_ip (SessionIPRule, also "unknown"), whose refusals mean every
// signed-in user behind that address fails (BE-264).
func Refused(ctx context.Context, log *slog.Logger, rule Rule, action string) {
	if action == "" {
		action = "unknown"
	}
	level := slog.LevelInfo
	if rule.Strict || rule.Key == KeyWeb || rule.Name == sessionIPName {
		level = slog.LevelWarn
	}
	log.LogAttrs(ctx, level, "rate limited", slog.String("rule", rule.Name), slog.String("action", action))
	httpx.MetricsFrom(ctx).RateLimitRejected(rule.Name, action)
}

// key builds the counter key of a request; it holds IDs and IPs only.
// byIP reports that the key is the client IP.
func key(ctx huma.Context, kind KeyKind) (k string, byIP bool) {
	c := ctx.Context()
	switch kind {
	case KeyOrg:
		if id, err := uuid.Parse(ctx.Param("org_id")); err == nil {
			return "org:" + id.String(), false
		}
		return key(ctx, KeyActor)
	case KeyProvider:
		if p := ctx.Param("provider"); p != "" && len(p) <= 32 {
			return "provider:" + p, false
		}
	case KeyActor:
		if a := authz.ActorOrAnonymous(c); a.IsUser() {
			return "user:" + a.UserID.String(), false
		}
	}
	return ClientKey(c), true
}

// ClientKey is the limiter key of the request's client address
// (httpx.ClientIPFrom): IPKey. Services that count per client address use
// it too, so that every per-IP counter treats IPv6 alike.
func ClientKey(ctx context.Context) string { return IPKey(httpx.ClientIPFrom(ctx)) }

// IPKey is the limiter key of a client address: "ip:" and the IPv4 address,
// or the /64 prefix of an IPv6 one. A subscriber's network is a whole /64
// (RFC 6177; SLAAC and privacy addresses pick any address in it at will),
// so a key per IPv6 address would let one caller step out of every per-IP
// limit by changing address. An IPv4-mapped IPv6 address counts as the
// IPv4 one; a zone is dropped. "ip:unknown" without an address; a value
// that does not parse is kept as it is.
func IPKey(ip string) string {
	a, err := netip.ParseAddr(strings.TrimSpace(ip))
	switch {
	case ip == "":
		return "ip:unknown"
	case err != nil:
		return "ip:" + ip
	}
	a = a.Unmap().WithZone("")
	if a.Is6() {
		p, err := a.Prefix(64)
		if err == nil {
			return "ip:" + p.String()
		}
	}
	return "ip:" + a.String()
}

// GlobalIP is the gin middleware of global_ip (every route except the
// health probes); it fails open. typeBase is PROBLEM_TYPE_BASE. web holds
// koro-web's keys (zero value: none): a request web recognises is counted
// in WebRule instead and marked for Middleware (web.go). WebKeyHeader is
// removed from every request here, so nothing after it sees the key.
//
// A request that carries a credential is counted in SessionIPRule instead
// and its global_ip count is left to Middleware, which knows the actor;
// if Middleware never counts it, it is counted here per IP once answered,
// a panic included (session.go, BE-264). A WebSocket handshake is counted
// in global_ip per IP before anything else, credential or not: its route
// authenticates itself, outside Middleware. Middleware must be installed
// with GlobalIP.
func GlobalIP(l Limiter, log *slog.Logger, typeBase string, web WebKeys) gin.HandlerFunc {
	global, webRule, session := Rules()[op.RateGlobalIP], WebRule(), SessionIPRule()
	return func(c *gin.Context) {
		isWeb := web.webCall(c.Request)
		c.Request.Header.Del(WebKeyHeader)
		if p := c.Request.URL.Path; p == "/healthz" || p == "/readyz" {
			c.Next()
			return
		}
		ctx := c.Request.Context()
		rule, k := global, ClientKey(ctx)
		var cred *credentialed
		switch {
		case isWeb:
			ctx = withWebCall(ctx)
			c.Request = c.Request.WithContext(ctx)
			rule, k = webRule, webBucket
		case isWebSocket(c.Request):
			// counted per IP like an anonymous request (session.go)
		case carriesCredential(c.Request):
			cred = &credentialed{}
			ctx = withCredentialed(ctx, cred)
			c.Request = c.Request.WithContext(ctx)
			rule = session
		}
		res, err := l.Allow(ctx, rule, k)
		switch {
		case err != nil:
			log.LogAttrs(ctx, slog.LevelWarn, "rate limiter unavailable (fail open)", slog.String("rule", rule.Name), slog.String("err", err.Error()))
		case !res.Allowed:
			if rule.Name != global.Name {
				Refused(ctx, log, rule, "")
			}
			p := problem.FromError(problem.ErrRateLimited, typeBase)
			if rid := obs.RequestID(ctx); rid != "" {
				p.Instance = "urn:koro:request:" + rid
			}
			b, _ := json.Marshal(p)
			c.Header("Retry-After", problem.RetryAfterSeconds(res.RetryAfter))
			c.Data(p.Status, problem.ContentType, b)
			c.Abort()
			return
		}
		if cred != nil {
			defer func() { // also while a panic unwinds to recoverProblem
				if cred.counted.CompareAndSwap(false, true) {
					countAnswered(ctx, l, log, global, k)
				}
			}()
		}
		c.Next()
	}
}

// countAnswered counts an answered credentialed request that Middleware
// did not count (a rejected credential on a protected operation, an
// unknown route, a panic before Middleware) in global_ip per IP, as if it
// had come without one. It cannot refuse what is already answered; it fills
// the bucket the address's next anonymous or unresolved requests meet.
// The request's context may be done by now; the count is not.
func countAnswered(ctx context.Context, l Limiter, log *slog.Logger, global Rule, ip string) {
	ctx = context.WithoutCancel(ctx)
	if _, err := l.Allow(ctx, global, ip); err != nil {
		log.LogAttrs(ctx, slog.LevelWarn, "rate limiter unavailable (fail open)", slog.String("rule", global.Name), slog.String("err", err.Error()))
	}
}
