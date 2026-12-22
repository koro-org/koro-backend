package config_test

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"koro/internal/platform/config"
)

type passwdConfig struct {
	config.Common
	Passwd config.Passwd
}

// TestPasswd_MinLength (BE-237): PASSWORD_MIN_LENGTH defaults to 8 and
// accepts 6 to 64 in every environment; anything else, or a value that is
// not a number, stops the start.
func TestPasswd_MinLength(t *testing.T) {
	t.Parallel()
	api, err := config.LoadAPI(validAPIEnv())
	if err != nil || api.Passwd.MinLength != 8 {
		t.Fatalf("LoadAPI() MinLength = %d, %v; want the default 8", api.Passwd.MinLength, err)
	}
	const pepper = "test-only-Zq8vN2kLw5Rt7Yp3Xc9Bm4Hd6Gf1Js0Ae"
	for _, env := range []string{config.EnvDev, config.EnvStaging, config.EnvProd} {
		for _, v := range []string{"", "6", "7", "15", "64"} {
			environ := map[string]string{"APP_ENV": env, "PASSWORD_PEPPER": pepper}
			want := 8
			if v != "" {
				environ["PASSWORD_MIN_LENGTH"] = v
				want, _ = strconv.Atoi(v)
			}
			cfg, err := config.Load[passwdConfig](environ)
			if err != nil || cfg.Passwd.MinLength != want {
				t.Fatalf("%s PASSWORD_MIN_LENGTH=%q: %d, %v; want %d", env, v, cfg.Passwd.MinLength, err, want)
			}
		}
	}
	for _, v := range []string{"0", "5", "65", "-8"} {
		_, err := config.LoadAPI(validAPIEnv("PASSWORD_MIN_LENGTH", v))
		if err == nil || !strings.Contains(err.Error(), "PASSWORD_MIN_LENGTH must be between 6 and 64") {
			t.Fatalf("PASSWORD_MIN_LENGTH=%s error = %v", v, err)
		}
	}
	if _, err := config.LoadAPI(validAPIEnv("PASSWORD_MIN_LENGTH", "eight")); err == nil || !strings.Contains(err.Error(), "MinLength") {
		t.Fatalf("unparsable PASSWORD_MIN_LENGTH error = %v", err)
	}
}

// TestPasswd_Peppers (BE-313): PASSWORD_PEPPER alone is accepted as before;
// a rotation names further peppers and the active one. A set without the
// active one, an ID twice or a short value stops the start, and no error
// prints a value.
func TestPasswd_Peppers(t *testing.T) {
	t.Parallel()
	const (
		one   = "test-only-Zq8vN2kLw5Rt7Yp3Xc9Bm4Hd6Gf1Js0Ae"
		two   = "test-only-Kd3uT7rVb1Wm9Qx5Lz8Nc2Pf4Hy6Gs0Ej"
		three = "test-only-Rb6yM1nXs4Vk8Ta2Ue9Dj5Wq7Cp3Zf0Lo"
	)
	for name, c := range map[string]struct {
		pepper, peppers, active string
		want                    string // the error; "" = accepted
		ids                     string // the accepted IDs
	}{
		"one":                      {pepper: one, ids: `[""]`},
		"a second one verifies":    {pepper: one, peppers: "p2:" + two, ids: `["" "p2"]`},
		"the second one is active": {pepper: one, peppers: "p2:" + two, active: "p2", ids: `["" "p2"]`},
		"the first one retired":    {peppers: "p2:" + two, active: " p2 ", ids: `["p2"]`},
		"lines":                    {peppers: "p3:" + three + "\np2:" + two + "\n", active: "p3", ids: `["p3" "p2"]`},

		"none":                     {want: "PASSWORD_PEPPER is required unless"},
		"no active one":            {peppers: "p2:" + two, want: "PASSWORD_PEPPER is required unless"},
		"active one not listed":    {pepper: one, peppers: "p2:" + two, active: "p3", want: `pepper "p3" is the active one but is not configured`},
		"active one without list":  {pepper: one, active: "p2", want: `pepper "p2" is the active one but is not configured`},
		"an ID twice":              {pepper: one, peppers: "p2:" + two + ",p2:" + three, want: `pepper "p2" is listed twice`},
		"the same value twice":     {pepper: one, peppers: "p2:" + one, want: `pepper "p2" has the value of the pepper without an ID`},
		"short":                    {pepper: "short-one-Zq8v", want: "PASSWORD_PEPPER must be at least 32 bytes"},
		"short, listed":            {pepper: one, peppers: "p2:short-one-Zq8v", want: "PASSWORD_PEPPERS: entry 1 must be id:value"},
		"without an ID":            {pepper: one, peppers: two, want: "PASSWORD_PEPPERS: entry 1 must be id:value"},
		"an empty ID":              {pepper: one, peppers: "p2:" + two + ",:" + three, want: "PASSWORD_PEPPERS: entry 2 must be id:value"},
		"an ID no hash can carry":  {pepper: one, peppers: "p$2:" + two, want: "needs an ID"},
		"a placeholder":            {pepper: one, peppers: "p2:devpepperdevpepperdevpepperdevpepper", want: `PASSWORD_PEPPERS: pepper "p2" looks like a placeholder`},
		"a placeholder, the first": {pepper: "devpepperdevpepperdevpepperdevpepper", want: "PASSWORD_PEPPER looks like a placeholder"},
	} {
		environ := map[string]string{"APP_ENV": config.EnvProd}
		for k, v := range map[string]string{"PASSWORD_PEPPER": c.pepper, "PASSWORD_PEPPERS": c.peppers, "PASSWORD_PEPPER_ACTIVE": c.active} {
			if v != "" {
				environ[k] = v
			}
		}
		cfg, err := config.Load[passwdConfig](environ)
		if c.want != "" {
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s: error %v, want %q", name, err, c.want)
			}
			for _, v := range []string{one, two, three, "short-one-Zq8v", "devpepper"} {
				if err != nil && strings.Contains(err.Error(), v) {
					t.Errorf("%s: the error prints a value", name)
				}
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		peppers, err := cfg.Passwd.PepperList()
		if err != nil {
			t.Errorf("%s: PepperList: %v", name, err)
		}
		ids := make([]string, len(peppers))
		for i, p := range peppers {
			ids[i] = p.ID
		}
		if got := fmt.Sprintf("%q", ids); got != c.ids || cfg.Passwd.ActivePepper() != strings.TrimSpace(c.active) {
			t.Errorf("%s: peppers %s, active %q", name, got, cfg.Passwd.ActivePepper())
		}
	}
}
