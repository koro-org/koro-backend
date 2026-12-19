package ingest

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// TestInstagramSignedRequest (BE-226): only a request whose payload the app's
// secret signed is read; a changed payload, another secret, another algorithm,
// a payload without an account and garbage are all refused alike. The account's
// ID may be a number or a string.
func TestInstagramSignedRequest(t *testing.T) {
	t.Parallel()
	const secret = "app-secret-of-the-test"
	at := time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC)
	good := signRequest(secret, InstagramSigned{AccountID: "17841400000000007", IssuedAt: at})
	got, err := parseSignedRequest(secret, good)
	if err != nil || got.AccountID != "17841400000000007" || !got.IssuedAt.Equal(at) {
		t.Fatalf("signed = %+v %v", got, err)
	}
	sign := func(payload string) string {
		p := base64.RawURLEncoding.EncodeToString([]byte(payload))
		return base64.RawURLEncoding.EncodeToString(signedMAC(secret, p)) + "." + p
	}
	got, err = parseSignedRequest(secret, sign(`{"algorithm":"hmac-sha256","user_id":17841400000000007}`))
	if err != nil || got.AccountID != "17841400000000007" || !got.IssuedAt.IsZero() {
		t.Fatalf("numeric user_id = %+v %v", got, err)
	}
	sig, payload, _ := strings.Cut(good, ".")
	other := base64.RawURLEncoding.EncodeToString([]byte(`{"algorithm":"HMAC-SHA256","user_id":"17841400000000008"}`))
	for name, raw := range map[string]string{
		"empty": "", "no signature": "." + payload, "no payload": sig + ".", "one part": sig, "another payload": sig + "." + other,
		"another secret":    signRequest("other", InstagramSigned{AccountID: "17841400000000007"}),
		"another algorithm": sign(`{"algorithm":"none","user_id":"17841400000000007"}`),
		"no algorithm":      sign(`{"user_id":"17841400000000007"}`),
		"no account":        sign(`{"algorithm":"HMAC-SHA256"}`),
		"account is text":   sign(`{"algorithm":"HMAC-SHA256","user_id":"x' OR 1=1"}`),
		"not JSON":          sign(`user_id=1`), "not base64": "!!!." + payload, "too long": good + strings.Repeat("A", maxSignedRequest),
	} {
		if got, err := parseSignedRequest(secret, raw); !errors.Is(err, errInstagramSignature) || got != (InstagramSigned{}) {
			t.Errorf("%s: %+v %v, want errInstagramSignature", name, got, err)
		}
	}
	if _, err := parseSignedRequest("", signRequest("", InstagramSigned{AccountID: "1"})); !errors.Is(err, errInstagramSignature) {
		t.Errorf("no secret configured: %v, want a refusal", err)
	}
}

// TestInstagramAccess_NeverPrints (BE-226): a token stays out of every way a
// value gets into a log, an error or a document.
func TestInstagramAccess_NeverPrints(t *testing.T) {
	t.Parallel()
	const value = "the-value-nobody-may-see"
	a := NewInstagramAccess(value, time.Hour)
	g := InstagramGrant{Access: a, Account: InstagramAccount{ID: "1"}}
	js, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	slog.New(slog.NewJSONHandler(&log, nil)).Info("x", "a", a, "g", g)
	prints := map[string]string{"json": string(js), "slog": log.String()}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
		prints[verb] = fmt.Sprintf(verb+" "+verb, a, g)
	}
	for name, s := range prints {
		if strings.Contains(s, value) {
			t.Errorf("%s shows the token: %s", name, s)
		}
	}
	if a.Reveal() != value {
		t.Fatal("Reveal lost the token")
	}
}

// TestInstagramAnswers_ReadBothForms (BE-226): Instagram's documents show the
// answers in a "data" list, its servers send the plain object; IDs come as
// numbers or strings and must not lose a digit; permissions as a list or as
// words between commas.
func TestInstagramAnswers_ReadBothForms(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		`{"user_id":17841405822304914,"permissions":["instagram_business_basic","x"]}`,
		`{"data":[{"user_id":"17841405822304914","permissions":"instagram_business_basic, x"}]}`,
	} {
		o, err := firstObject([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		words, ok := o.list("permissions")
		if o.text("user_id") != "17841405822304914" || !ok || len(words) != 2 || words[0] != instagramScope || words[1] != "x" {
			t.Errorf("%s = %q %v %v", raw, o.text("user_id"), words, ok)
		}
		if _, ok := o.list("nothing"); ok || o.text("nothing") != "" || o.int("permissions") != 0 {
			t.Errorf("%s: a missing key was read", raw)
		}
	}
	if _, err := firstObject([]byte(`<html>`)); err == nil {
		t.Error("a page was read as an answer")
	}
}
