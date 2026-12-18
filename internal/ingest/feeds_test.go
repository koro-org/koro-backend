package ingest_test

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/directory"
	"koro/internal/ingest"
	"koro/internal/platform/problem/problemtest"
)

const (
	lumaFeed    = "https://api.lu.ma/ics/get?entity=calendar&id=cal-Ornek"
	youtubeFeed = "https://www.youtube.com/feeds/videos.xml?channel_id=UCabcdefghijklmnopqrst-_"
)

// feedEnv is an env without a language model and a club with a feed.
func feedEnv(t *testing.T) (*env, uuid.UUID, uuid.UUID) {
	t.Helper()
	e := newEnv(t, ingest.Config{}, func(d *ingest.Deps) { d.Extractor = nil })
	uni := e.university(t, "ORNEK225", "Örnek Üniversitesi", "ornek225.example.org")
	club, _, err := e.dir.ImportClub(t.Context(), directory.ImportedClub{UniversityID: uni.ID, Name: "Örnek Robotik Topluluğu",
		Category: directory.CategoryTechnology, Job: "test"})
	if err != nil {
		t.Fatal(err)
	}
	return e, uni.ID, club
}

func rssSource(uni uuid.UUID, club *uuid.UUID, url string) ingest.SourceInput {
	return ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterRSS, URL: url, UniversityID: uni, ClubOrgID: club,
		Label: "Örnek Robotik Topluluğu", Enabled: on()}
}

// TestPipeline_PlatformCalendar (BE-225): a club's Luma calendar is read
// without a language model; the event its Instagram gave already is
// completed, not doubled, a near one and a tentative one wait for review; a
// second run adds nothing, an empty calendar raises no alarm.
func TestPipeline_PlatformCalendar(t *testing.T) {
	t.Parallel()
	e, uni, club := feedEnv(t)
	ctx := t.Context()
	other := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage,
		URL: "https://robotik.example.org/", UniversityID: uni, ClubOrgID: &club, Enabled: new(false)})
	known := importedEvent(uni, &club, time.Date(2026, 11, 20, 15, 0, 0, 0, time.UTC))
	known.Title, known.SourceID, known.LocationText, known.EndsAt = "Robotik Atölyesi İlk Adım!", &other.ID, nil, nil
	near := importedEvent(uni, &club, time.Date(2026, 11, 25, 16, 0, 0, 0, time.UTC))
	near.Title, near.SourceID = "Tanışma Çayı", &other.ID
	for _, ev := range []ingest.ImportedEvent{known, near} {
		if err := e.store.InsertEvent(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	src := e.source(t, rssSource(uni, &club, "webcal"+strings.TrimPrefix(lumaFeed, "https")))
	if src.URL != lumaFeed || src.Host != "api.lu.ma" {
		t.Fatalf("source = %+v", src)
	}
	e.fixture(t, lumaFeed, "luma_calendar.ics", "text/calendar")
	e.run(t)
	if r := e.runs(t, src.ID); len(r) != 1 || r[0].Outcome != ingest.OutcomeOK || r[0].Found != 3 || r[0].Created != 2 ||
		r[0].Updated != 1 || r[0].Rejected != 0 {
		t.Fatalf("run = %+v", r)
	}
	evs := e.importedEvents(t)
	if len(evs) != 4 {
		t.Fatalf("events = %d", len(evs))
	}
	got, err := e.store.GetEvent(ctx, known.ID)
	if err != nil || got.LocationText == nil || *got.LocationText != "Örnek Salon, Ankara" || got.EndsAt == nil ||
		got.Status != ingest.StatusImported {
		t.Fatalf("known = %+v %v", got, err)
	}
	if seen, _ := e.store.ListEventSources(ctx, known.ID); len(seen) != 1 || seen[0].SourceID != src.ID ||
		seen[0].URL != "https://luma.com/robotik-ilk-adim" {
		t.Fatalf("sightings = %+v", seen)
	}
	for title, want := range map[string]ingest.ReviewReason{"Çevrim İçi Tanışma": ingest.ReviewPossibleDuplicate,
		"Adresi Gizli Buluşma": ingest.ReviewLowConfidence} {
		if ev := evs[title].Event; ev.Status != ingest.StatusPendingReview ||
			!slices.Equal([]string(ev.ReviewReasons), []string{string(want)}) {
			t.Errorf("%s = %s %v, want %s", title, ev.Status, ev.ReviewReasons, want)
		}
	}

	for i := range 5 { // an empty calendar is a quiet one
		e.fetch.Set(lumaFeed, ingest.Page{ContentType: "text/calendar",
			Body: []byte("BEGIN:VCALENDAR\nX-N:" + strings.Repeat("1", i+1) + "\nEND:VCALENDAR")})
		e.clk.Advance(7 * time.Hour)
		e.run(t)
	}
	s, _ := e.store.GetSource(ctx, src.ID)
	if s.ZeroYieldRuns != 0 || !s.Enabled || strings.Contains(e.logs.String(), "yields nothing") {
		t.Fatalf("an empty calendar counted as a broken one: %+v", s)
	}
	if len(e.importedEvents(t)) != 4 {
		t.Fatal("a later run changed the events")
	}
}

// TestPipeline_FeedSameDayEvents: two alike workshops of one calendar on one
// day are two events, not copies of each other.
func TestPipeline_FeedSameDayEvents(t *testing.T) {
	t.Parallel()
	e, uni, club := feedEnv(t)
	src := e.source(t, rssSource(uni, &club, lumaFeed))
	e.fetch.Set(lumaFeed, ingest.Page{ContentType: "text/calendar", Body: []byte("BEGIN:VCALENDAR\n" +
		"X-WR-CALNAME:Örnek Robotik Topluluğu\nBEGIN:VEVENT\nSUMMARY:Robotik Atölyesi A Grubu\nDTSTART:20261120T150000Z\nEND:VEVENT\n" +
		"BEGIN:VEVENT\nSUMMARY:Robotik Atölyesi B Grubu\nDTSTART:20261120T150000Z\nEND:VEVENT\nEND:VCALENDAR")})
	e.run(t)
	if r := e.runs(t, src.ID); r[0].Created != 2 {
		t.Fatalf("run = %+v", r[0])
	}
}

// TestPipeline_RollingCalendarIsReadAgain: an unchanged calendar with later
// events than the window holds is read again, so they arrive in their time;
// one without is "unchanged".
func TestPipeline_RollingCalendarIsReadAgain(t *testing.T) {
	t.Parallel()
	e, uni, club := feedEnv(t)
	src := e.source(t, rssSource(uni, &club, lumaFeed))
	e.fetch.Set(lumaFeed, ingest.Page{ContentType: "text/calendar", ETag: `"1"`, Body: []byte("BEGIN:VCALENDAR\n" +
		"X-WR-CALNAME:Örnek Robotik Topluluğu\nBEGIN:VEVENT\nSUMMARY:Yaz Kampı\nDTSTART:20270601T150000Z\nEND:VEVENT\nEND:VCALENDAR")})
	e.run(t)
	if n := len(e.importedEvents(t)); n != 0 {
		t.Fatalf("an event after the window was stored: %d", n)
	}
	e.clk.Advance(60 * 24 * time.Hour)
	e.run(t)
	if _, ok := e.importedEvents(t)["Yaz Kampı"]; !ok {
		t.Fatal("the event never arrived")
	}
	e.clk.Advance(7 * time.Hour)
	e.run(t)
	if r := e.runs(t, src.ID); len(r) != 3 || r[0].Outcome != ingest.OutcomeNotModified {
		t.Fatalf("runs = %+v", r)
	}
}

// TestPipeline_YouTubeObeysRobots: YouTube's robots.txt refuses the channel
// feeds: without a Data API key the source pauses (youtube_api_off, BE-262),
// nothing is fetched. If it ever allowed them, what
// a video announces waits for review and no entry reaches a model.
func TestPipeline_YouTubeObeysRobots(t *testing.T) {
	t.Parallel()
	e, uni, club := feedEnv(t)
	src := e.source(t, rssSource(uni, &club, youtubeFeed))
	e.fixture(t, youtubeFeed, "youtube_channel.xml", "text/xml")
	e.fetch.Disallow(youtubeFeed)
	e.run(t)
	s, _ := e.store.GetSource(t.Context(), src.ID)
	if s.Enabled || deref(s.PausedReason) != ingest.PausedRobots || len(e.fetch.Fetched()) != 0 {
		t.Fatalf("source = %+v fetched %v", s, e.fetch.Fetched())
	}
	if r := e.runs(t, src.ID); len(r) != 1 || deref(r[0].ErrorCode) != "youtube_api_off" { // BE-262: no API key
		t.Fatalf("run = %+v", r)
	}

	e, uni, club = feedEnv(t)
	src = e.source(t, rssSource(uni, &club, youtubeFeed))
	e.fixture(t, youtubeFeed, "youtube_channel.xml", "text/xml")
	e.run(t)
	if r := e.runs(t, src.ID); r[0].Outcome != ingest.OutcomeOK || r[0].Found != 1 || r[0].Created != 1 {
		t.Fatalf("run = %+v", r[0])
	}
	if ev := e.importedEvents(t)["Robotik Zirvesi 2026"].Event; ev.Status != ingest.StatusPendingReview {
		t.Fatalf("a video's announcement was public: %+v", ev)
	}
}

// TestFeedAccounts_OptOut (BE-225, R-006 §4.8): the owner of a Meetup group
// asks that it not be read: its feed and its page stop, their events are
// hidden and an admin cannot add it again; another group on the same host
// keeps running.
func TestFeedAccounts_OptOut(t *testing.T) {
	t.Parallel()
	e, uni, club := feedEnv(t)
	ctx, a := t.Context(), admin(t)
	feed := e.source(t, rssSource(uni, &club, "https://www.meetup.com/Ornek-Grup/events/ical/"))
	page := rssSource(uni, &club, "https://www.meetup.com/tr-TR/ornek-grup/")
	page.Adapter = ingest.AdapterHTMLPage
	pageSrc := e.source(t, page)
	other := e.source(t, rssSource(uni, &club, "https://www.meetup.com/baska-grup/events/ical/"))
	ev := importedEvent(uni, &club, t0.Add(72*time.Hour))
	ev.SourceID = &feed.ID
	if err := e.store.InsertEvent(ctx, ev); err != nil {
		t.Fatal(err)
	}
	out, err := e.svc.AdminOptOutSocialAccount(ctx, a, ingest.OptOutInput{Platform: ingest.PlatformMeetup, Handle: "Ornek-Grup"})
	if err != nil || !out.Created || out.SourcesPaused != 2 || out.EventsHidden != 1 {
		t.Fatalf("opt-out = %+v %v", out, err)
	}
	for id, enabled := range map[uuid.UUID]bool{feed.ID: false, pageSrc.ID: false, other.ID: true} {
		if s, _ := e.store.GetSource(ctx, id); s.Enabled != enabled || !enabled && deref(s.PausedReason) != ingest.PausedOptOut {
			t.Errorf("source %s = %v %v", s.URL, s.Enabled, deref(s.PausedReason))
		}
	}
	if got, _ := e.store.GetEvent(ctx, ev.ID); got.Status != ingest.StatusHidden {
		t.Errorf("event = %s", got.Status)
	}
	_, err = e.svc.AdminUpdateSource(ctx, a, feed.ID, ingest.SourcePatch{Enabled: new(true)})
	problemtest.WantErr(t, err, ingest.ErrAccountOptedOut)
	_, err = e.svc.AdminCreateSource(ctx, a, rssSource(uni, &club, "webcal://meetup.com/de-DE/ORNEK-GRUP/events/ical"))
	problemtest.WantErr(t, err, ingest.ErrAccountOptedOut)
	_, err = e.svc.AdminCreateSource(ctx, a, rssSource(uni, &club, "https://api.lu.ma/ics/get?entity=user&id=usr-1"))
	problemtest.WantErr(t, err, ingest.ErrURLNotAllowed)
}

// listAdapter stands for a university's official club list.
type listAdapter struct{ clubs []ingest.ClubCandidate }

func (listAdapter) Name() ingest.AdapterName { return ingest.AdapterClubListYTU }
func (listAdapter) Kind() ingest.Kind        { return ingest.KindClubList }
func (listAdapter) Accept() []string         { return []string{"text/html"} }
func (a listAdapter) Parse(context.Context, ingest.Source, ingest.Page) (ingest.Parsed, error) {
	return ingest.Parsed{Clubs: a.clubs}, nil
}

// TestFeedAccounts_OptOutHoldsForOfficialLists: a list that names a club's
// page on a platform its account left opens the club without that source.
func TestFeedAccounts_OptOutHoldsForOfficialLists(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{SourceDefaultEnabled: true}, func(d *ingest.Deps) {
		d.Adapters = map[ingest.AdapterName]ingest.SourceAdapter{ingest.AdapterClubListYTU: listAdapter{clubs: []ingest.ClubCandidate{
			{Name: "Birinci Örnek Topluluğu", SourceCategory: "Spor", Website: "https://www.meetup.com/ornek-grup/"},
			{Name: "İkinci Örnek Topluluğu", SourceCategory: "Spor", Website: "https://www.meetup.com/baska-grup/"}}}}
	})
	uni := e.university(t, "ORNEK226", "Örnek Üniversitesi", "ornek226.example.org")
	if _, err := e.svc.AdminOptOutSocialAccount(t.Context(), admin(t), ingest.OptOutInput{Platform: ingest.PlatformMeetup,
		Handle: "ornek-grup"}); err != nil {
		t.Fatal(err)
	}
	list := e.source(t, ingest.SourceInput{Kind: ingest.KindClubList, Adapter: ingest.AdapterClubListYTU,
		URL: "https://liste.example.org/", UniversityID: uni.ID})
	e.fetch.Set(list.URL, ingest.Page{ContentType: "text/html", Body: []byte("x")})
	e.run(t)
	if r := e.runs(t, list.ID); len(r) != 1 || r[0].Created != 2 {
		t.Fatalf("run = %+v", r)
	}
	srcs, err := e.store.ListSources(t.Context(), ingest.SourceFilter{Kind: ingest.KindEvents}, nil, 10)
	if err != nil || len(srcs) != 1 || srcs[0].URL != "https://www.meetup.com/baska-grup/" {
		t.Fatalf("sources = %+v %v", srcs, err)
	}
}

// TestPipeline_RefusedSeriesIsCounted: a series too large to be read safely
// is not dropped silently: the run counts it as rejected, the calendar's
// other events are stored.
func TestPipeline_RefusedSeriesIsCounted(t *testing.T) {
	t.Parallel()
	e, uni, club := feedEnv(t)
	src := e.source(t, rssSource(uni, &club, lumaFeed))
	e.fetch.Set(lumaFeed, ingest.Page{ContentType: "text/calendar", Body: []byte("BEGIN:VCALENDAR\n" +
		"X-WR-CALNAME:Örnek Robotik Topluluğu\nBEGIN:VEVENT\nSUMMARY:Seri\nDTSTART:20261120T150000Z\nRRULE:FREQ=DAILY\n" +
		"EXDATE:20261121T150000Z" + strings.Repeat(",20261121T150000Z", 1000) + "\nEND:VEVENT\n" +
		"BEGIN:VEVENT\nSUMMARY:Robotik Atölyesi\nDTSTART:20261120T150000Z\nEND:VEVENT\nEND:VCALENDAR")})
	e.run(t)
	if r := e.runs(t, src.ID); r[0].Outcome != ingest.OutcomeOK || r[0].Found != 2 || r[0].Created != 1 || r[0].Rejected != 1 {
		t.Fatalf("run = %+v", r[0])
	}
}

// feedChannel is youtubeFeed's channel.
const feedChannel = "UCabcdefghijklmnopqrst-_"

// youtubeEnv is a feedEnv whose channels are read through a fake VideoFeed
// (BE-262) with a daily quota, and a club's channel source.
func youtubeEnv(t *testing.T, quota int) (*env, ingest.Source, *ingest.FakeVideoFeed) {
	t.Helper()
	videos := ingest.NewFakeVideoFeed()
	videos.SetChannel(feedChannel, "Örnek Robotik Topluluğu",
		video("ornek000001", time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC), "Robotik Zirvesi 2026 | 12 Aralık 2026 10:00",
			"Biletler yakında.\n12.12.2026 günü görüşürüz."),
		video("ornek000002", time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC), "Geçen Haftaki Söyleşinin Kaydı",
			"5 Kasım 2026 günü yaptığımız söyleşi."))
	e := newEnv(t, ingest.Config{YouTubeDailyQuota: quota}, func(d *ingest.Deps) { d.Extractor, d.Videos = nil, videos })
	uni := e.university(t, "ORNEK262", "Örnek Üniversitesi", "ornek262.example.org")
	club, _, err := e.dir.ImportClub(t.Context(), directory.ImportedClub{UniversityID: uni.ID, Name: "Örnek Robotik Topluluğu",
		Category: directory.CategoryTechnology, Job: "test"})
	if err != nil {
		t.Fatal(err)
	}
	src := e.source(t, rssSource(uni.ID, &club, youtubeFeed))
	e.fetch.Disallow(youtubeFeed) // robots.txt refuses the feed; the API is another way
	return e, src, videos
}

// youtubeCounters returns the youtube_calls and youtube_units counters.
func youtubeCounters(e *env) map[string]int64 {
	out := map[string]int64{}
	for _, c := range e.mod.Counters() {
		if strings.HasPrefix(c.Name, "youtube_") {
			out[c.Name+"."+c.Label] = c.Value
		}
	}
	return out
}

// TestPipeline_YouTubeDataAPI (BE-262, Q-112): with a VideoFeed a club's
// channel is read through the API, not its feed: robots.txt is not asked and
// nothing is fetched; the feed's rule reads the videos (one announcement,
// waiting for review, linked to its video); an unchanged channel is
// "unchanged" and costs only the call.
func TestPipeline_YouTubeDataAPI(t *testing.T) {
	t.Parallel()
	e, src, videos := youtubeEnv(t, 10000)
	e.run(t)
	if r := e.runs(t, src.ID); len(r) != 1 || r[0].Outcome != ingest.OutcomeOK || r[0].Found != 1 || r[0].Created != 1 {
		t.Fatalf("run = %+v", r)
	}
	if len(e.fetch.Fetched()) != 0 {
		t.Fatalf("fetched %v", e.fetch.Fetched())
	}
	ev := e.importedEvents(t)["Robotik Zirvesi 2026"].Event
	if ev.Status != ingest.StatusPendingReview {
		t.Fatalf("a video's announcement was public: %+v", ev)
	}
	if ev.SourceURL != "https://www.youtube.com/watch?v=ornek000001" {
		t.Fatalf("source_url = %q", ev.SourceURL)
	}
	if req := videos.Requests(); len(req) != 1 || req[0].ChannelID != feedChannel || req[0].Max != 50 {
		t.Fatalf("requests = %+v", req)
	}
	e.clk.Advance(7 * time.Hour)
	e.run(t)
	if r := e.runs(t, src.ID); len(r) != 2 || r[0].Outcome != ingest.OutcomeUnchanged {
		t.Fatalf("runs = %+v", r)
	}
	if c := youtubeCounters(e); c["youtube_calls.ok"] != 2 || c["youtube_units.spent"] != 4 {
		t.Fatalf("counters = %v", c)
	}
}

// TestPipeline_YouTubeQuota (BE-262): a read that would go over the day's
// budget is not made and Google's quotaExceeded spends the day: the source
// waits for the reset (midnight Pacific time) without a failure, then reads
// again.
func TestPipeline_YouTubeQuota(t *testing.T) {
	t.Parallel()
	e, src, videos := youtubeEnv(t, 3)
	ctx := t.Context()
	e.run(t) // 2 of 3 units
	e.clk.Advance(7 * time.Hour)
	e.run(t) // 2 more would be 4: not asked
	s, _ := e.store.GetSource(ctx, src.ID)
	reset := time.Date(2026, 11, 12, 8, 5, 0, 0, time.UTC) // 00:05 PST
	if r := e.runs(t, src.ID); len(r) != 2 || r[0].Outcome != ingest.OutcomeFetchError ||
		deref(r[0].ErrorCode) != "youtube_quota" || len(videos.Requests()) != 1 {
		t.Fatalf("runs = %+v requests %d", r, len(videos.Requests()))
	}
	if !s.Enabled || s.FailCount != 0 || s.NextRunAt == nil || !s.NextRunAt.Equal(reset) {
		t.Fatalf("source = %+v next %v", s, s.NextRunAt)
	}
	videos.SetUnits(1) // a known channel's read: its playlist only
	e.clk.Advance(reset.Sub(e.clk.Now()))
	e.run(t)
	if r := e.runs(t, src.ID); r[0].Outcome != ingest.OutcomeUnchanged || len(videos.Requests()) != 2 {
		t.Fatalf("after the reset: %+v", r[0])
	}

	videos.Fail(ingest.ErrVideoQuota) // Google's count says no
	e.clk.Advance(7 * time.Hour)
	e.run(t)
	s, _ = e.store.GetSource(ctx, src.ID)
	if r := e.runs(t, src.ID); deref(r[0].ErrorCode) != "youtube_quota" || s.FailCount != 0 || !s.Enabled ||
		!s.NextRunAt.Equal(reset.Add(24*time.Hour)) {
		t.Fatalf("quotaExceeded: %+v next %v", r[0], s.NextRunAt)
	}
	if c := youtubeCounters(e); c["youtube_calls.ok"] != 2 || c["youtube_calls.budget"] != 1 ||
		c["youtube_calls.quota"] != 1 || c["youtube_units.spent"] != 4 {
		t.Fatalf("counters = %v", c)
	}
}

// TestPipeline_YouTubeProviderFailures (BE-262): a rate limit and a refused
// key are Koro's, not the channel's (no failure counted; the key raises an
// alarm); a channel that is gone is the source's (http_error 404).
func TestPipeline_YouTubeProviderFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err   error
		code  string
		fails int
	}{
		{ingest.ErrVideoRateLimited, "youtube_rate_limited", 0},
		{ingest.ErrVideoAuth, "youtube_key_refused", 0},
		{ingest.ErrChannelNotFound, "http_error", 1},
	} {
		e, src, videos := youtubeEnv(t, 10000)
		videos.Fail(tc.err)
		e.run(t)
		s, _ := e.store.GetSource(t.Context(), src.ID)
		r := e.runs(t, src.ID)
		if code := cmp.Or(deref(r[0].ErrorCode), string(r[0].Outcome)); code != tc.code || s.FailCount != tc.fails || !s.Enabled {
			t.Errorf("%v: run %+v, fail count %d", tc.err, r[0], s.FailCount)
		}
		if errors.Is(tc.err, ingest.ErrChannelNotFound) && (r[0].HTTPStatus == nil || *r[0].HTTPStatus != 404) {
			t.Errorf("not found: %+v", r[0])
		}
		if alarm := strings.Contains(e.logs.String(), `"alarm":true`); alarm != errors.Is(tc.err, ingest.ErrVideoAuth) {
			t.Errorf("%v: alarm %v", tc.err, alarm)
		}
	}
}

// TestPipeline_YouTubeOptOut (BE-262, R-006 §4.8): a channel that opted out
// is never asked for through the API either.
func TestPipeline_YouTubeOptOut(t *testing.T) {
	t.Parallel()
	e, src, videos := youtubeEnv(t, 10000)
	out, err := e.svc.AdminOptOutSocialAccount(t.Context(), admin(t), ingest.OptOutInput{Platform: ingest.PlatformYouTube,
		Handle: feedChannel})
	if err != nil || out.SourcesPaused != 1 {
		t.Fatalf("opt-out = %+v %v", out, err)
	}
	e.run(t)
	s, _ := e.store.GetSource(t.Context(), src.ID)
	if len(videos.Requests()) != 0 || s.Enabled || deref(s.PausedReason) != ingest.PausedOptOut {
		t.Fatalf("source = %+v requests %v", s, videos.Requests())
	}
}
