package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/config"
	"koro/internal/platform/httpx"
	"koro/internal/platform/httpx/op"
	"koro/internal/platform/obs"
	"koro/internal/platform/problem"
	smsmailpit "koro/internal/platform/sms/mailpit"
	"koro/internal/platform/token"
)

// TestWire_SMSMailpitBox (BE-178): SMS_PROVIDER=mailpit wires the
// development SMS box at SMS_MAILPIT_ADDR without connecting (Mailpit may
// start later); an unusable address stops the build. Staging and prod
// never get here: the configuration refuses the adapter
// (config TestSMS_MailpitDevOnly).
func TestWire_SMSMailpitBox(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	cfg := config.SMS{Provider: config.SMSProviderMailpit, MailpitAddr: "127.0.0.1:1", Timeout: 10 * time.Second}
	s, err := smsSenders(c, cfg).pick("SMS_PROVIDER", config.SMSProviderMailpit)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.(*smsmailpit.Sender); !ok {
		t.Fatalf("sender = %T, want *mailpit.Sender", s)
	}
	cfg.MailpitAddr = "localhost"
	if _, err := smsSenders(c, cfg).pick("SMS_PROVIDER", config.SMSProviderMailpit); err == nil {
		t.Fatal("an address without a port was wired")
	}
}

// TestWire_SMSBudgetDefaults (BE-181): the configuration's budget and the
// value identity falls back to are the same.
func TestWire_SMSBudgetDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load[struct {
		config.Common
		SMS config.SMS
	}](map[string]string{"APP_ENV": "dev"})
	if err != nil {
		t.Fatal(err)
	}
	if got := (identity.SMSBudget{PerHour: cfg.SMS.BudgetPerHour, PerDay: cfg.SMS.BudgetPerDay}); got != identity.DefaultSMSBudget {
		t.Fatalf("configuration %+v, identity %+v", got, identity.DefaultSMSBudget)
	}
}

// TestWire_SMSMetrics (BE-181): the API and the worker each register
// koro_sms_codes_total on their own registry.
func TestWire_SMSMetrics(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	if err := c.identity.metrics(obs.NewMetrics()); err != nil {
		t.Fatal(err)
	}
	if err := c.identity.metrics(nil); err != nil {
		t.Fatalf("metrics off: %v", err)
	}
}

// TestWire_IdentityChallengeID (BE-310): over HTTP, both operations of the
// second step refuse a challenge_id that cannot name a sign-in with 422 on
// the field and answer 401 identity.mfa_login_failed to one that names none,
// in the form of either release.
func TestWire_IdentityChallengeID(t *testing.T) {
	t.Parallel()
	e := newActorEnv(t)
	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: e.c.actors})
	if err != nil {
		t.Fatal(err)
	}
	e.c.registerRoutes(app.V1)
	unknown, _, err := token.New()
	if err != nil {
		t.Fatal(err)
	}
	for path, rest := range map[string]string{"/api/v1/auth/sessions/mfa": `,"totp_code":"123456"`, "/api/v1/auth/sessions/mfa/sms": ""} {
		for _, c := range []struct {
			name, id, body string
			code           int
		}{
			{"empty", "", "body.challenge_id", http.StatusUnprocessableEntity},
			{"malformed", "not-a-challenge", "body.challenge_id", http.StatusUnprocessableEntity},
			{"cut short", unknown[:42], "body.challenge_id", http.StatusUnprocessableEntity},
			{"unknown", unknown, "identity.mfa_login_failed", http.StatusUnauthorized},
			{"unknown UUID", uuid.NewV4().String(), "identity.mfa_login_failed", http.StatusUnauthorized},
		} {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(`{"challenge_id":"`+c.id+`"`+rest+`}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			app.Handler().ServeHTTP(rec, req)
			if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.body) {
				t.Errorf("%s, %s challenge_id = %d %s; want %d with %q", path, c.name, rec.Code, rec.Body, c.code, c.body)
			}
		}
	}
}

// TestWire_IdentitySMSResetTwoSteps (BE-240): over HTTP, the SMS code of a
// password reset is verified alone (200 with reset_token, never cached), the
// token sets the new password once (204; the account's session closes) and a
// second use is 422 identity.invalid_token. The document marks the single
// step deprecated and gives both steps the action and the rate limit of a
// reset.
func TestWire_IdentitySMSResetTwoSteps(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newActorEnv(t)
	u := e.user(t, nil)
	sess := e.session(t, u, identity.ClientMobile)
	now := e.clk.Now().UTC().Truncate(time.Microsecond)
	const number, code = "+905550000093", "135791"
	on := now.Add(-identity.SMSResetWait)
	if err := e.store.PutPhone(ctx, identity.Phone{UserID: u.ID, Number: number, VerifiedAt: now, SMSResetEnabledAt: &on}); err != nil {
		t.Fatal(err)
	}
	id := uuid.NewV7()
	mac, err := identity.SMSCodeMAC(testDeriver(), "test1", id, code)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.InsertSMSCode(ctx, identity.SMSCode{ID: id, UserID: u.ID, Purpose: identity.SMSPasswordReset, Number: number,
		KeyID: "test1", CodeHash: mac, ExpiresAt: now.Add(10 * time.Minute), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: e.c.actors})
	if err != nil {
		t.Fatal(err)
	}
	e.c.registerRoutes(app.V1)
	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/auth/password-resets/sms/"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		return rec
	}

	rec := post("verify", `{"email":"`+u.Email+`","code":"`+code+`"}`)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("verify = %d %s (Cache-Control %q)", rec.Code, rec.Body, rec.Header().Get("Cache-Control"))
	}
	var grant struct {
		ResetToken string    `json:"reset_token"`
		ExpiresAt  time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &grant); err != nil || !token.WellFormed(grant.ResetToken) ||
		!grant.ExpiresAt.Equal(e.clk.Now().Add(identity.SMSResetGrantTTL)) {
		t.Fatalf("verify body %s: %v", rec.Body, err)
	}
	complete := `{"reset_token":"` + grant.ResetToken + `","new_password":"Yepyeni-Sifre-Matris-77"}`
	if rec := post("complete", complete); rec.Code != http.StatusNoContent {
		t.Fatalf("complete = %d %s", rec.Code, rec.Body)
	}
	if _, err := e.resolve(ctx, httpx.TransportBearer, sess); !errors.Is(err, problem.ErrUnauthenticated) {
		t.Fatalf("the session after the reset: %v, want closed", err)
	}
	if rec := post("complete", complete); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "identity.invalid_token") {
		t.Fatalf("second use = %d %s", rec.Code, rec.Body)
	}

	oapi := specApp(t)
	for path, want := range map[string]struct {
		id         string
		deprecated bool
		rate       op.RateLimit
	}{
		"/api/v1/auth/password-resets/sms/confirm":  {"confirmPasswordResetSms", true, op.RateAuthPasswordReset},
		"/api/v1/auth/password-resets/sms/verify":   {"verifyPasswordResetSmsCode", false, op.RateAuthPasswordReset},
		"/api/v1/auth/password-resets/sms/complete": {"completePasswordResetSms", false, op.RateTokenConfirm},
	} {
		item := oapi.Paths[path]
		if item == nil || item.Post == nil {
			t.Fatalf("no POST %s", path)
		}
		p := item.Post
		if p.OperationID != want.id || p.Deprecated != want.deprecated || p.Extensions[op.ExtAction] != string(authz.IdentityPasswordReset) ||
			p.Extensions[op.ExtRateLimit] != string(want.rate) {
			t.Errorf("%s: %s deprecated %v action %v rate %v", path, p.OperationID, p.Deprecated, p.Extensions[op.ExtAction],
				p.Extensions[op.ExtRateLimit])
		}
	}
}
