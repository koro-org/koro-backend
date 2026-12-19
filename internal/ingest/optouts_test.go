package ingest_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/ingest"
	"koro/internal/platform/problem"
	"koro/internal/platform/problem/problemtest"
)

// optOut records that the owner of an account asked that it not be read.
func (e *env) optOut(t *testing.T, p ingest.Platform, handle string) ingest.OptOutResult {
	t.Helper()
	out, err := e.svc.AdminOptOutSocialAccount(t.Context(), admin(t), ingest.OptOutInput{Platform: p, Handle: handle})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// storedEvent stores an event of a source, n days ahead, as mod leaves it.
func (s *socialEnv) storedEvent(t *testing.T, source *uuid.UUID, days int, mod func(*ingest.ImportedEvent)) ingest.ImportedEvent {
	t.Helper()
	e := importedEvent(s.uni.ID, &s.club, t0.Add(time.Duration(days)*24*time.Hour))
	e.SourceID = source
	if mod != nil {
		mod(&e)
	}
	if err := s.store.InsertEvent(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) event(t *testing.T, id uuid.UUID) ingest.ImportedEvent {
	t.Helper()
	got, err := e.store.GetEvent(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// TestOptOut_AdminCannotPublish (BE-253): once the account opted out, its
// events stay off the public list whatever state the opt-out found them in:
// neither the status operation nor the review queue's approval publishes one.
func TestOptOut_AdminCannotPublish(t *testing.T) {
	t.Parallel()
	s := newSocialEnv(t, ingest.Config{}, "robotik")
	ctx, a := t.Context(), admin(t)
	public := s.storedEvent(t, &s.source.ID, 3, nil)
	waiting := s.storedEvent(t, &s.source.ID, 4, func(e *ingest.ImportedEvent) {
		e.Status, e.ReviewReasons = ingest.StatusPendingReview, []string{string(ingest.ReviewLowConfidence)}
	})
	hidden := s.storedEvent(t, &s.source.ID, 5, func(e *ingest.ImportedEvent) {
		e.Status, e.HiddenReason = ingest.StatusHidden, new(ingest.HiddenByAdmin)
	})
	rejected := s.storedEvent(t, &s.source.ID, 6, func(e *ingest.ImportedEvent) {
		e.Status, e.RejectReason = ingest.StatusRejected, new(ingest.RejectOther)
	})
	if out := s.optOut(t, ingest.PlatformInstagram, "robotik"); out.EventsHidden != 2 {
		t.Fatalf("opt-out = %+v", out)
	}
	for name, id := range map[string]uuid.UUID{"public": public.ID, "waiting": waiting.ID, "hidden": hidden.ID} {
		_, err := s.svc.AdminSetEventStatus(ctx, a, id, ingest.StatusImported)
		if !errors.Is(err, ingest.ErrAccountOptedOut) || s.event(t, id).Status != ingest.StatusHidden {
			t.Errorf("restore of the %s event = %v, now %s", name, err, s.event(t, id).Status)
		}
	}
	_, err := s.svc.AdminApproveImportedEvent(ctx, a, rejected.ID)
	if !errors.Is(err, ingest.ErrAccountOptedOut) || s.event(t, rejected.ID).Status != ingest.StatusRejected {
		t.Errorf("approval of the rejected event = %v, now %s", err, s.event(t, rejected.ID).Status)
	}
}

// TestOptOut_ClubActsFreely: the opt-out holds the collection, not the club: it
// still makes an event another source lists its own draft, and its quick
// import still reads its own post. An event hidden by an anonymous removal
// request is the admin's to restore, as before.
func TestOptOut_ClubActsFreely(t *testing.T) {
	t.Parallel()
	s := newSocialEnv(t, ingest.Config{QuickImportOrgHourly: 5, QuickImportOrgDaily: 5, QuickImportDailyBudget: 5}, "robotik")
	ctx := t.Context()
	s.optOut(t, ingest.PlatformInstagram, "robotik")
	listed := s.storedEvent(t, nil, 3, nil)
	if _, err := s.svc.PromoteSuggestion(ctx, clubAdmin(s.club), s.club, listed.ID); err != nil ||
		s.event(t, listed.ID).Status != ingest.StatusPromoted {
		t.Errorf("promote = %v, now %s", err, s.event(t, listed.ID).Status)
	}
	if _, err := s.svc.QuickImport(ctx, clubAdmin(s.club), s.club, ingest.QuickImportInput{Text: workshopCaption}); err != nil {
		t.Errorf("quick import = %v", err)
	}
	asked := s.storedEvent(t, nil, 4, nil)
	if err := s.svc.RequestRemoval(ctx, authz.Anonymous(), asked.ID, ingest.RemovalIncorrect); err != nil {
		t.Fatal(err)
	}
	if v, err := s.svc.AdminSetEventStatus(ctx, admin(t), asked.ID, ingest.StatusImported); err != nil || v.Event.Status != ingest.StatusImported {
		t.Errorf("restore after a removal request = %v", err)
	}
}

// TestOptOut_SourceCannotBringBack (BE-250's way back): an event its source had
// withdrawn is hidden by the request from then on, so that no source that
// states it again lists it. What an admin hid keeps its reason.
func TestOptOut_SourceCannotBringBack(t *testing.T) {
	t.Parallel()
	s := newSocialEnv(t, ingest.Config{}, "robotik")
	hide := func(r ingest.HiddenReason) func(*ingest.ImportedEvent) {
		return func(e *ingest.ImportedEvent) { e.Status, e.HiddenReason = ingest.StatusHidden, &r }
	}
	withdrawn := s.storedEvent(t, &s.source.ID, 3, hide(ingest.HiddenBySource))
	byAdmin := s.storedEvent(t, &s.source.ID, 4, hide(ingest.HiddenByAdmin))
	cancelled := s.storedEvent(t, &s.source.ID, 5, hide(ingest.HiddenBySourceCancellation))
	if out := s.optOut(t, ingest.PlatformInstagram, "robotik"); out.EventsHidden != 0 {
		t.Errorf("events hidden = %d, none was public or waiting", out.EventsHidden)
	}
	for id, want := range map[uuid.UUID]ingest.HiddenReason{withdrawn.ID: ingest.HiddenByRequest,
		cancelled.ID: ingest.HiddenByRequest, byAdmin.ID: ingest.HiddenByAdmin} {
		if e := s.event(t, id); e.Status != ingest.StatusHidden || deref(e.HiddenReason) != want {
			t.Errorf("event = %s %s, want hidden %s", e.Status, deref(e.HiddenReason), want)
		}
	}
}

// TestOptOut_DuringARun: the owner's request comes while the language model
// reads a post: neither its event nor the post's record is stored.
func TestOptOut_DuringARun(t *testing.T) {
	t.Parallel()
	s := newSocialEnv(t, ingest.Config{}, "robotik")
	s.feed.SetAccount("robotik", ingest.AccountOK, igPost("RUN1", t0.Add(-time.Hour), workshopCaption))
	asked := 0
	s.setScript(func(ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
		asked++
		s.optOut(t, ingest.PlatformInstagram, "robotik")
		return []ingest.DraftCandidate{workshop(0.95)}, nil
	})
	s.poll(t)
	if evs := s.events(t); asked != 1 || len(evs) != 0 {
		t.Fatalf("extractor calls = %d, events = %+v", asked, evs)
	}
	if seen, _ := s.store.SeenSocialPosts(t.Context(), ingest.PlatformInstagram, []string{"RUN1"}); len(seen) != 0 {
		t.Error("the post's record was kept")
	}
	if src, _ := s.store.GetSource(t.Context(), s.source.ID); src.Enabled || deref(src.PausedReason) != ingest.PausedOptOut {
		t.Errorf("source = %v %s", src.Enabled, deref(src.PausedReason))
	}
}

// TestOptOut_SecondLocks: the list decides, not the source's state: an enabled
// source of an account on the list is paused instead of read, and one paused
// for another reason meanwhile is not enabled.
func TestOptOut_SecondLocks(t *testing.T) {
	t.Parallel()
	e, uni, club := feedEnv(t)
	ctx := t.Context()
	src := e.source(t, rssSource(uni, &club, "https://www.meetup.com/ornek-grup/events/ical/"))
	if _, err := e.store.InsertOptOut(ctx, ingest.SocialOptOut{Platform: ingest.PlatformMeetup, Handle: "ornek-grup"}); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	got, _ := e.store.GetSource(ctx, src.ID)
	if got.Enabled || deref(got.PausedReason) != ingest.PausedOptOut || len(e.runs(t, src.ID)) != 0 {
		t.Fatalf("source = %v %s, runs = %d", got.Enabled, deref(got.PausedReason), len(e.runs(t, src.ID)))
	}
	got.PausedReason = new(ingest.PausedRobots)
	if err := e.store.UpdateSource(ctx, got); err != nil {
		t.Fatal(err)
	}
	_, err := e.svc.AdminUpdateSource(ctx, admin(t), src.ID, ingest.SourcePatch{Enabled: new(true)})
	problemtest.WantErr(t, err, ingest.ErrAccountOptedOut)
}

// lumaPage is a page of luma.com as a source; parent: the page that named it.
func (e *env) lumaPage(t *testing.T, uni, club uuid.UUID, path string, parent *uuid.UUID) ingest.Source {
	t.Helper()
	row := src(uni, ingest.KindEvents, ingest.AdapterHTMLPage)
	row.URL, row.Host, row.ClubOrgID = "https://luma.com"+path, "luma.com", &club
	if parent != nil {
		row.ParentID, row.IntervalSeconds = parent, 0
	}
	out, _, err := e.store.InsertSource(t.Context(), row)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestOptOut_LumaPages: a calendar is found by its ID in its page's address
// too, and by its page's name with the event pages that page named, which do
// not say whose they are.
func TestOptOut_LumaPages(t *testing.T) {
	t.Parallel()
	e, uni, club := feedEnv(t)
	ctx := t.Context()
	byID := e.lumaPage(t, uni, club, "/calendar/cal-AbC1", nil)
	byName := e.lumaPage(t, uni, club, "/ornek-takvim", nil)
	child := e.lumaPage(t, uni, club, "/x1y2z3", &byName.ID)
	ev := importedEvent(uni, &club, t0.Add(72*time.Hour))
	ev.SourceID = &child.ID
	if err := e.store.InsertEvent(ctx, ev); err != nil {
		t.Fatal(err)
	}
	if out := e.optOut(t, ingest.PlatformLuma, "cal-abc1"); out.SourcesPaused != 1 {
		t.Errorf("by ID = %+v", out)
	}
	if got, _ := e.store.GetSource(ctx, byID.ID); deref(got.PausedReason) != ingest.PausedOptOut {
		t.Errorf("the calendar's page = %s", deref(got.PausedReason))
	}
	if out := e.optOut(t, ingest.PlatformLuma, "ornek-takvim"); out.SourcesPaused != 2 || out.EventsHidden != 1 {
		t.Errorf("by name = %+v", out)
	}
	_, err := e.svc.AdminSetEventStatus(ctx, admin(t), ev.ID, ingest.StatusImported)
	problemtest.WantErr(t, err, ingest.ErrAccountOptedOut)
}

// TestOptOut_GoneSource: an event whose one-off page is no longer a source is
// held by the group its link names.
func TestOptOut_GoneSource(t *testing.T) {
	t.Parallel()
	e, uni, club := feedEnv(t)
	ev := importedEvent(uni, &club, t0.Add(72*time.Hour))
	ev.SourceURL = "https://www.meetup.com/ornek-grup/events/123/"
	ev.Status, ev.HiddenReason = ingest.StatusHidden, new(ingest.HiddenByAdmin)
	if err := e.store.InsertEvent(t.Context(), ev); err != nil {
		t.Fatal(err)
	}
	e.optOut(t, ingest.PlatformMeetup, "ornek-grup")
	_, err := e.svc.AdminSetEventStatus(t.Context(), admin(t), ev.ID, ingest.StatusImported)
	problemtest.WantErr(t, err, ingest.ErrAccountOptedOut)
}

// TestOptOut_Names: a name that cannot be an account of its platform would
// stop nothing and is refused on the field; the others are kept lower case,
// without "@".
func TestOptOut_Names(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{})
	channel := "UC" + strings.Repeat("aB3_-x", 3) + "wxyz"
	for p, names := range map[ingest.Platform]struct{ good, bad []string }{
		ingest.PlatformInstagram: {[]string{"@Robotik.Klb_1"}, []string{"robotik-klb", "explore", strings.Repeat("a", 31), "robotik/"}},
		ingest.PlatformX:         {[]string{"@Robotik_1"}, []string{"robotik.klb", "home", strings.Repeat("a", 16)}},
		ingest.PlatformFacebook:  {[]string{"Robotik.Klb", "123456789", "event"}, []string{"abc", "robotik_klb", "events"}},
		ingest.PlatformTikTok:    {[]string{"@robotik.klb", "robotik"}, []string{"a", "robotik-klb"}},
		ingest.PlatformLinkedIn:  {[]string{"robotik-klb"}, []string{"robotik.klb", "a"}},
		ingest.PlatformYouTube:   {[]string{channel}, []string{"@robotikkulubu", "robotikkulubu", channel + "1", "uc123"}},
		ingest.PlatformLuma:      {[]string{"cal-AbC123", "robotik"}, []string{"evt-AbC123", "usr-AbC123", "calendar", "robotik klb"}},
		ingest.PlatformMeetup:    {[]string{"Robotik-Klb"}, []string{"events", "https://www.meetup.com/robotik", "@"}},
	} {
		for _, name := range names.good {
			if out := e.optOut(t, p, name); !out.Created || out.Handle != strings.ToLower(strings.TrimPrefix(name, "@")) {
				t.Errorf("%s %q = %+v", p, name, out)
			}
		}
		for _, name := range names.bad {
			_, err := e.svc.AdminOptOutSocialAccount(t.Context(), admin(t), ingest.OptOutInput{Platform: p, Handle: name})
			var pe *problem.Error
			if !errors.As(err, &pe) || pe.Status() != 422 || len(pe.Fields()) != 1 || pe.Fields()[0].Location != "body.handle" {
				t.Errorf("%s %q = %v, want 422 on body.handle", p, name, err)
			}
		}
	}
}

// TestOptOut_ListAndWithdraw: the list shows what was recorded, newest first,
// and how many sources each entry holds (none: perhaps mistyped). Taking one
// back deletes it and leaves everything as it was: the source paused, now an
// admin's to enable, its events hidden, now an admin's to restore. The audit
// record says why, never which account.
func TestOptOut_ListAndWithdraw(t *testing.T) {
	t.Parallel()
	s := newSocialEnv(t, ingest.Config{}, "robotik")
	ctx, a := t.Context(), admin(t)
	ev := s.storedEvent(t, &s.source.ID, 3, nil)
	s.optOut(t, ingest.PlatformInstagram, "robotik")
	s.clk.Advance(time.Hour)
	s.optOut(t, ingest.PlatformInstagram, "robotk")
	s.clk.Advance(time.Hour)
	s.optOut(t, ingest.PlatformMeetup, "robotik")

	first, err := s.svc.AdminListOptOuts(ctx, a, ingest.OptOutQuery{Limit: 2})
	if err != nil || len(first.Items) != 2 || first.Next == nil || first.Items[0].OptOut.Platform != ingest.PlatformMeetup ||
		first.Items[1].OptOut.Handle != "robotk" || first.Items[1].Sources != 0 {
		t.Fatalf("first page = %+v %v", first, err)
	}
	rest, err := s.svc.AdminListOptOuts(ctx, a, ingest.OptOutQuery{Limit: 2, After: first.Next})
	if err != nil || len(rest.Items) != 1 || rest.Next != nil || rest.Items[0].OptOut.Handle != "robotik" || rest.Items[0].Sources != 1 {
		t.Fatalf("second page = %+v %v", rest, err)
	}
	of, err := s.svc.AdminListOptOuts(ctx, a, ingest.OptOutQuery{Filter: ingest.OptOutFilter{Platform: ingest.PlatformInstagram}})
	if err != nil || len(of.Items) != 2 {
		t.Fatalf("of instagram = %+v %v", of, err)
	}
	_, err = s.svc.AdminListOptOuts(ctx, clubAdmin(s.club), ingest.OptOutQuery{})
	problemtest.WantErr(t, err, authz.ErrForbidden)

	in := ingest.WithdrawInput{Platform: ingest.PlatformInstagram, Handle: "@Robotik", Reason: ingest.WithdrawReturned}
	_, err = s.svc.AdminWithdrawOptOut(ctx, clubAdmin(s.club), in)
	problemtest.WantErr(t, err, authz.ErrForbidden)
	_, err = s.svc.AdminWithdrawOptOut(ctx, a, ingest.WithdrawInput{Platform: in.Platform, Handle: in.Handle, Reason: "x"})
	wantStatus(t, err, 422)
	before := len(s.audit.All())
	out, err := s.svc.AdminWithdrawOptOut(ctx, a, in)
	if err != nil || out.SourcesPaused != 1 || out.Handle != "robotik" {
		t.Fatalf("withdraw = %+v %v", out, err)
	}
	logged := s.audit.All()[before:]
	if len(logged) != 2 || logged[1].Reason != string(ingest.WithdrawReturned) || logged[1].Outcome != audit.Success ||
		logged[1].Metadata["withdrawn"] != true {
		t.Errorf("audit = %+v", logged)
	}
	for _, l := range logged {
		for k, v := range l.Metadata {
			if str, ok := v.(string); ok && strings.Contains(str, "robotik") {
				t.Errorf("the audit names the account: %s = %s", k, str)
			}
		}
	}
	_, err = s.svc.AdminWithdrawOptOut(ctx, a, in)
	problemtest.WantErr(t, err, ingest.ErrNotFound)

	src, _ := s.store.GetSource(ctx, s.source.ID)
	if src.Enabled || deref(src.PausedReason) != ingest.PausedAdmin || src.NextRunAt != nil {
		t.Errorf("source = %v %s %v", src.Enabled, deref(src.PausedReason), src.NextRunAt)
	}
	if e := s.event(t, ev.ID); e.Status != ingest.StatusHidden {
		t.Errorf("event = %s", e.Status)
	}
	if v, err := s.svc.AdminUpdateSource(ctx, a, s.source.ID, ingest.SourcePatch{Enabled: new(true)}); err != nil || !v.Source.Enabled {
		t.Errorf("enable = %v", err)
	}
	if _, err := s.svc.AdminSetEventStatus(ctx, a, ev.ID, ingest.StatusImported); err != nil {
		t.Errorf("restore = %v", err)
	}
}

// TestOptOut_WithdrawKeepsTheOther: a source two opt-outs hold (its own name,
// and the ID of the calendar whose page named it) stays held by the one left.
func TestOptOut_WithdrawKeepsTheOther(t *testing.T) {
	t.Parallel()
	e, uni, club := feedEnv(t)
	ctx := t.Context()
	calendar := e.lumaPage(t, uni, club, "/calendar/cal-AbC1", nil)
	child := e.lumaPage(t, uni, club, "/ornek-takvim", &calendar.ID)
	e.optOut(t, ingest.PlatformLuma, "cal-abc1")
	e.optOut(t, ingest.PlatformLuma, "ornek-takvim")
	out, err := e.svc.AdminWithdrawOptOut(ctx, admin(t), ingest.WithdrawInput{Platform: ingest.PlatformLuma, Handle: "cal-abc1",
		Reason: ingest.WithdrawMistyped})
	if err != nil || out.SourcesPaused != 1 {
		t.Fatalf("withdraw = %+v %v", out, err)
	}
	for id, want := range map[uuid.UUID]ingest.PausedReason{calendar.ID: ingest.PausedAdmin, child.ID: ingest.PausedOptOut} {
		if got, _ := e.store.GetSource(ctx, id); got.Enabled || deref(got.PausedReason) != want {
			t.Errorf("%s = %v %s, want %s", got.URL, got.Enabled, deref(got.PausedReason), want)
		}
	}
}

// leavingFeed is a feed during whose call something happens (during).
type leavingFeed struct {
	*ingest.FakeFeed
	during func()
}

func (f *leavingFeed) Recent(ctx context.Context, r ingest.FeedRequest) (ingest.FeedResult, error) {
	f.during()
	return f.FakeFeed.Recent(ctx, r)
}

// TestOptOut_KeepsItsPause: a run that fails after the opt-out came does not
// give the source another reason to be paused.
func TestOptOut_KeepsItsPause(t *testing.T) {
	t.Parallel()
	feed := &leavingFeed{FakeFeed: ingest.NewFakeFeed("fake")}
	s := newSocialEnvFeed(t, ingest.Config{FailLimit: 1}, "robotik", feed)
	feed.SetAccount("robotik", ingest.AccountNotFound)
	feed.during = func() { s.optOut(t, ingest.PlatformInstagram, "robotik") }
	s.poll(t)
	if src, _ := s.store.GetSource(t.Context(), s.source.ID); src.FailCount != 1 || deref(src.PausedReason) != ingest.PausedOptOut {
		t.Errorf("source = %d failures, %s", src.FailCount, deref(src.PausedReason))
	}
}

// linksAdapter stands for a page that names other pages.
type linksAdapter struct {
	links  []ingest.Link
	during func()
}

func (linksAdapter) Name() ingest.AdapterName { return ingest.AdapterHTMLPage }
func (linksAdapter) Kind() ingest.Kind        { return ingest.KindEvents }
func (linksAdapter) Accept() []string         { return []string{"text/html"} }
func (a linksAdapter) Parse(context.Context, ingest.Source, ingest.Page) (ingest.Parsed, error) {
	a.during()
	return ingest.Parsed{Links: a.links}, nil
}

// TestOptOut_NamedPages: a page adds no source of an account that opted out,
// nor any once its own account did.
func TestOptOut_NamedPages(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		handle string
		want   int // sources: the page and those it named
	}{"a page it names": {"cal-abc1", 2}, "its own, meanwhile": {"ornek-takvim", 1}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			page := &linksAdapter{links: []ingest.Link{{URL: "https://luma.com/calendar/cal-AbC1"}, {URL: "https://luma.com/x1y2z3"}}}
			e := newEnv(t, ingest.Config{SourceDefaultEnabled: true}, func(d *ingest.Deps) {
				d.Adapters = map[ingest.AdapterName]ingest.SourceAdapter{ingest.AdapterHTMLPage: page}
			})
			page.during = func() { e.optOut(t, ingest.PlatformLuma, c.handle) }
			uni := e.university(t, "ORNEK253", "Örnek Üniversitesi", "ornek253.example.org")
			src := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage,
				URL: "https://luma.com/ornek-takvim", UniversityID: uni.ID})
			e.fetch.Set(src.URL, ingest.Page{ContentType: "text/html", Body: []byte("x")})
			e.run(t)
			srcs, err := e.store.ListSources(t.Context(), ingest.SourceFilter{}, nil, 10)
			if err != nil || len(srcs) != c.want || len(e.runs(t, src.ID)) != 1 {
				t.Fatalf("sources = %+v %v", srcs, err)
			}
		})
	}
}
