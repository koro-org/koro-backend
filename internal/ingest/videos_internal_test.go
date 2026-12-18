package ingest

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestYouTube_APIUploadsReadAlike (BE-262): the videos the Data API answers
// with are read by the feed's rule: the same videos give the same events and
// evidence, whichever way they came.
func TestYouTube_APIUploadsReadAlike(t *testing.T) {
	t.Parallel()
	url := "https://www.youtube.com/feeds/videos.xml?channel_id=" + testChannel
	feed := fixture(t, "youtube_channel.xml", url, "text/xml")
	var f youtubeFeed
	if err := xml.NewDecoder(bytes.NewReader(feed.Body)).Decode(&f); err != nil {
		t.Fatal(err)
	}
	up := ChannelUploads{Title: "Örnek Robotik Topluluğu"}
	for _, e := range f.Entries {
		at, err := time.Parse(time.RFC3339, e.Published)
		if err != nil {
			t.Fatal(err)
		}
		up.Videos = append(up.Videos, Video{ID: e.ID, Title: e.Title, Description: e.Description, PublishedAt: at})
	}
	body, err := json.Marshal(up)
	if err != nil {
		t.Fatal(err)
	}
	fromFeed := readFeed(t, "youtube_channel.xml", url, "text/xml")
	fromAPI, err := rssAdapter{}.Parse(t.Context(), Source{}, Page{URL: url, Status: 200, ContentType: videosMediaType,
		Body: body, At: feedNow})
	if err != nil {
		t.Fatal(err)
	}
	if len(fromAPI.Events) != 1 || !reflect.DeepEqual(fromAPI.Events, fromFeed.Events) ||
		!reflect.DeepEqual(fromAPI.Docs, fromFeed.Docs) || !fromAPI.Quiet {
		t.Fatalf("api %+v\nfeed %+v", fromAPI, fromFeed)
	}
	if _, err := (rssAdapter{}).Parse(t.Context(), Source{}, Page{URL: url, ContentType: videosMediaType,
		Body: []byte(`{"videos":"x"}`)}); err == nil {
		t.Fatal("a broken uploads page was read")
	}
	// The club checks read the channel's title at the head of the page.
	if !strings.HasPrefix(string(body), `{"title":"Örnek Robotik Topluluğu"`) {
		t.Fatalf("body = %.60s", body)
	}
}

// TestVideoQuota_Day (BE-262): the quota day is Pacific time's, reset at its
// midnight (summer and winter); a read needs two units left; a quota Google
// refused stays spent until the day ends.
func TestVideoQuota_Day(t *testing.T) {
	t.Parallel()
	for now, want := range map[time.Time][2]string{
		time.Date(2026, 11, 11, 9, 0, 0, 0, time.UTC): {"2026-11-11", "2026-11-12T08:00:00Z"}, // PST
		time.Date(2026, 11, 11, 7, 0, 0, 0, time.UTC): {"2026-11-10", "2026-11-11T08:00:00Z"},
		time.Date(2026, 7, 1, 6, 0, 0, 0, time.UTC):   {"2026-06-30", "2026-07-01T07:00:00Z"}, // PDT
	} {
		day, reset := quotaDay(now)
		if day != want[0] || reset.Format(time.RFC3339) != want[1] {
			t.Errorf("quotaDay(%s) = %s %s, want %v", now, day, reset.Format(time.RFC3339), want)
		}
	}
	var q videoQuota
	now := time.Date(2026, 11, 11, 9, 0, 0, 0, time.UTC)
	if !q.take(now, 3, uploadsMaxUnits) {
		t.Fatal("a fresh day refused")
	}
	q.spend(now, 2, false)
	if q.take(now, 3, uploadsMaxUnits) || q.take(now, 4, 3) || !q.take(now, 4, uploadsMaxUnits) {
		t.Fatal("the budget was not counted")
	}
	q.spend(now, 1, true)
	if q.take(now.Add(time.Hour), 1000, uploadsMaxUnits) {
		t.Fatal("a spent quota was taken")
	}
	if !q.take(now.Add(24*time.Hour), 3, uploadsMaxUnits) {
		t.Fatal("the next day stayed spent")
	}
}
