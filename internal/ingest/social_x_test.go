package ingest_test

import (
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

// testXToken is a made-up token (no real one in a public repo).
const testXToken = "test-x-token-not-a-real-one"

const xProblems = "https://api.x.com/2/problems/"

// xAccount is an account of the fake X services.
type xAccount struct {
	id     string
	status ingest.AccountStatus
	posts  []ingest.SocialPost
}

// xAccounts are the accounts both fake X services answer from.
type xAccounts struct {
	mu     sync.Mutex
	byName map[string]xAccount
	calls  []string // method-less paths with their query
	auths  []string
	// refuse answers every call with this status and problem type.
	refuse     int
	refuseType string
}

func (f *xAccounts) set(h string, st ingest.AccountStatus, posts ...ingest.SocialPost) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byName[h] = xAccount{id: strconv.Itoa(1000 + len(f.byName)), status: st, posts: posts}
}

func (f *xAccounts) refuseWith(status int, kind string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuse, f.refuseType = status, kind
}

func (f *xAccounts) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
}

func (f *xAccounts) called() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// since returns an account's posts after t, newest first.
func (a xAccount) since(t time.Time) []ingest.SocialPost {
	out := slices.DeleteFunc(slices.Clone(a.posts), func(p ingest.SocialPost) bool { return p.PostedAt.Before(t) })
	slices.SortFunc(out, func(x, y ingest.SocialPost) int { return y.PostedAt.Compare(x.PostedAt) })
	return out
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// newFakeX is a local X API v2 (BE-224): the lookup by names, the timelines by
// ID (start_time counts, as the API's), a problem for what cannot be read. Its
// posts carry what the adapter must not ask for.
func newFakeX(t *testing.T) (*xAccounts, string) {
	t.Helper()
	f := &xAccounts{byName: map[string]xAccount{}}
	mux := http.NewServeMux()
	guard := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.calls = append(f.calls, r.URL.RequestURI())
			f.auths = append(f.auths, r.Header.Get("Authorization"))
			if f.refuse != 0 {
				writeJSON(w, f.refuse, map[string]any{"type": xProblems + f.refuseType, "title": "no"})
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("GET /2/users/by", guard(func(w http.ResponseWriter, r *http.Request) {
		var data, errs []map[string]any
		for _, n := range strings.Split(r.URL.Query().Get("usernames"), ",") {
			a, ok := f.byName[n]
			if !ok || a.status == ingest.AccountNotFound {
				errs = append(errs, map[string]any{"value": n, "type": xProblems + "resource-not-found"})
				continue
			}
			data = append(data, map[string]any{"id": a.id, "username": strings.ToUpper(n[:1]) + n[1:], "name": "Örnek Ad",
				"protected": a.status == ingest.AccountPrivate})
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": data, "errors": errs})
	}))
	mux.HandleFunc("GET /2/users/{id}/tweets", guard(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		start, err := time.Parse(time.RFC3339, q.Get("start_time"))
		n, _ := strconv.Atoi(q.Get("max_results"))
		if err != nil || n < 5 || n > 100 || q.Get("exclude") != "replies,retweets" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"type": xProblems + "invalid-request"})
			return
		}
		for _, a := range f.byName {
			if a.id != r.PathValue("id") {
				continue
			}
			if a.status == ingest.AccountPrivate {
				writeJSON(w, http.StatusOK, map[string]any{"errors": []map[string]any{{"resource_id": a.id,
					"type": xProblems + "not-authorized-for-resource"}}})
				return
			}
			var data, media []map[string]any
			posts := a.since(start)
			for _, p := range posts[:min(len(posts), n)] {
				d := map[string]any{"id": p.ExternalID, "created_at": p.PostedAt.UTC().Format("2006-01-02T15:04:05.000Z"),
					"text": p.Caption}
				if strings.HasPrefix(p.Caption, "uzun ") {
					d["text"] = "uzun…"
					d["note_post"] = map[string]any{"text": p.Caption}
				}
				if strings.Contains(p.Caption, "https://t.co/form1") {
					d["entities"] = map[string]any{"urls": []map[string]any{{"url": "https://t.co/form1",
						"expanded_url": "https://forms.gle/AbC123xyz"}}, "mentions": []map[string]any{{"username": "etiketli_kisi"}}}
				}
				var keys []string
				for i, img := range p.ImageURLs {
					k := "3_" + p.ExternalID + strconv.Itoa(i)
					keys = append(keys, k)
					media = append(media, map[string]any{"media_key": k, "type": "photo", "url": img})
				}
				d["attachments"] = map[string]any{"media_keys": keys}
				data = append(data, d)
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": data, "includes": map[string]any{"media": media}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"errors": []map[string]any{{"type": xProblems + "resource-not-found"}}})
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return f, srv.URL
}

func newXFeed(t *testing.T, base string) *ingest.XFeed {
	t.Helper()
	feed, err := ingest.NewXFeed(ingest.XConfig{BearerToken: testXToken, PostPricePer1000Micros: 5_000_000,
		UserPricePer1000Micros: 10_000_000, BaseURL: base, Backoff: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	return feed
}

func TestSocialFeed_Contract_XAPI(t *testing.T) {
	t.Parallel()
	socialFeedContract(t, func(t *testing.T) feedUnderTest {
		f, base := newFakeX(t)
		return feedUnderTest{feed: newXFeed(t, base), seed: f.set, platform: ingest.PlatformX, ownerless: true}
	})
}

// TestXFeed_LooksAnAccountUpOnceAndBillsWhatItReads (BE-224): the accounts
// without a known ID are looked up together, one known is not; the IDs come
// back; every post and user answered is billed at its price; only a post's own
// facts are asked for; the token is in the header, never in a URL; a long
// post's whole text is read, a t.co link is where it goes, an image is kept;
// the last post read is not asked for (and paid) again.
func TestXFeed_LooksAnAccountUpOnceAndBillsWhatItReads(t *testing.T) {
	t.Parallel()
	f, base := newFakeX(t)
	feed := newXFeed(t, base)
	since := t0.Add(-6 * time.Hour)
	img := igPost("202", since.Add(2*time.Hour), "Söyleşi https://t.co/form1")
	img.ImageURLs = []string{"https://pbs.twimg.com/media/a.jpg"}
	f.set("ornek_kulup", ingest.AccountOK, igPost("200", since, "son okunan"),
		igPost("201", since.Add(time.Hour), "uzun "+strings.Repeat("metin ", 60)), img)
	f.set("bilinen_kulup", ingest.AccountOK)
	req := ingest.FeedRequest{Platform: ingest.PlatformX, MaxPosts: 12, Accounts: []ingest.SocialAccount{
		{Handle: "ornek_kulup", Since: since}, {Handle: "bilinen_kulup", Since: since, AccountID: "1001"}}}
	res, err := feed.Recent(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if id := res.Accounts["ornek_kulup"].AccountID; id != "1000" || res.Accounts["bilinen_kulup"].AccountID != "1001" {
		t.Fatalf("accounts = %+v", res.Accounts)
	}
	calls := f.called()
	if len(calls) != 3 || !strings.HasSuffix(calls[0], "&usernames=ornek_kulup") {
		t.Fatalf("calls = %v, want one lookup of the unknown account and two timelines", calls)
	}
	for i, c := range calls {
		if f.auths[i] != "Bearer "+testXToken || strings.Contains(c, testXToken) {
			t.Errorf("call %s: auth %q", c, f.auths[i])
		}
		for _, personal := range []string{"metrics", "mentions", "author_id", "in_reply_to", "referenced", "description"} {
			if strings.Contains(c, personal) {
				t.Errorf("call %s asks for %s", c, personal)
			}
		}
	}
	// One user and two posts: $0.010 + 2 × $0.005.
	if want := (ingest.FeedUsage{Provider: "xapi", Calls: 3, CostUSDMicros: 20_000}); len(res.Usage) != 1 || res.Usage[0] != want {
		t.Fatalf("usage = %+v, want %+v", res.Usage, want)
	}
	if len(res.Posts) != 2 {
		t.Fatalf("posts = %+v", res.Posts)
	}
	newest, long := res.Posts[0], res.Posts[1]
	if newest.Caption != "Söyleşi https://forms.gle/AbC123xyz" || len(newest.ImageURLs) != 1 ||
		newest.Permalink != "https://x.com/ornek_kulup/status/202" {
		t.Errorf("newest = %+v", newest)
	}
	if len(long.Caption) < 300 {
		t.Errorf("a long post was cut: %q", long.Caption)
	}
	if dump := fmt.Sprintf("%+v", res); strings.Contains(dump, "etiketli_kisi") || strings.Contains(dump, "Örnek Ad") {
		t.Errorf("the result carries a person: %s", dump)
	}
}

// TestXFeed_RefusalsAndLimits (BE-224): a refused token, spent credits or a
// usage cap fails the call (an operator's to fix); a rate limit only puts the
// accounts off, without another call; a protected account known by its ID
// answers private.
func TestXFeed_RefusalsAndLimits(t *testing.T) {
	t.Parallel()
	f, base := newFakeX(t)
	feed := newXFeed(t, base)
	f.set("a_kulup", ingest.AccountOK, igPost("300", t0.Add(-time.Hour), "Atölye"))
	f.set("b_kulup", ingest.AccountPrivate)
	req := ingest.FeedRequest{Platform: ingest.PlatformX, Accounts: []ingest.SocialAccount{
		{Handle: "a_kulup", Since: t0.Add(-6 * time.Hour), AccountID: "1000"},
		{Handle: "b_kulup", Since: t0.Add(-6 * time.Hour), AccountID: "1001"}}}
	for _, tc := range []struct {
		status int
		kind   string
	}{{http.StatusUnauthorized, "unauthorized"}, {http.StatusPaymentRequired, "credits-depleted"},
		{http.StatusForbidden, "client-forbidden"}, {http.StatusTooManyRequests, "usage-capped"}} {
		f.refuseWith(tc.status, tc.kind)
		if _, err := feed.Recent(t.Context(), req); err == nil || strings.Contains(err.Error(), "kulup") {
			t.Errorf("%s: err = %v", tc.kind, err)
		}
	}
	f.refuseWith(http.StatusTooManyRequests, "rate-limit-exceeded")
	f.reset()
	res, err := feed.Recent(t.Context(), req)
	if err != nil || res.Accounts["a_kulup"].Status != ingest.AccountRateLimited ||
		res.Accounts["b_kulup"].Status != ingest.AccountRateLimited {
		t.Fatalf("rate limited = %+v %v", res, err)
	}
	for _, c := range f.called() {
		if !strings.HasPrefix(c, "/2/users/1000/") {
			t.Errorf("call %s after the rate limit", c)
		}
	}
	f.refuseWith(0, "")
	res, err = feed.Recent(t.Context(), req)
	if err != nil || res.Accounts["a_kulup"].Status != ingest.AccountOK || res.Accounts["b_kulup"].Status != ingest.AccountPrivate {
		t.Fatalf("answers = %+v %v", res, err)
	}
	for _, cfg := range []ingest.XConfig{{PostPricePer1000Micros: 1, UserPricePer1000Micros: 1}, {BearerToken: testXToken}} {
		if _, err := ingest.NewXFeed(cfg); err == nil {
			t.Error("a feed without a token or prices was built")
		}
	}
}

// ---- twitterapi.io

const testTwitterAPIKey = "test-key-not-a-real-one"

// newFakeTwitterAPI is a local twitterapi.io (BE-224): the profile, always HTTP
// 200, and the search by account and time.
func newFakeTwitterAPI(t *testing.T) (*xAccounts, string) {
	t.Helper()
	f := &xAccounts{byName: map[string]xAccount{}}
	mux := http.NewServeMux()
	guard := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.calls = append(f.calls, r.URL.Path)
			if r.Header.Get("X-API-Key") != testTwitterAPIKey || f.refuse != 0 {
				writeJSON(w, max(f.refuse, http.StatusUnauthorized), map[string]any{"error": 1, "message": "no"})
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("GET /twitter/user/info", guard(func(w http.ResponseWriter, r *http.Request) {
		a, ok := f.byName[r.URL.Query().Get("userName")]
		if !ok {
			writeJSON(w, http.StatusOK, map[string]any{"status": "error", "msg": "user not found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "success", "data": map[string]any{"id": a.id,
			"protected": a.status == ingest.AccountPrivate, "description": "biyografi"}})
	}))
	mux.HandleFunc("GET /twitter/tweet/advanced_search", guard(func(w http.ResponseWriter, r *http.Request) {
		var h string
		var since int64
		for _, w := range strings.Fields(r.URL.Query().Get("query")) {
			if v, ok := strings.CutPrefix(w, "from:"); ok {
				h = v
			}
			if v, ok := strings.CutPrefix(w, "since_time:"); ok {
				since, _ = strconv.ParseInt(v, 10, 64)
			}
		}
		a := f.byName[h]
		tweets := []map[string]any{}
		for _, p := range a.since(time.Unix(since, 0)) {
			tweets = append(tweets, map[string]any{"id": p.ExternalID, "text": p.Caption,
				"createdAt": p.PostedAt.UTC().Format(time.RubyDate), "author": map[string]any{"id": a.id, "name": "Örnek Ad"}})
		}
		// The name's new owner, and a repost: never the account's own.
		tweets = append(tweets, map[string]any{"id": "999", "text": "başkası", "createdAt": t0.Format(time.RubyDate),
			"author": map[string]any{"id": "77"}}, map[string]any{"id": "998", "text": "paylaşım", "isRetweet": true,
			"createdAt": t0.Format(time.RubyDate), "author": map[string]any{"id": a.id}})
		writeJSON(w, http.StatusOK, map[string]any{"tweets": tweets, "has_next_page": false, "next_cursor": ""})
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return f, srv.URL
}

func newTwitterAPIFeed(t *testing.T, base string) *ingest.TwitterAPIIOFeed {
	t.Helper()
	feed, err := ingest.NewTwitterAPIIOFeed(ingest.TwitterAPIIOConfig{APIKey: testTwitterAPIKey,
		PostPricePer1000Micros: 150_000, UserPricePer1000Micros: 180_000, BaseURL: base, Backoff: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	return feed
}

func TestSocialFeed_Contract_TwitterAPIIO(t *testing.T) {
	t.Parallel()
	socialFeedContract(t, func(t *testing.T) feedUnderTest {
		f, base := newFakeTwitterAPI(t)
		return feedUnderTest{feed: newTwitterAPIFeed(t, base), seed: f.set, platform: ingest.PlatformX, ownerless: true}
	})
}

// TestTwitterAPIIOFeed_ReadsTheAccountItKnows (BE-224): an account whose ID is
// known (the official API's, the same) is not looked up; a post of whoever took
// its name, and a repost, are not the account's; what is answered is billed, at
// least a post a search; a refused key fails the call.
func TestTwitterAPIIOFeed_ReadsTheAccountItKnows(t *testing.T) {
	t.Parallel()
	f, base := newFakeTwitterAPI(t)
	feed := newTwitterAPIFeed(t, base)
	f.set("ornek_kulup", ingest.AccountOK, igPost("400", t0.Add(-time.Hour), "Atölye"))
	req := ingest.FeedRequest{Platform: ingest.PlatformX, Accounts: []ingest.SocialAccount{
		{Handle: "ornek_kulup", Since: t0.Add(-6 * time.Hour), AccountID: "1000"}}}
	res, err := feed.Recent(t.Context(), req)
	if err != nil || len(res.Posts) != 1 || res.Posts[0].ExternalID != "400" {
		t.Fatalf("posts = %+v %v", res.Posts, err)
	}
	if calls := f.called(); !slices.Equal(calls, []string{"/twitter/tweet/advanced_search"}) {
		t.Fatalf("calls = %v", calls)
	}
	if want := (ingest.FeedUsage{Provider: "twitterapiio", Calls: 1, CostUSDMicros: 450}); res.Usage[0] != want {
		t.Fatalf("usage = %+v, want %+v", res.Usage, want)
	}
	f.refuseWith(http.StatusPaymentRequired, "")
	if _, err := feed.Recent(t.Context(), req); err == nil {
		t.Fatal("spent credits were not an error")
	}
	if _, err := ingest.NewTwitterAPIIOFeed(ingest.TwitterAPIIOConfig{PostPricePer1000Micros: 1, UserPricePer1000Micros: 1}); err == nil {
		t.Fatal("a feed without a key was built")
	}
}
