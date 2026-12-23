package main

import (
	"net/http"
	"strings"
	"testing"

	"koro/internal/identity"
	"koro/internal/platform/httpx"
	"koro/internal/platform/sms/smsfake"
)

// TestWire_ChangeCodeWithinTheReauthLimit (BE-318): with the SMS second step
// on, a new password or a new e-mail address takes two requests of the reauth
// class (5 per 15 minutes per account): the code and the change. One wrong
// code makes it three and needs no second SMS, so the holder still finishes,
// with two requests to spare; the sixth is refused before its handler.
func TestWire_ChangeCodeWithinTheReauthLimit(t *testing.T) {
	t.Parallel()
	const number, proof = "+905550000001", `{` + pwReauth + `}`
	for name, tc := range map[string]struct {
		path, body string
		done       int
	}{
		"password": {"/api/v1/me/password",
			`{"current_password":"` + matrixReauthPassword + `","new_password":"Yepyeni-Sifre-Matris-77"`, http.StatusNoContent},
		"e-mail address": {"/api/v1/me/email-change", `{"new_email":"changed@matrix.koro.test",` + pwReauth, http.StatusAccepted},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSessionsHTTP(t, func(c *container, app *httpx.App) { c.apiMiddleware(app.API, true) })
			mine := s.device(false)
			s.login(mine, s.u)
			now := s.clk.Now()
			if err := s.store.PutPhone(t.Context(), identity.Phone{UserID: s.u.ID, Number: number, VerifiedAt: now, SMSMFAEnabledAt: &now}); err != nil {
				t.Fatal(err)
			}
			with := func(code string) string { return tc.body + `,"phone_code":"` + code + `"}` }

			mine.want(http.StatusAccepted, http.MethodPost, "/api/v1/me/phone/change-code", proof) // 1
			drain(t, s.c)
			m, ok := s.c.identity.sms.(*smsfake.Fake).Last(number)
			_, code, found := strings.Cut(m.Text, ": ")
			if !ok || !found || len(code) < 6 {
				t.Fatal("no SMS to the current number")
			}
			code = code[:6]
			wrong := "000000"
			if code == wrong {
				wrong = "111111"
			}
			if a := mine.want(http.StatusUnprocessableEntity, http.MethodPost, tc.path, with(wrong)); a.body["code"] != "identity.invalid_sms_code" { // 2
				t.Fatalf("a wrong code = %v", a.body["code"])
			}
			mine.want(tc.done, http.MethodPost, tc.path, with(code)) // 3
			for range 2 {
				mine.want(http.StatusConflict, http.MethodPost, "/api/v1/me/mfa/totp/change/confirm", `{"code":"123456",`+pwReauth+`}`) // 4, 5: another operation of the class
			}
			if a := mine.want(http.StatusTooManyRequests, http.MethodPost, tc.path, with(code)); a.body["code"] != "rate_limited" { // 6
				t.Fatalf("the sixth = %v", a.body["code"])
			}
		})
	}
}
