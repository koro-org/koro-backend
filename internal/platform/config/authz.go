package config

import "errors"

// Authz configures the decision core (internal/authz). Owner: BE-236; only
// its tickets edit this file and the "# --- authz ---" block of
// .env.example (BE-001 R7). koro api reads it (the only process that
// decides for signed-in users).
type Authz struct {
	// PlatformMFARequired is AUTHZ_PLATFORM_MFA_REQUIRED (default true;
	// Q-94): the platform roles need an MFA-verified session (03 §6.4,
	// k-mfa). false waives only that for the platform staff paths (a
	// demo/staging choice); every other check stays (authz.
	// SetPlatformMFARequired). Refused with APP_ENV=prod.
	PlatformMFARequired bool `env:"AUTHZ_PLATFORM_MFA_REQUIRED" envDefault:"true"`
}

func (s *Authz) validate(c Common) error {
	if !s.PlatformMFARequired && c.Env == EnvProd {
		return errors.New("AUTHZ_PLATFORM_MFA_REQUIRED=false is refused with APP_ENV=prod: platform roles always need MFA in production")
	}
	return nil
}
