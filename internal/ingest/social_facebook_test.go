package ingest_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"koro/internal/ingest"
)

// fakeActor is a local Apify API that runs one actor (BE-224): every run
// succeeds at once with the items answer gives for its input.
type fakeActor struct {
	mu     sync.Mutex
	answer func(in map[string]any) []map[string]any
	inputs []map[string]any
	fields []string
	actors []string
	items  []map[string]any
}

func newFakeActor(t *testing.T, answer func(in map[string]any) []map[string]any) (*fakeActor, ingest.ApifyConfig) {
	t.Helper()
	f := &fakeActor{answer: answer}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v2/acts/{actor}/runs", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var in map[string]any
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || r.Header.Get("Authorization") != "Bearer "+testApifyToken {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.inputs, f.actors, f.items = append(f.inputs, in), append(f.actors, r.PathValue("actor")), f.answer(in)
		writeJSON(w, http.StatusCreated, map[string]any{"data": map[string]any{"id": "run1", "status": "SUCCEEDED",
			"defaultDatasetId": "ds1"}})
	})
	mux.HandleFunc("GET /v2/datasets/ds1/items", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.fields = append(f.fields, r.URL.Query().Get("fields"))
		if f.items == nil {
			f.items = []map[string]any{}
		}
		writeJSON(w, http.StatusOK, f.items)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return f, ingest.ApifyConfig{Token: testApifyToken, PricePer1000Micros: 7_000_000, BaseURL: srv.URL,
		Backoff: time.Millisecond, PollGap: time.Millisecond}
}

func (f *fakeActor) setAnswer(answer func(in map[string]any) []map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answer = answer
}

func pageHandle(raw string) string {
	h, _, _ := strings.Cut(strings.TrimPrefix(raw, "https://www.facebook.com/"), "/")
	return h
}

func TestSocialFeed_Contract_FacebookPosts(t *testing.T) {
	t.Parallel()
	socialFeedContract(t, func(t *testing.T) feedUnderTest {
		pages := map[string]fakeApifyAccount{}
		_, cfg := newFakeActor(t, func(in map[string]any) []map[string]any {
			var out []map[string]any
			since, _ := time.Parse(time.RFC3339, fmt.Sprint(in["onlyPostsNewerThan"]))
			for _, u := range in["startUrls"].([]any) {
				raw := u.(map[string]any)["url"].(string)
				pg, ok := pages[pageHandle(raw)]
				if !ok || pg.status != ingest.AccountOK {
					code := "not_found"
					if ok {
						code = "private"
					}
					out = append(out, map[string]any{"inputUrl": raw, "error": code})
					continue
				}
				for _, p := range pg.posts {
					if p.PostedAt.After(since) {
						out = append(out, map[string]any{"inputUrl": raw, "postId": p.ExternalID, "text": p.Caption,
							"time": p.PostedAt.Format(time.RFC3339Nano), "url": raw + "/posts/pfbid0" + p.ExternalID})
					}
				}
			}
			return out
		})
		feed, err := ingest.NewFacebookPostsFeed(cfg)
		if err != nil {
			t.Fatal(err)
		}
		// Facebook names have no '_': the contract's are asked for as they are.
		return feedUnderTest{feed: feed, platform: ingest.PlatformFacebook, ownerless: true,
			handle: func(h string) string { return strings.ReplaceAll(h, "_", ".") },
			seed: func(h string, st ingest.AccountStatus, posts ...ingest.SocialPost) {
				pages[h] = fakeApifyAccount{status: st, posts: posts}
			}}
	})
}

// TestFacebookPostsFeed_ReadsOnlyThePost (BE-224): the pages go by their
// address with the post limit and the run's Since; only a post's own facts are
// fetched, no comment, reaction or author; its link ends in its key, its image
// is kept; every result is billed. Results that name no page asked for are an
// error: the actor changed, its pages are not empty.
func TestFacebookPostsFeed_ReadsOnlyThePost(t *testing.T) {
	t.Parallel()
	post := map[string]any{"inputUrl": "https://www.facebook.com/ornek.kulup", "facebookUrl": "https://www.facebook.com/ornek.kulup",
		"postId": "1234567890", "text": "Söyleşi 14 Kasım", "time": t0.Add(-time.Hour).Format("2006-01-02T15:04:05.000Z"),
		"url":         "https://www.facebook.com/ornek.kulup/posts/pfbid0abc",
		"topLevelUrl": "https://www.facebook.com/100000000000001/posts/1234567890",
		"media": []map[string]any{{"photo_image": map[string]any{"uri": "https://scontent-ist1-1.xx.fbcdn.net/a.jpg"},
			"ocrText": "AFIS_METNI"}},
		"user": map[string]any{"name": "Örnek Kişi Adı"}, "likes": 4, "collaborators": []string{"ortak_kisi"}}
	f, cfg := newFakeActor(t, func(map[string]any) []map[string]any { return []map[string]any{post} })
	feed, err := ingest.NewFacebookPostsFeed(cfg)
	if err != nil {
		t.Fatal(err)
	}
	since := t0.Add(-6 * time.Hour)
	req := ingest.FeedRequest{Platform: ingest.PlatformFacebook, MaxPosts: 12,
		Accounts: []ingest.SocialAccount{{Handle: "ornek.kulup", Since: since}}}
	res, err := feed.Recent(t.Context(), req)
	if err != nil || len(res.Posts) != 1 {
		t.Fatalf("recent = %+v %v", res, err)
	}
	p := res.Posts[0]
	if p.ExternalID != "1234567890" || p.Permalink != "https://www.facebook.com/100000000000001/posts/1234567890" ||
		len(p.ImageURLs) != 1 || p.Caption != "Söyleşi 14 Kasım" || p.Owner != "" {
		t.Errorf("post = %+v", p)
	}
	for _, leak := range []string{"AFIS_METNI", "Örnek Kişi", "ortak_kisi"} {
		if strings.Contains(fmt.Sprintf("%+v", res), leak) {
			t.Errorf("the result carries %q", leak)
		}
	}
	if want := (ingest.FeedUsage{Provider: "apify", Calls: 1, CostUSDMicros: 7000}); res.Usage[0] != want {
		t.Errorf("usage = %+v, want %+v", res.Usage, want)
	}
	in := f.inputs[0]
	if f.actors[0] != "apify~facebook-posts-scraper" || fmt.Sprint(in["startUrls"]) != "[map[url:https://www.facebook.com/ornek.kulup]]" ||
		in["resultsLimit"] != float64(12) || in["onlyPostsNewerThan"] != since.Format(time.RFC3339) || len(in) != 3 {
		t.Errorf("run %s input %v", f.actors[0], in)
	}
	for _, personal := range []string{"user", "likes", "comments", "collaborators", "reaction"} {
		if slices.Contains(strings.Split(f.fields[0], ","), personal) {
			t.Errorf("fields %q ask for %s", f.fields[0], personal)
		}
	}
	f.setAnswer(func(map[string]any) []map[string]any { return []map[string]any{{"postId": "1", "text": "kimin"}} })
	if res, err := feed.Recent(t.Context(), req); err == nil || res.Usage[0].CostUSDMicros != 7000 {
		t.Fatalf("unnamed results = %+v %v, want an error and the bill", res, err)
	}
}

// ---- the events of a page

func hosted(id string, at time.Time, title string) ingest.HostedEvent {
	return ingest.HostedEvent{ExternalID: id, URL: "https://www.facebook.com/events/" + id + "/", Title: title, StartsAt: at,
		Place: "B-201"}
}

type eventFeedUnderTest struct {
	feed ingest.EventFeed
	seed func(handle string, st ingest.AccountStatus, events ...ingest.HostedEvent)
}

// eventFeedContract is the EventFeed contract every adapter passes (ports.go):
// a valid name; every page asked for answered, an unknown one not_found; a
// page's events with their page, key, address, title, start and place, the
// cancelled ones said so, at most MaxEvents; a usage entry per call.
func eventFeedContract(t *testing.T, mk func(t *testing.T) eventFeedUnderTest) {
	t.Run("answers", func(t *testing.T) {
		t.Parallel()
		ft := mk(t)
		if !providerNameRe.MatchString(ft.feed.Name()) {
			t.Fatalf("name %q", ft.feed.Name())
		}
		off := hosted("1000002", t0.Add(72*time.Hour), "İptal edilen söyleşi")
		off.Canceled = true
		ft.seed("ornek.kulup", ingest.AccountOK, hosted("1000001", t0.Add(48*time.Hour), "Robotik Atölyesi"), off,
			hosted("1000003", t0.Add(96*time.Hour), "Üçüncü"))
		ft.seed("sessiz.kulup", ingest.AccountOK)
		res, err := ft.feed.Upcoming(t.Context(), ingest.EventsRequest{Platform: ingest.PlatformFacebook, MaxEvents: 2,
			Handles: []string{"ornek.kulup", "sessiz.kulup", "olmayan.kulup"}})
		if err != nil {
			t.Fatal(err)
		}
		for h, want := range map[string]ingest.AccountStatus{"ornek.kulup": ingest.AccountOK, "sessiz.kulup": ingest.AccountOK,
			"olmayan.kulup": ingest.AccountNotFound} {
			if r := res.Accounts[h]; r.Status != want || !providerNameRe.MatchString(r.Provider) {
				t.Errorf("%s = %+v, want %s", h, r, want)
			}
		}
		if len(res.Events) != 2 {
			t.Fatalf("events = %+v", res.Events)
		}
		for i, want := range []ingest.HostedEvent{hosted("1000001", t0.Add(48*time.Hour), "Robotik Atölyesi"), off} {
			want.Handle = "ornek.kulup"
			got := res.Events[i]
			if !got.StartsAt.Equal(want.StartsAt) {
				t.Errorf("start = %v, want %v", got.StartsAt, want.StartsAt)
			}
			if got.StartsAt = want.StartsAt; got != want {
				t.Errorf("event = %+v, want %+v", got, want)
			}
		}
		if len(res.Usage) != 1 || !providerNameRe.MatchString(res.Usage[0].Provider) {
			t.Fatalf("usage = %+v", res.Usage)
		}
	})
}

func TestEventFeed_Contract_Fake(t *testing.T) {
	t.Parallel()
	eventFeedContract(t, func(*testing.T) eventFeedUnderTest {
		f := ingest.NewFakeEventFeed()
		return eventFeedUnderTest{feed: f, seed: f.SetPage}
	})
}

func facebookEventItem(page string, e ingest.HostedEvent) map[string]any {
	return map[string]any{"inputUrl": "https://www.facebook.com/" + page + "/upcoming_hosted_events", "id": e.ExternalID,
		"url": e.URL, "name": e.Title, "utcStartDate": e.StartsAt.UTC().Format("2006-01-02T15:04:05.000Z"), "isCanceled": e.Canceled,
		"isPast": false, "isOnline": e.Online, "eventType": "PUBLIC", "location": map[string]any{"name": e.Place},
		"organizedBy": "Event by Örnek Kişi Adı", "organizators": []map[string]any{{"name": "Örnek Kişi Adı"}}, "usersGoing": 12}
}

func TestEventFeed_Contract_Facebook(t *testing.T) {
	t.Parallel()
	eventFeedContract(t, func(t *testing.T) eventFeedUnderTest {
		pages := map[string][]ingest.HostedEvent{}
		_, cfg := newFakeActor(t, func(in map[string]any) []map[string]any {
			var out []map[string]any
			for _, u := range in["startUrls"].([]any) {
				h := pageHandle(u.(string))
				events, ok := pages[h]
				if !ok {
					out = append(out, map[string]any{"inputUrl": u, "error": "not_found"})
				}
				for _, e := range events {
					out = append(out, facebookEventItem(h, e))
				}
			}
			return out
		})
		feed, err := ingest.NewFacebookEventsFeed(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return eventFeedUnderTest{feed: feed, seed: func(h string, _ ingest.AccountStatus, events ...ingest.HostedEvent) {
			pages[h] = events
		}}
	})
}

// TestFacebookEventsFeed_ReadsOnlyPublicFacts (BE-224): the pages' hosted events
// tabs are one run; no organizer, guest count or description is asked for; a
// past, a private or an event without a start is left out; one with several
// dates is doubtful; every result is billed.
func TestFacebookEventsFeed_ReadsOnlyPublicFacts(t *testing.T) {
	t.Parallel()
	item := func(id string, mut func(map[string]any)) map[string]any {
		it := facebookEventItem("ornek.kulup", hosted(id, t0.Add(48*time.Hour), "Atölye "+id))
		mut(it)
		return it
	}
	f, cfg := newFakeActor(t, func(map[string]any) []map[string]any {
		return []map[string]any{
			item("2000001", func(m map[string]any) { m["hasChildEvents"] = true }),
			item("2000002", func(m map[string]any) { m["isPast"] = true }),
			item("2000003", func(m map[string]any) { m["eventType"] = "PRIVATE" }),
			item("2000004", func(m map[string]any) { delete(m, "utcStartDate") }),
			item("2000005", func(m map[string]any) { m["id"] = "../x" }),
		}
	})
	feed, err := ingest.NewFacebookEventsFeed(cfg)
	if err != nil {
		t.Fatal(err)
	}
	res, err := feed.Upcoming(t.Context(), ingest.EventsRequest{Platform: ingest.PlatformFacebook, MaxEvents: 20,
		Handles: []string{"ornek.kulup", "diger.kulup"}})
	if err != nil || len(res.Events) != 1 || !res.Events[0].Doubtful || res.Usage[0].CostUSDMicros != 35_000 {
		t.Fatalf("events = %+v %v", res, err)
	}
	if want := "[https://www.facebook.com/ornek.kulup/upcoming_hosted_events https://www.facebook.com/diger.kulup/upcoming_hosted_events]"; fmt.Sprint(f.inputs[0]["startUrls"]) != want || f.inputs[0]["maxEvents"] != float64(20) || len(f.inputs) != 1 {
		t.Errorf("inputs = %v", f.inputs)
	}
	for _, personal := range []string{"organizedBy", "organizators", "usersGoing", "usersInterested", "description"} {
		if strings.Contains(f.fields[0], personal) {
			t.Errorf("fields %q ask for %s", f.fields[0], personal)
		}
	}
	if strings.Contains(fmt.Sprintf("%+v", res), "Örnek Kişi") {
		t.Error("the result names an organizer")
	}
}
