package ingest_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"koro/internal/ingest"
)

// TestYouTubeDataFeed_KeyAndUnits (BE-262): the key travels in its header,
// never in a URL; the first read of a channel costs channels.list and
// playlistItems.list (2 units), a later one only the playlist (1); a gone
// uploads playlist makes the channel asked for again; no key, no adapter.
func TestYouTubeDataFeed_KeyAndUnits(t *testing.T) {
	t.Parallel()
	if _, err := ingest.NewYouTubeDataFeed(ingest.YouTubeDataConfig{APIKey: " "}); err == nil {
		t.Fatal("an adapter without a key")
	}
	srv := newYouTubeServer(t)
	f, err := ingest.NewYouTubeDataFeed(ingest.YouTubeDataConfig{APIKey: testVideoKey, BaseURL: srv.URL() + "/"})
	if err != nil {
		t.Fatal(err)
	}
	srv.setChannel(testChannelA, "Örnek", video("ornekVid001", t0, "Bir", ""))
	var units []int
	for range 2 {
		up, err := f.Uploads(t.Context(), ingest.UploadsRequest{ChannelID: testChannelA, Max: 50})
		if err != nil || len(up.Videos) != 1 {
			t.Fatalf("uploads = %+v %v", up, err)
		}
		units = append(units, up.Units)
	}
	srv.mu.Lock()
	delete(srv.channels, testChannelA)
	srv.mu.Unlock()
	up, err := f.Uploads(t.Context(), ingest.UploadsRequest{ChannelID: testChannelA, Max: 50})
	units = append(units, up.Units)
	if !errors.Is(err, ingest.ErrChannelNotFound) {
		t.Fatalf("gone channel: %v", err)
	}
	srv.setChannel(testChannelA, "Örnek", video("ornekVid001", t0, "Bir", ""))
	up, _ = f.Uploads(t.Context(), ingest.UploadsRequest{ChannelID: testChannelA, Max: 50})
	units = append(units, up.Units)
	if !slices.Equal(units, []int{2, 1, 1, 2}) || len(srv.misplacedKey()) != 0 ||
		!slices.Equal(srv.requests(), []string{"channels", "playlistItems", "playlistItems", "playlistItems", "channels", "playlistItems"}) {
		t.Fatalf("units %v, requests %v, key misplaced %v", units, srv.requests(), srv.misplacedKey())
	}
	if _, err := f.Uploads(t.Context(), ingest.UploadsRequest{ChannelID: "@ornek"}); !errors.Is(err, ingest.ErrChannelNotFound) ||
		len(srv.requests()) != 6 {
		t.Fatalf("a malformed channel ID was asked for: %v", err)
	}
}

// TestYouTubeDataFeed_HostileAnswer (BE-262): an answer over the size bound,
// one that is not JSON and one whose items break the bounds fail or are
// dropped, never read whole; the call is still counted.
func TestYouTubeDataFeed_HostileAnswer(t *testing.T) {
	t.Parallel()
	srv := newYouTubeServer(t)
	f, err := ingest.NewYouTubeDataFeed(ingest.YouTubeDataConfig{APIKey: testVideoKey, BaseURL: srv.URL()})
	if err != nil {
		t.Fatal(err)
	}
	srv.setChannel(testChannelA, "Örnek", video("ornekVid001", t0, "Bir", ""))
	if _, err := f.Uploads(t.Context(), ingest.UploadsRequest{ChannelID: testChannelA, Max: 50}); err != nil {
		t.Fatal(err)
	}
	item := func(id, owner, title, description, published string) string {
		return `{"snippet":{"title":"` + title + `","description":"` + description + `","videoOwnerChannelId":"` + owner +
			`","resourceId":{"kind":"youtube#video","videoId":"` + id + `"}},"contentDetails":{"videoPublishedAt":"` +
			published + `"},"status":{"privacyStatus":"public"}}`
	}
	at := t0.Format(time.RFC3339)
	for _, tc := range []struct {
		name   string
		body   string
		videos int
		fails  bool
	}{
		{"too large", `{"items":[{"snippet":{"description":"` + strings.Repeat("a", 3<<20) + `"}}]}`, 0, true},
		{"not JSON", `<html>`, 0, true},
		{"bounds", `{"items":[` + strings.Join([]string{
			item("ornekVid001", testChannelA, "Kalır", "", at),
			item("ornekVid002", testChannelA, strings.Repeat("u", 1001), "", at),
			item("ornekVid003", testChannelA, "Uzun", strings.Repeat("a", 17<<10), at),
			item("../../x", testChannelA, "Kimlik", "", at),
			item("ornekVid005", testChannelB, "Başkası", "", at),
			item("ornekVid006", testChannelA, "Tarihsiz", "", "dün"),
		}, ",") + `]}`, 1, false},
	} {
		srv.setBody([]byte(tc.body))
		up, err := f.Uploads(t.Context(), ingest.UploadsRequest{ChannelID: testChannelA, Max: 50})
		if (err != nil) != tc.fails || len(up.Videos) != tc.videos || up.Units != 1 {
			t.Errorf("%s = %d videos, %d units, %v", tc.name, len(up.Videos), up.Units, err)
		}
	}
}
