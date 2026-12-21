package main

import (
	"context"
	"log/slog"

	"koro/internal/authz"
	"koro/internal/platform/config"
)

// applyAuthz applies the decision core's settings (BE-236, BE-290) once at
// start, before the API serves. AUTHZ_PLATFORM_MFA_REQUIRED=false and
// AUTHZ_ORG_MFA_REQUIRED=false (config refuses both in prod) warn: the
// platform roles, or the org MFA roles, then act without MFA.
func applyAuthz(ctx context.Context, log *slog.Logger, c config.Common, cfg config.Authz) {
	authz.SetPlatformMFARequired(cfg.PlatformMFARequired)
	if !cfg.PlatformMFARequired {
		log.LogAttrs(ctx, slog.LevelWarn, "platform MFA is off: platform roles act without an MFA-verified session (AUTHZ_PLATFORM_MFA_REQUIRED=false)",
			slog.String("env", c.Env))
	}
	authz.SetOrgMFARequired(cfg.OrgMFARequired)
	if !cfg.OrgMFARequired {
		log.LogAttrs(ctx, slog.LevelWarn, "org MFA is off: university_rep, company_admin and company_owner act without an MFA-verified session (AUTHZ_ORG_MFA_REQUIRED=false)",
			slog.String("env", c.Env))
	}
}
