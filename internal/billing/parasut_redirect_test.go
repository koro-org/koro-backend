package billing_test

import (
	"net/http"
	"strings"
	"testing"

	"koro/internal/billing"
	"koro/internal/platform/httpclient/httpclienttest"
)

// TestParasut_HTTPSOnly (BE-303): the client secret and the tokens go over
// https; http is accepted for a double on this machine only, whatever the
// environment. An http address stops the adapter from being built (the
// process does not start).
func TestParasut_HTTPSOnly(t *testing.T) {
	t.Parallel()
	for raw, ok := range map[string]bool{
		"https://api.parasut.example":      true,
		"http://127.0.0.1:9000":            true,
		"http://[::1]:9000":                true,
		"http://localhost:9000":            true,
		"http://api.parasut.example":       false,
		"http://127.0.0.1.parasut.example": false,
		"http://10.0.0.5:9000":             false,
	} {
		_, err := billing.NewParasutOAuth(billing.ParasutOAuthConfig{TokenURL: raw, ClientID: "test-client"})
		if (err == nil) != ok || err != nil && !strings.Contains(err.Error(), "https") {
			t.Errorf("token URL %s = %v, want accepted %v", raw, err, ok)
		}
		_, err = billing.NewParasutProvider(billing.ParasutConfig{BaseURL: raw, Tokens: &billing.ProviderTokens{}})
		if (err == nil) != ok || err != nil && !strings.Contains(err.Error(), "https") {
			t.Errorf("base URL %s = %v, want accepted %v", raw, err, ok)
		}
	}
}

// TestParasutOAuth_NeverFollowsRedirects: the client secret and the refresh
// token (the form) stay with the token endpoint.
func TestParasutOAuth_NeverFollowsRedirects(t *testing.T) {
	t.Parallel()
	r := httpclienttest.NewRedirector(t, http.StatusTemporaryRedirect)
	o, err := billing.NewParasutOAuth(billing.ParasutOAuthConfig{TokenURL: r.URL + "/token", ClientID: "test-client",
		ClientSecret: "test-secret-not-real"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.Refresh(t.Context(), "test-refresh-not-real"); err == nil {
		t.Error("a redirect counted as a grant")
	}
	r.WantNotFollowed(t)
}
