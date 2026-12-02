package main

import (
	"bytes"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"testing"

	"koro/internal/authz"
	"koro/internal/consent"
	"koro/internal/identity"
	"koro/internal/platform/config"
	"koro/internal/platform/problem"
)

// TestWire_IdentityPasswordMinLength (BE-237): koro api hands
// PASSWORD_MIN_LENGTH to identity: at 6 a six-character password is set
// and the start warns; at the default 8 (and without the section: the
// worker, tests) it is refused naming the minimum, silently. The
// configuration accepts exactly identity's bounds.
func TestWire_IdentityPasswordMinLength(t *testing.T) {
	t.Parallel()
	type passwdOnly struct {
		config.Common
		Passwd config.Passwd
	}
	load := func(v string) (config.Passwd, error) {
		environ := map[string]string{"APP_ENV": config.EnvDev, "PASSWORD_PEPPER": "devpepperdevpepperdevpepperdevpepper"}
		if v != "" {
			environ["PASSWORD_MIN_LENGTH"] = v
		}
		cfg, err := config.Load[passwdOnly](environ)
		return cfg.Passwd, err
	}
	if p, err := load(""); err != nil || p.MinLength != identity.DefaultPasswordMinLen {
		t.Fatalf("default PASSWORD_MIN_LENGTH = %d, %v; want identity.DefaultPasswordMinLen %d", p.MinLength, err, identity.DefaultPasswordMinLen)
	}
	for n, ok := range map[int]bool{
		identity.PasswordMinLenFloor - 1: false, identity.PasswordMinLenFloor: true,
		identity.PasswordMinLenCeiling: true, identity.PasswordMinLenCeiling + 1: false,
	} {
		if _, err := load(strconv.Itoa(n)); (err == nil) != ok {
			t.Fatalf("PASSWORD_MIN_LENGTH=%d: %v, want accepted %v", n, err, ok)
		}
	}

	const six = "Kx9#mz"
	for _, tc := range []struct {
		name   string
		passwd *config.Passwd
		accept bool
	}{
		{"demo 6", &config.Passwd{MinLength: 6}, true},
		{"default 8", &config.Passwd{MinLength: 8}, false},
		{"no section", nil, false},
	} {
		c := newTestContainer(t)
		var logs bytes.Buffer
		c.infra.log = slog.New(slog.NewJSONHandler(&logs, nil))
		c.identity.passwd = tc.passwd
		if err := c.build(); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		privacy := publishNotice(t, c, consent.KindPrivacyNotice, nil, "Aydınlatma metni\n")
		terms := publishNotice(t, c, consent.KindTermsOfUse, nil, "Kullanım koşulları\n")
		err := c.identity.svc.Register(t.Context(), authz.Anonymous(), identity.Registration{
			Email: "bea.kisa@sirket.example.test", Password: six, FirstName: "Bea", LastName: "Kaya",
			Persona: identity.PersonaCompany, Locale: identity.LocaleTR, PrivacyNoticeID: privacy.ID, TermsNoticeID: terms.ID,
		})
		pe, _ := errors.AsType[*problem.Error](err)
		switch {
		case tc.accept && err != nil:
			t.Fatalf("%s: six characters refused: %v", tc.name, err)
		case !tc.accept && (!errors.Is(err, identity.ErrWeakPassword) || pe == nil || len(pe.Fields()) != 1 ||
			pe.Fields()[0].Message != "must be at least 8 characters"):
			t.Fatalf("%s: six characters = %v, want %s naming 8", tc.name, err, identity.ErrWeakPassword.Code())
		}
		warned := strings.Contains(logs.String(), `"level":"WARN"`) && strings.Contains(logs.String(), "PASSWORD_MIN_LENGTH")
		if warned != tc.accept {
			t.Fatalf("%s: warning %v, logs %q", tc.name, warned, logs.String())
		}
	}
}
