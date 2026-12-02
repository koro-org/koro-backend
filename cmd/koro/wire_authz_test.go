package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"koro/internal/authz"
	"koro/internal/platform/config"
)

// TestWire_ApplyAuthz (BE-236): koro api applies AUTHZ_PLATFORM_MFA_REQUIRED
// and warns when it is off; the default is silent.
func TestWire_ApplyAuthz(t *testing.T) { //nolint:paralleltest // toggles the process-wide authz setting; parallel tests resume only after it restores it
	t.Cleanup(func() { authz.SetPlatformMFARequired(true) })
	for _, required := range []bool{true, false} {
		var buf bytes.Buffer
		applyAuthz(t.Context(), slog.New(slog.NewJSONHandler(&buf, nil)), config.Common{Env: config.EnvStaging},
			config.Authz{PlatformMFARequired: required})
		if authz.PlatformMFARequired() != required {
			t.Fatalf("PlatformMFARequired() = %v, want %v", authz.PlatformMFARequired(), required)
		}
		warned := strings.Contains(buf.String(), `"level":"WARN"`) && strings.Contains(buf.String(), "AUTHZ_PLATFORM_MFA_REQUIRED=false")
		if warned == required {
			t.Fatalf("required=%v: log %q", required, buf.String())
		}
	}
}
