package ingest

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The InstagramLogin contract's values (ports.go; BE-226, R-006 §4.9) and the
// check of Meta's signed requests.

// Errors of an InstagramLogin. They never carry a token, a code, an account
// name or the provider's text.
var (
	// errInstagramCode: the authorization code is not one the provider gave,
	// or it was used already.
	errInstagramCode = errors.New("ingest: instagram refused the authorization code")
	// errInstagramScope: the account's owner did not allow its posts to be read.
	errInstagramScope = errors.New("ingest: instagram_business_basic was not granted")
	// errInstagramRefused: the account's token is dead: its owner removed Koro,
	// changed the password, or it expired.
	errInstagramRefused = errors.New("ingest: instagram refused the account's token")
	// errInstagramRate: too many calls for now.
	errInstagramRate = errors.New("ingest: instagram rate limit")
	// errInstagramSignature: a request that does not come from the provider.
	errInstagramSignature = errors.New("ingest: the signed request is not the provider's")
)

// InstagramAccess is a long-lived access token of a connected account: a
// credential, kept sealed (InstagramConnection.AccessTokenEnc).
type InstagramAccess struct {
	value     string
	ExpiresIn time.Duration
}

// NewInstagramAccess builds a token (adapters, tests).
func NewInstagramAccess(value string, expiresIn time.Duration) InstagramAccess {
	return InstagramAccess{value: value, ExpiresIn: expiresIn}
}

// Reveal returns the token itself: for the provider's call and the envelope.
func (a InstagramAccess) Reveal() string { return a.value }

// String keeps the token out of %v.
func (InstagramAccess) String() string { return "ingest.InstagramAccess{redacted}" }

// GoString keeps the token out of %#v.
func (a InstagramAccess) GoString() string { return a.String() }

// LogValue keeps the token out of slog.
func (a InstagramAccess) LogValue() slog.Value { return slog.StringValue(a.String()) }

// MarshalJSON keeps the token out of every JSON document.
func (InstagramAccess) MarshalJSON() ([]byte, error) { return []byte(`"redacted"`), nil }

// InstagramAccount is the account a token belongs to.
type InstagramAccount struct {
	// ID is the professional account's ID (/me user_id): the posts are read by it.
	ID string
	// ScopedID is the app's own ID of the account (/me id); "" not said. Meta's
	// callbacks name the account by one of the two (which, its documents do not
	// say for Instagram Login): both are matched.
	ScopedID string
	// Username is its name now, lower case.
	Username string
}

// InstagramGrant is what a consent gives: the account and its token.
type InstagramGrant struct {
	Access  InstagramAccess
	Account InstagramAccount
}

// InstagramSigned is a verified signed request of Meta (the app was removed, or
// the deletion of its data is asked for).
type InstagramSigned struct {
	// AccountID is one of the account's two IDs.
	AccountID string
	// IssuedAt is when it was signed (zero: not said).
	IssuedAt time.Time
}

// Bounds of what the provider answers.
const (
	maxSignedRequest   = 8 << 10
	maxInstagramAccess = 4 << 10
	// instagramAccessLife is a long-lived token's life when the answer does not
	// say (Meta: 60 days).
	instagramAccessLife = 60 * 24 * time.Hour
)

// scopedIDRe is the app's own ID of an account as stored
// (ingest_instagram_connections_scoped_id_chk).
var scopedIDRe = regexp.MustCompile(`^[0-9]{1,32}$`)

// valid reports whether the account can be kept: its ID and a name that is an
// Instagram account's.
func (a InstagramAccount) valid() bool {
	return platformAccountIDRe.MatchString(a.ID) && (a.ScopedID == "" || scopedIDRe.MatchString(a.ScopedID)) &&
		namesAccount(PlatformInstagram, a.Username)
}

// jsonObject is a provider's JSON object read key by key: Instagram answers
// the same fact as a number or a string, alone or in a list.
type jsonObject map[string]json.RawMessage

// firstObject reads an object, or the first one of its "data" list (the form
// Instagram's documents show; its servers answer the plain one too).
func firstObject(raw []byte) (jsonObject, error) {
	var o jsonObject
	if err := json.Unmarshal(raw, &o); err != nil {
		return nil, errors.New("ingest: the provider's answer is not a JSON object")
	}
	if data, ok := o["data"]; ok {
		var list []jsonObject
		if json.Unmarshal(data, &list) == nil && len(list) > 0 {
			return list[0], nil
		}
	}
	return o, nil
}

// text returns a string or a number as it is written ("" for anything else):
// an account's ID does not fit a float.
func (o jsonObject) text(key string) string {
	raw := o[key]
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}

// int returns a whole number (0 for anything else).
func (o jsonObject) int(key string) int64 {
	n, err := strconv.ParseInt(o.text(key), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// list returns a list of words, written as a list or separated by commas; ok is
// false when the key is not there.
func (o jsonObject) list(key string) (words []string, ok bool) {
	raw, ok := o[key]
	if !ok {
		return nil, false
	}
	if json.Unmarshal(raw, &words) == nil {
		return words, true
	}
	for _, w := range strings.Split(o.text(key), ",") {
		words = append(words, strings.TrimSpace(w))
	}
	return words, true
}

// parseSignedRequest verifies Meta's signed_request: "<signature>.<payload>",
// both base64url, the signature the HMAC-SHA256 of the encoded payload under
// the app's secret. Anything wrong is errInstagramSignature.
func parseSignedRequest(secret, raw string) (InstagramSigned, error) {
	sig, payload, ok := strings.Cut(raw, ".")
	if secret == "" || !ok || len(raw) > maxSignedRequest {
		return InstagramSigned{}, errInstagramSignature
	}
	got, err := unpadded(sig)
	if err != nil || !hmac.Equal(got, signedMAC(secret, payload)) {
		return InstagramSigned{}, errInstagramSignature
	}
	body, err := unpadded(payload)
	if err != nil {
		return InstagramSigned{}, errInstagramSignature
	}
	var o jsonObject
	if json.Unmarshal(body, &o) != nil || !strings.EqualFold(o.text("algorithm"), "HMAC-SHA256") {
		return InstagramSigned{}, errInstagramSignature
	}
	out := InstagramSigned{AccountID: o.text("user_id")}
	if !scopedIDRe.MatchString(out.AccountID) {
		return InstagramSigned{}, errInstagramSignature
	}
	if at := o.int("issued_at"); at > 0 {
		out.IssuedAt = time.Unix(at, 0).UTC()
	}
	return out, nil
}

func signedMAC(secret, payload string) []byte {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(payload))
	return m.Sum(nil)
}

func unpadded(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}

// signRequest is parseSignedRequest's inverse (FakeInstagramLogin, tests).
func signRequest(secret string, s InstagramSigned) string {
	fields := map[string]any{"algorithm": "HMAC-SHA256", "user_id": s.AccountID}
	if !s.IssuedAt.IsZero() {
		fields["issued_at"] = s.IssuedAt.Unix()
	}
	body, err := json.Marshal(fields)
	if err != nil {
		return "" // strings and a number always encode
	}
	payload := base64.RawURLEncoding.EncodeToString(body)
	return base64.RawURLEncoding.EncodeToString(signedMAC(secret, payload)) + "." + payload
}
