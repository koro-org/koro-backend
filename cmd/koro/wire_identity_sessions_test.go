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
	"uuid"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"

	"koro/internal/authz"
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

// wantNoCredential checks that a refusal gives the device no new credential.
func (a answer) wantNoCredential(t *testing.T) {
	t.Helper()
	if c, h := a.rec.Header().Get("Set-Cookie"), a.rec.Header().Get(identity.HeaderSessionToken); c != "" || h != "" {
		t.Fatal("the refusal carries a credential")
	}
}

// eachClient runs test for the web and for the mobile app.
func eachClient(t *testing.T, test func(t *testing.T, mobile bool)) {
	t.Helper()
	for name, mobile := range map[string]bool{"web": false, "mobile": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test(t, mobile)
		})
	}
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

// opened is a device that holds a session of the account already, without the
// second step.
func (s *sessionsHTTP) opened(mobile bool) *device {
	s.t.Helper()
	d := s.device(mobile)
	d.cred = s.session(s.t, s.u, map[bool]identity.ClientKind{false: identity.ClientWeb, true: identity.ClientMobile}[mobile])
	return d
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
					others = append(others, s.opened(kind))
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
// in the answer, and the holder's goes on working. The refusal spends nothing:
// the same body is good for the session's own credential. So for every kind of
// operation that renews a session (BE-320), on the web and in the mobile app.
func TestSession_RenewedWhileARequestArrives(t *testing.T) {
	t.Parallel()
	const recovery = "/api/v1/me/mfa/recovery-codes"
	for name, tc := range map[string]struct {
		path string
		body func(code string) string
		ok   int
	}{
		"regenerateRecoveryCodes": {recovery, func(code string) string { return `{"reauth":{"totp_code":"` + code + `"}}` }, http.StatusOK},
		"verifyMfa":               {verifyPath, func(code string) string { return `{"code":"` + code + `"}` }, http.StatusNoContent},
		"changeMyPassword": {passwordPath, func(code string) string {
			return `{"current_password":"` + matrixReauthPassword + `","new_password":"` + anotherPassword + `","reauth":{"totp_code":"` + code + `"}}`
		}, http.StatusNoContent},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eachClient(t, func(t *testing.T, mobile bool) {
				s := newSessionsHTTP(t)
				mine := s.device(mobile)
				s.login(mine, s.u)
				secret := s.enableMFA(mine)

				early := *mine
				var late string // the body that arrived too late
				a := early.send(http.MethodPost, tc.path, &lateBody{arrive: func() string {
					mine.want(http.StatusOK, http.MethodPost, recovery, `{"reauth":{"totp_code":"`+s.code(secret)+`"}}`)
					late = tc.body(s.code(secret))
					return late
				}})
				if late == "" || early.cred == mine.cred {
					t.Fatalf("the session was not renewed while the body arrived (%v)", late != "")
				}
				if a.code != http.StatusUnauthorized || a.body["code"] != "unauthenticated" || a.body["recovery_codes"] != nil {
					t.Fatalf("the earlier request = %d %v, want 401", a.code, a.body["code"])
				}
				a.wantNoCredential(t)
				mine.want(http.StatusOK, http.MethodGet, "/api/v1/me", "")
				mine.want(tc.ok, http.MethodPost, tc.path, late)
			})
		})
	}
}

const (
	passwordPath    = "/api/v1/me/password"
	verifyPath      = "/api/v1/me/mfa/verify"
	anotherPassword = "Yeni-Ve-Uzun-Parola-4821"
)

// enableMFA turns the authenticator of d's account on and returns its secret.
func (s *sessionsHTTP) enableMFA(d *device) string {
	d.t.Helper()
	secret, _ := d.want(http.StatusOK, http.MethodPost, "/api/v1/me/mfa/totp", "{"+pwReauth+"}").body["secret_base32"].(string)
	d.want(http.StatusOK, http.MethodPost, "/api/v1/me/mfa/totp/confirm", `{"code":"`+s.code(secret)+`",`+pwReauth+`}`)
	return secret
}

// TestSession_PasswordChangeRenewsTheCredential (BE-320): a new password ends
// the account's other sessions and gives the holder's own a new credential in
// the answer; the earlier one, and every copy of it, stops working. A refused
// change leaves all of them as they were.
func TestSession_PasswordChangeRenewsTheCredential(t *testing.T) {
	t.Parallel()
	eachClient(t, func(t *testing.T, mobile bool) {
		s := newSessionsHTTP(t)
		mine := s.device(mobile)
		s.login(mine, s.u)
		copied := *mine
		others := []*device{&copied, s.opened(false), s.opened(true)}
		all := func(code int) {
			t.Helper()
			for _, d := range others {
				d.want(code, http.MethodGet, "/api/v1/me", "")
			}
			mine.want(http.StatusOK, http.MethodGet, "/api/v1/me", "")
		}
		body := func(current, next string) string {
			return `{"current_password":"` + current + `","new_password":"` + next + `"}`
		}
		for _, refused := range []struct {
			code          int
			current, next string
		}{
			{http.StatusForbidden, "Yanlis-Parola-Deneme-1", anotherPassword},
			{http.StatusUnprocessableEntity, matrixReauthPassword, matrixReauthPassword},
			{http.StatusUnprocessableEntity, matrixReauthPassword, "kisa"},
		} {
			mine.want(refused.code, http.MethodPost, passwordPath, body(refused.current, refused.next)).wantNoCredential(t)
			all(http.StatusOK)
		}

		a := mine.want(http.StatusNoContent, http.MethodPost, passwordPath, body(matrixReauthPassword, anotherPassword))
		if mine.cred == copied.cred || mine.cred == "" {
			t.Fatal("the current session kept its credential")
		}
		if a.rec.Body.Len() != 0 {
			t.Fatal("204 with a body")
		}
		all(http.StatusUnauthorized)
		if log := s.logs.String(); strings.Contains(log, mine.cred) || strings.Contains(log, copied.cred) {
			t.Fatal("the log holds a session's token")
		}
		// The new credential serves the next change as the first one did.
		mine.want(http.StatusNoContent, http.MethodPost, passwordPath, body(anotherPassword, matrixReauthPassword))
		mine.want(http.StatusOK, http.MethodGet, "/api/v1/me", "")
	})
}

// TestSession_StepUpRenewsTheCredential (BE-320): a role that requires MFA
// refuses the session until verifyMfa; the accepted code raises the session
// and gives it a new credential in the answer, with which the refused request
// then works. The earlier credential does not get the raised session: it stops
// working. A refused code changes nothing, the account's other sessions stay
// open and as they were, and a session that is verified already is renewed
// again by the next accepted code.
func TestSession_StepUpRenewsTheCredential(t *testing.T) {
	t.Parallel()
	const roles = "/api/v1/admin/platform-roles"
	eachClient(t, func(t *testing.T, mobile bool) {
		s := newSessionsHTTP(t)
		now := s.clk.Now()
		if err := s.store.InsertRoleAssignment(t.Context(), identity.RoleAssignment{ID: uuid.NewV7(), UserID: s.u.ID, Role: authz.PlatformAdmin,
			Reason: "bootstrap", Status: identity.RoleActive, RequestedAt: now, GrantedAt: &now}); err != nil {
			t.Fatal(err)
		}
		secret := s.enableMFA(s.opened(false))
		mine, other := s.opened(mobile), s.opened(!mobile)
		copied := *mine
		needsMFA := func(d *device) {
			t.Helper()
			if a := d.want(http.StatusForbidden, http.MethodGet, roles, ""); a.body["code"] != "authz.mfa_required" {
				t.Fatalf("without the second step = %v", a.body["code"])
			}
		}
		for _, d := range []*device{mine, &copied, other} {
			needsMFA(d)
		}

		code := s.code(secret)
		mine.want(http.StatusNoContent, http.MethodPost, verifyPath, `{"code":"`+code+`"}`)
		if mine.cred == copied.cred || mine.cred == "" {
			t.Fatal("the session kept its credential")
		}
		mine.want(http.StatusOK, http.MethodGet, roles, "")
		copied.want(http.StatusUnauthorized, http.MethodGet, roles, "")
		copied.want(http.StatusUnauthorized, http.MethodGet, "/api/v1/me", "")
		needsMFA(other)

		// The same code a second time is a wrong one.
		before := *mine
		a := mine.want(http.StatusUnprocessableEntity, http.MethodPost, verifyPath, `{"code":"`+code+`"}`)
		a.wantNoCredential(t)
		before.want(http.StatusOK, http.MethodGet, roles, "")

		mine.want(http.StatusNoContent, http.MethodPost, verifyPath, `{"code":"`+s.code(secret)+`"}`)
		if mine.cred == before.cred {
			t.Fatal("a verified session kept its credential")
		}
		before.want(http.StatusUnauthorized, http.MethodGet, "/api/v1/me", "")
		mine.want(http.StatusOK, http.MethodGet, roles, "")
		needsMFA(other)
		if log := s.logs.String(); strings.Contains(log, mine.cred) || strings.Contains(log, before.cred) || strings.Contains(log, copied.cred) {
			t.Fatal("the log holds a session's token")
		}
	})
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

// TestSession_RevokeMySession (BE-321) over HTTP, on the web and in the mobile
// app: one session of the list closes with the proof and not without it. The
// others and the caller's credential stay as they are, a refused proof is
// answered alike for a session of somebody else and for none, and the current
// one may be closed too.
func TestSession_RevokeMySession(t *testing.T) {
	t.Parallel()
	const wrong = `{"reauth":{"password":"Yanlis-Parola-Deneme-1"}}`
	eachClient(t, func(t *testing.T, mobile bool) {
		s := newSessionsHTTP(t)
		current := func(d *device) string {
			t.Helper()
			items, _ := d.want(http.StatusOK, http.MethodGet, "/api/v1/me/sessions", "").body["items"].([]any)
			for _, it := range items {
				if m := it.(map[string]any); m["current"] == true {
					return m["session_id"].(string)
				}
			}
			t.Fatal("the list does not name the current session")
			return ""
		}
		mine, lost, other, theirs := s.device(mobile), s.device(!mobile), s.device(mobile), s.device(mobile)
		for _, d := range []*device{mine, lost, other} {
			s.login(d, s.u)
		}
		s.login(theirs, s.user(t, nil))
		signedIn := func(ds ...*device) {
			t.Helper()
			for _, d := range ds {
				d.want(http.StatusOK, http.MethodGet, "/api/v1/me", "")
			}
		}
		path := func(id string) string { return "/api/v1/me/sessions/" + id + "/revoke" }
		id, before := current(lost), mine.cred

		if a := mine.do(http.MethodDelete, "/api/v1/me/sessions/"+id, ""); a.code < http.StatusBadRequest {
			t.Fatalf("a session closed without a proof: DELETE = %d", a.code)
		}
		s.device(mobile).want(http.StatusUnauthorized, http.MethodPost, path(id), "{"+pwReauth+"}")
		const unknown = "00000000-0000-7000-8000-0000000000e1"
		for _, x := range []string{id, current(theirs), unknown} {
			if a := mine.want(http.StatusForbidden, http.MethodPost, path(x), "{}"); a.body["code"] != "identity.reauth_required" {
				t.Fatalf("without a proof = %v", a.body)
			}
			if a := mine.want(http.StatusForbidden, http.MethodPost, path(x), wrong); a.body["code"] != "identity.reauth_failed" {
				t.Fatalf("with a wrong proof = %v", a.body)
			}
		}
		for _, x := range []string{current(theirs), unknown, "not-a-session"} {
			if a := mine.want(http.StatusNotFound, http.MethodPost, path(x), "{"+pwReauth+"}"); a.body["code"] != "not_found" {
				t.Fatalf("a session that is not the caller's = %v", a.body)
			}
		}
		signedIn(mine, lost, other, theirs)

		for range 2 { // the second time it has ended already
			mine.want(http.StatusNoContent, http.MethodPost, path(id), "{"+pwReauth+"}").wantNoCredential(t)
			lost.want(http.StatusUnauthorized, http.MethodGet, "/api/v1/me", "")
			signedIn(mine, other, theirs)
		}
		if mine.cred != before {
			t.Fatal("the current session got another credential")
		}

		mine.want(http.StatusNoContent, http.MethodPost, path(current(mine)), "{"+pwReauth+"}").wantNoCredential(t)
		mine.want(http.StatusUnauthorized, http.MethodGet, "/api/v1/me", "")
		signedIn(other, theirs)
	})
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
