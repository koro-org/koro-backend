package config_test

import (
	"strings"
	"testing"

	"koro/internal/platform/config"
)

type authzConfig struct {
	config.Common
	Authz config.Authz
}

// TestAuthz_PlatformMFARequired (BE-236): on by default everywhere; false
// is accepted in dev and staging and refused in prod.
func TestAuthz_PlatformMFARequired(t *testing.T) {
	t.Parallel()
	api, err := config.LoadAPI(validAPIEnv())
	if err != nil || !api.Authz.PlatformMFARequired {
		t.Fatalf("LoadAPI() Authz = %+v, %v; want PlatformMFARequired by default", api.Authz, err)
	}
	for _, env := range []string{config.EnvDev, config.EnvStaging, config.EnvProd} {
		cfg, err := config.Load[authzConfig](map[string]string{"APP_ENV": env})
		if err != nil || !cfg.Authz.PlatformMFARequired {
			t.Fatalf("%s default = %+v, %v", env, cfg.Authz, err)
		}
	}
	for _, env := range []string{config.EnvDev, config.EnvStaging} {
		cfg, err := config.Load[authzConfig](map[string]string{"APP_ENV": env, "AUTHZ_PLATFORM_MFA_REQUIRED": "false"})
		if err != nil || cfg.Authz.PlatformMFARequired {
			t.Fatalf("%s false = %+v, %v", env, cfg.Authz, err)
		}
	}
	_, err = config.Load[authzConfig](map[string]string{"APP_ENV": config.EnvProd, "AUTHZ_PLATFORM_MFA_REQUIRED": "false"})
	if err == nil || !strings.Contains(err.Error(), "AUTHZ_PLATFORM_MFA_REQUIRED=false is refused with APP_ENV=prod") {
		t.Fatalf("prod false error = %v", err)
	}
	_, err = config.Load[authzConfig](map[string]string{"APP_ENV": config.EnvStaging, "AUTHZ_PLATFORM_MFA_REQUIRED": "off"})
	if err == nil || !strings.Contains(err.Error(), "PlatformMFARequired") {
		t.Fatalf("unparsable value error = %v", err)
	}
}
