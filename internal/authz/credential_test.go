package authz_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"uuid"

	"koro/internal/authz"
)

func TestCredentialDigest_Matches(t *testing.T) {
	t.Parallel()
	sum, other := sha256.Sum256([]byte("credential")), sha256.Sum256([]byte("another"))
	d := authz.NewCredentialDigest(sum)
	if !d.Matches(sum[:]) {
		t.Fatal("the digest does not match itself")
	}
	for name, hash := range map[string][]byte{"another": other[:], "shorter": sum[:31], "empty": {}, "nil": nil} {
		if d.Matches(hash) {
			t.Errorf("the digest matches %s", name)
		}
	}
	var none authz.CredentialDigest
	var zero [sha256.Size]byte
	for name, hash := range map[string][]byte{"a digest": sum[:], "zero bytes": zero[:], "nil": nil} {
		if none.Matches(hash) {
			t.Errorf("no credential matches %s", name)
		}
	}
	sum[0] ^= 1 // the caller's array is not the digest's
	if d.Matches(sum[:]) {
		t.Error("the digest changed with the caller's array")
	}
}

// TestCredentialDigest_NeverShown: neither the digest nor an actor or any
// other value that holds one shows its bytes, however it is written down.
func TestCredentialDigest_NeverShown(t *testing.T) {
	t.Parallel()
	sum := sha256.Sum256([]byte("credential"))
	d := authz.NewCredentialDigest(sum)
	a := authz.Actor{Kind: authz.KindUser, UserID: uuid.NewV7(), SessionID: uuid.NewV7(), Credential: d}
	values := map[string]any{
		"digest": d, "digest pointer": &d, "actor": a, "actor pointer": &a,
		"exported field": struct{ D authz.CredentialDigest }{d}, "unexported field": struct{ d authz.CredentialDigest }{d},
		"unexported actor": struct{ a authz.Actor }{a}, "slice": []authz.CredentialDigest{d}, "map": map[string]authz.Actor{"a": a},
	}
	var out bytes.Buffer
	for _, h := range []slog.Handler{slog.NewTextHandler(&out, nil), slog.NewJSONHandler(&out, nil)} {
		for name, v := range values {
			slog.New(h).Info("value", "name", name, "value", v)
		}
	}
	for name, v := range values {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d"} {
			fmt.Fprintf(&out, "%s "+verb+"\n", name, v)
		}
		if name == "unexported field" || name == "unexported actor" {
			continue // JSON leaves them out
		}
		if b, err := json.Marshal(v); err == nil {
			t.Errorf("%s was serialised: %d bytes", name, len(b))
		}
	}
	text := out.String()
	for form, s := range map[string]string{
		"hex": hex.EncodeToString(sum[:]), "HEX": strings.ToUpper(hex.EncodeToString(sum[:])), "base64": base64.StdEncoding.EncodeToString(sum[:]),
		"base64url": base64.RawURLEncoding.EncodeToString(sum[:]), "bytes": strings.Trim(fmt.Sprint(sum), "[]"),
		"Go bytes": strings.Trim(fmt.Sprintf("%#v", sum[:]), "[]byte{}"),
	} {
		if strings.Contains(text, s) {
			t.Errorf("the digest is written as %s", form)
		}
	}
}
