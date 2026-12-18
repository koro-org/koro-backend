package ingest_test

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"koro/internal/ingest"
)

// testApifyToken is a made-up token (no real one in a public repo).
const testApifyToken = "test-token-not-a-real-one"

// fakeApify is a local Apify API (BE-222): the actor's runs, their status
// and their datasets. Its items carry the scraper's personal fields too
// (comments, likers' count, tagged people, the owner's full name): the
// adapter must neither ask for nor keep them.
type fakeApify struct {
	*httptest.Server
	mu       sync.Mutex
	accounts map[string]fakeApifyAccount
	inputs   []map[string]any
	auths    []string
	urls     []string
	fields   []string
	starts   int
	aborts   int
	// startStatus answers the next run starts with it (429, 500), once
	// each.
	startStatus []int
	// stuck: runs never finish.
	stuck    bool
	datasets map[string][]map[string]any
}

type fakeApifyAccount struct {
	status ingest.AccountStatus
	posts  []ingest.SocialPost
}

func newFakeApify(t *testing.T) *fakeApify {
	t.Helper()
	f := &fakeApify{accounts: map[string]fakeApifyAccount{}, datasets: map[string][]map[string]any{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v2/acts/{actor}/runs", f.start)
	mux.HandleFunc("GET /v2/actor-runs/{id}", f.run)
	mux.HandleFunc("POST /v2/actor-runs/{id}/abort", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		f.mu.Lock()
		f.aborts++
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"data":{"status":"ABORTED"}}`))
	})
	mux.HandleFunc("GET /v2/datasets/{id}/items", f.items)
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func (f *fakeApify) set(h string, st ingest.AccountStatus, posts ...ingest.SocialPost) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accounts[h] = fakeApifyAccount{status: st, posts: posts}
}

func (f *fakeApify) record(r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auths = append(f.auths, r.Header.Get("Authorization"))
	f.urls = append(f.urls, r.URL.String())
}

func (f *fakeApify) start(w http.ResponseWriter, r *http.Request) {
	f.record(r)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts++
	if r.PathValue("actor") != "apify~instagram-post-scraper" || r.Header.Get("Authorization") != "Bearer "+testApifyToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if len(f.startStatus) > 0 {
		st := f.startStatus[0]
		f.startStatus = f.startStatus[1:]
		w.WriteHeader(st)
		return
	}
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.inputs = append(f.inputs, in)
	since, _ := time.Parse(time.RFC3339, fmt.Sprint(in["onlyPostsNewerThan"]))
	limit := int(in["resultsLimit"].(float64))
	var items []map[string]any
	for _, u := range in["username"].([]any) {
		h := u.(string)
		acc, ok := f.accounts[h]
		switch {
		case !ok:
			items = append(items, map[string]any{"inputUrl": "https://www.instagram.com/" + h, "error": "not_found",
				"errorDescription": "Page not found"})
			continue
		case acc.status == ingest.AccountPrivate:
			items = append(items, map[string]any{"username": h, "error": "private_profile",
				"errorDescription": "Profile is private"})
			continue
		}
		posts := slices.Clone(acc.posts)
		slices.SortFunc(posts, func(a, b ingest.SocialPost) int { return b.PostedAt.Compare(a.PostedAt) })
		n := 0
		for _, p := range posts {
			if !p.PostedAt.After(since) || n == limit {
				continue
			}
			n++
			owner := cmp.Or(p.Owner, h) // another one's: a collaboration on h's page (BE-260)
			item := map[string]any{"shortCode": p.ExternalID, "caption": p.Caption, "inputUrl": "https://www.instagram.com/" + h,
				"timestamp": p.PostedAt.UTC().Format("2006-01-02T15:04:05.000Z"), "url": p.Permalink,
				"displayUrl": "https://scontent-ist1-1.cdninstagram.com/" + p.ExternalID + ".jpg", "ownerUsername": owner,
				"type": "Image", "isPinned": p.Pinned, "likesCount": 41, "commentsCount": 2,
				"ownerFullName":     "Örnek Kişi Adı",
				"latestComments":    []map[string]any{{"text": "YORUM_METNI", "ownerUsername": "yorumcu_kisi"}},
				"taggedUsers":       []map[string]any{{"username": "etiketli_kisi", "full_name": "Etiketli Kişi"}},
				"coauthorProducers": []map[string]any{{"username": "ortak_hesap"}},
			}
			if len(p.ImageURLs) > 0 {
				item["images"] = p.ImageURLs
			}
			items = append(items, item)
		}
	}
	id := "run" + strconv.Itoa(len(f.inputs))
	f.datasets["ds"+id] = items
	_, _ = fmt.Fprintf(w, `{"data":{"id":%q,"status":"RUNNING","defaultDatasetId":%q}}`, id, "ds"+id)
}

func (f *fakeApify) run(w http.ResponseWriter, r *http.Request) {
	f.record(r)
	f.mu.Lock()
	defer f.mu.Unlock()
	status := "SUCCEEDED"
	if f.stuck {
		status = "RUNNING"
	}
	_, _ = fmt.Fprintf(w, `{"data":{"id":%q,"status":%q,"defaultDatasetId":%q}}`, r.PathValue("id"), status,
		"ds"+r.PathValue("id"))
}

func (f *fakeApify) items(w http.ResponseWriter, r *http.Request) {
	f.record(r)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fields = append(f.fields, r.URL.Query().Get("fields"))
	items, ok := f.datasets[r.PathValue("id")]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if items == nil {
		items = []map[string]any{}
	}
	_ = json.NewEncoder(w).Encode(items)
}

func newApifyFeed(t *testing.T, srv *fakeApify, timeout time.Duration) *ingest.ApifyFeed {
	t.Helper()
	feed, err := ingest.NewApifyFeed(ingest.ApifyConfig{Token: testApifyToken, PricePer1000Micros: 2_700_000,
		BaseURL: srv.URL, Timeout: timeout, Backoff: time.Millisecond, PollGap: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	return feed
}

func TestSocialFeed_Contract_Apify(t *testing.T) {
	t.Parallel()
	socialFeedContract(t, func(t *testing.T) feedUnderTest {
		srv := newFakeApify(t)
		return feedUnderTest{feed: newApifyFeed(t, srv, 0), seed: srv.set}
	})
}

// TestApifyFeed_ReadsOnlyFactsAndBillsEveryResult (BE-222): the token goes
// in the Authorization header, never in a URL; accounts whose Since are
// far apart get a run each (a 45-day-old cursor does not make the others
// pay for 45 days of posts); the input names the accounts, the post limit
// and the run's Since; the dataset is read with the post's facts only, and
// no comment, liker count, tagged person or owner's name reaches the
// result; every result is billed at the configured price.
func TestApifyFeed_ReadsOnlyFactsAndBillsEveryResult(t *testing.T) {
	t.Parallel()
	srv := newFakeApify(t)
	feed := newApifyFeed(t, srv, 0)
	recent, old := t0.Add(-12*time.Hour), t0.Add(-45*24*time.Hour)
	carousel := igPost("CAR1", t0.Add(-time.Hour), "Atölye 14 Kasım")
	carousel.ImageURLs = []string{"https://scontent-ist1-1.cdninstagram.com/a.jpg", "https://scontent-ist1-1.cdninstagram.com/b.jpg"}
	srv.set("ornek_kulup", ingest.AccountOK, carousel, igPost("NEW1", t0.Add(-2*time.Hour), "Söyleşi"),
		igPost("OLD1", t0.Add(-20*time.Hour), "eski"))
	srv.set("sessiz_kulup", ingest.AccountOK, igPost("Q1", t0.Add(-10*24*time.Hour), "on gün önce"))
	res, err := feed.Recent(t.Context(), ingest.FeedRequest{Platform: ingest.PlatformInstagram, MaxPosts: 12,
		Accounts: []ingest.SocialAccount{{Handle: "ornek_kulup", Since: recent}, {Handle: "sessiz_kulup", Since: old}}})
	if err != nil {
		t.Fatal(err)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	for i, a := range srv.auths {
		if a != "Bearer "+testApifyToken || strings.Contains(srv.urls[i], testApifyToken) {
			t.Fatalf("request %s: auth %q", srv.urls[i], a)
		}
	}
	if len(srv.inputs) != 2 {
		t.Fatalf("runs = %v, want one per Since group", srv.inputs)
	}
	for i, want := range []struct {
		user  string
		since time.Time
	}{{"ornek_kulup", recent}, {"sessiz_kulup", old}} {
		in := srv.inputs[i]
		if fmt.Sprint(in["username"]) != "["+want.user+"]" || in["resultsLimit"] != float64(12) ||
			in["onlyPostsNewerThan"] != want.since.UTC().Format(time.RFC3339) || len(in) != 3 {
			t.Errorf("input %d = %v", i, in)
		}
	}
	for _, f := range srv.fields {
		for _, personal := range []string{"latestComments", "taggedUsers", "likesCount", "ownerFullName", "mentions",
			"firstComment", "commentsCount", "coauthorProducers"} {
			if strings.Contains(f, personal) {
				t.Errorf("dataset fields %q ask for %s", f, personal)
			}
		}
		if !strings.Contains(f, "caption") || !strings.Contains(f, "shortCode") {
			t.Errorf("dataset fields %q", f)
		}
	}
	dump := fmt.Sprintf("%+v", res)
	for _, leak := range []string{"YORUM_METNI", "yorumcu_kisi", "etiketli_kisi", "Örnek Kişi Adı", "ortak_hesap"} {
		if strings.Contains(dump, leak) {
			t.Fatalf("result carries %q: %s", leak, dump)
		}
	}
	var codes []string
	for _, p := range res.Posts {
		codes = append(codes, p.ExternalID)
		if p.ExternalID == "CAR1" && len(p.ImageURLs) != 2 || p.ExternalID == "NEW1" && len(p.ImageURLs) != 1 {
			t.Errorf("images of %s = %v", p.ExternalID, p.ImageURLs)
		}
	}
	slices.Sort(codes)
	if !slices.Equal(codes, []string{"CAR1", "NEW1", "Q1"}) {
		t.Fatalf("posts = %v", codes)
	}
	// 3 results at $2.70 per 1,000.
	if len(res.Usage) != 1 || res.Usage[0] != (ingest.FeedUsage{Provider: "apify", Calls: 2, CostUSDMicros: 8100}) {
		t.Fatalf("usage = %+v", res.Usage)
	}
}

// TestApifyFeed_RetriesARateLimitAndAbortsALateRun (BE-222): a run start
// refused with 429 is retried; one answered 500 is not (it may have
// started: a second start would bill twice) and the call fails; a run past
// the timeout is aborted (it would keep billing), its dataset still read
// (billed); an account it gave nothing for answers error (read again next
// poll) and the call fails.
func TestApifyFeed_RetriesARateLimitAndAbortsALateRun(t *testing.T) {
	t.Parallel()
	srv := newFakeApify(t)
	srv.set("ornek_kulup", ingest.AccountOK, igPost("R1", t0.Add(-time.Hour), "Atölye"))
	req := ingest.FeedRequest{Platform: ingest.PlatformInstagram,
		Accounts: []ingest.SocialAccount{{Handle: "ornek_kulup", Since: t0.Add(-6 * time.Hour)}}}

	srv.mu.Lock()
	srv.startStatus = []int{http.StatusTooManyRequests}
	srv.mu.Unlock()
	res, err := newApifyFeed(t, srv, 0).Recent(t.Context(), req)
	if err != nil || len(res.Posts) != 1 || res.Accounts["ornek_kulup"].Status != ingest.AccountOK {
		t.Fatalf("after a 429 = %+v %v", res, err)
	}

	srv.mu.Lock()
	srv.startStatus, srv.starts = []int{http.StatusInternalServerError}, 0
	srv.mu.Unlock()
	if _, err := newApifyFeed(t, srv, 0).Recent(t.Context(), req); err == nil {
		t.Fatal("a 500 at start was not an error")
	}
	srv.mu.Lock()
	if srv.starts != 1 {
		t.Errorf("a 500 at start was retried: %d starts", srv.starts)
	}
	srv.stuck = true
	srv.mu.Unlock()
	// An account without posts in the late run: nothing says it was read.
	srv.set("bos_kulup", ingest.AccountOK)
	req.Accounts = []ingest.SocialAccount{{Handle: "bos_kulup", Since: t0.Add(-6 * time.Hour)}}
	res, err = newApifyFeed(t, srv, 100*time.Millisecond).Recent(t.Context(), req)
	if err == nil || res.Accounts["bos_kulup"].Status != ingest.AccountError || len(res.Usage) != 1 {
		t.Fatalf("a late run = %+v %v", res, err)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.aborts != 1 {
		t.Fatalf("aborts = %d, want the late run aborted", srv.aborts)
	}
}

// TestApifyFeed_RefusesAMissingTokenOrPrice: no token, no price or a
// malformed actor builds nothing.
func TestApifyFeed_RefusesAMissingTokenOrPrice(t *testing.T) {
	t.Parallel()
	for _, cfg := range []ingest.ApifyConfig{
		{PricePer1000Micros: 1},
		{Token: testApifyToken},
		{Token: testApifyToken, PricePer1000Micros: 1, Actor: "not an actor"},
	} {
		if _, err := ingest.NewApifyFeed(cfg); err == nil {
			t.Errorf("%+v was built", cfg.Actor)
		}
	}
	if _, err := ingest.NewApifyFeed(ingest.ApifyConfig{Token: testApifyToken, PricePer1000Micros: 1,
		Actor: "apify/instagram-post-scraper"}); err != nil {
		t.Fatalf("owner/name actor: %v", err)
	}
}
