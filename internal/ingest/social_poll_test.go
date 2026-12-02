package ingest_test

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/ingest"
	"koro/internal/platform/problem/problemtest"
)

// haikuPrice is the test price of the scripted model (micro-USD per million
// tokens: 0.10/0.50/0.125/0.01 USD).
var haikuPrice = ingest.Price{Input: 100_000, Output: 500_000, CacheWrite: 125_000, CacheRead: 10_000}

// socialEnv is the module with the social collection on: one Instagram
// feed (a fake), the scripted extractor (it may publish), a club of a new
// university and the club's account as a source.
type socialEnv struct {
	*env
	feed   *ingest.FakeFeed
	uni    directory.University
	club   uuid.UUID
	source ingest.Source
	mu     sync.Mutex
	script func(req ingest.DraftRequest) ([]ingest.DraftCandidate, error)
}

func newSocialEnv(t *testing.T, cfg ingest.Config, handle string, opts ...func(*ingest.Deps)) *socialEnv {
	t.Helper()
	feed := ingest.NewFakeFeed("fake")
	s := newSocialEnvFeed(t, cfg, handle, feed, opts...)
	s.feed = feed
	return s
}

// newSocialEnvFeed is socialEnv over any Instagram feed (BE-222: a chain);
// its feed field is nil.
func newSocialEnvFeed(t *testing.T, cfg ingest.Config, handle string, feed ingest.SocialFeed,
	opts ...func(*ingest.Deps)) *socialEnv {
	t.Helper()
	cfg.SocialEnabled = true
	if cfg.Prices == nil {
		cfg.Prices = map[string]ingest.Price{"claude-haiku-5-5": haikuPrice}
	}
	s := &socialEnv{}
	s.env = newEnv(t, cfg, append([]func(*ingest.Deps){func(d *ingest.Deps) {
		d.Social = map[ingest.Platform]ingest.SocialFeed{ingest.PlatformInstagram: feed}
	}}, opts...)...)
	s.ext.draftScript = func(req ingest.DraftRequest) (ingest.DraftExtraction, error) {
		s.mu.Lock()
		script := s.script
		s.mu.Unlock()
		x := ingest.DraftExtraction{ImagesRead: true, InputTokens: 1000, OutputTokens: 200, Model: "claude-haiku-5-5"}
		if script == nil {
			return x, nil
		}
		drafts, err := script(req)
		x.Drafts = drafts
		return x, err
	}
	s.uni = s.university(t, "SOC"+next(), "Sosyal Üniversitesi", "soc"+next()+".example.org")
	club, _, err := s.dir.ImportClub(t.Context(), directory.ImportedClub{UniversityID: s.uni.ID, Name: "Robotik Kulübü",
		Category: directory.CategoryTechnology, Job: "test"})
	if err != nil {
		t.Fatal(err)
	}
	s.club = club
	s.source = s.env.source(t, ingest.SourceInput{Kind: ingest.KindSocial, Adapter: ingest.AdapterInstagramPublic,
		URL: "https://www.instagram.com/" + handle + "/?igsh=abc", Label: "Robotik Kulübü", UniversityID: s.uni.ID,
		ClubOrgID: &club})
	return s
}

func (s *socialEnv) setScript(f func(req ingest.DraftRequest) ([]ingest.DraftCandidate, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.script = f
}

func (s *socialEnv) poll(t *testing.T) ingest.SocialResult {
	t.Helper()
	res, err := s.svc.RunSocialPoll(t.Context())
	if err != nil {
		t.Fatalf("RunSocialPoll: %v", err)
	}
	return res
}

func (s *socialEnv) events(t *testing.T) []ingest.ImportedEvent {
	t.Helper()
	evs, err := s.store.ListEvents(t.Context(), ingest.EventFilter{ClubOrgID: &s.club}, nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

// workshop is the extractor's answer for the workshop post: every field
// sure, the evidence a quote of the caption, the year written (BE-218's
// year rule: a caption without one waits for review).
func workshop(conf float64) ingest.DraftCandidate {
	return ingest.DraftCandidate{Title: "Yapay Zekâ Atölyesi", StartDate: "2026-11-14", StartTime: "18:00", YearStated: true,
		Location: "B-201", Category: "workshop", Evidence: "Yapay Zekâ Atölyesi 14 Kasım 2026 18:00'de B-201'de",
		Confidence: ingest.DraftConfidence{Title: conf, Start: conf, Location: conf, Summary: conf, Category: conf}}
}

const workshopCaption = "Yapay Zekâ Atölyesi 14 Kasım 2026 18:00'de B-201'de! Herkes davetli.\nKayıt: https://forms.gle/AbC123xyz"

// TestSocialPoll_PublishesAQuotedEventOnce (BE-221; R-006 §4.5–4.7, Q-82,
// Q-76): an account's new post with a date in its caption goes to the
// extractor as masked text read on the post's date; the event, quoted and
// sure enough (field confidences × the provider's trust ≥ 0.75), is public
// at once as an Instagram event of the club with the post's link, time and
// sign-up form; the provider's run and the model's call are both in the
// usage ledger; the run is ok, the cursor is kept (no provider hint: one
// is kept only for an account a chain's earlier link cannot read, BE-222).
// The same post read again costs no call; an edited caption is read again.
func TestSocialPoll_PublishesAQuotedEventOnce(t *testing.T) {
	t.Parallel()
	s := newSocialEnv(t, ingest.Config{}, "Robotik_Kulubu")
	posted := t0.Add(-2 * time.Hour)
	s.feed.SetCost(2300)
	s.feed.SetAccount("robotik_kulubu", ingest.AccountOK, igPost("CODE1", posted, workshopCaption))
	s.setScript(func(ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
		return []ingest.DraftCandidate{workshop(0.95)}, nil
	})
	if deref(s.source.Handle) != "robotik_kulubu" || s.source.URL != "https://www.instagram.com/robotik_kulubu/" ||
		s.source.IntervalSeconds != 6*3600 {
		t.Fatalf("source = %+v", s.source)
	}
	res := s.poll(t)
	if res.Accounts != 1 || res.Posts != 1 || res.Calls != 1 || res.Stopped != "" {
		t.Fatalf("poll = %+v", res)
	}
	reqs := s.feed.Requests()
	if len(reqs) != 1 || reqs[0].Accounts[0].Handle != "robotik_kulubu" ||
		!reqs[0].Accounts[0].Since.Equal(t0.Add(-45*24*time.Hour)) {
		t.Fatalf("feed requests = %+v", reqs)
	}
	if len(s.ext.drafts) != 1 || len(s.ext.drafts[0].Images) != 0 ||
		s.ext.drafts[0].Today.Format(time.DateOnly) != "2026-11-11" || s.ext.drafts[0].Club != "Robotik Kulübü" {
		t.Fatalf("draft request = %+v", s.ext.drafts)
	}
	evs := s.events(t)
	if len(evs) != 1 {
		t.Fatalf("events = %d", len(evs))
	}
	e := evs[0]
	if e.Status != ingest.StatusImported || e.SourceKind != ingest.SourceKindInstagram ||
		deref(e.SourceHandle) != "robotik_kulubu" || e.SourcePublishedAt == nil || !e.SourcePublishedAt.Equal(posted) ||
		e.SourceURL != "https://www.instagram.com/p/CODE1/" || deref(e.RegistrationURL) != "https://forms.gle/AbC123xyz" ||
		e.Confidence != 0.81 || deref(e.LocationText) != "B-201" || e.Category != "workshop" {
		t.Fatalf("event = %+v", e)
	}
	// 1000 input + 200 output tokens of haiku = 200 micro-USD; the run 2300.
	totals, err := s.store.UsageSince(t.Context(), t0.Add(-time.Hour))
	if err != nil || totals.Calls != 2 || totals.CostUSDMicros != 2500 {
		t.Fatalf("usage = %+v %v", totals, err)
	}
	runs := s.runs(t, s.source.ID)
	if len(runs) != 1 || runs[0].Outcome != ingest.OutcomeOK || runs[0].Found != 1 || runs[0].Created != 1 ||
		runs[0].InputTokens != 1000 {
		t.Fatalf("runs = %+v", runs)
	}
	got, _ := s.store.GetSource(t.Context(), s.source.ID)
	if got.CursorAt == nil || !got.CursorAt.Equal(posted) || got.ProviderHint != nil || got.FailCount != 0 {
		t.Fatalf("source after = %+v", got)
	}

	// The account pins it: read again, unchanged, no call.
	pinned := igPost("CODE1", posted, workshopCaption)
	pinned.Pinned = true
	s.feed.SetAccount("robotik_kulubu", ingest.AccountOK, pinned)
	s.clk.Advance(7 * time.Hour)
	if res := s.poll(t); res.Accounts != 1 || res.Calls != 0 || res.Posts != 0 {
		t.Fatalf("second poll = %+v", res)
	}
	// An edited caption is read again; the event is the same row.
	pinned.Caption = workshopCaption + "\nYer değişmedi."
	s.feed.SetAccount("robotik_kulubu", ingest.AccountOK, pinned)
	s.clk.Advance(7 * time.Hour)
	if res := s.poll(t); res.Calls != 1 || res.Posts != 1 {
		t.Fatalf("edited poll = %+v", res)
	}
	if evs := s.events(t); len(evs) != 1 {
		t.Fatalf("events after the edit = %d", len(evs))
	}
}

// TestSocialPoll_HoldsWhatCannotBeChecked (Q-82, R-006 §4.7): an event the
// extractor is less sure of (0.8 × 0.85 < 0.75) and one read from a poster
// alone (its words are not in the caption) wait for review; a caption
// without an event signal never reaches the model; a poster is read only
// from the platform's CDN, in memory, when the caption gives no date.
func TestSocialPoll_HoldsWhatCannotBeChecked(t *testing.T) {
	t.Parallel()
	s := newSocialEnv(t, ingest.Config{SocialImages: true}, "robotik")
	img := "https://scontent-ist1-1.cdninstagram.com/v/poster.jpg"
	s.fetch.Set(img, ingest.Page{ContentType: "image/jpeg", Body: []byte("jpeg bytes")})
	unsure := igPost("UNSURE", t0.Add(-3*time.Hour), workshopCaption)
	poster := igPost("POSTER", t0.Add(-2*time.Hour), "Yeni atölyemiz geliyor, detaylar afişte!")
	poster.ImageURLs = []string{img, "https://evil.example.org/x.jpg"}
	thanks := igPost("THANKS", t0.Add(-time.Hour), "Dünkü buluşmaya katılan herkese teşekkürler, harika bir akşamdı arkadaşlar!")
	s.feed.SetAccount("robotik", ingest.AccountOK, unsure, poster, thanks)
	s.setScript(func(req ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
		if len(req.Images) > 0 {
			c := workshop(0.99)
			c.Title, c.StartDate, c.Evidence = "Robot Kol Atölyesi", "2026-11-20", "ROBOT KOL ATÖLYESİ 20 KASIM 18:00"
			c.Location = ""
			return []ingest.DraftCandidate{c}, nil
		}
		return []ingest.DraftCandidate{workshop(0.8)}, nil
	})
	if res := s.poll(t); res.Calls != 2 || res.Posts != 3 {
		t.Fatalf("poll = %+v", res)
	}
	for _, f := range s.fetch.Fetched() {
		if strings.Contains(f, "evil.example.org") {
			t.Fatal("an image off the platform CDN was fetched")
		}
	}
	var withImages int
	for _, d := range s.ext.drafts {
		if len(d.Images) == 1 && d.Images[0].MediaType == "image/jpeg" {
			withImages++
		}
		if strings.Contains(d.Text, "teşekkürler") {
			t.Fatal("a post without an event signal reached the model")
		}
	}
	if withImages != 1 {
		t.Fatalf("poster calls = %d", withImages)
	}
	evs := s.events(t)
	if len(evs) != 2 {
		t.Fatalf("events = %+v", evs)
	}
	// BE-233's reasons: the unsure one is under the threshold; the
	// poster's fails the evidence check (its yearless date takes the
	// post's year at full confidence).
	want := map[string][]string{
		"Yapay Zekâ Atölyesi": {string(ingest.ReviewLowConfidence)},
		"Robot Kol Atölyesi":  {string(ingest.ReviewEvidenceIncomplete)},
	}
	for _, e := range evs {
		if e.Status != ingest.StatusPendingReview || !slices.Equal([]string(e.ReviewReasons), want[e.Title]) {
			t.Errorf("%q = %s %v, want pending_review %v", e.Title, e.Status, e.ReviewReasons, want[e.Title])
		}
	}
}

// TestSocialPoll_MergesTheSameEventAcrossChannels (R-006 §4.6): the event a
// club's site gave is the event its Instagram post announces: one row, the
// post added as another source, the missing place filled, the status kept;
// another event of the club the same day is a row of its own.
func TestSocialPoll_MergesTheSameEventAcrossChannels(t *testing.T) {
	t.Parallel()
	s := newSocialEnv(t, ingest.Config{}, "robotik")
	ctx := t.Context()
	site := s.env.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage,
		URL: "https://robotik.example.org/etkinlikler", UniversityID: s.uni.ID, ClubOrgID: &s.club, Enabled: new(false)})
	loc, _ := time.LoadLocation("Europe/Istanbul")
	start := time.Date(2026, 11, 14, 18, 30, 0, 0, loc)
	web := importedEvent(s.uni.ID, &s.club, start.UTC())
	web.Title, web.SourceID, web.ExpiresAt = "Yapay Zeka Atölyesi 2026", &site.ID, start.Add(8*24*time.Hour)
	if err := s.store.InsertEvent(ctx, web); err != nil {
		t.Fatal(err)
	}
	other := "Satranç Turnuvası 14 Kasım 10:00'da kantinde. Yapay Zekâ Atölyesi 14 Kasım 2026 18:00'de B-201'de"
	s.feed.SetAccount("robotik", ingest.AccountOK, igPost("MERGE", t0.Add(-time.Hour), other))
	s.setScript(func(ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
		chess := workshop(0.95)
		chess.Title, chess.StartTime, chess.Location, chess.Category = "Satranç Turnuvası", "10:00", "kantin", "competition"
		chess.Evidence = "Satranç Turnuvası 14 Kasım 10:00'da kantinde"
		return []ingest.DraftCandidate{workshop(0.95), chess}, nil
	})
	if res := s.poll(t); res.Posts != 1 {
		t.Fatalf("poll = %+v", res)
	}
	evs := s.events(t)
	if len(evs) != 2 {
		t.Fatalf("events = %+v", evs)
	}
	got, err := s.store.GetEvent(ctx, web.ID)
	if err != nil || got.Title != web.Title || deref(got.LocationText) != "B-201" || got.Status != ingest.StatusImported {
		t.Fatalf("merged = %+v %v", got, err)
	}
	srcs, err := s.store.ListEventSources(ctx, web.ID)
	if err != nil || len(srcs) != 1 || srcs[0].SourceID != s.source.ID || srcs[0].URL != "https://www.instagram.com/p/MERGE/" {
		t.Fatalf("other sources = %+v %v", srcs, err)
	}
	runs := s.runs(t, s.source.ID)
	if runs[0].Created != 1 || runs[0].Updated != 1 {
		t.Fatalf("run = %+v", runs[0])
	}
}

// TestSocialPoll_SpendCapFailsClosed (Q-76): at the month's cap the poll
// asks no provider and the pipeline sends no page to the model (spend_cap,
// not the source's fault, the page read again later); a cap reached by a
// call stops the poll before the next post, whose account keeps its cursor
// before it.
func TestSocialPoll_SpendCapFailsClosed(t *testing.T) {
	t.Parallel()
	s := newSocialEnv(t, ingest.Config{MonthlySpendCap: 300}, "robotik")
	ctx := t.Context()
	first := igPost("FIRST", t0.Add(-3*time.Hour), workshopCaption)
	second := igPost("SECOND", t0.Add(-2*time.Hour), "Satranç Turnuvası 15 Kasım 10:00'da")
	s.feed.SetAccount("robotik", ingest.AccountOK, first, second)
	s.setScript(func(ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
		return []ingest.DraftCandidate{workshop(0.95)}, nil
	})
	// 200 micro-USD a call; the provider is free: the first call spends 200,
	// the second would pass 300.
	s.feed.SetCost(150)
	res := s.poll(t)
	if res.Stopped != "spend_cap" || res.Calls != 1 || res.Posts != 1 {
		t.Fatalf("poll = %+v", res)
	}
	got, _ := s.store.GetSource(ctx, s.source.ID)
	runs := s.runs(t, s.source.ID)
	if got.CursorAt == nil || !got.CursorAt.Equal(first.PostedAt) || got.FailCount != 0 ||
		runs[0].Outcome != ingest.OutcomeExtractError || deref(runs[0].ErrorCode) != "spend_cap" {
		t.Fatalf("after the cap: source %+v run %+v", got, runs[0])
	}
	calls := len(s.feed.Requests())
	s.clk.Advance(7 * time.Hour)
	if res := s.poll(t); res.Stopped != "spend_cap" || len(s.feed.Requests()) != calls {
		t.Fatalf("over the cap = %+v, provider calls %d → %d", res, calls, len(s.feed.Requests()))
	}
	pageURL := "https://etkinlik.soc.example.org/takvim"
	s.fetch.Set(pageURL, ingest.Page{ContentType: "text/html",
		Body: []byte("<html><body><h1>Etkinlikler</h1><p>Kariyer Günü 20 Kasım 2026 14:00 Konferans Salonu</p></body></html>")})
	page := s.env.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage, URL: pageURL,
		UniversityID: s.uni.ID})
	before := s.ext.count()
	s.run(t)
	if prs := s.runs(t, page.ID); len(prs) != 1 || deref(prs[0].ErrorCode) != "spend_cap" || s.ext.count() != before {
		t.Fatalf("page runs = %+v, extractor calls %d → %d", prs, before, s.ext.count())
	}
	if p, _ := s.store.GetSource(ctx, page.ID); p.FailCount != 0 {
		t.Fatalf("the cap counted as the page's failure: %d", p.FailCount)
	}
}

// TestSocialPoll_FailsClosedWithoutTheLanguageModel (saha testi B-03): the
// development extractor or none at all: no provider is asked.
func TestSocialPoll_FailsClosedWithoutTheLanguageModel(t *testing.T) {
	t.Parallel()
	for _, x := range []ingest.Extractor{ingest.FakeExtractor{}, nil} {
		feed := ingest.NewFakeFeed("fake")
		e := newEnv(t, ingest.Config{SocialEnabled: true}, func(d *ingest.Deps) {
			d.Extractor = x
			d.Social = map[ingest.Platform]ingest.SocialFeed{ingest.PlatformInstagram: feed}
		})
		res, err := e.svc.RunSocialPoll(t.Context())
		if err != nil || res.Stopped != "extractor_off" || len(feed.Requests()) != 0 {
			t.Fatalf("%T: poll = %+v %v, requests %d", x, res, err, len(feed.Requests()))
		}
	}
	e := newEnv(t, ingest.Config{})
	if res, err := e.svc.RunSocialPoll(t.Context()); err != nil || res.Stopped != "off" {
		t.Fatalf("off = %+v %v", res, err)
	}
}

// TestSocialPoll_AccountsAndProviderFailures: a missing or private account
// is the source's failure (it pauses after INGEST_FAIL_LIMIT polls); a
// provider down is not.
func TestSocialPoll_AccountsAndProviderFailures(t *testing.T) {
	t.Parallel()
	s := newSocialEnv(t, ingest.Config{FailLimit: 2}, "gone")
	s.poll(t)
	got, _ := s.store.GetSource(t.Context(), s.source.ID)
	if runs := s.runs(t, s.source.ID); runs[0].Outcome != ingest.OutcomeHTTPError ||
		deref(runs[0].ErrorCode) != "account_not_found" || got.FailCount != 1 {
		t.Fatalf("not found: run %+v, fails %d", runs[0], got.FailCount)
	}
	s.feed.Fail(errors.New("provider down"))
	s.clk.Advance(7 * time.Hour)
	s.poll(t)
	got, _ = s.store.GetSource(t.Context(), s.source.ID)
	if runs := s.runs(t, s.source.ID); deref(runs[0].ErrorCode) != "provider" || got.FailCount != 1 || !got.Enabled {
		t.Fatalf("provider down: run %+v, source %+v", runs[0], got)
	}
	s.feed.Fail(nil)
	s.clk.Advance(7 * time.Hour)
	s.poll(t)
	got, _ = s.store.GetSource(t.Context(), s.source.ID)
	if got.Enabled || deref(got.PausedReason) != ingest.PausedFailures {
		t.Fatalf("after two misses = %+v", got)
	}
}

// TestSocialSources_CreateAndOptOut (R-006 §4.4, §4.8): a social source is
// a club's profile URL (its account read from it); not a club's, a post's
// link or another platform's is refused; an opt-out pauses the account's
// sources for good, hides their events and keeps the account out: it is
// never polled, enabled or added again.
func TestSocialSources_CreateAndOptOut(t *testing.T) {
	t.Parallel()
	s := newSocialEnv(t, ingest.Config{}, "robotik")
	ctx := t.Context()
	a := admin(t)
	for _, in := range []ingest.SourceInput{
		{Kind: ingest.KindSocial, Adapter: ingest.AdapterInstagramPublic, URL: "https://www.instagram.com/baska/",
			Label: "x", UniversityID: s.uni.ID},
		{Kind: ingest.KindSocial, Adapter: ingest.AdapterInstagramPublic, URL: "https://www.instagram.com/p/Cx1/",
			Label: "x", UniversityID: s.uni.ID, ClubOrgID: &s.club},
		{Kind: ingest.KindSocial, Adapter: ingest.AdapterInstagramPublic, URL: "https://x.com/robotik",
			Label: "x", UniversityID: s.uni.ID, ClubOrgID: &s.club},
	} {
		if _, err := s.svc.AdminCreateSource(ctx, a, in); err == nil {
			t.Errorf("created %s without a club or an account", in.URL)
		}
	}
	if _, err := s.svc.AdminCreateSource(ctx, a, ingest.SourceInput{Kind: ingest.KindSocial,
		Adapter: ingest.AdapterInstagramPublic, URL: "https://instagram.com/Robotik", Label: "x", UniversityID: s.uni.ID,
		ClubOrgID: &s.club}); !errors.Is(err, ingest.ErrSourceExists) {
		t.Fatalf("the same account again = %v", err)
	}
	pub := importedEvent(s.uni.ID, &s.club, t0.Add(72*time.Hour))
	pub.SourceID = &s.source.ID
	if err := s.store.InsertEvent(ctx, pub); err != nil {
		t.Fatal(err)
	}
	if err := s.store.UpsertSocialPost(ctx, ingest.SocialPostRow{Platform: ingest.PlatformInstagram, ExternalID: "OPT1",
		SourceID: s.source.ID, PostedAt: t0, CaptionSHA256: fp("c"), ProcessedAt: t0, Outcome: ingest.PostImported}); err != nil {
		t.Fatal(err)
	}
	problemtest.WantErr(t, func() error {
		_, err := s.svc.AdminOptOutSocialAccount(ctx, clubAdmin(s.club), ingest.OptOutInput{Platform: "instagram", Handle: "robotik"})
		return err
	}(), authz.ErrForbidden)
	out, err := s.svc.AdminOptOutSocialAccount(ctx, a, ingest.OptOutInput{Platform: ingest.PlatformInstagram, Handle: "@Robotik"})
	if err != nil || !out.Created || out.SourcesPaused != 1 || out.EventsHidden != 1 || out.Handle != "robotik" {
		t.Fatalf("opt-out = %+v %v", out, err)
	}
	if again, err := s.svc.AdminOptOutSocialAccount(ctx, a, ingest.OptOutInput{Platform: ingest.PlatformInstagram,
		Handle: "robotik"}); err != nil || again.Created || again.SourcesPaused != 0 {
		t.Fatalf("opt-out again = %+v %v", again, err)
	}
	got, _ := s.store.GetSource(ctx, s.source.ID)
	if got.Enabled || deref(got.PausedReason) != ingest.PausedOptOut {
		t.Fatalf("source = %+v", got)
	}
	if e, _ := s.store.GetEvent(ctx, pub.ID); e.Status != ingest.StatusHidden {
		t.Fatalf("event = %s", e.Status)
	}
	if seen, _ := s.store.SeenSocialPosts(ctx, ingest.PlatformInstagram, []string{"OPT1"}); len(seen) != 0 {
		t.Fatal("the opted-out account's processed posts were kept")
	}
	problemtest.WantErr(t, func() error {
		_, err := s.svc.AdminUpdateSource(ctx, a, s.source.ID, ingest.SourcePatch{Enabled: new(true)})
		return err
	}(), ingest.ErrAccountOptedOut)
	problemtest.WantErr(t, func() error {
		_, err := s.svc.AdminCreateSource(ctx, a, ingest.SourceInput{Kind: ingest.KindSocial,
			Adapter: ingest.AdapterInstagramPublic, URL: "https://www.instagram.com/robotik/", Label: "x",
			UniversityID: s.uni.ID, ClubOrgID: &s.club})
		return err
	}(), ingest.ErrAccountOptedOut)
	s.clk.Advance(7 * time.Hour)
	if s.poll(t); len(s.feed.Requests()) != 0 {
		t.Fatal("an opted-out account was polled")
	}
}
