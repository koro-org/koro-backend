package errtrack_test

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"koro/internal/platform/errtrack"
	"koro/internal/platform/httpclient/httpclienttest"
)

// TestSentry_NeverFollowsRedirects (BE-303): the ingest key and the event
// stay with the configured server.
func TestSentry_NeverFollowsRedirects(t *testing.T) {
	t.Parallel()
	r := httpclienttest.NewRedirector(t, http.StatusTemporaryRedirect)
	s, err := errtrack.NewSentry(errtrack.SentryOptions{DSN: strings.Replace(r.URL, "http://", "http://examplepublickey@", 1) + "/7",
		Environment: "staging", Service: "koro-api"})
	if err != nil {
		t.Fatal(err)
	}
	slog.New(errtrack.NewHandler(slog.DiscardHandler, s)).ErrorContext(t.Context(), "internal error", slog.Any("err", errors.New("boom")))
	if !s.Flush(5 * time.Second) {
		t.Fatal("flush timed out")
	}
	r.WantNotFollowed(t)
}
