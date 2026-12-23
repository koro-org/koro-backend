package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"

	"koro/internal/identity"
	"koro/internal/notify"
	"koro/internal/platform/httpx"
)

// device is one client of an account over HTTP: a browser that keeps the
// session cookie, or the mobile app that keeps the bearer token. It stores
// what the answers tell it to, like the real ones (BE-302): a browser every
// Set-Cookie, the app the token of its sign-in and every
// X-Koro-Session-Token.
type device struct {
	t      *testing.T
	app    *httpx.App
	mobile bool
	cred   string // the token it holds; "" signed out
}

// answer is one decoded answer.
type answer struct {
	code int
	body map[string]any
	rec  *httptest.ResponseRecorder
}

func (d *device) do(method, path, body string) answer {
	d.t.Helper()
	if body == "" {
		return d.send(method, path, nil)
	}
	return d.send(method, path, strings.NewReader(body))
}

func (d *device) send(method, path string, body io.Reader) answer {
	d.t.Helper()
	req := httptest.NewRequestWithContext(d.t.Context(), method, path, body)
	req.Header.Set("X-Koro-Client", "web")
	if d.mobile {
		req.Header.Set("X-Koro-Client", "mobile")
	}
	switch {
	case d.cred == "":
	case d.mobile:
		req.Header.Set("Authorization", "Bearer "+d.cred)
	default:
		req.Header.Set("Cookie", httpx.SessionCookieName+"="+d.cred)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	d.app.Handler().ServeHTTP(rec, req)
	a := answer{code: rec.Code, rec: rec}
	_ = json.Unmarshal(rec.Body.Bytes(), &a.body)
	res := rec.Result()
	defer func() { _ = res.Body.Close() }()
	cookies, header := res.Cookies(), res.Header.Get(identity.HeaderSessionToken)
	if d.mobile {
		if len(cookies) != 0 {
			d.t.Fatalf("%s %s set a cookie on the mobile app", method, path)
		}
		if tok, _ := a.body["token"].(string); tok != "" {
			d.cred = tok
		}
		if header != "" {
			d.cred = header
		}
		return a
	}
	if _, ok := a.body["token"]; ok || header != "" {
		d.t.Fatalf("%s %s showed a browser its token", method, path)
	}
	for _, c := range cookies {
		if c.Name != httpx.SessionCookieName {
			continue
		}
		if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" {
			d.t.Fatalf("%s %s: session cookie attributes %+v", method, path, c.SameSite)
		}
		d.cred = c.Value
	}
	return a
}

// want is do with the expected status.
func (d *device) want(code int, method, path, body string) answer {
	d.t.Helper()
	a := d.do(method, path, body)
	if a.code != code {
		d.t.Fatalf("%s %s = %d %v, want %d", method, path, a.code, a.body["code"], code)
	}
	return a
}

// sessionsHTTP is an account and the container its devices talk to.
type sessionsHTTP struct {
	*actorEnv
	t    *testing.T
	u    identity.User
	app  *httpx.App
	logs *bytes.Buffer
}

// newSessionsHTTP builds the container's API; setup may install middleware
// before the routes.
func newSessionsHTTP(t *testing.T, setup ...func(c *container, app *httpx.App)) *sessionsHTTP {
	t.Helper()
	e := newActorEnv(t)
	logs := &bytes.Buffer{}
	app, err := httpx.New(httpx.Deps{Log: slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})), Actors: e.c.actors})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range setup {
		f(e.c, app)
	}
	e.c.registerRoutes(app.V1)
	return &sessionsHTTP{actorEnv: e, t: t, u: e.user(t, nil), app: app, logs: logs}
}

func (s *sessionsHTTP) device(mobile bool) *device {
	return &device{t: s.t, app: s.app, mobile: mobile}
}

func (s *sessionsHTTP) login(d *device, u identity.User) {
	d.t.Helper()
	before := d.cred
	d.want(http.StatusOK, http.MethodPost, "/api/v1/auth/sessions", `{"email":"`+u.Email+`","password":"`+matrixReauthPassword+`"}`)
	if d.cred == "" || d.cred == before {
		d.t.Fatal("the sign-in gave no new credential")
	}
}

// changeProof is the body of startTotpChange: the password and one code.
func (s *sessionsHTTP) changeProof(kind, code string) string {
	return `{"reauth":{"password":"` + matrixReauthPassword + `","` + kind + `":"` + code + `"}}`
}

// code is the TOTP code of a new step of secret.
func (s *sessionsHTTP) code(secret string) string {
	s.t.Helper()
	s.c.infra.clock.(interface{ Advance(time.Duration) }).Advance(30 * time.Second)
	c, err := totp.GenerateCodeCustom(secret, s.clk.Now(), totp.ValidateOpts{Period: 30, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
	if err != nil {
		s.t.Fatal(err)
	}
	return c
}

const pwReauth = `"reauth":{"password":"` + matrixReauthPassword + `"}`

// TestSession_OtherSessionsEndWithMFA (BE-302): when the holder turns the
// second step on, the account's sessions on other devices are refused at
// their next request (401) and the holder's own goes on, with a new
// credential the answer itself carries; the earlier credential stops working
// too. The same when another authenticator app takes over (BE-311), when the
// recovery codes are replaced and when the second step goes off. On the web
// and in the mobile app.
func TestSession_OtherSessionsEndWithMFA(t *testing.T) {
	t.Parallel()
	for name, mobile := range map[string]bool{"web": false, "mobile": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSessionsHTTP(t)
			mine := s.device(mobile)
			s.login(mine, s.u)

			// step runs one change of the second step on the holder's device
			// while others hold a web session, a mobile session and a copy of the
			// holder's credential.
			var secret string
			step := func(what string, change func() answer) answer {
				t.Helper()
				copied := *mine
				others := []*device{&copied}
				for _, kind := range []bool{false, true} {
					d := s.device(kind)
					d.cred = s.session(t, s.u, map[bool]identity.ClientKind{false: identity.ClientWeb, true: identity.ClientMobile}[kind])
					others = append(others, d)
				}
				for _, d := range others {
					d.want(http.StatusOK, http.MethodGet, "/api/v1/me", "")
				}
				a := change()
				if mine.cred == "" || mine.cred == copied.cred {
					t.Fatalf("%s kept the credential of the current session", what)
				}
				if log := s.logs.String(); strings.Contains(log, mine.cred) || strings.Contains(log, copied.cred) {
					t.Fatalf("%s: the log holds a session's token", what)
				}
				for i, d := range others {
					if got := d.want(http.StatusUnauthorized, http.MethodGet, "/api/v1/me", ""); got.body["code"] != "unauthenticated" {
						t.Fatalf("%s: other device %d = %v", what, i, got.body)
					}
				}
				mine.want(http.StatusOK, http.MethodGet, "/api/v1/me", "")
				list := mine.want(http.StatusOK, http.MethodGet, "/api/v1/me/sessions", "")
				if items, _ := list.body["items"].([]any); len(items) != 1 || items[0].(map[string]any)["current"] != true {
					t.Fatalf("%s: sessions left = %v, want the current one", what, list.body["items"])
				}
				return a
			}

			enr := mine.want(http.StatusOK, http.MethodPost, "/api/v1/me/mfa/totp", "{"+pwReauth+"}")
			secret, _ = enr.body["secret_base32"].(string)
			a := step("confirmTotp", func() answer {
				return mine.want(http.StatusOK, http.MethodPost, "/api/v1/me/mfa/totp/confirm", `{"code":"`+s.code(secret)+`",`+pwReauth+`}`)
			})
			if codes, _ := a.body["recovery_codes"].([]any); len(codes) != 10 {
				t.Fatalf("recovery codes: %d", len(codes))
			}
			// Another authenticator app (BE-311): the new one's secret is the
			// account's from here on.
			var next string
			a = step("confirmTotpChange", func() answer {
				const path = "/api/v1/me/mfa/totp/change"
				if r := mine.want(http.StatusForbidden, http.MethodPost, path, "{"+pwReauth+"}"); r.body["code"] != "identity.reauth_required" {
					t.Fatalf("a change with the password alone = %v", r.body["code"])
				}
				if r := mine.want(http.StatusForbidden, http.MethodPost, path, s.changeProof("recovery_code", "aaaaa-aaaaa-aaaaa-aaaaa-aaaaaa")); r.body["code"] != "identity.reauth_failed" {
					t.Fatalf("a change with an unknown recovery code = %v", r.body["code"])
				}
				mine.want(http.StatusUnprocessableEntity, http.MethodPost, path, s.changeProof("totp_code", "12345"))
				before := mine.cred
				c := mine.want(http.StatusOK, http.MethodPost, path, s.changeProof("totp_code", s.code(secret)))
				next, _ = c.body["secret_base32"].(string)
				if uri, _ := c.body["otpauth_uri"].(string); next == "" || !strings.Contains(uri, "secret="+next) || c.body["expires_at"] == nil || len(c.body) > 4 {
					t.Fatalf("startTotpChange answered %d members", len(c.body))
				}
				if mine.cred != before {
					t.Fatal("the start renewed the session")
				}
				return mine.want(http.StatusOK, http.MethodPost, path+"/confirm", `{"code":"`+s.code(next)+`",`+pwReauth+`}`)
			})
			if codes, _ := a.body["recovery_codes"].([]any); len(codes) != 10 {
				t.Fatalf("recovery codes after the change: %d", len(codes))
			}
			if r := mine.want(http.StatusConflict, http.MethodPost, "/api/v1/me/mfa/totp/change/confirm", `{"code":"`+s.code(next)+`",`+pwReauth+`}`); r.body["code"] != "identity.mfa_not_enrolled" {
				t.Fatalf("the change a second time = %v", r.body["code"])
			}
			if strings.Contains(s.logs.String(), next) {
				t.Fatal("the log holds the new secret")
			}
			secret = next
			step("regenerateRecoveryCodes", func() answer {
				return mine.want(http.StatusOK, http.MethodPost, "/api/v1/me/mfa/recovery-codes", `{"reauth":{"totp_code":"`+s.code(secret)+`"}}`)
			})
			step("disableTotp", func() answer {
				return mine.want(http.StatusNoContent, http.MethodPost, "/api/v1/me/mfa/totp/disable", `{"reauth":{"totp_code":"`+s.code(secret)+`"}}`)
			})
		})
	}
}

// lateBody is a request body that arrives only after something else happened.
type lateBody struct {
	arrive func() string
	r      io.Reader
}

func (b *lateBody) Read(p []byte) (int, error) {
	if b.r == nil {
		b.r = strings.NewReader(b.arrive())
	}
	return b.r.Read(p)
}

// TestSession_RenewedWhileARequestArrives (BE-314): a request is authenticated
// before its body is read. When the holder renews the session in between, the
// request's credential is not the session's any more: 401, no new credential
// in the answer, and the holder's goes on working. On the web and in the mobile
// app.
func TestSession_RenewedWhileARequestArrives(t *testing.T) {
	t.Parallel()
	const path = "/api/v1/me/mfa/recovery-codes"
	for name, mobile := range map[string]bool{"web": false, "mobile": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSessionsHTTP(t)
			mine := s.device(mobile)
			s.login(mine, s.u)
			secret, _ := mine.want(http.StatusOK, http.MethodPost, "/api/v1/me/mfa/totp", "{"+pwReauth+"}").body["secret_base32"].(string)
			mine.want(http.StatusOK, http.MethodPost, "/api/v1/me/mfa/totp/confirm", `{"code":"`+s.code(secret)+`",`+pwReauth+`}`)
			body := func() string { return `{"reauth":{"totp_code":"` + s.code(secret) + `"}}` }

			early := *mine
			arrived := false
			a := early.send(http.MethodPost, path, &lateBody{arrive: func() string {
				arrived = true
				mine.want(http.StatusOK, http.MethodPost, path, body())
				return body()
			}})
			if !arrived || early.cred == mine.cred {
				t.Fatalf("the session was not renewed while the body arrived (%v)", arrived)
			}
			if a.code != http.StatusUnauthorized || a.body["code"] != "unauthenticated" || a.body["recovery_codes"] != nil {
				t.Fatalf("the earlier request = %d %v, want 401", a.code, a.body["code"])
			}
			if c, h := a.rec.Header().Get("Set-Cookie"), a.rec.Header().Get(identity.HeaderSessionToken); c != "" || h != "" {
				t.Fatal("the refusal carries a credential")
			}
			mine.want(http.StatusOK, http.MethodGet, "/api/v1/me", "")
			mine.want(http.StatusOK, http.MethodPost, path, body())
		})
	}
}

// TestSession_SignInReplacesTheClientsSession (BE-302): a sign-in that
// carries a session closes it: the credential it is about to overwrite. The
// account's other sessions stay, and a refused sign-in closes nothing.
func TestSession_SignInReplacesTheClientsSession(t *testing.T) {
	t.Parallel()
	for name, mobile := range map[string]bool{"web": false, "mobile": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSessionsHTTP(t)
			mine, other := s.device(mobile), s.device(mobile)
			s.login(mine, s.u)
			s.login(other, s.u)

			mine.want(http.StatusUnauthorized, http.MethodPost, "/api/v1/auth/sessions", `{"email":"`+s.u.Email+`","password":"Yanlis-Parola-Deneme-1"}`)
			mine.want(http.StatusOK, http.MethodGet, "/api/v1/me", "")

			old := *mine
			s.login(mine, s.u)
			old.want(http.StatusUnauthorized, http.MethodGet, "/api/v1/me", "")
			mine.want(http.StatusOK, http.MethodGet, "/api/v1/me", "")
			other.want(http.StatusOK, http.MethodGet, "/api/v1/me", "")

			// Another account on the same device: the first one's session would be
			// left behind with nobody holding its credential.
			old = *mine
			s.login(mine, s.user(t, nil))
			old.want(http.StatusUnauthorized, http.MethodGet, "/api/v1/me", "")
			mine.want(http.StatusOK, http.MethodGet, "/api/v1/me", "")
			other.want(http.StatusOK, http.MethodGet, "/api/v1/me", "")
		})
	}
}

// TestSession_RevokeMyOtherSessions (BE-302) over HTTP: the proof first, then
// every session but the caller's ends, the caller's credential stays as it
// is, and a second call finds nothing left to do.
func TestSession_RevokeMyOtherSessions(t *testing.T) {
	t.Parallel()
	s := newSessionsHTTP(t)
	mine, web, phone := s.device(false), s.device(false), s.device(true)
	for _, d := range []*device{mine, web, phone} {
		s.login(d, s.u)
	}
	const path = "/api/v1/me/sessions/revoke-others"
	s.device(false).want(http.StatusUnauthorized, http.MethodPost, path, "{"+pwReauth+"}")
	if a := mine.want(http.StatusForbidden, http.MethodPost, path, "{}"); a.body["code"] != "identity.reauth_required" {
		t.Fatalf("without a proof = %v", a.body)
	}
	if a := mine.want(http.StatusForbidden, http.MethodPost, path, `{"reauth":{"password":"Yanlis-Parola-Deneme-1"}}`); a.body["code"] != "identity.reauth_failed" {
		t.Fatalf("with a wrong proof = %v", a.body)
	}
	for _, d := range []*device{web, phone} {
		d.want(http.StatusOK, http.MethodGet, "/api/v1/me", "")
	}
	before := mine.cred
	for range 2 {
		mine.want(http.StatusNoContent, http.MethodPost, path, "{"+pwReauth+"}")
		for _, d := range []*device{web, phone} {
			d.want(http.StatusUnauthorized, http.MethodGet, "/api/v1/me", "")
		}
		mine.want(http.StatusOK, http.MethodGet, "/api/v1/me", "")
	}
	if mine.cred != before {
		t.Fatal("the current session got another credential")
	}
}

// TestSession_SecondStepNoticesNameTheClosedSessions (BE-302): the e-mail and
// the in-app notice of a change that closes the other sessions say so, as
// the one of a new password does.
func TestSession_SecondStepNoticesNameTheClosedSessions(t *testing.T) {
	t.Parallel()
	tpl, err := notify.EmbeddedTemplates()
	if err != nil {
		t.Fatal(err)
	}
	for kind, mail := range map[string]string{
		identity.NoticeMFAEnabled: "identity.mfa_notice", identity.NoticeMFADisabled: "identity.mfa_notice",
		identity.NoticeRecoveryCodesRegenerated: "identity.mfa_notice", identity.NoticeMFAChanged: "identity.mfa_notice",
		identity.NoticeSMSMFAEnabled: "identity.phone_notice", identity.NoticeSMSMFADisabled: "identity.phone_notice",
	} {
		for loc, sentence := range map[string]string{"tr": "iğer oturumların", "en": "our other sessions were signed out"} {
			r, err := tpl.Render(mail, loc, notify.RenderInput{Data: map[string]any{"name": "Ada", "kind": kind, "phone_hint": "77", "link": "https://x.test"}})
			if err != nil {
				t.Fatalf("%s %s: %v", kind, loc, err)
			}
			n, ok := tpl.Notice("identity.security_"+kind, loc)
			if !ok {
				t.Fatalf("%s %s: no in-app notice", kind, loc)
			}
			for where, text := range map[string]string{"e-mail text": r.Text, "e-mail HTML": r.HTML, "in-app notice": n.Body} {
				if !strings.Contains(text, sentence) {
					t.Errorf("%s %s: the %s does not name the closed sessions: %q", kind, loc, where, text)
				}
			}
		}
	}
}
