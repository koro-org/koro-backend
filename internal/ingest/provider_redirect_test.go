package ingest_test

import (
	"net/http"
	"testing"
	"time"

	"koro/internal/ingest"
	"koro/internal/platform/httpclient/httpclienttest"
)

// TestProviders_NeverFollowRedirects (BE-303): the client every provider
// adapter builds for itself stops at a redirect: neither the key nor the
// request reaches the host the provider names, and the call is not a success.
func TestProviders_NeverFollowRedirects(t *testing.T) {
	t.Parallel()
	account := []ingest.SocialAccount{{Handle: "ornek_kulup"}}
	social := func(f ingest.SocialFeed, p ingest.Platform) func(*testing.T) bool {
		return func(t *testing.T) bool {
			res, err := f.Recent(t.Context(), ingest.FeedRequest{Platform: p, Accounts: account, MaxPosts: 5})
			return err == nil && res.Accounts["ornek_kulup"].Status == ingest.AccountOK
		}
	}
	apify := func(url string) ingest.ApifyConfig {
		return ingest.ApifyConfig{Token: testApifyToken, PricePer1000Micros: 1, BaseURL: url, Backoff: time.Millisecond}
	}
	providers := map[string]func(url string) (func(*testing.T) bool, error){
		"twitterapiio": func(url string) (func(*testing.T) bool, error) {
			f, err := ingest.NewTwitterAPIIOFeed(ingest.TwitterAPIIOConfig{APIKey: testTwitterAPIKey,
				PostPricePer1000Micros: 1, UserPricePer1000Micros: 1, BaseURL: url, Backoff: time.Millisecond})
			return social(f, ingest.PlatformX), err
		},
		"xapi": func(url string) (func(*testing.T) bool, error) {
			f, err := ingest.NewXFeed(ingest.XConfig{BearerToken: testXToken,
				PostPricePer1000Micros: 1, UserPricePer1000Micros: 1, BaseURL: url, Backoff: time.Millisecond})
			return social(f, ingest.PlatformX), err
		},
		"graph_discovery": func(url string) (func(*testing.T) bool, error) {
			f, err := ingest.NewGraphDiscoveryFeed(ingest.GraphDiscoveryConfig{IGUserID: testIGUserID, Token: testMetaToken,
				BaseURL: url, Backoff: time.Millisecond})
			return social(f, ingest.PlatformInstagram), err
		},
		"apify": func(url string) (func(*testing.T) bool, error) {
			f, err := ingest.NewApifyFeed(apify(url))
			return social(f, ingest.PlatformInstagram), err
		},
		"youtube_data_api": func(url string) (func(*testing.T) bool, error) {
			f, err := ingest.NewYouTubeDataFeed(ingest.YouTubeDataConfig{APIKey: testVideoKey, BaseURL: url})
			return func(t *testing.T) bool {
				_, err := f.ChannelByHandle(t.Context(), "@ornekkulup")
				return err == nil
			}, err
		},
		"claude": func(url string) (func(*testing.T) bool, error) {
			x, err := ingest.NewClaudeExtractor(ingest.ClaudeConfig{APIKey: "test-key-not-a-real-one", Model: "claude-haiku-5-5",
				BaseURL: url, Timeout: 5 * time.Second})
			return func(t *testing.T) bool {
				_, err := x.Extract(t.Context(), ingest.ExtractRequest{Today: t0, University: "Örnek Üniversitesi",
					Docs: []ingest.Document{{URL: "https://kim.example.org/etkinlikler", Text: "11 KASIM 2026 Film Gösterimi"}}})
				return err == nil
			}, err
		},
	}
	for name, build := range providers {
		for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
			t.Run(name+"/"+http.StatusText(status), func(t *testing.T) {
				t.Parallel()
				r := httpclienttest.NewRedirector(t, status)
				succeeds, err := build(r.URL)
				if err != nil {
					t.Fatal(err)
				}
				if succeeds(t) {
					t.Error("a redirect counted as a success")
				}
				r.WantNotFollowed(t)
			})
		}
	}
}
