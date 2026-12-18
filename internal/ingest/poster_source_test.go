package ingest_test

import (
	"errors"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/files"
	"koro/internal/ingest"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/outbox"
)

// The account a poster was copied from (BE-257): an event read from a club's
// own site may show the poster of the club's Instagram post about it.

// siteEvent stores the workshop of workshopCaption as the club's own site
// lists it; edit changes it first (nil: nothing).
func (p *posterEnv) siteEvent(t *testing.T, edit func(*ingest.ImportedEvent)) ingest.ImportedEvent {
	t.Helper()
	site := src(p.uni.ID, ingest.KindEvents, ingest.AdapterHTMLPage)
	site.ClubOrgID = &p.club
	if _, _, err := p.store.InsertSource(t.Context(), site); err != nil {
		t.Fatal(err)
	}
	return p.storedEvent(t, &site.ID, 0, func(e *ingest.ImportedEvent) {
		e.Title, e.StartsAt = "Yapay Zekâ Atölyesi", time.Date(2026, 11, 14, 15, 0, 0, 0, time.UTC)
		e.ExpiresAt = e.StartsAt.Add(7 * 24 * time.Hour)
		if edit != nil {
			edit(e)
		}
	})
}

// postWithPoster polls the account's post about the workshop, image included.
func (p *posterEnv) postWithPoster(t *testing.T) {
	t.Helper()
	post := igPost("POST"+next(), t0.Add(-time.Hour), workshopCaption)
	post.ImageURLs = []string{p.img}
	p.feed.SetAccount("robotik", ingest.AccountOK, post)
	p.poll(t)
}

// scanned lets files scan a poster and returns the key of its public copy ("" none).
func (p *posterEnv) scanned(t *testing.T, id uuid.UUID) string {
	t.Helper()
	reg := outbox.NewRegistry()
	p.fileMod.Subscribe(reg)
	ev, err := domainevent.New(domainevent.FileUploaded{FileID: id}, "file", id)
	if err != nil {
		t.Fatal(err)
	}
	for _, sub := range reg.For(domainevent.TopicFileUploaded) {
		if err := sub.Handle(t.Context(), ev); err != nil {
			t.Fatal(err)
		}
	}
	f, err := p.fs.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return deref(f.PublicKey)
}

// noPoster checks that e is as it was, without a poster, and that no object of
// any file is left: neither the original nor the public copy.
func (p *posterEnv) noPoster(t *testing.T, e ingest.ImportedEvent) {
	t.Helper()
	got := p.event(t, e.ID)
	if got.ImageFileID != nil || got.Status != e.Status || got.Title != e.Title {
		t.Errorf("event = %s %q, poster %v", got.Status, got.Title, got.ImageFileID)
	}
	if n := p.objects.Len(); n != 0 {
		t.Errorf("%d objects of posters left", n)
	}
}

// TestPosterSource_OptOut: the account's opt-out takes its poster off the event
// the club's site lists, the public copy too; the event stays public. Taking
// the opt-out back brings nothing.
func TestPosterSource_OptOut(t *testing.T) {
	t.Parallel()
	p := newPosterEnv(t, ingest.Config{})
	e := p.siteEvent(t, nil)
	p.postWithPoster(t)
	shown := p.only(t)
	if deref(shown.ImageSourceID) != p.source.ID || deref(shown.SourceID) != deref(e.SourceID) {
		t.Fatalf("event of %v with a poster of %v, want the site's with the account's", shown.SourceID, shown.ImageSourceID)
	}
	f := p.posterOf(t, shown)
	key := p.scanned(t, f.ID)
	if _, _, _, ok := p.objects.Object(posterMedia.Bucket, key); !ok {
		t.Fatalf("no public copy of the poster (%q)", key)
	}

	if out := p.optOut(t, ingest.PlatformInstagram, "robotik"); out.EventsHidden != 0 || out.SourcesPaused != 1 {
		t.Errorf("opt-out = %+v", out)
	}
	p.gone(t, f.ID)
	p.noPoster(t, e)

	if _, err := p.svc.AdminWithdrawOptOut(t.Context(), admin(t), ingest.WithdrawInput{Platform: ingest.PlatformInstagram,
		Handle: "robotik", Reason: ingest.WithdrawMistyped}); err != nil {
		t.Fatal(err)
	}
	p.poll(t)
	p.noPoster(t, e)
}

// TestPosterSource_OptOutDuringTheCopy: the opt-out comes while the poster is
// being copied, after the post merged into the site's event: the copy is
// dropped instead of linked.
func TestPosterSource_OptOutDuringTheCopy(t *testing.T) {
	t.Parallel()
	p := newPosterEnv(t, ingest.Config{})
	e := p.siteEvent(t, nil)
	p.during = func() { p.optOut(t, ingest.PlatformInstagram, "robotik") }
	p.postWithPoster(t)
	if p.fetches() != 1 {
		t.Fatalf("downloads = %d, want 1", p.fetches())
	}
	p.noPoster(t, e)
}

// poster stores a poster of source for e (nil: of an unknown one).
func (p *posterEnv) poster(t *testing.T, e ingest.ImportedEvent, source *uuid.UUID) uuid.UUID {
	t.Helper()
	a := authz.SystemActor(ingest.SocialPollJobName)
	id, err := p.files.PutFetched(t.Context(), a, files.FetchedFile{Purpose: files.PurposeIngestPoster, Name: "poster", Content: posterJPEG(t)})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.files.Attach(t.Context(), a, id, files.Owner{Module: "ingest", EntityID: e.ID, Purpose: files.PurposeIngestPoster}); err != nil {
		t.Fatal(err)
	}
	if err := p.store.SetEventImage(t.Context(), e.ID, &id, source, nil); err != nil {
		t.Fatal(err)
	}
	return id
}

// posterEvents are events of the club's site with a poster each.
type posterEvents struct {
	ended, promoted, unknown, other ingest.ImportedEvent
	another                         uuid.UUID // the other account's source
}

// posterEvents stores one event that is over, one the club made its own and one
// whose poster came from nobody knows where, and one with the poster of the
// club's X account; the first two show the Instagram account's.
func (p *posterEnv) posterEvents(t *testing.T) posterEvents {
	t.Helper()
	x := p.env.source(t, ingest.SourceInput{Kind: ingest.KindSocial, Adapter: ingest.AdapterXPublic, URL: "https://x.com/robotik",
		UniversityID: p.uni.ID, ClubOrgID: &p.club})
	draft := uuid.NewV7()
	out := posterEvents{
		ended:    p.storedEvent(t, nil, -2, nil),
		promoted: p.storedEvent(t, nil, 3, func(e *ingest.ImportedEvent) { e.Status, e.PromotedEventID = ingest.StatusPromoted, &draft }),
		unknown:  p.storedEvent(t, nil, 4, nil),
		other:    p.storedEvent(t, nil, 5, nil),
		another:  x.ID,
	}
	p.poster(t, out.ended, &p.source.ID)
	p.poster(t, out.promoted, &p.source.ID)
	p.poster(t, out.unknown, nil)
	p.poster(t, out.other, &x.ID)
	return out
}

// keeps checks which of the events still show a poster.
func (p *posterEnv) keeps(t *testing.T, want map[string]bool, evs posterEvents) {
	t.Helper()
	left := 0
	for name, e := range map[string]ingest.ImportedEvent{"ended": evs.ended, "promoted": evs.promoted, "unknown": evs.unknown, "other": evs.other} {
		got := p.event(t, e.ID)
		if got.Status != e.Status || (got.ImageFileID != nil) != want[name] {
			t.Errorf("%s event = %s, poster %v, want kept %v", name, got.Status, got.ImageFileID, want[name])
		}
		if want[name] {
			p.posterOf(t, got)
			left++
		}
	}
	if n := p.objects.Len(); n != left {
		t.Errorf("%d objects of posters left, want %d", n, left)
	}
}

// TestPosterSource_OptOutTakesEveryCopy: the account's posters go whatever
// became of their events (over, made the club's own), and so does one nobody
// knows the origin of; another account's stays. The audit says how many.
func TestPosterSource_OptOutTakesEveryCopy(t *testing.T) {
	t.Parallel()
	p := newPosterEnv(t, ingest.Config{})
	evs := p.posterEvents(t)
	p.keeps(t, map[string]bool{"ended": true, "promoted": true, "unknown": true, "other": true}, evs)
	p.optOut(t, ingest.PlatformInstagram, "robotik")
	p.keeps(t, map[string]bool{"other": true}, evs)
	logged := p.audit.All()
	if last := logged[len(logged)-1]; last.Metadata["posters_deleted"] != 3 {
		t.Errorf("audit = %+v", last)
	}
	// The other account leaves too: nothing is left.
	p.optOut(t, ingest.PlatformX, "robotik")
	p.keeps(t, nil, evs)
}

// TestPosterSource_PurgeDropsTheUnknown: the nightly purge deletes a poster
// whose origin is not known (a row older than 000207, a source that is gone),
// and no other before its event's retention ends.
func TestPosterSource_PurgeDropsTheUnknown(t *testing.T) {
	t.Parallel()
	p := newPosterEnv(t, ingest.Config{})
	evs := p.posterEvents(t)
	if err := p.mod.PurgeForTest(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.keeps(t, map[string]bool{"ended": true, "promoted": true, "other": true}, evs)
	p.clk.Advance(evs.ended.ExpiresAt.Sub(p.clk.Now()) + time.Hour)
	if err := p.mod.PurgeForTest(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := p.store.GetEvent(t.Context(), evs.ended.ID); !errors.Is(err, ingest.ErrNoRow) || p.objects.Len() != 2 {
		t.Errorf("after the retention: event %v, %d objects", err, p.objects.Len())
	}
}

// TestPosterSource_EventChangesHands: the account's own event becomes the
// site's, whose change it followed last (BE-250, applied). The poster is still
// the account's: its opt-out takes it and leaves the event.
func TestPosterSource_EventChangesHands(t *testing.T) {
	t.Parallel()
	p := newPosterEnv(t, ingest.Config{})
	p.postWithPoster(t)
	e := p.only(t)
	p.posterOf(t, e)
	site := src(p.uni.ID, ingest.KindEvents, ingest.AdapterHTMLPage)
	if _, _, err := p.store.InsertSource(t.Context(), site); err != nil {
		t.Fatal(err)
	}
	e.SourceID, e.SourceKind, e.SourceHandle, e.Title = &site.ID, ingest.SourceKindWeb, nil, "Yapay Zekâ Atölyesi 2"
	if err := p.store.UpdateEvent(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	p.optOut(t, ingest.PlatformInstagram, "robotik")
	p.noPoster(t, e)
}
