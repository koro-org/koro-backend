package ingest_test

import (
	"testing"
	"time"
	"uuid"

	"koro/internal/ingest"
	"koro/internal/platform/problem/problemtest"
)

// A post two accounts share (BE-260, shared_posts.go): Instagram shows a
// collaboration on both accounts' pages, so a post of one account is read from
// the other's source too. Here "robotik" is the account read and sharedOwner
// the one the post belongs to.
const sharedOwner = "ortak_kulup"

// share puts a post of sharedOwner about the workshop, with an image, on the
// page of "robotik", beside its own posts.
func (p *posterEnv) share(own ...ingest.SocialPost) ingest.SocialPost {
	post := igPost("SHARED"+next(), t0.Add(-2*time.Hour), workshopCaption)
	post.Owner, post.ImageURLs = "@Ortak_Kulup", []string{p.img}
	p.feed.SetAccount("robotik", ingest.AccountOK, append(own, post)...)
	return post
}

// chess makes the extractor read the chess tournament of chessPost, and the
// workshop of any other post.
func (p *posterEnv) chess() {
	p.setScript(func(req ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
		c := workshop(0.95)
		if req.Text == chessCaption {
			c.Title, c.StartDate, c.StartTime, c.Category = "Satranç Turnuvası", "2026-11-15", "10:00", "competition"
			c.Evidence = "Satranç Turnuvası 15 Kasım 2026 10:00'da B-201'de"
		}
		return []ingest.DraftCandidate{c}, nil
	})
}

const chessCaption = "Satranç Turnuvası 15 Kasım 2026 10:00'da B-201'de!"

func chessPost() ingest.SocialPost { return igPost("CHESS"+next(), t0.Add(-time.Hour), chessCaption) }

// untouched checks that nothing of the shared post is left: one event, the
// account's own tournament, public; no object of a poster; no key of the post.
func (p *posterEnv) untouched(t *testing.T, post ingest.SocialPost) {
	t.Helper()
	if e := p.only(t); e.Title != "Satranç Turnuvası" || e.Status != ingest.StatusImported || e.OwnerKey != nil {
		t.Errorf("event = %s %q, owner key %x", e.Status, e.Title, e.OwnerKey)
	}
	if n := p.objects.Len(); n != 0 {
		t.Errorf("%d objects of posters left", n)
	}
	seen, err := p.store.SeenSocialPosts(t.Context(), ingest.PlatformInstagram, []string{post.ExternalID})
	if err != nil || len(seen) != 0 {
		t.Errorf("the post's key was kept: %v %v", seen, err)
	}
}

// runsOn checks that the account's own source is still read.
func (p *posterEnv) runsOn(t *testing.T) ingest.Source {
	t.Helper()
	src, err := p.store.GetSource(t.Context(), p.source.ID)
	if err != nil || !src.Enabled || src.PausedReason != nil {
		t.Errorf("the account's source = %v %s, %v", src.Enabled, deref(src.PausedReason), err)
	}
	return src
}

// TestSharedPost_OwnerLeft: a post of an account that opted out is not read on
// another account's page: no language model, no image, no event, no trace. The
// page's own posts are read, and the cursor passes the post (a paid provider
// is not asked for it again).
func TestSharedPost_OwnerLeft(t *testing.T) {
	t.Parallel()
	p := newPosterEnv(t, ingest.Config{})
	p.chess()
	p.optOut(t, ingest.PlatformInstagram, sharedOwner)
	post := p.share(chessPost())
	if res := p.poll(t); res.Calls != 1 || res.Posts != 1 || p.fetches() != 0 {
		t.Errorf("poll = %+v, %d downloads", res, p.fetches())
	}
	p.untouched(t, post)
	p.runsOn(t)

	p.clk.Advance(7 * time.Hour)
	late := p.share()
	late.PostedAt = p.clk.Now().Add(-time.Hour).Truncate(time.Microsecond)
	p.feed.SetAccount("robotik", ingest.AccountOK, late)
	if res := p.poll(t); res.Calls != 0 || res.Posts != 0 {
		t.Errorf("a page with the owner's post alone = %+v", res)
	}
	if src := p.runsOn(t); src.CursorAt == nil || !src.CursorAt.Equal(late.PostedAt) {
		t.Errorf("cursor = %v, want %v", src.CursorAt, late.PostedAt)
	}
}

// TestSharedPost_OwnerLeavesLater: the owner opts out after its post was read
// on another account's page. The event is hidden and its poster deleted, and
// no admin brings it back while the opt-out stands; the other account's source
// runs on and its own event stays.
func TestSharedPost_OwnerLeavesLater(t *testing.T) {
	t.Parallel()
	p := newPosterEnv(t, ingest.Config{})
	p.chess()
	p.share(chessPost())
	p.poll(t)
	evs := p.events(t) // by start: the workshop, the tournament
	if len(evs) != 2 || evs[0].OwnerKey == nil || evs[1].OwnerKey != nil {
		t.Fatalf("events = %+v", evs)
	}
	shared, own := evs[0], evs[1]
	p.posterOf(t, shared)

	// Another account of that name, on another platform, is somebody else.
	if out := p.optOut(t, ingest.PlatformX, sharedOwner); out.EventsHidden != 0 || p.event(t, shared.ID).ImageFileID == nil {
		t.Fatalf("opt-out on X = %+v", out)
	}
	if out := p.optOut(t, ingest.PlatformInstagram, sharedOwner); out.EventsHidden != 1 || out.SourcesPaused != 0 {
		t.Errorf("opt-out = %+v", out)
	}
	got := p.event(t, shared.ID)
	if got.Status != ingest.StatusHidden || deref(got.HiddenReason) != ingest.HiddenByRequest || got.ImageFileID != nil || got.ImageOwnerKey != nil {
		t.Errorf("shared event = %s %s, poster %v", got.Status, deref(got.HiddenReason), got.ImageFileID)
	}
	if e := p.event(t, own.ID); e.Status != ingest.StatusImported || p.objects.Len() != 0 {
		t.Errorf("own event = %s, %d objects of posters left", e.Status, p.objects.Len())
	}
	p.runsOn(t)
	logged := p.audit.All()
	if m := logged[len(logged)-1].Metadata; m["shared_events_hidden"] != 1 || m["posters_deleted"] != 1 {
		t.Errorf("audit = %+v", m)
	}

	_, err := p.svc.AdminSetEventStatus(t.Context(), admin(t), shared.ID, ingest.StatusImported)
	problemtest.WantErr(t, err, ingest.ErrAccountOptedOut)
	if _, err := p.svc.AdminWithdrawOptOut(t.Context(), admin(t), ingest.WithdrawInput{Platform: ingest.PlatformInstagram,
		Handle: sharedOwner, Reason: ingest.WithdrawMistyped}); err != nil {
		t.Fatal(err)
	}
	if e := p.event(t, shared.ID); e.Status != ingest.StatusHidden {
		t.Errorf("after the withdrawal = %s", e.Status)
	}
	if _, err := p.svc.AdminSetEventStatus(t.Context(), admin(t), shared.ID, ingest.StatusImported); err != nil {
		t.Errorf("restore after the withdrawal = %v", err)
	}
}

// TestSharedPost_OwnerLeavesDuringTheRun: the owner opts out while the language
// model reads its post: nothing of it is stored, and the account's next post is
// read all the same.
func TestSharedPost_OwnerLeavesDuringTheRun(t *testing.T) {
	t.Parallel()
	p := newPosterEnv(t, ingest.Config{})
	p.chess()
	read := p.script
	p.setScript(func(req ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
		if req.Text != chessCaption {
			p.optOut(t, ingest.PlatformInstagram, sharedOwner)
		}
		return read(req)
	})
	post := p.share(chessPost())
	if res := p.poll(t); res.Calls != 2 || p.fetches() != 0 {
		t.Errorf("poll = %+v, %d downloads", res, p.fetches())
	}
	p.untouched(t, post)
	p.runsOn(t)
}

// TestSharedPost_PosterOfAnothersEvent: the shared post gave its poster to the
// event the club's site lists. The owner's opt-out, whenever it comes, takes
// the poster and leaves the event; nothing there names the post.
func TestSharedPost_PosterOfAnothersEvent(t *testing.T) {
	t.Parallel()
	for _, during := range []bool{false, true} {
		p := newPosterEnv(t, ingest.Config{})
		e := p.siteEvent(t, nil)
		if during {
			p.during = func() { p.optOut(t, ingest.PlatformInstagram, sharedOwner) }
		}
		p.share()
		p.poll(t)
		if p.fetches() != 1 {
			t.Fatalf("downloads = %d, want 1", p.fetches())
		}
		if !during {
			if got := p.only(t); got.OwnerKey != nil || got.ImageOwnerKey == nil {
				t.Errorf("event of %x with a poster of %x, want the site's with the owner's", got.OwnerKey, got.ImageOwnerKey)
			}
			p.posterOf(t, p.only(t))
			if out := p.optOut(t, ingest.PlatformInstagram, sharedOwner); out.EventsHidden != 0 || out.SourcesPaused != 0 {
				t.Errorf("opt-out = %+v", out)
			}
		}
		p.noPoster(t, e)
		seen, err := p.store.ListEventSources(t.Context(), e.ID)
		if err != nil || len(seen) != 1 || seen[0].SourceID != p.source.ID || seen[0].URL != p.source.URL {
			t.Errorf("sightings = %+v %v, want the account's page", seen, err)
		}
	}
}

// TestSharedPost_PartnerLeft: an account the post is shared with opted out, its
// owner did not: the owner's page is read and its post stays, whether the
// partner leaves before or after. Nobody asks who the partners are.
func TestSharedPost_PartnerLeft(t *testing.T) {
	t.Parallel()
	for _, before := range []bool{true, false} {
		p := newPosterEnv(t, ingest.Config{})
		if before {
			p.optOut(t, ingest.PlatformInstagram, sharedOwner)
		}
		post := p.share()
		post.Owner = "robotik"
		p.feed.SetAccount("robotik", ingest.AccountOK, post)
		p.poll(t)
		if !before {
			p.optOut(t, ingest.PlatformInstagram, sharedOwner)
		}
		e := p.only(t)
		if e.Status != ingest.StatusImported || e.OwnerKey != nil || e.ImageOwnerKey != nil {
			t.Errorf("event = %s, owner keys %x %x", e.Status, e.OwnerKey, e.ImageOwnerKey)
		}
		p.posterOf(t, e)
	}
}

// TestSharedPost_TheReaderLeaves: the account on whose page the post was read
// opts out: what came from its page goes, as for its own posts.
func TestSharedPost_TheReaderLeaves(t *testing.T) {
	t.Parallel()
	p := newPosterEnv(t, ingest.Config{})
	p.share()
	p.poll(t)
	if out := p.optOut(t, ingest.PlatformInstagram, "robotik"); out.EventsHidden != 1 || out.SourcesPaused != 1 {
		t.Errorf("opt-out = %+v", out)
	}
	if e := p.only(t); e.Status != ingest.StatusHidden || e.ImageFileID != nil || p.objects.Len() != 0 {
		t.Errorf("event = %s, poster %v", e.Status, e.ImageFileID)
	}
}

// TestSharedPost_EventFollowsItsPost: when another post changes the event, the
// event is that post's: it goes with that one's owner, and with no other's.
func TestSharedPost_EventFollowsItsPost(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ first, then, want string }{
		"the owner's, then its own": {sharedOwner, "", string(ingest.StatusPendingReview)},
		"its own, then the owner's": {"", sharedOwner, string(ingest.StatusHidden)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPosterEnv(t, ingest.Config{})
			post := igPost("FIRST", t0.Add(-time.Hour), workshopCaption)
			post.Owner = c.first
			p.feed.SetAccount("robotik", ingest.AccountOK, post)
			p.poll(t)
			const later = "Yapay Zekâ Atölyesi 14 Kasım 2026 19:00'da B-201'de!"
			p.setScript(func(ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
				d := workshop(0.95)
				d.StartTime, d.Evidence = "19:00", "Yapay Zekâ Atölyesi 14 Kasım 2026 19:00'da B-201'de"
				return []ingest.DraftCandidate{d}, nil
			})
			then := igPost("THEN", t0, later)
			then.Owner = c.then
			p.feed.SetAccount("robotik", ingest.AccountOK, then)
			p.clk.Advance(7 * time.Hour)
			p.poll(t)
			p.want(t, "changed", "Yapay Zekâ Atölyesi|11-14 19:00|B-201|pending_review:unverified_club,source_changed")
			p.optOut(t, ingest.PlatformInstagram, sharedOwner)
			if e := p.only(t); string(e.Status) != c.want {
				t.Errorf("event = %s, want %s", e.Status, c.want)
			}
		})
	}
}

// TestSharedPost_OverApify: the owner is Apify's ownerUsername: an item found
// through the page of another account is kept from the model, and one read
// before is found when its owner leaves.
func TestSharedPost_OverApify(t *testing.T) {
	t.Parallel()
	for _, before := range []bool{true, false} {
		srv := newFakeApify(t)
		p := newPosterEnv(t, ingest.Config{}, func(d *ingest.Deps) {
			d.Social = map[ingest.Platform]ingest.SocialFeed{ingest.PlatformInstagram: newApifyFeed(t, srv, 0)}
		})
		if before {
			p.optOut(t, ingest.PlatformInstagram, sharedOwner)
		}
		srv.set("robotik", ingest.AccountOK, p.share())
		if res := p.poll(t); (res.Calls == 0) != before {
			t.Errorf("owner left before: %v, poll = %+v", before, res)
		}
		if before {
			if evs := p.events(t); len(evs) != 0 {
				t.Errorf("events = %+v", evs)
			}
			continue
		}
		p.posterOf(t, p.only(t))
		p.optOut(t, ingest.PlatformInstagram, sharedOwner)
		if e := p.only(t); e.Status != ingest.StatusHidden || e.ImageFileID != nil || p.objects.Len() != 0 {
			t.Errorf("event = %s, poster %v", e.Status, e.ImageFileID)
		}
	}
}

// sourceIDs are IDs in the order of SharedEventSources.
func sourceIDs(a, b uuid.UUID) []uuid.UUID {
	if a.Compare(b) > 0 {
		return []uuid.UUID{b, a}
	}
	return []uuid.UUID{a, b}
}
