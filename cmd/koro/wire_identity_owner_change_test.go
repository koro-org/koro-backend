package main

import (
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/consent"
	"koro/internal/identity"
	"koro/internal/platform/config"
	"koro/internal/platform/httpx"
	"koro/internal/platform/obs"
	"koro/internal/platform/token"
)

// TestWire_IdentityOwnerChange (BE-269, T-468, T-469) runs the owner change
// over HTTP with the real consent module and the in-memory İYS: a student
// registers with the commercial consent, signing in answers the generic
// 401, and a password reset opens the account for the owner of the
// address. The consent is withdrawn and nothing reaches İYS; getMe asks for
// the terms and the birth date again through the members the clients
// already read, the terms gate refuses writes until the owner accepted, and
// the persona may be corrected until the owner confirms the details.
func TestWire_IdentityOwnerChange(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	c.consent.iys = nil
	c.consent.cfg = &config.Consent{UnsubscribeBaseURL: testUnsubscribeBase, IYSProvider: config.IYSProviderFake,
		IYSRecipientType: "BIREYSEL", IYSTimeout: 5 * time.Second}
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: c.actors})
	if err != nil {
		t.Fatal(err)
	}
	c.apiMiddleware(app.API, false) // the terms gate
	c.registerRoutes(app.V1)
	purpose := consent.PurposeCommercialEmail
	text := publishNotice(t, c, consent.KindConsentText, &purpose, "Ticari elektronik ileti izni\n")
	privacyNotice := publishNotice(t, c, consent.KindPrivacyNotice, nil, "Aydınlatma metni\n")
	terms := publishNotice(t, c, consent.KindTermsOfUse, nil, "Kullanım koşulları\n")
	tok := ""
	do := func(method, path string, body any, want int) map[string]any {
		t.Helper()
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequestWithContext(ctx, method, "/api/v1"+path, strings.NewReader(string(b)))
		req.Header.Set("X-Koro-Client", "mobile")
		req.Header.Set("Content-Type", "application/json")
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s = %d %s, want %d", method, path, rec.Code, rec.Body, want)
		}
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out) // 202 and 204 carry nothing to read
		return out
	}
	type m = map[string]any
	const address, formPassword, ownPassword = "deniz.kara@actor.koro.test", "Formdaki-Uzun-Parola-2026", "Kendi-Sectigim-Parola-2026"
	do(http.MethodPost, "/auth/register", m{"email": address, "password": formPassword, "first_name": "Deniz", "last_name": "Kara",
		"signup_persona": "student", "birth_date": "1999-01-02", "locale": "tr-TR", "privacy_notice_version_id": privacyNotice.ID.String(),
		"terms_notice_version_id": terms.ID.String(),
		"consents":                []m{{"purpose_code": string(purpose), "notice_version_id": text.ID.String(), "text_sha256": hex.EncodeToString(text.BodySHA256)}}},
		http.StatusAccepted)
	if body := do(http.MethodPost, "/auth/sessions", m{"email": address, "password": formPassword}, http.StatusUnauthorized); body["code"] != "identity.invalid_credentials" {
		t.Fatalf("sign-in of an unverified account = %v", body)
	}

	id, found, err := c.identity.svc.FindByEmail(ctx, address)
	if err != nil || !found {
		t.Fatalf("account missing: %v", err)
	}
	tokenID := uuid.NewV7()
	b, err := testDeriver().DerivedToken("identity.email_token", "test1", tokenID[:])
	if err != nil {
		t.Fatal(err)
	}
	link := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
	now := c.infra.clock.Now().UTC().Truncate(time.Microsecond)
	if err := c.identity.store.InsertEmailToken(ctx, identity.EmailToken{ID: tokenID, UserID: id, Purpose: identity.PurposePasswordReset,
		KeyID: "test1", TokenHash: token.Hash(link), ExpiresAt: now.Add(time.Hour), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	do(http.MethodPost, "/auth/password-resets/confirm", m{"token": link, "new_password": ownPassword}, http.StatusNoContent)
	drain(t, c)
	rows, err := c.consent.store.AllOf(ctx, id)
	if err != nil || len(rows) != 2 || rows[1].Action != consent.Withdrawn || rows[1].Channel != consent.ChannelSystem {
		t.Fatalf("ledger = %+v, %v; want the grant and the system's withdrawal", rows, err)
	}
	for _, r := range rows {
		if sub, err := c.consent.store.SubmissionOf(ctx, r.ID); err != nil || sub.Status != consent.SubmissionCancelled || sub.Attempts != 0 {
			t.Fatalf("İYS submission of the %s = %+v, %v; want cancelled", r.Action, sub, err)
		}
	}

	tok, _ = do(http.MethodPost, "/auth/sessions", m{"email": address, "password": ownPassword}, http.StatusOK)["token"].(string)
	required := func(me m) bool { return me["terms"].(m)["acceptance_required"] == true }
	me := do(http.MethodGet, "/me", nil, http.StatusOK)
	if !required(me) || me["birth_date_required"] != true || me["is_minor"] != true || me["signup_details_unconfirmed"] != true || me["birth_date"] != nil {
		t.Fatalf("getMe after the owner change = %v", me)
	}
	if body := do(http.MethodPatch, "/me", m{"birth_date": "2004-05-20"}, http.StatusForbidden); body["code"] != "consent.terms_acceptance_required" {
		t.Fatalf("a write before the acceptance = %v", body)
	}
	do(http.MethodPost, "/me/terms-acceptances", m{"notice_version_id": terms.ID.String()}, http.StatusOK)
	me = do(http.MethodPatch, "/me", m{"birth_date": "2004-05-20", "first_name": "Ada"}, http.StatusOK)
	if required(me) || me["birth_date_required"] != false || me["is_minor"] != false || me["first_name"] != "Ada" {
		t.Fatalf("getMe with the owner's details = %v", me)
	}
	if me = do(http.MethodPatch, "/me", m{"signup_persona": "club"}, http.StatusOK); me["signup_persona"] != "club" || me["signup_details_unconfirmed"] != true {
		t.Fatalf("getMe after the correction = %v", me)
	}
	if me = do(http.MethodPatch, "/me", m{"confirm_signup_details": true}, http.StatusOK); me["signup_details_unconfirmed"] != false {
		t.Fatalf("getMe after the confirmation = %v", me)
	}
	if body := do(http.MethodPatch, "/me", m{"signup_persona": "student"}, http.StatusConflict); body["code"] != "identity.signup_persona_locked" {
		t.Fatalf("persona after the confirmation = %v", body)
	}
	if got, err := c.consent.store.TermsAcceptancesOf(ctx, id); err != nil || len(got) != 2 || got[0].AfterOwnerChange || !got[1].AfterOwnerChange {
		t.Fatalf("acceptances = %+v, %v; want the registration's and the owner's", got, err)
	}
}
