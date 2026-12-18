package ingest_test

import (
	"cmp"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"koro/internal/ingest"
)

// testMetaToken and testIGUserID are made up.
const (
	testMetaToken = "test-meta-token-not-a-real-one"
	testIGUserID  = "17841400000000000"
)

// fakeGraph is a local Graph API answering Business Discovery (BE-222): a
// professional account's media; "cannot find user" (code 110, subcode
// 2207013) for a personal, private or missing one; a rate limit (code 4)
// once rateLimitAfter calls were answered; a token error (code 190).
type fakeGraph struct {
	*httptest.Server
	mu             sync.Mutex
	accounts       map[string][]ingest.SocialPost // professional accounts
	calls          []string                       // the user names asked for
	fields         []string
	auths          []string
	urls           []string
	rateLimitAfter int // -1: never
	badToken       bool
}

var bdFieldsRe = regexp.MustCompile(`^business_discovery\.username\(([^)]*)\)\{media\.limit\(([0-9]+)\)\{(.*)\}\}$`)

func newFakeGraph(t *testing.T) *fakeGraph {
	t.Helper()
	f := &fakeGraph{accounts: map[string][]ingest.SocialPost{}, rateLimitAfter: -1}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v24.0/{id}", f.serve)
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

// set makes an account professional (ok) or not readable (any other
// status: Business Discovery cannot tell them apart).
func (f *fakeGraph) set(h string, st ingest.AccountStatus, posts ...ingest.SocialPost) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st == ingest.AccountOK {
		f.accounts[h] = append([]ingest.SocialPost{}, posts...)
	}
}

func graphErr(w http.ResponseWriter, code, sub int) {
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "error", "type": "OAuthException",
		"code": code, "error_subcode": sub}})
}

func (f *fakeGraph) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auths = append(f.auths, r.Header.Get("Authorization"))
	f.urls = append(f.urls, r.URL.String())
	if r.PathValue("id") != testIGUserID || r.Header.Get("Authorization") != "Bearer "+testMetaToken || f.badToken {
		graphErr(w, 190, 0)
		return
	}
	m := bdFieldsRe.FindStringSubmatch(r.URL.Query().Get("fields"))
	if m == nil {
		graphErr(w, 100, 0)
		return
	}
	if f.rateLimitAfter >= 0 && len(f.calls) >= f.rateLimitAfter {
		f.calls = append(f.calls, m[1])
		graphErr(w, 4, 0)
		return
	}
	f.calls = append(f.calls, m[1])
	f.fields = append(f.fields, m[3])
	posts, ok := f.accounts[m[1]]
	if !ok {
		graphErr(w, 110, 2207013)
		return
	}
	limit, _ := strconv.Atoi(m[2])
	posts = slices.Clone(posts)
	slices.SortFunc(posts, func(a, b ingest.SocialPost) int { return b.PostedAt.Compare(a.PostedAt) })
	data := []map[string]any{}
	for i, p := range posts {
		if i == limit {
			break
		}
		data = append(data, map[string]any{"username": cmp.Or(p.Owner, m[1]), "caption": p.Caption, "timestamp": p.PostedAt.UTC().Format("2006-01-02T15:04:05-0700"),
			"permalink": p.Permalink, "shortcode": p.ExternalID, "media_type": "CAROUSEL_ALBUM",
			"media_url": "https://scontent.cdninstagram.com/" + p.ExternalID + ".jpg",
			"children": map[string]any{"data": []map[string]any{
				{"media_type": "IMAGE", "media_url": "https://scontent.cdninstagram.com/" + p.ExternalID + "-1.jpg"},
				{"media_type": "VIDEO", "media_url": "https://scontent.cdninstagram.com/" + p.ExternalID + "-2.mp4"}}},
			"id": "1790000000000" + strconv.Itoa(i)})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"id": testIGUserID, "business_discovery": map[string]any{
		"username": m[1], "id": "1784140000000999", "media": map[string]any{"data": data}}})
}

func newGraphFeed(t *testing.T, srv *fakeGraph) *ingest.GraphDiscoveryFeed {
	t.Helper()
	feed, err := ingest.NewGraphDiscoveryFeed(ingest.GraphDiscoveryConfig{IGUserID: testIGUserID, Token: testMetaToken,
		BaseURL: srv.URL, Backoff: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	return feed
}

func TestSocialFeed_Contract_GraphDiscovery(t *testing.T) {
	t.Parallel()
	socialFeedContract(t, func(t *testing.T) feedUnderTest {
		srv := newFakeGraph(t)
		return feedUnderTest{feed: newGraphFeed(t, srv), seed: srv.set, unreadable: ingest.AccountNotProfessional}
	})
}

// TestGraphDiscovery_PersonalAccountFallsToApifyAndRateLimitStopsCalls
// (BE-222, R-006 §2.1): in the graph_discovery,apify chain a professional
// account is read free by Business Discovery, which asks only for the
// posts' public facts with Koro's token in the header; a personal account
// (Business Discovery's "cannot find user") is read by Apify and keeps
// apify as its hint (the next poll starts there). A rate limit stops the
// Business Discovery calls of the poll: that account and the ones after it
// go to Apify without a hint (tried again next time). A refused token
// fails Business Discovery as a whole; the chain still answers through
// Apify.
func TestGraphDiscovery_PersonalAccountFallsToApifyAndRateLimitStopsCalls(t *testing.T) {
	t.Parallel()
	srv := newFakeGraph(t)
	graph := newGraphFeed(t, srv)
	apify := ingest.NewFakeFeed("apify")
	apify.SetCost(2700)
	since := t0.Add(-12 * time.Hour)
	srv.set("pro_kulup", ingest.AccountOK, igPost("PRO1", t0.Add(-time.Hour), "Söyleşi 20 Kasım"),
		igPost("PRO0", t0.Add(-24*time.Hour), "eski"))
	apify.SetAccount("kisisel_kulup", ingest.AccountOK, igPost("KIS1", t0.Add(-time.Hour), "Atölye 21 Kasım"))
	apify.SetAccount("pro_kulup", ingest.AccountOK, igPost("PRO1", t0.Add(-time.Hour), "Söyleşi 20 Kasım"))
	chain, err := ingest.NewChainFeed(graph, apify)
	if err != nil {
		t.Fatal(err)
	}
	req := ingest.FeedRequest{Platform: ingest.PlatformInstagram, MaxPosts: 12, Accounts: []ingest.SocialAccount{
		{Handle: "pro_kulup", Since: since}, {Handle: "kisisel_kulup", Since: since}}}
	res, err := chain.Recent(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	for h, want := range map[string]ingest.AccountResult{
		"pro_kulup":     {Status: ingest.AccountOK, Provider: "graph_discovery"},
		"kisisel_kulup": {Status: ingest.AccountOK, Provider: "apify", Hint: "apify"},
	} {
		if res.Accounts[h] != want {
			t.Errorf("%s = %+v, want %+v", h, res.Accounts[h], want)
		}
	}
	var codes []string
	for _, p := range res.Posts {
		codes = append(codes, p.ExternalID)
		if p.ExternalID == "PRO1" && (len(p.ImageURLs) != 1 || !strings.HasSuffix(p.ImageURLs[0], "PRO1-1.jpg")) {
			t.Errorf("images of PRO1 = %v, want the carousel's image", p.ImageURLs)
		}
	}
	slices.Sort(codes)
	if !slices.Equal(codes, []string{"KIS1", "PRO1"}) {
		t.Fatalf("posts = %v", codes)
	}
	if len(res.Usage) != 2 || res.Usage[0] != (ingest.FeedUsage{Provider: "graph_discovery", Calls: 2}) {
		t.Fatalf("usage = %+v", res.Usage)
	}
	srv.mu.Lock()
	for i, a := range srv.auths {
		if a != "Bearer "+testMetaToken || strings.Contains(srv.urls[i], testMetaToken) {
			t.Fatalf("request %s: auth %q", srv.urls[i], a)
		}
	}
	for _, f := range srv.fields {
		for _, personal := range []string{"like_count", "comments", "comments_count", "owner", "view_count"} {
			if strings.Contains(f, personal) {
				t.Errorf("fields %q ask for %s", f, personal)
			}
		}
	}
	srv.calls, srv.rateLimitAfter = nil, 0
	srv.mu.Unlock()

	res, err = chain.Recent(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	srv.mu.Lock()
	if len(srv.calls) != 1 {
		t.Errorf("Business Discovery calls after a rate limit = %v, want the first only", srv.calls)
	}
	srv.badToken, srv.rateLimitAfter = true, -1
	srv.mu.Unlock()
	for _, h := range []string{"pro_kulup", "kisisel_kulup"} {
		if r := res.Accounts[h]; r.Status != ingest.AccountOK || r.Provider != "apify" || r.Hint != "" {
			t.Errorf("rate limited %s = %+v, want read by apify without a hint", h, r)
		}
	}

	if _, err := graph.Recent(t.Context(), req); err == nil {
		t.Fatal("a refused token was not an error")
	}
	res, err = chain.Recent(t.Context(), req)
	if err != nil || res.Accounts["pro_kulup"].Provider != "apify" || len(res.Posts) != 2 {
		t.Fatalf("chain with a refused token = %+v %v", res, err)
	}
	if _, err := ingest.NewGraphDiscoveryFeed(ingest.GraphDiscoveryConfig{IGUserID: "ornek", Token: testMetaToken}); err == nil {
		t.Fatal("a non-numeric user id was accepted")
	}
	if _, err := ingest.NewGraphDiscoveryFeed(ingest.GraphDiscoveryConfig{IGUserID: testIGUserID}); err == nil {
		t.Fatal("no token was accepted")
	}
}
