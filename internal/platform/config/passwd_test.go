package config_test

import (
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
