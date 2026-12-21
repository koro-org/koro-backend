package config

import "errors"

// Authz configures the decision core (internal/authz). Owner: BE-236, BE-290;
// only its tickets edit this file and the "# --- authz ---" block of
// .env.example (BE-001 R7). koro api reads it (the only process that
// decides for signed-in users).
type Authz struct {
	// PlatformMFARequired is AUTHZ_PLATFORM_MFA_REQUIRED (default true;
	// Q-94): the platform roles need an MFA-verified session (03 §6.4,
	// k-mfa). false waives only that for the platform staff paths (a
	// demo/staging choice); every other check stays (authz.
	// SetPlatformMFARequired). Refused with APP_ENV=prod.
	PlatformMFARequired bool `env:"AUTHZ_PLATFORM_MFA_REQUIRED" envDefault:"true"`
	// OrgMFARequired is AUTHZ_ORG_MFA_REQUIRED (default true; BE-290): the
	// same choice for university_rep, company_admin and company_owner,
	// independent of the platform roles' (authz.SetOrgMFARequired). Refused
	// with APP_ENV=prod.
	OrgMFARequired bool `env:"AUTHZ_ORG_MFA_REQUIRED" envDefault:"true"`
}

func (s *Authz) validate(c Common) error {
	if c.Env != EnvProd {
		return nil
	}
	var errs []error
	if !s.PlatformMFARequired {
		errs = append(errs, errors.New("AUTHZ_PLATFORM_MFA_REQUIRED=false is refused with APP_ENV=prod: platform roles always need MFA in production"))
	}
	if !s.OrgMFARequired {
		errs = append(errs, errors.New("AUTHZ_ORG_MFA_REQUIRED=false is refused with APP_ENV=prod: "+
			"university_rep, company_admin and company_owner always need MFA in production"))
	}
	return errors.Join(errs...)
}
