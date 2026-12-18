package ingest_test

import (
	"encoding/json"
	"errors"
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

// Synthetic channel and video IDs (no real channel).
const (
	testChannelA = "UCornekKanalAAAAAAAAAAAA"
	testChannelB = "UCornekKanalBBBBBBBBBBBB"
	// testVideoKey is not a Google key's form (push protection).
	testVideoKey = "test-video-key-not-real"
)

// videoFailure is a provider failure the contract asks an adapter's fixture
// to make.
type videoFailure string

const (
	failNone  videoFailure = ""
	failQuota videoFailure = "quota"
	failRate  videoFailure = "rate"
	failKey   videoFailure = "key"
)

// videoFeedUnderTest is an adapter with its fixture.
type videoFeedUnderTest struct {
	feed ingest.VideoFeed
	seed func(channel, title string, videos ...ingest.FakeVideo)
	// handle gives a seeded channel a handle (BE-270).
	handle func(handle, channel string)
	fail   func(videoFailure)
}

func video(id string, at time.Time, title, description string) ingest.FakeVideo {
	return ingest.FakeVideo{Video: ingest.Video{ID: id, Title: title, Description: description, PublishedAt: at}}
}

// videoFeedContract is the VideoFeed contract every adapter passes
// (ports.go): a valid name; a known channel's title and only its own public
// videos, newest first, at most Max; every call costs at least a unit; an
// unknown channel ErrChannelNotFound; the quota, a rate limit and a refused
// key their errors.
func videoFeedContract(t *testing.T, mk func(t *testing.T) videoFeedUnderTest) {
	t.Run("answers", func(t *testing.T) {
		t.Parallel()
		ft := mk(t)
		if !providerNameRe.MatchString(ft.feed.Name()) {
			t.Fatalf("name %q", ft.feed.Name())
		}
		private := video("ornekVid002", t0.Add(-2*time.Hour), "Gizli", "")
		private.Private = true
		other := video("ornekVid003", t0.Add(-time.Hour), "Başkasının", "")
		other.Owner = testChannelB
		ft.seed(testChannelA, "Örnek Robotik Topluluğu",
			video("ornekVid001", t0.Add(-3*time.Hour), "Eski", "12.12.2026"), private, other,
			video("ornekVid004", t0.Add(-30*time.Minute), "Yeni", "açıklama"),
			video("ornekVid005", t0.Add(-4*time.Hour), "En eski", ""))
		up, err := ft.feed.Uploads(t.Context(), ingest.UploadsRequest{ChannelID: testChannelA, Max: 2})
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, v := range up.Videos {
			ids = append(ids, v.ID)
		}
		if up.Title != "Örnek Robotik Topluluğu" || strings.Join(ids, ",") != "ornekVid004,ornekVid001" || up.Units < 1 ||
			up.Videos[1].Description != "12.12.2026" || !up.Videos[1].PublishedAt.Equal(t0.Add(-3*time.Hour)) {
			t.Fatalf("uploads = %+v", up)
		}
		up, err = ft.feed.Uploads(t.Context(), ingest.UploadsRequest{ChannelID: testChannelB, Max: 5})
		if !errors.Is(err, ingest.ErrChannelNotFound) || up.Units < 1 {
			t.Fatalf("unknown channel = %+v %v", up, err)
		}
	})
	// BE-270: a handle names its channel, in any case; an unknown one is
	// ErrChannelNotFound (a call all the same), what is no handle is not
	// asked for.
	t.Run("handles", func(t *testing.T) {
		t.Parallel()
		ft := mk(t)
		ft.seed(testChannelA, "Örnek Robotik Topluluğu")
		ft.handle("@ornek.robotik", testChannelA)
		ch, err := ft.feed.ChannelByHandle(t.Context(), "@Ornek.Robotik")
		if err != nil || ch.ChannelID != testChannelA || ch.Units < 1 {
			t.Fatalf("handle = %+v %v", ch, err)
		}
		ch, err = ft.feed.ChannelByHandle(t.Context(), "@baskaornek")
		if !errors.Is(err, ingest.ErrChannelNotFound) || ch.ChannelID != "" || ch.Units < 1 {
			t.Fatalf("unknown handle = %+v %v", ch, err)
		}
		for _, bad := range []string{"ornek.robotik", "@ab", "@a/b", "@" + strings.Repeat("x", 31)} {
			ch, err = ft.feed.ChannelByHandle(t.Context(), bad)
			if !errors.Is(err, ingest.ErrChannelNotFound) || ch.Units != 0 {
				t.Errorf("%q = %+v %v", bad, ch, err)
			}
		}
	})
	t.Run("failures", func(t *testing.T) {
		t.Parallel()
		for f, want := range map[videoFailure]error{failQuota: ingest.ErrVideoQuota, failRate: ingest.ErrVideoRateLimited,
			failKey: ingest.ErrVideoAuth} {
			ft := mk(t)
			ft.seed(testChannelA, "Örnek", video("ornekVid001", t0, "Bir", ""))
			ft.handle("@ornekbir", testChannelA)
			ft.fail(f)
			up, err := ft.feed.Uploads(t.Context(), ingest.UploadsRequest{ChannelID: testChannelA, Max: 5})
			if !errors.Is(err, want) || up.Units < 1 || len(up.Videos) != 0 {
				t.Errorf("%s = %+v %v, want %v", f, up, err, want)
			}
			ch, err := ft.feed.ChannelByHandle(t.Context(), "@ornekbir")
			if !errors.Is(err, want) || ch.Units < 1 || ch.ChannelID != "" {
				t.Errorf("%s handle = %+v %v, want %v", f, ch, err, want)
			}
		}
	})
}

func TestVideoFeedContract_Fake(t *testing.T) {
	t.Parallel()
	videoFeedContract(t, func(*testing.T) videoFeedUnderTest {
		f := ingest.NewFakeVideoFeed()
		return videoFeedUnderTest{feed: f, seed: f.SetChannel, handle: f.SetHandle, fail: func(v videoFailure) {
			f.Fail(map[videoFailure]error{failQuota: ingest.ErrVideoQuota, failRate: ingest.ErrVideoRateLimited,
				failKey: ingest.ErrVideoAuth}[v])
		}}
	})
}

func TestVideoFeedContract_DataAPI(t *testing.T) {
	t.Parallel()
	videoFeedContract(t, func(t *testing.T) videoFeedUnderTest {
		srv := newYouTubeServer(t)
		f, err := ingest.NewYouTubeDataFeed(ingest.YouTubeDataConfig{APIKey: testVideoKey, BaseURL: srv.URL()})
		if err != nil {
			t.Fatal(err)
		}
		return videoFeedUnderTest{feed: f, seed: srv.setChannel, handle: srv.setHandle, fail: srv.setFailure}
	})
}

// youtubeServer imitates the two YouTube Data API v3 resources the adapter
// reads (synthetic data; the answers' shape of the API's reference).
type youtubeServer struct {
	srv *httptest.Server

	mu       sync.Mutex
	channels map[string]youtubeChannel
	handles  map[string]string // lower case, with its @
	failure  videoFailure
	paths    []string // the resources asked for
	badAuth  []string // what a request carried that it should not
	// body replaces every answer (hostile input tests).
	body []byte
}

type youtubeChannel struct {
	title  string
	videos []ingest.FakeVideo
}

func newYouTubeServer(t *testing.T) *youtubeServer {
	t.Helper()
	s := &youtubeServer{channels: map[string]youtubeChannel{}, handles: map[string]string{}}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *youtubeServer) URL() string { return s.srv.URL }

func (s *youtubeServer) setChannel(id, title string, videos ...ingest.FakeVideo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.channels[id] = youtubeChannel{title: title, videos: videos}
}

func (s *youtubeServer) setHandle(handle, channel string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handles[strings.ToLower(handle)] = channel
}

func (s *youtubeServer) setFailure(f videoFailure) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failure = f
}

func (s *youtubeServer) setBody(b []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.body = b
}

func (s *youtubeServer) misplacedKey() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.badAuth...)
}

func (s *youtubeServer) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.paths...)
}

func googleErr(w http.ResponseWriter, status int, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"error":{"code":` + strconv.Itoa(status) + `,"message":"synthetic","errors":[{"message":"synthetic",` +
		`"domain":"youtube","reason":"` + reason + `"}]}}`))
}

func (s *youtubeServer) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	resource := strings.TrimPrefix(r.URL.Path, "/")
	s.paths = append(s.paths, resource)
	if r.Header.Get("X-Goog-Api-Key") != testVideoKey || r.Header.Get("Authorization") != "" {
		s.badAuth = append(s.badAuth, "header")
	}
	if strings.Contains(r.URL.RawQuery, testVideoKey) || r.URL.Query().Has("key") {
		s.badAuth = append(s.badAuth, "url")
	}
	switch s.failure {
	case failQuota:
		googleErr(w, http.StatusForbidden, "quotaExceeded")
		return
	case failRate:
		googleErr(w, http.StatusForbidden, "rateLimitExceeded")
		return
	case failKey:
		googleErr(w, http.StatusBadRequest, "badRequest")
		return
	case failNone:
	}
	if s.body != nil {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(s.body)
		return
	}
	q := r.URL.Query()
	switch resource {
	case "channels":
		if q.Has("forHandle") { // BE-270: an unknown handle is no item (not an error)
			items := []any{}
			if id, ok := s.handles[strings.ToLower(q.Get("forHandle"))]; ok && q.Get("part") == "id" {
				items = append(items, map[string]any{"kind": "youtube#channel", "id": id})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "youtube#channelListResponse", "items": items})
			return
		}
		if q.Get("part") != "snippet,contentDetails" {
			googleErr(w, http.StatusBadRequest, "badRequest")
			return
		}
		items := []any{}
		if ch, ok := s.channels[q.Get("id")]; ok {
			items = append(items, map[string]any{"kind": "youtube#channel", "id": q.Get("id"),
				"snippet":        map[string]any{"title": ch.title},
				"contentDetails": map[string]any{"relatedPlaylists": map[string]any{"uploads": "UU" + q.Get("id")[2:]}}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"kind": "youtube#channelListResponse", "items": items})
	case "playlistItems":
		id := "UC" + strings.TrimPrefix(q.Get("playlistId"), "UU")
		ch, ok := s.channels[id]
		if !ok || q.Get("part") != "snippet,contentDetails,status" {
			googleErr(w, http.StatusNotFound, "playlistNotFound")
			return
		}
		n, _ := strconv.Atoi(q.Get("maxResults"))
		items := []any{}
		videos := slices.Clone(ch.videos) // the playlist's order: the latest first
		slices.SortStableFunc(videos, func(a, b ingest.FakeVideo) int { return b.PublishedAt.Compare(a.PublishedAt) })
		for _, v := range videos {
			if len(items) == n {
				break
			}
			owner, privacy := id, "public"
			if v.Owner != "" {
				owner = v.Owner
			}
			if v.Private {
				privacy = "private"
			}
			items = append(items, map[string]any{"kind": "youtube#playlistItem",
				"snippet": map[string]any{"publishedAt": v.PublishedAt.Format(time.RFC3339), "channelId": id,
					"title": v.Title, "description": v.Description, "videoOwnerChannelId": owner,
					"resourceId": map[string]any{"kind": "youtube#video", "videoId": v.ID}},
				"contentDetails": map[string]any{"videoId": v.ID, "videoPublishedAt": v.PublishedAt.Format(time.RFC3339)},
				"status":         map[string]any{"privacyStatus": privacy}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"kind": "youtube#playlistItemListResponse", "items": items})
	default:
		googleErr(w, http.StatusNotFound, "notFound")
	}
}
