// Package httpclienttest holds the test double of the redirect rule of
// platform/httpclient (BE-303): two local servers, one of which sends every
// request on to the other.
package httpclienttest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync"
	"testing"
)

// Redirector is a provider (URL) that answers every request with a redirect
// to another host, and that host, which records what reaches it.
type Redirector struct {
	// URL is the provider's base URL (127.0.0.1).
	URL string

	mu      sync.Mutex
	asked   int
	reached []string
}

// NewRedirector starts the two servers. status is the redirect's (302, 307).
// The other host is named localhost, a host other than the provider's
// 127.0.0.1, as a foreign host would be.
func NewRedirector(t *testing.T, status int) *Redirector {
	t.Helper()
	r := &Redirector{}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.reached = append(r.reached, fmt.Sprintf("%s %s %v", req.Method, req.URL, req.Header))
		r.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(other.Close)
	u, err := url.Parse(other.URL)
	if err != nil {
		t.Fatal(err)
	}
	target := "http://localhost:" + u.Port()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.asked++
		r.mu.Unlock()
		w.Header().Set("Location", target+req.URL.RequestURI())
		w.WriteHeader(status)
	}))
	t.Cleanup(provider.Close)
	r.URL = provider.URL
	return r
}

// Reached returns the requests the other host got, headers included.
func (r *Redirector) Reached() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.reached)
}

// WantNotFollowed fails unless the provider was asked and nothing reached
// the other host.
func (r *Redirector) WantNotFollowed(t *testing.T) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.asked == 0 {
		t.Error("the provider was not asked: the test proves nothing")
	}
	if len(r.reached) > 0 {
		t.Errorf("the redirect was followed: %q", r.reached)
	}
}
