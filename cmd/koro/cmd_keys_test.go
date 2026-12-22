package main

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"koro/internal/platform/config"
	"koro/internal/platform/passwd"
)

// TestKeys_Usage: `koro keys` knows status alone and needs the configuration
// of the API.
func TestKeys_Usage(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"keys"}, {"keys", "rotate"}, {"keys", "status", "now"}} {
		var stderr bytes.Buffer
		if got := run(args, map[string]string{}, io.Discard, &stderr); got != 2 || !strings.Contains(stderr.String(), "koro keys status") {
			t.Errorf("%v: exit %d, %q; want the usage", args, got, stderr.String())
		}
	}
	var stderr bytes.Buffer
	if got := run([]string{"keys", "status"}, map[string]string{}, io.Discard, &stderr); got != 1 || !strings.Contains(stderr.String(), "DATABASE_URL") {
		t.Errorf("without configuration: exit %d, %q", got, stderr.String())
	}
}

// TestKeys_PepperStatus: one line per configured pepper and per pepper a hash
// still names, with counts and IDs alone.
func TestKeys_PepperStatus(t *testing.T) {
	t.Parallel()
	const first, second = "status-test-pepper-one-0123456789abcdef", "status-test-pepper-two-0123456789abcdef"
	both := []passwd.Pepper{{Secret: []byte(first)}, {ID: "p2", Secret: []byte(second)}}
	for name, c := range map[string]struct {
		peppers []passwd.Pepper
		active  string
		counts  map[string]int
		want    []string
	}{
		"one pepper": {both[:1], "", map[string]int{"": 7}, []string{"(no ID) 7 active"}},
		"rotating": {both, "p2", map[string]int{"": 3, "p2": 4},
			[]string{"(no ID) 3 verifies only", "p2 4 active"}},
		"done": {both, "p2", map[string]int{"p2": 7}, []string{"(no ID) 0 verifies only", "p2 7 active"}},
		"retired too early": {both[1:], "p2", map[string]int{"": 2, "p2": 5},
			[]string{"(no ID) 2 not configured: these accounts must reset their password", "p2 5 active"}},
	} {
		var out bytes.Buffer
		if err := writePepperStatus(&out, c.peppers, c.active, c.counts); err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")[1:] // without the header
		for i := range lines {
			lines[i] = strings.Join(strings.Fields(lines[i]), " ")
		}
		if got := strings.Join(lines, "\n"); got != strings.Join(c.want, "\n") {
			t.Errorf("%s:\n%s\nwant\n%s", name, got, strings.Join(c.want, "\n"))
		}
		if strings.Contains(out.String(), "status-test-pepper") {
			t.Errorf("%s: a pepper is printed", name)
		}
	}
}

// TestWire_PasswordHasher (BE-313): PASSWORD_PEPPER alone gives the hashes of
// before; the active one of PASSWORD_PEPPERS is named in new hashes and the
// others still verify.
func TestWire_PasswordHasher(t *testing.T) {
	t.Parallel()
	const pw = "Mavi-Kayik-Bogazda-1923"
	cfg := config.Passwd{Pepper: config.NewSecret("wiring-test-pepper-one-0123456789abcdef"), Concurrency: 1}
	before, err := passwordHasher(cfg)
	if err != nil {
		t.Fatal(err)
	}
	old, err := before.Hash(t.Context(), pw)
	if err != nil || strings.Contains(old, "pepper") {
		t.Fatalf("hash %q, %v; want one that names no pepper", old, err)
	}
	cfg.Peppers, cfg.PepperActive = config.NewSecret("p2:wiring-test-pepper-two-0123456789abcdef"), "p2"
	after, err := passwordHasher(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if ok, rehash, err := after.Verify(t.Context(), pw, old); !ok || !rehash || err != nil {
		t.Errorf("the hash of before = %v, %v, %v; want ok and a rehash", ok, rehash, err)
	}
	if enc, err := after.Hash(t.Context(), pw); err != nil || !strings.Contains(enc, ",pepper=p2$") {
		t.Errorf("new hash %q, %v; want pepper p2", enc, err)
	}
}
