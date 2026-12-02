package main

import (
	"context"
	"log/slog"

	"koro/internal/authz"
	"koro/internal/platform/config"
)

// applyAuthz applies the decision core's settings (BE-236) once at start,
// before the API serves. AUTHZ_PLATFORM_MFA_REQUIRED=false (config refuses
// it in prod) warns: the platform roles then act without MFA.
func applyAuthz(ctx context.Context, log *slog.Logger, c config.Common, cfg config.Authz) {
	authz.SetPlatformMFARequired(cfg.PlatformMFARequired)
	if !cfg.PlatformMFARequired {
		log.LogAttrs(ctx, slog.LevelWarn, "platform MFA is off: platform roles act without an MFA-verified session (AUTHZ_PLATFORM_MFA_REQUIRED=false)",
			slog.String("env", c.Env))
	}
}
