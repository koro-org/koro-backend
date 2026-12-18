package identity_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/gin-gonic/gin"

	"koro/internal/authz/authztest"
	"koro/internal/identity"
	"koro/internal/platform/httpx"
	"koro/internal/platform/httpx/op"
	"koro/internal/platform/obs"
	"koro/internal/platform/ratelimit"
)

// BE-263 (Q-115): sign-up and its e-mail verification carry no per-IP
// limit (a campus network reaches the API from one address); the limits
// that protect a person, per e-mail address, stay and fail closed.

// campusIP is the one address a campus network's students share.
const campusIP = "198.51.100.10"

// newSignupApp serves identity's operations behind the production rate
// limits: global_ip (gin) and the operation classes (huma), both on e.lim.
func newSignupApp(t *testing.T, e *env) http.Handler {
	t.Helper()
	app, err := httpx.New(httpx.Deps{
		Log: obs.Discard(), Actors: authztest.NewResolver(authztest.Personas()...),
		Middleware: []gin.HandlerFunc{ratelimit.GlobalIP(e.lim, obs.Discard(), "", ratelimit.WebKeys{})},
	})
	if err != nil {
		t.Fatal(err)
	}
	app.API.UseMiddleware(ratelimit.Middleware(app.API, e.lim, obs.Discard()))
	identity.Register(app.V1, e.svc)
	return app.Handler()
}

// signupPost posts body as JSON to /api/v1+path from ip.
func signupPost(t *testing.T, h http.Handler, path, ip string, body any) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1"+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = ip + ":40000"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// registerBody is a valid registerAccount body for email.
func registerBody(e *env, email string) map[string]any {
	return map[string]any{
		"email": email, "password": goodPassword, "first_name": "Ada", "last_name": "Yılmaz", "birth_date": "2003-04-23",
		"signup_persona": "student", "locale": identity.LocaleTR,
		"privacy_notice_version_id": e.notices.privacy.ID.String(), "terms_notice_version_id": e.notices.terms.ID.String(),
	}
}

// wantRateLimited checks a 429 rate_limited answer with its Retry-After.
func wantRateLimited(t *testing.T, what string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), `"code":"rate_limited"`) ||
		rec.Header().Get("Retry-After") == "" {
		t.Fatalf("%s = %d %s (Retry-After %q), want 429 rate_limited with Retry-After", what, rec.Code, rec.Body,
			rec.Header().Get("Retry-After"))
	}
}

// TestSignup_NoPerIPLimit: a whole stand of students behind one campus IP
// registers, confirms and asks for the e-mail again, more often than any
// former per-IP class allowed (auth_register 5/h, auth_email 3/h,
// token_confirm 20/h). Only the general ceilings (global_ip, write_default)
// count the IP; the sign-up classes count addresses.
func TestSignup_NoPerIPLimit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	h := newSignupApp(t, e)
	const n = 25
	for i := range n {
		if rec := signupPost(t, h, "/auth/register", campusIP, registerBody(e, fmt.Sprintf("student%02d@example.com", i))); rec.Code != http.StatusAccepted {
			t.Fatalf("registration %d = %d %s", i+1, rec.Code, rec.Body)
		}
	}
	e.deliver(t)
	var tokens []string
	for _, m := range e.mail.sent() {
		if m.Template == "identity.verify_email" {
			tokens = append(tokens, m.Data["token"].(string))
		}
	}
	if len(tokens) != n {
		t.Fatalf("%d verification e-mails, want %d", len(tokens), n)
	}
	for i, tok := range tokens {
		if rec := signupPost(t, h, "/auth/email-verifications/confirm", campusIP, map[string]string{"token": tok}); rec.Code != http.StatusNoContent {
			t.Fatalf("confirmation %d = %d %s", i+1, rec.Code, rec.Body)
		}
	}
	for i := range n {
		id, ok, err := e.svc.FindByEmail(t.Context(), fmt.Sprintf("student%02d@example.com", i))
		if err != nil || !ok {
			t.Fatalf("student %d: %v %v", i, ok, err)
		}
		if u, err := e.store.User(t.Context(), id); err != nil || u.Status != identity.StatusActive {
			t.Fatalf("student %d after confirmation: %+v %v", i, u.Status, err)
		}
	}
	for i := range n {
		if rec := signupPost(t, h, "/auth/email-verifications/resend", campusIP, map[string]string{"email": fmt.Sprintf("late%02d@example.com", i)}); rec.Code != http.StatusAccepted {
			t.Fatalf("resend %d = %d %s", i+1, rec.Code, rec.Body)
		}
	}

	counted := map[string]int{}
	for _, c := range e.lim.Calls() {
		rule, key, _ := strings.Cut(c, "|")
		counted[rule]++
		switch rule {
		case string(op.RateGlobalIP), string(op.RateWriteDefault): // the general ceilings of every anonymous write
			if key != "ip:"+campusIP {
				t.Errorf("%s counted %q", rule, key)
			}
		case string(op.RateAuthRegister), string(op.RateAuthEmail): // per address, in the service
			if !strings.HasPrefix(key, "email:") && !strings.HasPrefix(key, "ip:"+campusIP+"|email:") {
				t.Errorf("%s counted %q, want an address key", rule, key)
			}
		case "signup_email_budget_hour", "signup_email_budget_day": // BE-265: the worker's platform budget, never per IP
			if key != "all" {
				t.Errorf("%s counted %q, want the platform key", rule, key)
			}
		case "signup_email_source_hour", "signup_email_source_day": // BE-265: the source's share of the e-mails, not of the sign-ups
			if key != "src:"+campusIP {
				t.Errorf("%s counted %q, want the source key", rule, key)
			}
		default:
			t.Errorf("unexpected rate limit count %q", c)
		}
	}
	// 3n requests; registrations and resends each count their address alone
	// and with the IP.
	if counted["global_ip"] != 3*n || counted["write_default"] != 3*n || counted["auth_register"] != 2*n || counted["auth_email"] != 2*n {
		t.Fatalf("rate limit counts %v", counted)
	}
}

// TestSignup_PerAddressLimitsStay: what protects one person's mailbox
// stays, whatever the IP: 5 registrations an hour per address (a new and a
// taken one alike, so the 429 tells nothing), 3 verification e-mails an
// hour per address; both fail closed without the limiter. Confirming a
// token needs no limiter (256 random bits).
func TestSignup_PerAddressLimitsStay(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	h := newSignupApp(t, e)
	ipOf := func(i int) string { return fmt.Sprintf("203.0.113.%d", i+1) }
	mailsTo := func(addr, template string) int {
		n := 0
		for _, m := range e.mail.sent() {
			if m.ToEmail == addr && m.Template == template {
				n++
			}
		}
		return n
	}

	// A new address: five registrations from five networks, each mails
	// its owner a fresh link; the sixth stops, from yet another network.
	for i := range 5 {
		if rec := signupPost(t, h, "/auth/register", ipOf(i), registerBody(e, "target@example.com")); rec.Code != http.StatusAccepted {
			t.Fatalf("registration %d = %d %s", i+1, rec.Code, rec.Body)
		}
		e.deliver(t)
	}
	wantRateLimited(t, "6th registration of a new address", signupPost(t, h, "/auth/register", ipOf(5), registerBody(e, "TARGET@example.com")))
	// BE-268: the first registration's verification link, then for each
	// newer one a link that sets the password of the account the second
	// one opened in place of the unverified one.
	if verify, signup := mailsTo("target@example.com", "identity.verify_email"), mailsTo("target@example.com", "identity.signup_password"); verify != 1 || signup != 4 {
		t.Fatalf("%d verification and %d sign-up e-mails to the address, want 1 and 4", verify, signup)
	}

	// A taken address answers alike: its own registration and four more,
	// each a sign-up attempt notice to the owner, then 429.
	e.activeUser(t, "owner@example.com")
	e.runNotices(t)
	for i := range 4 {
		if rec := signupPost(t, h, "/auth/register", ipOf(i), registerBody(e, "owner@example.com")); rec.Code != http.StatusAccepted {
			t.Fatalf("registration %d of a taken address = %d %s", i+2, rec.Code, rec.Body)
		}
	}
	wantRateLimited(t, "6th registration of a taken address", signupPost(t, h, "/auth/register", ipOf(9), registerBody(e, "owner@example.com")))
	e.runNotices(t)
	notices := 0
	for _, m := range e.mail.sent() {
		if m.ToEmail == "owner@example.com" && m.Template == "identity.security_notice" && m.Data["kind"] == identity.NoticeSignupAttempt {
			notices++
		}
	}
	if notices != 4 {
		t.Fatalf("%d sign-up attempt notices to the owner, want 4", notices)
	}

	// Resend: three an hour per address, from any network.
	for i := range 3 {
		if rec := signupPost(t, h, "/auth/email-verifications/resend", ipOf(i), map[string]string{"email": "quiet@example.com"}); rec.Code != http.StatusAccepted {
			t.Fatalf("resend %d = %d %s", i+1, rec.Code, rec.Body)
		}
	}
	wantRateLimited(t, "4th resend", signupPost(t, h, "/auth/email-verifications/resend", ipOf(7), map[string]string{"email": "quiet@example.com"}))

	// Limiter down: the general ceilings fail open, the address limits
	// fail closed; a token confirmation depends on no limiter.
	e.lim.Fail(ratelimit.ErrUnavailable)
	if rec := signupPost(t, h, "/auth/register", campusIP, registerBody(e, "fresh@example.com")); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("registration without the limiter = %d %s, want 503", rec.Code, rec.Body)
	}
	if rec := signupPost(t, h, "/auth/email-verifications/resend", campusIP, map[string]string{"email": "fresh@example.com"}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("resend without the limiter = %d %s, want 503", rec.Code, rec.Body)
	}
	stranger := strings.Repeat("A", 52)
	if rec := signupPost(t, h, "/auth/email-verifications/confirm", campusIP, map[string]string{"token": stranger}); rec.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(rec.Body.String(), `"code":"identity.invalid_token"`) {
		t.Fatalf("confirmation without the limiter = %d %s, want 422 identity.invalid_token", rec.Code, rec.Body)
	}
	if _, found, err := e.svc.FindByEmail(t.Context(), "fresh@example.com"); err != nil || found {
		t.Fatalf("account created without the limiter: %v %v", found, err)
	}
	// The keys never hold an address.
	for _, c := range e.lim.Calls() {
		hasNoSecret(t, "rate limit key", strings.ToLower(c), "target@example.com", "owner@example.com", "quiet@example.com", "fresh@example.com")
	}
}

// TestSignup_RateLimitClasses pins the classes in the OpenAPI document:
// the sign-up operations take write_default, confirmPasswordReset, which
// finishes a sign-up too, among them (BE-268); the other token and e-mail
// operations keep their per-IP classes (BE-263 changes only sign-up).
func TestSignup_RateLimitClasses(t *testing.T) {
	t.Parallel()
	app, err := httpx.New(httpx.Deps{Log: obs.Discard()})
	if err != nil {
		t.Fatal(err)
	}
	identity.Register(app.V1, nil)
	ops := map[string]*huma.Operation{}
	for _, item := range app.API.OpenAPI().Paths {
		for _, o := range []*huma.Operation{item.Get, item.Post, item.Put, item.Patch, item.Delete} {
			if o != nil {
				ops[o.OperationID] = o
			}
		}
	}
	for id, want := range map[string]op.RateLimit{
		"registerAccount":            op.RateWriteDefault,
		"confirmEmail":               op.RateWriteDefault,
		"resendEmailVerification":    op.RateWriteDefault,
		"createSession":              op.RateAuthLogin,
		"requestPasswordReset":       op.RateAuthPasswordReset,
		"confirmPasswordReset":       op.RateWriteDefault, // BE-268
		"verifyPasswordResetSmsCode": op.RateAuthPasswordReset,
		"completePasswordResetSms":   op.RateTokenConfirm,
		"confirmEmailChange":         op.RateTokenConfirm,
		"confirmEduVerification":     op.RateWriteDefault, // BE-264
		"startEduVerification":       op.RateWriteDefault, // BE-264
	} {
		o := ops[id]
		if o == nil {
			t.Errorf("%s not registered", id)
			continue
		}
		if got := fmt.Sprint(o.Extensions[op.ExtRateLimit]); got != string(want) {
			t.Errorf("%s rate class = %s, want %s", id, got, want)
		}
	}
	// No operation carries auth_register any more; the class lives on as
	// identity's per-address registration limit.
	for id, o := range ops {
		if o.Extensions[op.ExtRateLimit] == string(op.RateAuthRegister) {
			t.Errorf("%s carries auth_register", id)
		}
	}
}
