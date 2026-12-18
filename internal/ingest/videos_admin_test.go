package ingest_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/ingest"
	"koro/internal/platform/problem"
	"koro/internal/platform/problem/problemtest"
)

// channelPage and channelHandle are youtubeFeed's channel's page and handle
// (synthetic).
const (
	channelPage   = "https://www.youtube.com/channel/" + feedChannel + "/videos"
	channelHandle = "https://www.youtube.com/@ornek.robotik/featured"
)

// wantURLMessage checks a 422 ingest.url_not_allowed at body.url whose
// message holds want.
func wantURLMessage(t *testing.T, err error, want string) {
	t.Helper()
	problemtest.WantProblem(t, err, 422, "ingest.url_not_allowed")
	var p *problem.Error
	if !errors.As(err, &p) || len(p.Fields()) != 1 || p.Fields()[0].Location != "body.url" ||
		!strings.Contains(p.Fields()[0].Message, want) {
		t.Fatalf("fields of %v, want %q", err, want)
	}
}

// TestAdmin_YouTubeChannelPageAndHandle (BE-270): a channel's page is stored
// as its feed with or without a key; a handle is found through the
// VideoFeed (one unit of the day's budget) and stored as its channel's feed,
// and without a key it is a 422 that says to give the page. An unknown
// handle is a 422, a spent quota a 503 with Retry-After.
func TestAdmin_YouTubeChannelPageAndHandle(t *testing.T) {
	t.Parallel()
	ctx, a := t.Context(), admin(t)

	// No key: the page is the feed, the handle is refused (nothing fetched).
	e, uni, club := feedEnv(t)
	src := e.source(t, rssSource(uni, &club, channelPage))
	if src.URL != youtubeFeed || src.Host != "www.youtube.com" {
		t.Fatalf("page stored as %q (%s)", src.URL, src.Host)
	}
	_, err := e.svc.AdminCreateSource(ctx, a, rssSource(uni, &club, channelHandle))
	wantURLMessage(t, err, "has no key")
	_, err = e.svc.AdminCreateSource(ctx, a, rssSource(uni, &club, "https://www.youtube.com/@x"))
	wantURLMessage(t, err, "not a YouTube handle")
	if len(e.fetch.Fetched()) != 0 {
		t.Fatalf("fetched %v", e.fetch.Fetched())
	}

	// A key: the handle is its channel's feed; the page of the same channel
	// is the same source.
	e, _, videos := youtubeEnv(t, 3)
	videos.SetHandle("@ornek.robotik", feedChannel)
	uni2 := e.university(t, "ORNEK270", "Başka Örnek Üniversitesi", "ornek270.example.org")
	_, err = e.svc.AdminCreateSource(ctx, a, rssSource(uni2.ID, nil, channelHandle))
	problemtest.WantErr(t, err, ingest.ErrSourceExists)
	if asked := videos.HandlesAsked(); len(asked) != 1 || asked[0] != "@ornek.robotik" {
		t.Fatalf("handles asked = %v", asked)
	}
	_, err = e.svc.AdminCreateSource(ctx, a, rssSource(uni2.ID, nil, "https://youtube.com/channel/"+feedChannel))
	problemtest.WantErr(t, err, ingest.ErrSourceExists)
	_, err = e.svc.AdminCreateSource(ctx, a, rssSource(uni2.ID, nil, "https://www.youtube.com/@baskaornek"))
	wantURLMessage(t, err, "no public YouTube channel")
	// Two units spent of three: a handle (one) fits, a read (two) would not.
	videos.SetHandle("@ornek.ikinci", "UCornekKanalIkinciAAAAAA")
	v, err := e.svc.AdminCreateSource(ctx, a, rssSource(uni2.ID, nil, "https://m.youtube.com/@Ornek.Ikinci"))
	if err != nil || v.Source.URL != "https://www.youtube.com/feeds/videos.xml?channel_id=UCornekKanalIkinciAAAAAA" {
		t.Fatalf("second handle = %+v %v", v.Source, err)
	}
	_, err = e.svc.AdminCreateSource(ctx, a, rssSource(uni2.ID, nil, "https://www.youtube.com/@ornek.ucuncu"))
	problemtest.WantProblem(t, err, 503, "unavailable")
	var p *problem.Error
	if !errors.As(err, &p) || p.RetryAfter() <= 0 || p.RetryAfter() > 25*time.Hour {
		t.Fatalf("retry after of %v", err)
	}
	if len(videos.HandlesAsked()) != 3 {
		t.Fatalf("handles asked = %v", videos.HandlesAsked())
	}
	if c := youtubeCounters(e); c["youtube_calls.ok"] != 2 || c["youtube_calls.not_found"] != 1 ||
		c["youtube_calls.budget"] != 1 || c["youtube_units.spent"] != 3 {
		t.Fatalf("counters = %v", c)
	}
	// Refused key: the API does not answer (503), no source.
	videos.Fail(ingest.ErrVideoAuth)
	e.clk.Advance(24 * time.Hour)
	_, err = e.svc.AdminCreateSource(ctx, a, rssSource(uni2.ID, nil, "https://www.youtube.com/@ornek.dorduncu"))
	problemtest.WantProblem(t, err, 503, "unavailable")
}

// TestPipeline_YouTubeChannelsResumeWithKey (BE-270): once a key is
// configured, the channel sources that paused on robots.txt for want of it
// start again by themselves at the first tick and are read through the API;
// an admin's pause (also one set on a channel paused on robots.txt), a pause
// for failures and a channel that opted out stay; a claimed club's pauses as
// claimed.
func TestPipeline_YouTubeChannelsResumeWithKey(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, src, videos := youtubeEnv(t, 10000)
	other := "UCornekKanalDigerAAAAAAA"
	videos.SetChannel(other, "Örnek Robotik Topluluğu")
	add := func(id string) ingest.Source {
		t.Helper()
		return e.source(t, rssSource(src.UniversityID, src.ClubOrgID, "https://www.youtube.com/channel/"+id))
	}
	pause := func(s ingest.Source, reason ingest.PausedReason) ingest.Source {
		t.Helper()
		s, err := e.store.GetSource(ctx, s.ID)
		if err != nil {
			t.Fatal(err)
		}
		s.Enabled, s.PausedReason, s.NextRunAt = false, &reason, nil
		if err := e.store.UpdateSource(ctx, s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	robots := pause(src, ingest.PausedRobots)
	byAdmin := pause(add(other), ingest.PausedAdmin)
	failing := pause(add("UCornekKanalUcuncuAAAAAA"), ingest.PausedFailures)
	gone := add("UCornekKanalDorduncuAAAA")
	if _, err := e.svc.AdminOptOutSocialAccount(ctx, admin(t), ingest.OptOutInput{Platform: ingest.PlatformYouTube,
		Handle: "UCornekKanalDorduncuAAAA"}); err != nil {
		t.Fatal(err)
	}
	gone = pause(gone, ingest.PausedRobots) // as if it paused on robots.txt before
	// Its club claimed its profile while it was paused: the club speaks for itself.
	theirs, _, err := e.dir.ImportClub(ctx, directory.ImportedClub{UniversityID: src.UniversityID,
		Name: "Örnek Satranç Topluluğu", Category: directory.CategoryArts, Job: "test"})
	if err != nil {
		t.Fatal(err)
	}
	claimClub(t, e, theirs)
	claimed := pause(e.source(t, rssSource(src.UniversityID, &theirs, "https://www.youtube.com/channel/UCornekKanalBesinciAAAAA")),
		ingest.PausedRobots)
	// An admin turned it off while it was paused on robots.txt.
	off := false
	turnedOff := pause(add("UCornekKanalAltinciAAAAA"), ingest.PausedRobots)
	if _, err := e.svc.AdminUpdateSource(ctx, admin(t), turnedOff.ID, ingest.SourcePatch{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	s, _ := e.store.GetSource(ctx, robots.ID)
	if !s.Enabled || s.PausedReason != nil {
		t.Fatalf("robots-paused channel = %+v", s)
	}
	if r := e.runs(t, robots.ID); len(r) != 1 || r[0].Outcome != ingest.OutcomeOK || r[0].Created != 1 {
		t.Fatalf("runs = %+v", r)
	}
	for _, id := range []struct {
		src  ingest.Source
		want ingest.PausedReason
	}{{byAdmin, ingest.PausedAdmin}, {failing, ingest.PausedFailures}, {gone, ingest.PausedRobots},
		{claimed, ingest.PausedClaimed}, {turnedOff, ingest.PausedAdmin}} {
		if s, _ := e.store.GetSource(ctx, id.src.ID); s.Enabled || deref(s.PausedReason) != id.want {
			t.Errorf("%s = %+v, want paused %s", id.src.URL, s, id.want)
		}
	}
	var audits []audit.Event
	for _, ev := range e.audit.Of(authz.IngestSourceUpdate) {
		if ev.SystemJob == ingest.FetchDueJobName {
			audits = append(audits, ev)
		}
	}
	if len(audits) != 1 || audits[0].ResourceID == nil || *audits[0].ResourceID != robots.ID ||
		audits[0].Metadata["resumed_by"] != ingest.FakeVideoProvider {
		t.Fatalf("audits = %+v", audits)
	}
	// Once per process: a channel that pauses on robots.txt later (it cannot
	// with a key; an admin's restore of an old row) is not picked up again.
	pause(robots, ingest.PausedRobots)
	e.run(t)
	if s, _ := e.store.GetSource(ctx, robots.ID); s.Enabled {
		t.Fatalf("resumed twice: %+v", s)
	}
}
