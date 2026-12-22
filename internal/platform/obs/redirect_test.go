package obs_test

import (
	"net/http"
	"testing"

	"koro/internal/platform/httpclient/httpclienttest"
	"koro/internal/platform/obs"
)

// TestTelemetry_ExporterNeverFollowsRedirects (BE-303): the spans stay with
// the configured collector.
func TestTelemetry_ExporterNeverFollowsRedirects(t *testing.T) {
	t.Parallel()
	r := httpclienttest.NewRedirector(t, http.StatusTemporaryRedirect)
	tel, err := obs.SetupTelemetry(t.Context(), obs.TelemetryOptions{OTLPEndpoint: r.URL, SampleRatio: 1,
		Service: "koro-api", Version: "test", Env: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	_, span := tel.TracerProvider().Tracer("test").Start(t.Context(), "op")
	span.End()
	_ = tel.Shutdown(t.Context()) // flushes; the refused export may be reported here
	r.WantNotFollowed(t)
}
