// Package httpclient builds the outbound HTTP clients (BE-303, ASVS 15.3.2).
// A client that carries a credential must not follow a redirect: Go drops
// Authorization on the way to another host, but not a provider's own key
// header, a form or a JSON body. Every client of the code is built here;
// internal/arch (TestArch_OutboundClients) names the exceptions.
package httpclient

import (
	"net/http"
	"net/netip"
	"net/url"
	"time"
)

// DefaultTimeout bounds a request when the caller sets no timeout: no
// outbound call waits for ever.
const DefaultTimeout = 30 * time.Second

// New returns a client bounded by timeout (DefaultTimeout when ≤ 0) that
// never follows a redirect: the 3xx answer comes back as it is, which no
// adapter takes for a success. transport nil is http.DefaultTransport.
func New(timeout time.Duration, transport http.RoundTripper) *http.Client {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return NoRedirects(&http.Client{Timeout: timeout, Transport: transport})
}

// NoRedirects returns a copy of c that never follows a redirect.
func NoRedirects(c *http.Client) *http.Client {
	out := *c
	out.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &out
}

// Secure reports whether a credential may be sent to u: https, or http to
// this machine (a local double). A name counts only when it is localhost;
// "127.0.0.1.example.org" is not this machine.
func Secure(u *url.URL) bool {
	switch u.Scheme {
	case "https":
		return true
	case "http":
		ip, err := netip.ParseAddr(u.Hostname())
		return err == nil && ip.IsLoopback() || u.Hostname() == "localhost"
	}
	return false
}
