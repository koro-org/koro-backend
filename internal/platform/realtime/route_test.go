package realtime_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"koro/internal/authz"
	"koro/internal/platform/httpx"
	"koro/internal/platform/obs"
	"koro/internal/platform/realtime"
)

// TestRoute_CrossOriginHandshake_Counted: a handshake refused for its
// Origin is counted in koro_cross_origin_rejected_total{channel="websocket"},
// one refused for its credential is not; the origin is no label.
func TestRoute_CrossOriginHandshake_Counted(t *testing.T) {
	t.Parallel()
	m := obs.NewMetrics()
	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Metrics: m})
	if err != nil {
		t.Fatal(err)
	}
	realtime.Register(app.V1, realtime.Route{Path: "/board", Hub: newHub(t),
		Open: func(context.Context, authz.Actor, func(string) string) (realtime.Subscription, error) {
			t.Error("a handshake without a credential was opened")
			return realtime.Subscription{}, nil
		}})
	get := func(path, origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		return rec
	}
	for origin, want := range map[string]int{
		"https://evil.example":  http.StatusForbidden,
		"null":                  http.StatusForbidden,
		"https://app.koro.test": http.StatusUnauthorized,
		"":                      http.StatusUnauthorized,
	} {
		if rec := get("/api/v1/board", origin); rec.Code != want {
			t.Errorf("origin %q = %d, want %d", origin, rec.Code, want)
		}
	}
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, obs.MetricsPath, nil))
	out := rec.Body.String()
	for _, want := range []string{
		`koro_cross_origin_rejected_total{channel="websocket"} 2`,
		`koro_cross_origin_rejected_total{channel="http"} 0`,
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("metrics lack %s", want)
		}
	}
	if strings.Contains(out, "evil") {
		t.Error("the origin became a label")
	}
}
