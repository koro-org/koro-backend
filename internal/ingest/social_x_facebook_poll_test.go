package ingest_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"koro/internal/ingest"
)

// withFeeds puts X's and the Facebook events' feeds beside the environment's.
func withFeeds(x ingest.SocialFeed, events ingest.EventFeed) func(*ingest.Deps) {
	return func(d *ingest.Deps) {
		if x != nil {
			d.Social[ingest.PlatformX] = x
		}
		if events != nil {
			d.SocialEvents = map[ingest.Platform]ingest.EventFeed{ingest.PlatformFacebook: events}
		}
	}
}

// addAccount adds another account of the environment's club.
func (s *socialEnv) addAccount(t *testing.T, a ingest.AdapterName, url string) ingest.Source {
	t.Helper()
	return s.env.source(t, ingest.SourceInput{Kind: ingest.KindSocial, Adapter: a, URL: url, Label: "Robotik Kulübü",
		UniversityID: s.uni.ID, ClubOrgID: &s.club})
}

func (s *socialEnv) get(t *testing.T, src ingest.Source) ingest.Source {
	t.Helper()
	got, err := s.store.GetSource(t.Context(), src.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// TestSocialPoll_XAccountIsLookedUpOnce (BE-224): an X account's post goes the
// way of an Instagram one to a public event that links it; the account's ID is
// kept, so the next poll does not pay for a lookup; a name that changed hands
// is not read for the club; only an admin who enables the source after it
// failed has the name looked up again.
func TestSocialPoll_XAccountIsLookedUpOnce(t *testing.T) {
	t.Parallel()
	f, base := newFakeX(t)
	s := newSocialEnv(t, ingest.Config{FailLimit: 1}, "robotik_ig", withFeeds(newXFeed(t, base), nil))
	s.feed.SetAccount("robotik_ig", ingest.AccountOK)
	f.set("robotik_x", ingest.AccountOK, igPost("500", t0.Add(-time.Hour), workshopCaption))
	src := s.addAccount(t, ingest.AdapterXPublic, "https://twitter.com/Robotik_X")
	s.setScript(func(ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
		return []ingest.DraftCandidate{workshop(0.95)}, nil
	})
	if res := s.poll(t); res.Accounts != 2 || res.Posts != 1 {
		t.Fatalf("poll = %+v", res)
	}
	evs := s.events(t)
	if len(evs) != 1 || evs[0].Status != ingest.StatusImported || evs[0].SourceURL != "https://x.com/robotik_x/status/500" {
		t.Fatalf("events = %+v", evs)
	}
	if id := deref(s.get(t, src).PlatformAccountID); id != "1000" {
		t.Fatalf("account ID = %q", id)
	}
	f.reset()
	s.clk.Advance(7 * time.Hour)
	s.poll(t)
	if calls := f.called(); len(calls) != 1 || !strings.HasPrefix(calls[0], "/2/users/1000/tweets?") {
		t.Fatalf("second poll's calls = %v, want the timeline alone", calls)
	}

	// The account goes, and somebody else takes its name.
	f.mu.Lock()
	delete(f.byName, "robotik_x")
	f.byName["robotik_x"] = xAccount{id: "2000", status: ingest.AccountOK}
	f.mu.Unlock()
	s.clk.Advance(7 * time.Hour)
	s.poll(t)
	got := s.get(t, src)
	if got.Enabled || deref(got.PausedReason) != ingest.PausedFailures || deref(got.PlatformAccountID) != "1000" {
		t.Fatalf("after the account went: %+v", got)
	}
	if _, err := s.svc.AdminUpdateSource(t.Context(), admin(t), src.ID, ingest.SourcePatch{Enabled: new(true)}); err != nil {
		t.Fatal(err)
	}
	s.poll(t)
	if id := deref(s.get(t, src).PlatformAccountID); id != "2000" {
		t.Fatalf("account ID after an admin enabled it = %q, want looked up anew", id)
	}
}

// TestSocialPoll_FacebookEventsNeedNoLanguageModel (BE-224; R-006 §2.3): the
// events a page hosts are stored from their fields, without a call of the
// extractor: public at once for a verified club, linked to the event, in
// Istanbul's time; a title that names a person, and an event with several
// dates, wait. A moved event moves, a cancelled one leaves, one the page no
// longer lists stays. The page is read daily, its cost is in the ledger.
func TestSocialPoll_FacebookEventsNeedNoLanguageModel(t *testing.T) {
	t.Parallel()
	feed := ingest.NewFakeEventFeed()
	feed.SetCost(26_000)
	s := newSocialEnv(t, ingest.Config{}, "robotik_ig", withFeeds(nil, feed))
	s.feed.SetAccount("robotik_ig", ingest.AccountOK)
	src := s.addAccount(t, ingest.AdapterFacebookEvents, "https://www.facebook.com/Robotik.Kulubu/?ref=x")
	if src.URL != "https://www.facebook.com/robotik.kulubu/upcoming_hosted_events" || deref(src.Handle) != "robotik.kulubu" ||
		src.IntervalSeconds != 20*3600 {
		t.Fatalf("source = %+v", src)
	}
	at := time.Date(2026, 11, 20, 15, 0, 0, 0, time.UTC)
	doubt := hosted("3000003", at.AddDate(0, 0, 2), "Haftalık Buluşma")
	doubt.Doubtful = true
	feed.SetPage("robotik.kulubu", ingest.AccountOK, hosted("3000001", at, "Robotik Atölyesi"),
		hosted("3000002", at.AddDate(0, 0, 1), "Arduino Semineri"), doubt)
	res := s.poll(t)
	if res.Events != 3 || res.Calls != 0 || s.ext.count() != 0 {
		t.Fatalf("poll = %+v, extractor calls %d", res, s.ext.count())
	}
	byURL := func() map[string]ingest.ImportedEvent {
		out := map[string]ingest.ImportedEvent{}
		for _, e := range s.events(t) {
			out[strings.TrimSuffix(strings.TrimPrefix(e.SourceURL, "https://www.facebook.com/events/"), "/")] = e
		}
		return out
	}
	evs := byURL()
	if e := evs["3000001"]; len(evs) != 3 || e.Status != ingest.StatusImported || !e.StartsAt.Equal(at) || e.AllDay ||
		deref(e.LocationText) != "B-201" || e.Title != "Robotik Atölyesi" {
		t.Fatalf("events = %+v", evs)
	}
	if e := evs["3000003"]; e.Status != ingest.StatusPendingReview || !slices.Contains(e.ReviewReasons, "low_confidence") {
		t.Errorf("an event with several dates = %+v", e)
	}
	usage, err := s.store.UsageSince(t.Context(), t0.Add(-time.Hour))
	if err != nil || usage.CostUSDMicros != 26_000 {
		t.Errorf("usage = %+v %v", usage, err)
	}

	// Read again only a day later.
	s.clk.Advance(9 * time.Hour)
	s.poll(t)
	if n := len(feed.Requests()); n != 1 {
		t.Fatalf("the page was read %d times on its first day", n)
	}
	off := hosted("3000002", at.AddDate(0, 0, 1), "Arduino Semineri")
	off.Canceled = true
	feed.SetPage("robotik.kulubu", ingest.AccountOK, hosted("3000001", at.Add(2*time.Hour), "Robotik Atölyesi"), off)
	s.clk.Advance(15 * time.Hour)
	s.poll(t)
	evs = byURL()
	if e := evs["3000001"]; !e.StartsAt.Equal(at.Add(2*time.Hour)) || e.Status != ingest.StatusImported {
		t.Errorf("a moved event = %+v", e)
	}
	if e := evs["3000002"]; e.Status != ingest.StatusHidden || deref(e.HiddenReason) != ingest.HiddenBySourceCancellation {
		t.Errorf("a cancelled event = %+v", e)
	}
	if e := evs["3000003"]; e.Status != ingest.StatusPendingReview {
		t.Errorf("an event the page no longer lists = %+v, want it left as it is", e)
	}

	// A provider that is down is not the page's fault.
	feed.Fail(errors.New("apify down"))
	s.clk.Advance(24 * time.Hour)
	s.poll(t)
	if got := s.get(t, src); got.FailCount != 0 || !got.Enabled || deref(s.runs(t, src.ID)[0].ErrorCode) != "provider" {
		t.Errorf("after a provider failure: %+v", got)
	}
}

// TestSocialPoll_FacebookOptOutCoversBothSources (BE-224; R-006 §4.8): a page's
// posts and its events are two sources of one account: its opt-out pauses both
// and hides the events, and neither is added again.
func TestSocialPoll_FacebookOptOutCoversBothSources(t *testing.T) {
	t.Parallel()
	feed := ingest.NewFakeEventFeed()
	s := newSocialEnv(t, ingest.Config{}, "robotik_ig", withFeeds(nil, feed))
	s.feed.SetAccount("robotik_ig", ingest.AccountOK)
	posts := s.addAccount(t, ingest.AdapterFacebookPublic, "https://www.facebook.com/robotik.kulubu")
	events := s.addAccount(t, ingest.AdapterFacebookEvents, "https://www.facebook.com/robotik.kulubu")
	feed.SetPage("robotik.kulubu", ingest.AccountOK, hosted("3000001", t0.Add(72*time.Hour), "Robotik Atölyesi"))
	s.poll(t)
	out, err := s.svc.AdminOptOutSocialAccount(t.Context(), admin(t), ingest.OptOutInput{
		Platform: ingest.PlatformFacebook, Handle: "Robotik.Kulubu"})
	if err != nil || out.SourcesPaused != 2 || out.EventsHidden != 1 {
		t.Fatalf("opt-out = %+v %v", out, err)
	}
	for _, src := range []ingest.Source{posts, events} {
		if got := s.get(t, src); got.Enabled || deref(got.PausedReason) != ingest.PausedOptOut {
			t.Errorf("%s after the opt-out = %+v", src.Adapter, got)
		}
	}
	s.clk.Advance(48 * time.Hour)
	before := len(feed.Requests())
	if s.poll(t); len(feed.Requests()) != before {
		t.Error("an opted-out page was read")
	}
}

// TestSocialPoll_WithoutAProviderSaysWhy (BE-224; Q-75): a platform without a
// provider (no key) asks nothing and pays nothing: its sources' runs end
// unsupported/provider_off, which is not their failure; the other platforms
// run on.
func TestSocialPoll_WithoutAProviderSaysWhy(t *testing.T) {
	t.Parallel()
	for _, none := range []bool{false, true} {
		s := newSocialEnv(t, ingest.Config{FailLimit: 1}, "robotik_ig", func(d *ingest.Deps) {
			if none {
				d.Social = nil
			}
		})
		s.feed.SetAccount("robotik_ig", ingest.AccountOK)
		srcs := []ingest.Source{s.addAccount(t, ingest.AdapterXPublic, "https://x.com/robotik_x"),
			s.addAccount(t, ingest.AdapterFacebookPublic, "https://www.facebook.com/robotik.kulubu"),
			s.addAccount(t, ingest.AdapterFacebookEvents, "https://www.facebook.com/robotik.kulubu")}
		res := s.poll(t)
		if none && (res.Stopped != "off" || res.Accounts != 0) || !none && (res.Stopped != "" || res.Accounts != 1) {
			t.Errorf("no provider at all %v: poll = %+v", none, res)
		}
		for _, src := range srcs {
			got, runs := s.get(t, src), s.runs(t, src.ID)
			if !got.Enabled || got.FailCount != 0 || len(runs) != 1 || runs[0].Outcome != ingest.OutcomeUnsupported ||
				deref(runs[0].ErrorCode) != "provider_off" || got.NextRunAt == nil || !got.NextRunAt.After(t0) {
				t.Errorf("%s: source %+v, runs %+v", src.Adapter, got, runs)
			}
		}
	}
}
