package feed_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"koro/internal/authz/authztest"
	"koro/internal/feed"
	"koro/internal/platform/httpx"
	"koro/internal/platform/httpx/httpxtest"
	"koro/internal/platform/obs"
)

// TestHTTP_ReportQueueTellsClubInquiries (BE-304): adminListReports says
// whether the club inquiries are open, on an empty page too, to the readers
// of the queue and to nobody else.
func TestHTTP_ReportQueueTellsClubInquiries(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{false, true} {
		e := newEnvWith(t, func(d *feed.Deps) { d.ClubInquiries = on })
		app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: authztest.NewResolver(authztest.Personas()...)})
		if err != nil {
			t.Fatal(err)
		}
		feed.Register(app.V1, e.svc)
		for _, p := range authztest.Personas() {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/admin/reports?target_type=club_inquiry_message", nil)
			if p.Token != "" {
				req.Header.Set("Authorization", "Bearer "+p.Token)
			}
			rec := httptest.NewRecorder()
			app.Handler().ServeHTTP(rec, req)
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			got, told := body["club_inquiries_enabled"]
			if p.Name == "moderator" || p.Name == "platform_admin" {
				httpxtest.WantConforms(t, app.API, "adminListReports", rec.Code, rec.Body.Bytes())
				if rec.Code != http.StatusOK || got != on {
					t.Errorf("%s: %d %s, want club_inquiries_enabled %v", p.Name, rec.Code, rec.Body, on)
				}
			} else if rec.Code < 400 || told {
				t.Errorf("%s: %d %s", p.Name, rec.Code, rec.Body)
			}
		}
	}
}
