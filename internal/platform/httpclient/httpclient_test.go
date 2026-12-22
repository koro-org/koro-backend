package httpclient_test

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	"koro/internal/platform/httpclient"
	"koro/internal/platform/httpclient/httpclienttest"
)

// TestNew_StopsAtRedirects: a request with a key in its own header stops at
// the redirect and returns the 3xx; the stock client takes the key along
// (what the rule is for).
func TestNew_StopsAtRedirects(t *testing.T) {
	t.Parallel()
	get := func(t *testing.T, c *http.Client, base string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/v1", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Api-Key", "test-key-not-real")
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		stock := &http.Client{Timeout: 5 * time.Second}
		for name, c := range map[string]*http.Client{"New": httpclient.New(5*time.Second, nil), "NoRedirects": httpclient.NoRedirects(stock)} {
			r := httpclienttest.NewRedirector(t, status)
			if got := get(t, c, r.URL); got != status {
				t.Errorf("%s: status = %d, want %d", name, got, status)
			}
			r.WantNotFollowed(t)
		}
		r := httpclienttest.NewRedirector(t, status)
		if get(t, stock, r.URL); len(r.Reached()) != 1 {
			t.Errorf("HTTP %d: the stock client did not follow: the double proves nothing", status)
		}
		if stock.CheckRedirect != nil {
			t.Error("NoRedirects changed the client it was given")
		}
	}
}

func TestNew_Settings(t *testing.T) {
	t.Parallel()
	tr := &http.Transport{}
	if c := httpclient.New(3*time.Second, tr); c.Timeout != 3*time.Second || c.Transport != tr {
		t.Errorf("New = %+v", c)
	}
	if c := httpclient.New(0, nil); c.Timeout != httpclient.DefaultTimeout || c.Transport != nil {
		t.Errorf("New(0) = %+v, want the default timeout and transport", c)
	}
}

func TestSecure(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]bool{
		"https://api.example.org": true, "http://localhost:9000": true, "http://127.0.0.1:9000": true, "http://[::1]:9000": true,
		"http://api.example.org": false, "http://127.0.0.1.example.org": false, "http://0.0.0.0:9000": false,
		"http://10.0.0.5": false, "ftp://localhost": false, "//localhost": false,
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := httpclient.Secure(u); got != want {
			t.Errorf("Secure(%s) = %v, want %v", raw, got, want)
		}
	}
}
