package feed

import (
	"net/http"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	errs "github.com/getsentry/sentry-go"

	"koro/internal/platform/httpclient"
)

// Broken: clients that follow redirects (TestArch_OutboundClients).
var shared = http.DefaultClient

func literal() *http.Client { return &http.Client{Timeout: time.Second} }

func made() *http.Client { return new(http.Client) }

func ping() { _, _ = http.Get("https://example.org") }

func ownPolicy(c *http.Client) { c.CheckRedirect = nil }

func sdk(key string) any { return anthropic.NewClient(option.WithAPIKey(key)) }

func tracker() { _, _ = errs.NewClient(errs.ClientOptions{}) }

// Fine: built by platform/httpclient, or handed in.
type config struct{ HTTPClient *http.Client }

func built() *http.Client { return httpclient.New(time.Second, nil) }

func sdkGiven(key string) any {
	return anthropic.NewClient(option.WithAPIKey(key), option.WithHTTPClient(httpclient.New(time.Second, nil)))
}
