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

// TestAuthz_OrgMFARequired (BE-290): the same rules for
// AUTHZ_ORG_MFA_REQUIRED, and neither variable moves the other's setting.
func TestAuthz_OrgMFARequired(t *testing.T) {
	t.Parallel()
	api, err := config.LoadAPI(validAPIEnv())
	if err != nil || !api.Authz.OrgMFARequired {
		t.Fatalf("LoadAPI() Authz = %+v, %v; want OrgMFARequired by default", api.Authz, err)
	}
	load := func(env string, kv ...string) (config.Authz, error) {
		m := map[string]string{"APP_ENV": env}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		cfg, err := config.Load[authzConfig](m)
		return cfg.Authz, err
	}
	for _, env := range []string{config.EnvDev, config.EnvStaging, config.EnvProd} {
		if got, err := load(env); err != nil || got != (config.Authz{PlatformMFARequired: true, OrgMFARequired: true}) {
			t.Fatalf("%s default = %+v, %v", env, got, err)
		}
	}
	for _, env := range []string{config.EnvDev, config.EnvStaging} {
		if got, err := load(env, "AUTHZ_ORG_MFA_REQUIRED", "false"); err != nil || got != (config.Authz{PlatformMFARequired: true}) {
			t.Fatalf("%s org false = %+v, %v", env, got, err)
		}
		if got, err := load(env, "AUTHZ_PLATFORM_MFA_REQUIRED", "false"); err != nil || got != (config.Authz{OrgMFARequired: true}) {
			t.Fatalf("%s platform false = %+v, %v", env, got, err)
		}
	}
	const refused = "AUTHZ_ORG_MFA_REQUIRED=false is refused with APP_ENV=prod"
	if _, err = load(config.EnvProd, "AUTHZ_ORG_MFA_REQUIRED", "false"); err == nil || !strings.Contains(err.Error(), refused) ||
		strings.Contains(err.Error(), "AUTHZ_PLATFORM_MFA_REQUIRED") {
		t.Fatalf("prod org false error = %v", err)
	}
	if _, err = load(config.EnvProd, "AUTHZ_ORG_MFA_REQUIRED", "false", "AUTHZ_PLATFORM_MFA_REQUIRED", "false"); err == nil ||
		!strings.Contains(err.Error(), refused) || !strings.Contains(err.Error(), "AUTHZ_PLATFORM_MFA_REQUIRED=false is refused") {
		t.Fatalf("prod both false error = %v", err)
	}
	if _, err = load(config.EnvStaging, "AUTHZ_ORG_MFA_REQUIRED", "off"); err == nil || !strings.Contains(err.Error(), "OrgMFARequired") {
		t.Fatalf("unparsable value error = %v", err)
	}
}
