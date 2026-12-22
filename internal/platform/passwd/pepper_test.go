package passwd_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"

	"golang.org/x/crypto/argon2"

	"koro/internal/platform/passwd"
)

var (
	oldPepper = passwd.Pepper{Secret: testPepper} // PASSWORD_PEPPER: the hashes that name no pepper
	newPepper = passwd.Pepper{ID: "p2", Secret: []byte("rotated-pepper-0123456789abcdef-01234567")}
)

func rotating(t testing.TB, active string, peppers ...passwd.Pepper) *passwd.Hasher {
	t.Helper()
	h, err := passwd.NewRotating(peppers, active, 2)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func hashed(t testing.TB, h *passwd.Hasher, pw string) string {
	t.Helper()
	enc, err := h.Hash(t.Context(), pw)
	if err != nil {
		t.Fatal(err)
	}
	return enc
}

// TestPepper_OnePepperKeepsTheEncoding: with PASSWORD_PEPPER alone a hash is
// what it was before BE-313, byte for byte: HMAC-SHA256, argon2id and a PHC
// string of three parameters.
func TestPepper_OnePepperKeepsTheEncoding(t *testing.T) {
	t.Parallel()
	const pw = "bugunku-Parola-42"
	before := func(salt []byte) string {
		m := hmac.New(sha256.New, testPepper)
		m.Write([]byte(pw))
		b64 := base64.RawStdEncoding
		return fmt.Sprintf("$argon2id$v=19$m=19456,t=2,p=1$%s$%s", b64.EncodeToString(salt),
			b64.EncodeToString(argon2.IDKey(m.Sum(nil), salt, 2, 19456, 1, 32)))
	}
	one, listed := hasher(), rotating(t, "", oldPepper, newPepper) // the second pepper only verifies
	for name, h := range map[string]*passwd.Hasher{"one pepper": one, "a second one listed": listed} {
		enc := hashed(t, h, pw)
		salt, err := base64.RawStdEncoding.DecodeString(strings.Split(enc, "$")[4])
		if err != nil {
			t.Fatal(err)
		}
		if want := before(salt); enc != want {
			t.Errorf("%s: hash %q, want %q", name, enc, want)
		}
		if ok, rehash, err := h.Verify(t.Context(), pw, before([]byte("0123456789abcdef"))); !ok || rehash || err != nil {
			t.Errorf("%s: a hash from before = %v, %v, %v; want ok without a rehash", name, ok, rehash, err)
		}
	}
}

// TestPepper_Rotation: the active pepper makes the new hashes and is named in
// them; the hashes of the other one verify and are due for a fresh one. The
// same back again.
func TestPepper_Rotation(t *testing.T) {
	t.Parallel()
	const pw = "dondurulen-Parola-42"
	before, after := rotating(t, "", oldPepper, newPepper), rotating(t, "p2", oldPepper, newPepper)
	unnamed, named := hashed(t, before, pw), hashed(t, after, pw)
	if !strings.HasPrefix(named, "$argon2id$v=19$m=19456,t=2,p=1,pepper=p2$") {
		t.Fatalf("hash %q does not name its pepper", named)
	}
	for enc, want := range map[string]string{unnamed: "", named: "p2"} {
		if id, err := passwd.PepperID(enc); id != want || err != nil {
			t.Errorf("PepperID = %q, %v; want %q", id, err, want)
		}
	}
	for _, c := range []struct {
		name   string
		h      *passwd.Hasher
		enc    string
		rehash bool
	}{
		{"old hash, new pepper active", after, unnamed, true},
		{"new hash, new pepper active", after, named, false},
		{"old hash, undone", before, unnamed, false},
		{"new hash, undone", before, named, true},
	} {
		if ok, rehash, err := c.h.Verify(t.Context(), pw, c.enc); !ok || rehash != c.rehash || err != nil {
			t.Errorf("%s: %v, %v, %v; want ok, rehash %v", c.name, ok, rehash, err, c.rehash)
		}
		if ok, rehash, err := c.h.Verify(t.Context(), pw+"x", c.enc); ok || rehash || err != nil {
			t.Errorf("%s, wrong password: %v, %v, %v; want a plain no", c.name, ok, rehash, err)
		}
		if got := c.h.NeedsRehash(c.enc); got != c.rehash {
			t.Errorf("%s: NeedsRehash = %v", c.name, got)
		}
	}
	if err := after.VerifyDummy(t.Context(), pw); err != nil {
		t.Errorf("VerifyDummy = %v", err)
	}
}

// TestPepper_NameIsNotTrusted: a hash whose pepper name was exchanged does not
// verify under the other pepper.
func TestPepper_NameIsNotTrusted(t *testing.T) {
	t.Parallel()
	const pw = "adi-degisen-Parola-42"
	h := rotating(t, "p2", oldPepper, newPepper)
	named := hashed(t, h, pw)
	if ok, _, err := h.Verify(t.Context(), pw, strings.Replace(named, ",pepper=p2", "", 1)); ok || err != nil {
		t.Errorf("the name removed: %v, %v; want a plain no", ok, err)
	}
}

// TestPepper_Retired: without its pepper a hash gives no verdict, right
// password or wrong, and the answer costs a comparison like any other: it
// waits for its turn and ends with the request.
func TestPepper_Retired(t *testing.T) {
	t.Parallel()
	const pw = "emekli-Parola-42"
	both := rotating(t, "p2", oldPepper, newPepper)
	unnamed, named := hashed(t, rotating(t, "", oldPepper), pw), hashed(t, both, pw)
	for _, c := range []struct {
		name string
		h    *passwd.Hasher
		enc  string
	}{
		{"the old pepper removed", rotating(t, "p2", newPepper), unnamed},
		{"the new pepper removed", rotating(t, "", oldPepper), named},
	} {
		for _, given := range []string{pw, pw + "x"} {
			if ok, rehash, err := c.h.Verify(t.Context(), given, c.enc); ok || rehash || !errors.Is(err, passwd.ErrUnknownPepper) {
				t.Errorf("%s: %v, %v, %v; want ErrUnknownPepper", c.name, ok, rehash, err)
			}
		}
		gone, cancel := context.WithCancel(t.Context())
		cancel()
		if _, _, err := c.h.Verify(gone, pw, c.enc); !errors.Is(err, context.Canceled) {
			t.Errorf("%s, request gone: %v; want context.Canceled (no answer ahead of the comparison)", c.name, err)
		}
	}
}

// TestCheckPeppers: a set that cannot work is refused, naming IDs and never a
// value.
func TestCheckPeppers(t *testing.T) {
	t.Parallel()
	short := passwd.Pepper{ID: "p3", Secret: []byte("too-short-a-value")}
	for name, c := range map[string]struct {
		peppers []passwd.Pepper
		active  string
		want    string // "" = accepted
	}{
		"one without an ID":       {[]passwd.Pepper{oldPepper}, "", ""},
		"both, old active":        {[]passwd.Pepper{oldPepper, newPepper}, "", ""},
		"both, new active":        {[]passwd.Pepper{oldPepper, newPepper}, "p2", ""},
		"the old one retired":     {[]passwd.Pepper{newPepper}, "p2", ""},
		"none":                    {nil, "", "is the active one but is not configured"},
		"no active one":           {[]passwd.Pepper{newPepper}, "", "the pepper without an ID is the active one but is not configured"},
		"active one not listed":   {[]passwd.Pepper{oldPepper, newPepper}, "p9", `pepper "p9" is the active one but is not configured`},
		"an ID twice":             {[]passwd.Pepper{oldPepper, newPepper, {ID: "p2", Secret: []byte(strings.Repeat("another-value-", 3))}}, "p2", `pepper "p2" is listed twice`},
		"no ID twice":             {[]passwd.Pepper{oldPepper, {Secret: newPepper.Secret}}, "", "the pepper without an ID is listed twice"},
		"a value under two IDs":   {[]passwd.Pepper{oldPepper, {ID: "p2", Secret: testPepper}}, "p2", `pepper "p2" has the value of the pepper without an ID`},
		"short, active":           {[]passwd.Pepper{oldPepper, short}, "p3", `pepper "p3" must be at least 32 bytes`},
		"short, only verifies":    {[]passwd.Pepper{oldPepper, short}, "", `pepper "p3" must be at least 32 bytes`},
		"an ID no hash can carry": {[]passwd.Pepper{oldPepper, {ID: "p$2", Secret: newPepper.Secret}}, "", "needs an ID"},
	} {
		err := passwd.CheckPeppers(c.peppers, c.active)
		if _, nerr := passwd.NewRotating(c.peppers, c.active, 1); (nerr == nil) != (err == nil) {
			t.Errorf("%s: CheckPeppers = %v, NewRotating = %v", name, err, nerr)
		}
		if c.want == "" {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if !errors.Is(err, passwd.ErrConfig) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %v, want %q", name, err, c.want)
			continue
		}
		for _, p := range c.peppers {
			if strings.Contains(err.Error(), string(p.Secret)) {
				t.Errorf("%s: the error prints a pepper", name)
			}
		}
	}
}

// BenchmarkPepper_Verify is the time of a refused sign-in's comparison by the
// state of the account: they must not differ (05 §14.1).
func BenchmarkPepper_Verify(b *testing.B) {
	h := rotating(b, "p2", oldPepper, newPepper)
	unnamed := hashed(b, rotating(b, "", oldPepper), "olculen-Parola-42")
	named := hashed(b, h, "olculen-Parola-42")
	retired := strings.Replace(named, "pepper=p2", "pepper=p1", 1)
	for _, c := range []struct {
		name string
		run  func(ctx context.Context) error
	}{
		{"unknown account", func(ctx context.Context) error { return h.VerifyDummy(ctx, "yanlis") }},
		{"old pepper", func(ctx context.Context) error { _, _, err := h.Verify(ctx, "yanlis", unnamed); return err }},
		{"new pepper", func(ctx context.Context) error { _, _, err := h.Verify(ctx, "yanlis", named); return err }},
		{"retired pepper", func(ctx context.Context) error { _, _, err := h.Verify(ctx, "yanlis", retired); return err }},
	} {
		b.Run(c.name, func(b *testing.B) {
			for b.Loop() {
				if err := c.run(b.Context()); err != nil && !errors.Is(err, passwd.ErrUnknownPepper) {
					b.Fatal(err)
				}
			}
		})
	}
}
