package ingest_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/audit/audittest"
	"koro/internal/directory"
	"koro/internal/ingest"
)

// Whose club a shared post's event is (BE-261, shared_club.go). "robotik" and
// sharedOwner are accounts of two clubs; a post of sharedOwner is on both
// pages.

// moveAudit runs moved inside the transaction that gives an event to another
// club, once its audit record is written.
type moveAudit struct {
	*audittest.Recorder
	moved func()
}

func (a moveAudit) Log(ctx context.Context, e audit.Event) error {
	if _, ok := e.Metadata["club_org_id_to"]; ok {
		a.moved()
	}
	return a.Recorder.Log(ctx, e)
}

// sharedClubEnv is posterEnv with the club of sharedOwner, whose account is no
// source until addOwner.
type sharedClubEnv struct {
	*posterEnv
	ownerClub uuid.UUID
	owner     ingest.Source
	post      ingest.SocialPost
}

func newSharedClubEnv(t *testing.T, opts ...func(*ingest.Deps)) *sharedClubEnv {
	t.Helper()
	p := &sharedClubEnv{posterEnv: newPosterEnv(t, ingest.Config{}, opts...)}
	club, _, err := p.dir.ImportClub(t.Context(), directory.ImportedClub{UniversityID: p.uni.ID, Name: "Ortak Kulüp",
		Category: directory.CategoryTechnology, Job: "test"})
	if err != nil {
		t.Fatal(err)
	}
	p.ownerClub = club
	p.chess()
	p.post = p.share()
	p.feed.SetAccount(sharedOwner, ingest.AccountOK, p.post)
	return p
}

// addOwner makes sharedOwner's account a source of its club.
func (p *sharedClubEnv) addOwner(t *testing.T) {
	t.Helper()
	p.owner = p.env.source(t, ingest.SourceInput{Kind: ingest.KindSocial, Adapter: ingest.AdapterInstagramPublic,
		URL: "https://www.instagram.com/" + sharedOwner + "/", Label: "Ortak Kulüp", UniversityID: p.uni.ID, ClubOrgID: &p.ownerClub})
}

// due makes one source due now and the other not, so that the next poll reads
// that page alone.
func (p *sharedClubEnv) due(t *testing.T, only ingest.Source) {
	t.Helper()
	for _, id := range []uuid.UUID{p.source.ID, p.owner.ID} {
		src, err := p.store.GetSource(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		at := p.clk.Now().Add(-time.Minute)
		if id != only.ID {
			at = p.clk.Now().Add(time.Hour)
		}
		src.NextRunAt = &at
		if err := p.store.UpdateSource(t.Context(), src); err != nil {
			t.Fatal(err)
		}
	}
}

func (p *sharedClubEnv) of(t *testing.T, club uuid.UUID) []ingest.ImportedEvent {
	t.Helper()
	evs, err := p.store.ListEvents(t.Context(), ingest.EventFilter{ClubOrgID: &club}, nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

// ownersEvent checks that the shared post's event is the owner's: its club, its
// source, its poster, and that the partner's club has none. It returns it.
func (p *sharedClubEnv) ownersEvent(t *testing.T, st ingest.Status, reasons ...string) ingest.ImportedEvent {
	t.Helper()
	evs := p.of(t, p.ownerClub)
	if len(evs) != 1 {
		t.Fatalf("events of the owner's club = %+v", evs)
	}
	e := evs[0]
	if e.Status != st || !slices.Equal([]string(e.ReviewReasons), reasons) {
		t.Errorf("event = %s %v, want %s %v", e.Status, e.ReviewReasons, st, reasons)
	}
	if deref(e.SourceID) != p.owner.ID || deref(e.SourceHandle) != sharedOwner || e.OwnerKey != nil ||
		e.SourceURL != p.post.Permalink || e.UniversityID != p.uni.ID {
		t.Errorf("event of %v @%s at %s, owner key %x", e.SourceID, deref(e.SourceHandle), e.SourceURL, e.OwnerKey)
	}
	if e.ImageFileID == nil || deref(e.ImageSourceID) != p.owner.ID || e.ImageOwnerKey != nil {
		t.Fatalf("poster %v of %v, owner key %x", e.ImageFileID, e.ImageSourceID, e.ImageOwnerKey)
	}
	if f, err := p.fs.Get(t.Context(), *e.ImageFileID); err != nil || deref(f.AttachedEntityID) != e.ID {
		t.Errorf("poster file of %v %v", f.AttachedEntityID, err)
	}
	for _, x := range p.of(t, p.club) {
		if x.Status == ingest.StatusImported || x.Status == ingest.StatusPendingReview {
			t.Errorf("the partner's club lists %q (%s)", x.Title, x.Status)
		}
	}
	return e
}

// seenBy checks that the partner's page is the only other place e was seen at.
func (p *sharedClubEnv) seenBy(t *testing.T, e ingest.ImportedEvent, partner bool) {
	t.Helper()
	seen, err := p.store.ListEventSources(t.Context(), e.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !partner && len(seen) != 0 ||
		partner && (len(seen) != 1 || seen[0].SourceID != p.source.ID || seen[0].URL != p.source.URL) {
		t.Errorf("sightings = %+v, want the partner's page: %v", seen, partner)
	}
}

// TestSharedClub_OwnerIsASource: whichever page is read first, or both in one
// call, the event is the owner's club's, from one call of the language model
// and one download; the partner keeps that it saw it, at its own page.
func TestSharedClub_OwnerIsASource(t *testing.T) {
	t.Parallel()
	for _, first := range []string{"partner", "owner", "one call", "one call, owner first"} {
		t.Run(first, func(t *testing.T) {
			t.Parallel()
			p := newSharedClubEnv(t)
			p.addOwner(t)
			order := map[string][]ingest.Source{"partner": {p.source, p.owner}, "owner": {p.owner, p.source}}[first]
			calls := 0
			for _, src := range order {
				p.due(t, src)
				calls += p.poll(t).Calls
			}
			if order == nil {
				if first != "one call" {
					due := p.clk.Now().Add(-time.Hour)
					p.owner.NextRunAt = &due
					if err := p.store.UpdateSource(t.Context(), p.owner); err != nil {
						t.Fatal(err)
					}
				}
				calls = p.poll(t).Calls
			}
			if calls != 1 || p.fetches() != 1 {
				t.Errorf("%d calls, %d downloads, want one of each", calls, p.fetches())
			}
			p.seenBy(t, p.ownersEvent(t, ingest.StatusImported), true)
		})
	}
}

// TestSharedClub_OwnerIsNoSource: whose event it is is not known: it is not
// listed as the partner's, but waits for a platform admin.
func TestSharedClub_OwnerIsNoSource(t *testing.T) {
	t.Parallel()
	p := newSharedClubEnv(t)
	p.poll(t)
	e := p.only(t)
	if e.Status != ingest.StatusPendingReview || strings.Join(e.ReviewReasons, ",") != "unverified_club" || e.OwnerKey == nil {
		t.Errorf("event = %s %v, owner key %x", e.Status, e.ReviewReasons, e.OwnerKey)
	}
	p.posterOf(t, e)
}

// TestSharedClub_OwnerAddedLater: the owner's account becomes a source after
// the partner's page gave the event.
func TestSharedClub_OwnerAddedLater(t *testing.T) {
	t.Parallel()
	p := newSharedClubEnv(t)
	p.poll(t)
	was := p.only(t)
	p.addOwner(t)
	p.due(t, p.owner)
	if res := p.poll(t); res.Calls != 0 || p.fetches() != 1 {
		t.Errorf("poll = %+v, %d downloads, want no second reading", res, p.fetches())
	}
	e := p.ownersEvent(t, ingest.StatusImported)
	if e.ID != was.ID || deref(e.ImageFileID) != deref(was.ImageFileID) {
		t.Errorf("event %v with poster %v, want %v with %v", e.ID, e.ImageFileID, was.ID, was.ImageFileID)
	}
	p.seenBy(t, e, true)
}

// TestSharedClub_OwnerIsOff: the owner's source is paused, whatever the reason,
// when the partner's page gives the post: the event is not lost, nor listed
// under the wrong club, nor public at once. Switched on again, the source finds
// nothing new to pay for.
func TestSharedClub_OwnerIsOff(t *testing.T) {
	t.Parallel()
	for _, why := range []ingest.PausedReason{ingest.PausedAdmin, ingest.PausedFailures, ingest.PausedClaimed} {
		t.Run(string(why), func(t *testing.T) {
			t.Parallel()
			p := newSharedClubEnv(t)
			p.addOwner(t)
			off := p.owner
			off.Enabled, off.PausedReason, off.NextRunAt = false, &why, nil
			if err := p.store.UpdateSource(t.Context(), off); err != nil {
				t.Fatal(err)
			}
			p.poll(t)
			p.seenBy(t, p.ownersEvent(t, ingest.StatusPendingReview, "unverified_club"), true)
			if src, err := p.store.GetSource(t.Context(), off.ID); err != nil || src.Enabled || deref(src.PausedReason) != why || !src.ClubVerified {
				t.Errorf("the owner's source = %+v %v", src, err)
			}
			if _, err := p.svc.AdminUpdateSource(t.Context(), admin(t), off.ID, ingest.SourcePatch{Enabled: on()}); err != nil {
				t.Fatal(err)
			}
			if res := p.poll(t); res.Accounts != 1 || res.Calls != 0 || p.fetches() != 1 {
				t.Errorf("poll = %+v, %d downloads", res, p.fetches())
			}
			p.ownersEvent(t, ingest.StatusPendingReview, "unverified_club")
		})
	}
}

// TestSharedClub_TakenOverFollowsItsPost: an edit of the post changes the event
// that moved (BE-250), it does not add another; the partner's page alone shows
// the edit here.
func TestSharedClub_TakenOverFollowsItsPost(t *testing.T) {
	t.Parallel()
	p := newSharedClubEnv(t)
	p.poll(t)
	p.addOwner(t)
	p.due(t, p.owner)
	p.poll(t)
	e := p.ownersEvent(t, ingest.StatusImported)

	p.setScript(func(ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
		d := workshop(0.95)
		d.StartDate, d.Evidence = "2026-11-16", "Yapay Zekâ Atölyesi 16 Kasım 2026 18:00'de B-201'de"
		return []ingest.DraftCandidate{d}, nil
	})
	edited := p.post
	edited.Caption, edited.Pinned = strings.Replace(workshopCaption, "14 Kasım", "16 Kasım", 1), true
	p.feed.SetAccount("robotik", ingest.AccountOK, edited)
	p.due(t, p.source)
	if res := p.poll(t); res.Calls != 1 {
		t.Errorf("poll = %+v", res)
	}
	p.want(t, "edited", "Yapay Zekâ Atölyesi|11-16 18:00|B-201|imported")
	if got := p.event(t, e.ID); deref(got.ClubOrgID) != p.ownerClub || deref(got.SourceID) != p.owner.ID || got.OwnerKey != nil {
		t.Errorf("event = club %v, source %v, owner key %x", got.ClubOrgID, got.SourceID, got.OwnerKey)
	}
}

// TestSharedClub_TakenOverReasons: the club's reasons are the new club's: an
// event an admin approved under the partner's club waits again when nobody
// verified the owner's account, and one whose facts were in doubt still waits.
func TestSharedClub_TakenOverReasons(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		approve, verified bool
		conf              float64
		want              ingest.Status
		reasons           []string
	}{
		"approved":                   {true, true, 0.95, ingest.StatusImported, nil},
		"approved, not verified":     {true, false, 0.95, ingest.StatusPendingReview, []string{"unverified_club"}},
		"doubtful":                   {false, true, 0.75, ingest.StatusPendingReview, []string{"low_confidence"}},
		"doubtful, approved":         {true, true, 0.75, ingest.StatusImported, []string{"low_confidence"}},
		"not approved, not verified": {false, false, 0.95, ingest.StatusPendingReview, []string{"unverified_club"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newSharedClubEnv(t)
			p.setScript(func(ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
				return []ingest.DraftCandidate{workshop(c.conf)}, nil
			})
			p.poll(t)
			was := p.only(t)
			if c.approve {
				if _, err := p.svc.AdminApproveImportedEvent(t.Context(), admin(t), was.ID); err != nil {
					t.Fatal(err)
				}
			}
			key := p.scanned(t, *was.ImageFileID)
			if c.verified {
				p.addOwner(t)
			} else { // a bulk import's name match
				p.owner = socialSource(p.uni.ID, p.ownerClub, sharedOwner)
				p.owner.Enabled, p.owner.ClubVerified = true, false
				if _, _, err := p.store.InsertSource(t.Context(), p.owner); err != nil {
					t.Fatal(err)
				}
			}
			p.due(t, p.owner)
			p.poll(t)
			e := p.ownersEvent(t, c.want, c.reasons...)
			f, err := p.fs.Get(t.Context(), *e.ImageFileID)
			if err != nil || (f.PublicKey != nil) != (c.want == ingest.StatusImported) {
				t.Errorf("public copy = %q (was %q) %v, event %s", deref(f.PublicKey), key, err, e.Status)
			}
			if last := p.audit.All()[len(p.audit.All())-1]; last.Metadata["club_org_id_to"] != p.ownerClub.String() {
				t.Errorf("audit = %+v", last)
			}
		})
	}
}

// TestSharedClub_TakenOverOntoKnown: the owner's club lists the event already:
// that one stays alone, seen by both accounts.
func TestSharedClub_TakenOverOntoKnown(t *testing.T) {
	t.Parallel()
	p := newSharedClubEnv(t)
	p.poll(t)
	was := p.only(t)
	known := p.siteEvent(t, func(e *ingest.ImportedEvent) { e.ClubOrgID = &p.ownerClub })
	p.addOwner(t)
	p.due(t, p.owner)
	if res := p.poll(t); res.Calls != 0 {
		t.Errorf("poll = %+v", res)
	}
	if evs := p.of(t, p.ownerClub); len(evs) != 1 || evs[0].ID != known.ID || evs[0].Status != ingest.StatusImported {
		t.Fatalf("events of the owner's club = %+v", evs)
	}
	if e := p.event(t, was.ID); e.Status != ingest.StatusHidden || deref(e.HiddenReason) != ingest.HiddenBySource {
		t.Errorf("the partner's copy = %s %s", e.Status, deref(e.HiddenReason))
	}
	seen, err := p.store.ListEventSources(t.Context(), known.ID)
	if err != nil || len(seen) != 2 {
		t.Fatalf("sightings = %+v %v", seen, err)
	}
	for _, s := range seen {
		if want := map[uuid.UUID]string{p.source.ID: p.source.URL, p.owner.ID: p.post.Permalink}[s.SourceID]; s.URL != want {
			t.Errorf("sighting of %v at %s, want %s", s.SourceID, s.URL, want)
		}
	}
}

// TestSharedClub_DecidedStays: what somebody decided on the partner's event is
// never touched. A decision about the club lets the owner's club have its own,
// once; one about the event does not.
func TestSharedClub_DecidedStays(t *testing.T) {
	t.Parallel()
	status := func(st ingest.Status) func(*testing.T, *sharedClubEnv, uuid.UUID) {
		return func(t *testing.T, p *sharedClubEnv, id uuid.UUID) {
			t.Helper()
			if _, err := p.svc.AdminSetEventStatus(t.Context(), admin(t), id, st); err != nil {
				t.Fatal(err)
			}
		}
	}
	reject := func(why ingest.RejectReason) func(*testing.T, *sharedClubEnv, uuid.UUID) {
		return func(t *testing.T, p *sharedClubEnv, id uuid.UUID) {
			t.Helper()
			if _, err := p.svc.AdminRejectImportedEvent(t.Context(), admin(t), id, why); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, c := range map[string]struct {
		decide func(*testing.T, *sharedClubEnv, uuid.UUID)
		again  bool
	}{
		"draft of the club": {func(t *testing.T, p *sharedClubEnv, id uuid.UUID) {
			t.Helper()
			status(ingest.StatusImported)(t, p, id)
			if _, err := p.svc.PromoteSuggestion(t.Context(), clubAdmin(p.club), p.club, id); err != nil {
				t.Fatal(err)
			}
		}, true},
		"declined by the club": {func(t *testing.T, p *sharedClubEnv, id uuid.UUID) {
			t.Helper()
			status(ingest.StatusImported)(t, p, id)
			if err := p.svc.RejectSuggestion(t.Context(), clubAdmin(p.club), p.club, id); err != nil {
				t.Fatal(err)
			}
		}, true},
		"wrong club":      {reject(ingest.RejectWrongClub), true},
		"not an event":    {reject(ingest.RejectNotAnEvent), false},
		"hidden by admin": {status(ingest.StatusHidden), false},
		"removal request": {func(t *testing.T, p *sharedClubEnv, id uuid.UUID) {
			t.Helper()
			status(ingest.StatusImported)(t, p, id)
			if err := p.svc.RequestRemoval(t.Context(), admin(t), id, ingest.RemovalPersonalData); err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newSharedClubEnv(t)
			p.poll(t)
			c.decide(t, p, p.only(t).ID)
			was := p.only(t)
			p.post.Owner, p.post.Pinned = sharedOwner, true
			p.feed.SetAccount(sharedOwner, ingest.AccountOK, p.post)
			p.addOwner(t)
			p.due(t, p.owner)
			calls := p.poll(t).Calls
			for range 2 { // pinned: read at every poll, paid for once
				p.due(t, p.owner)
				if res := p.poll(t); res.Calls != 0 || res.Accounts != 1 {
					t.Errorf("a later poll = %+v", res)
				}
			}
			if now := p.only(t); now.Status != was.Status || deref(now.ClubOrgID) != p.club || deref(now.SourceID) != p.source.ID ||
				deref(now.PromotedEventID) != deref(was.PromotedEventID) || deref(now.RejectReason) != deref(was.RejectReason) {
				t.Errorf("decided event = %+v, was %+v", now, was)
			}
			if !c.again {
				if evs := p.of(t, p.ownerClub); len(evs) != 0 || calls != 0 {
					t.Errorf("%d calls, events of the owner's club = %+v", calls, evs)
				}
				return
			}
			if calls != 1 {
				t.Errorf("%d calls, want one", calls)
			}
			p.ownersEvent(t, ingest.StatusImported)
		})
	}
}

// TestSharedClub_MergedBefore: the shared post merged into the event the
// partner's own site lists. That event is the partner's; the owner's club gets
// its own when its account is read.
func TestSharedClub_MergedBefore(t *testing.T) {
	t.Parallel()
	p := newSharedClubEnv(t)
	site := p.siteEvent(t, nil)
	p.poll(t)
	p.post.Owner = sharedOwner
	p.feed.SetAccount(sharedOwner, ingest.AccountOK, p.post)
	p.addOwner(t)
	p.due(t, p.owner)
	if res := p.poll(t); res.Calls != 1 {
		t.Errorf("poll = %+v", res)
	}
	if e := p.only(t); e.ID != site.ID || e.Status != ingest.StatusImported || deref(e.SourceID) != deref(site.SourceID) {
		t.Errorf("the partner's event = %+v", e)
	}
	if evs := p.of(t, p.ownerClub); len(evs) != 1 || evs[0].Status != ingest.StatusImported || deref(evs[0].SourceID) != p.owner.ID {
		t.Errorf("events of the owner's club = %+v", evs)
	}
}

// TestSharedClub_OwnPostAfterTheMove: the partner's own post about the event was
// merged into the one that moved. Its edit is the partner's news: it gives its
// club an event and does not touch the owner's.
func TestSharedClub_OwnPostAfterTheMove(t *testing.T) {
	t.Parallel()
	p := newSharedClubEnv(t)
	own := igPost("OWN", t0.Add(-time.Hour), workshopCaption)
	own.Pinned = true
	p.feed.SetAccount("robotik", ingest.AccountOK, p.post, own)
	p.poll(t)
	p.only(t)
	p.addOwner(t)
	p.due(t, p.owner)
	p.poll(t)
	e := p.ownersEvent(t, ingest.StatusImported)

	own.Caption = strings.Replace(workshopCaption, "18:00'de", "19:00'da", 1)
	p.setScript(func(ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
		d := workshop(0.95)
		d.StartTime, d.Evidence = "19:00", "Yapay Zekâ Atölyesi 14 Kasım 2026 19:00'da B-201'de"
		return []ingest.DraftCandidate{d}, nil
	})
	p.feed.SetAccount("robotik", ingest.AccountOK, own)
	p.due(t, p.source)
	p.poll(t)
	if got := p.event(t, e.ID); !got.StartsAt.Equal(e.StartsAt) || deref(got.SourceID) != p.owner.ID || got.Status != ingest.StatusImported {
		t.Errorf("the owner's event = %+v", got)
	}
	if got := p.only(t); deref(got.SourceID) != p.source.ID || got.Status != ingest.StatusImported || got.StartsAt.Equal(e.StartsAt) {
		t.Errorf("the partner's event = %+v", got)
	}
}

// TestSharedClub_TwoEvents: a post with two events moves with both, and each
// follows the post.
func TestSharedClub_TwoEvents(t *testing.T) {
	t.Parallel()
	p := newSharedClubEnv(t)
	both := func(ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
		c := workshop(0.95)
		c.Title, c.StartDate, c.Evidence = "Yapay Zekâ Paneli", "2026-11-15", "Yapay Zekâ Paneli 15 Kasım 2026 18:00'de B-201'de"
		return []ingest.DraftCandidate{workshop(0.95), c}, nil
	}
	p.setScript(both)
	p.post.Caption, p.post.Pinned = workshopCaption+"\nYapay Zekâ Paneli 15 Kasım 2026 18:00'de B-201'de!", true
	p.feed.SetAccount("robotik", ingest.AccountOK, p.post)
	p.feed.SetAccount(sharedOwner, ingest.AccountOK, p.post)
	p.poll(t)
	if evs := p.events(t); len(evs) != 2 {
		t.Fatalf("events = %+v", evs)
	}
	p.addOwner(t)
	p.due(t, p.owner)
	if res := p.poll(t); res.Calls != 0 {
		t.Errorf("poll = %+v", res)
	}
	p.post.Caption += "\nGörüşmek üzere."
	p.feed.SetAccount(sharedOwner, ingest.AccountOK, p.post)
	p.due(t, p.owner)
	p.poll(t)
	evs := p.of(t, p.ownerClub)
	if len(evs) != 2 || len(p.events(t)) != 0 {
		t.Fatalf("events = %+v", p.all(t))
	}
	recs, err := p.store.SourceRecords(t.Context(), p.owner.ID)
	if err != nil || len(recs) != 2 {
		t.Errorf("records of the owner = %+v %v", recs, err)
	}
	for _, e := range evs {
		if e.Status != ingest.StatusImported {
			t.Errorf("event = %s %v", e.Status, e.ReviewReasons)
		}
		p.seenBy(t, e, true)
	}
}

// TestSharedClub_OptOuts: the rules of BE-260 over the owner's source: the
// partner's opt-out leaves the owner's event and poster and takes only its own
// sighting; the owner's takes the event, also while the post is read.
func TestSharedClub_OptOuts(t *testing.T) {
	t.Parallel()
	t.Run("the partner, later", func(t *testing.T) {
		t.Parallel()
		for _, late := range []bool{false, true} { // late: the event was taken over
			p := newSharedClubEnv(t)
			if late {
				p.poll(t)
			}
			p.addOwner(t)
			p.poll(t)
			if out := p.optOut(t, ingest.PlatformInstagram, "robotik"); out.EventsHidden != 0 || out.SourcesPaused != 1 {
				t.Errorf("opt-out = %+v", out)
			}
			p.seenBy(t, p.ownersEvent(t, ingest.StatusImported), false)
		}
	})
	t.Run("the partner, during the run", func(t *testing.T) {
		t.Parallel()
		p := newSharedClubEnv(t)
		p.addOwner(t)
		own := chessPost()
		p.feed.SetAccount("robotik", ingest.AccountOK, p.post, own)
		read := p.script
		p.setScript(func(req ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
			p.optOut(t, ingest.PlatformInstagram, "robotik")
			return read(req)
		})
		p.due(t, p.source)
		if res := p.poll(t); res.Calls != 1 {
			t.Errorf("poll = %+v, want the partner's next post left", res)
		}
		p.seenBy(t, p.ownersEvent(t, ingest.StatusImported), false)
	})
	t.Run("the owner, later", func(t *testing.T) {
		t.Parallel()
		for _, late := range []bool{false, true} {
			p := newSharedClubEnv(t)
			if late {
				p.poll(t)
			}
			p.addOwner(t)
			p.poll(t)
			if out := p.optOut(t, ingest.PlatformInstagram, sharedOwner); out.EventsHidden != 1 || out.SourcesPaused != 1 {
				t.Errorf("opt-out = %+v", out)
			}
			evs := p.of(t, p.ownerClub)
			if len(evs) != 1 || evs[0].Status != ingest.StatusHidden || evs[0].ImageFileID != nil || p.objects.Len() != 0 {
				t.Errorf("events = %+v", evs)
			}
			if rows, err := p.store.SeenSocialPosts(t.Context(), ingest.PlatformInstagram, []string{p.post.ExternalID}); err != nil || len(rows) != 0 {
				t.Errorf("the post's key was kept: %+v %v", rows, err)
			}
			p.runsOn(t)
		}
	})
	t.Run("the owner, during the run", func(t *testing.T) {
		t.Parallel()
		p := newSharedClubEnv(t)
		p.addOwner(t)
		p.feed.SetAccount("robotik", ingest.AccountOK, p.post, chessPost())
		read := p.script
		p.setScript(func(req ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
			if req.Text != chessCaption {
				p.optOut(t, ingest.PlatformInstagram, sharedOwner)
			}
			return read(req)
		})
		p.due(t, p.source)
		p.poll(t)
		p.untouched(t, p.post)
		if evs := p.of(t, p.ownerClub); len(evs) != 0 {
			t.Errorf("events = %+v", evs)
		}
	})
	t.Run("the owner, before the move", func(t *testing.T) {
		t.Parallel()
		p := newSharedClubEnv(t)
		p.poll(t)
		p.addOwner(t)
		p.optOut(t, ingest.PlatformInstagram, sharedOwner)
		p.poll(t)
		if e := p.only(t); e.Status != ingest.StatusHidden || len(p.of(t, p.ownerClub)) != 0 {
			t.Errorf("event = %s", e.Status)
		}
	})
}

// TestSharedClub_OverApify: both accounts in one run of the scraper, which
// finds the post on both pages.
func TestSharedClub_OverApify(t *testing.T) {
	t.Parallel()
	srv := newFakeApify(t)
	p := &sharedClubEnv{posterEnv: newPosterEnv(t, ingest.Config{}, func(d *ingest.Deps) {
		d.Social = map[ingest.Platform]ingest.SocialFeed{ingest.PlatformInstagram: newApifyFeed(t, srv, 0)}
	})}
	club, _, err := p.dir.ImportClub(t.Context(), directory.ImportedClub{UniversityID: p.uni.ID, Name: "Ortak Kulüp",
		Category: directory.CategoryTechnology, Job: "test"})
	if err != nil {
		t.Fatal(err)
	}
	p.ownerClub = club
	p.addOwner(t)
	p.post = p.share()
	srv.set("robotik", ingest.AccountOK, p.post)
	srv.set(sharedOwner, ingest.AccountOK, p.post)
	if res := p.poll(t); res.Calls != 1 || res.Accounts != 2 {
		t.Errorf("poll = %+v", res)
	}
	p.seenBy(t, p.ownersEvent(t, ingest.StatusImported), true)
}

// TestSharedClub_NotReadAgain: a post is read once more for its owner only when
// the provider says that the account is the owner, and not after the owner's
// own reading: an event an admin deleted does not come back.
func TestSharedClub_NotReadAgain(t *testing.T) {
	t.Parallel()
	t.Run("no owner named", func(t *testing.T) {
		t.Parallel()
		p := newSharedClubEnv(t)
		p.post.Owner, p.post.Pinned = "", true
		p.feed.SetAccount("robotik", ingest.AccountOK, p.post)
		p.feed.SetAccount(sharedOwner, ingest.AccountOK, p.post)
		p.poll(t)
		p.addOwner(t)
		for _, src := range []ingest.Source{p.owner, p.source, p.owner} {
			p.due(t, src)
			if res := p.poll(t); res.Accounts != 1 || res.Calls != 0 {
				t.Errorf("poll = %+v", res)
			}
		}
	})
	t.Run("deleted by an admin", func(t *testing.T) {
		t.Parallel()
		for _, late := range []bool{false, true} { // late: the event was taken over
			p := newSharedClubEnv(t)
			p.post.Owner, p.post.Pinned = sharedOwner, true
			p.feed.SetAccount(sharedOwner, ingest.AccountOK, p.post)
			if late {
				p.poll(t)
			}
			p.addOwner(t)
			p.due(t, p.owner)
			p.poll(t)
			if err := p.svc.AdminDeleteImportedEvent(t.Context(), admin(t), p.ownersEvent(t, ingest.StatusImported).ID); err != nil {
				t.Fatal(err)
			}
			p.due(t, p.owner)
			if res := p.poll(t); res.Accounts != 1 || res.Calls != 0 || len(p.of(t, p.ownerClub)) != 0 {
				t.Errorf("late %v: poll = %+v, events %q", late, res, p.all(t))
			}
		}
	})
}

// TestSharedClub_TakenOverAlike: what was near an event of the partner's club is
// not near one of the owner's, and two of the owner's posts about one event,
// read for two sources, become one event.
func TestSharedClub_TakenOverAlike(t *testing.T) {
	t.Parallel()
	p := newSharedClubEnv(t)
	p.poll(t)
	was := p.only(t)
	was.ReviewReasons = []string{"unverified_club", "possible_duplicate"}
	if err := p.store.UpdateEvent(t.Context(), was); err != nil {
		t.Fatal(err)
	}
	p.storedEvent(t, &p.source.ID, 0, func(e *ingest.ImportedEvent) {
		e.Title, e.StartsAt, e.OwnerKey = "Yapay Zekâ Atölyesi 2", was.StartsAt.Add(30*time.Minute), was.OwnerKey
		e.ExpiresAt = was.ExpiresAt
	})
	p.addOwner(t)
	p.due(t, p.owner)
	p.poll(t)
	if e := p.ownersEvent(t, ingest.StatusImported); e.ID != was.ID {
		t.Errorf("event = %v, want %v", e.ID, was.ID)
	}
}

// TestSharedClub_FormerDay: the event moved to another day before it moved to
// the owner's club. A post of the partner about the old day is about an event of
// its own.
func TestSharedClub_FormerDay(t *testing.T) {
	t.Parallel()
	p := newSharedClubEnv(t)
	p.poll(t)
	later := p.post
	later.Caption, later.Pinned = strings.Replace(workshopCaption, "14 Kasım", "16 Kasım", 1), true
	p.setScript(func(req ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
		d := workshop(0.95)
		if strings.Contains(req.Text, "16 Kasım") {
			d.StartDate, d.Evidence = "2026-11-16", "Yapay Zekâ Atölyesi 16 Kasım 2026 18:00'de B-201'de"
		}
		return []ingest.DraftCandidate{d}, nil
	})
	p.feed.SetAccount("robotik", ingest.AccountOK, later)
	p.feed.SetAccount(sharedOwner, ingest.AccountOK, later)
	p.clk.Advance(7 * time.Hour)
	p.poll(t)
	p.want(t, "another day", "Yapay Zekâ Atölyesi|11-16 18:00|B-201|pending_review:unverified_club")
	p.addOwner(t)
	p.due(t, p.owner)
	p.poll(t)
	p.feed.SetAccount("robotik", ingest.AccountOK, igPost("OWN", p.clk.Now().Add(-time.Minute), workshopCaption))
	p.due(t, p.source)
	p.poll(t)
	if e := p.only(t); deref(e.SourceID) != p.source.ID || e.Status != ingest.StatusImported || !e.StartsAt.Equal(time.Date(2026, 11, 14, 15, 0, 0, 0, time.UTC)) {
		t.Errorf("the partner's event = %+v", e)
	}
	if evs := p.of(t, p.ownerClub); len(evs) != 1 || evs[0].StartsAt.Day() != 16 {
		t.Errorf("events = %q", p.all(t))
	}
}

// TestSharedClub_ChangedDuringTheMove: an event that another post changed while
// the account's events are taken over is that post's: it stays.
func TestSharedClub_ChangedDuringTheMove(t *testing.T) {
	t.Parallel()
	var p *sharedClubEnv
	var second ingest.ImportedEvent
	p = newSharedClubEnv(t, func(d *ingest.Deps) {
		rec, ok := d.Audit.(*audittest.Recorder)
		if !ok {
			t.Fatal("not the recorder")
		}
		d.Audit = moveAudit{Recorder: rec, moved: func() {
			e := p.event(t, second.ID)
			e.OwnerKey = nil
			if err := p.store.UpdateEvent(t.Context(), e); err != nil {
				t.Error(err)
			}
		}}
	})
	p.poll(t)
	was := p.only(t)
	second = p.storedEvent(t, &p.source.ID, 5, func(e *ingest.ImportedEvent) { e.OwnerKey = was.OwnerKey })
	p.addOwner(t)
	p.due(t, p.owner)
	p.poll(t)
	if evs := p.of(t, p.ownerClub); len(evs) != 1 || evs[0].ID != was.ID {
		t.Errorf("events of the owner's club = %+v", evs)
	}
	if e := p.event(t, second.ID); deref(e.ClubOrgID) != p.club || deref(e.SourceID) != p.source.ID {
		t.Errorf("the changed event = club %v, source %v", e.ClubOrgID, e.SourceID)
	}
}

// TestSharedClub_OneClubTwoAccounts: both accounts are one club's: its event is
// one, and its own source is not another place it was seen at.
func TestSharedClub_OneClubTwoAccounts(t *testing.T) {
	t.Parallel()
	p := newSharedClubEnv(t)
	p.ownerClub = p.club
	p.addOwner(t)
	p.feed.SetAccount("robotik", ingest.AccountOK, igPost("OWN", t0.Add(-3*time.Hour), workshopCaption), p.post)
	p.due(t, p.source)
	p.poll(t)
	e := p.only(t)
	seen, err := p.store.ListEventSources(t.Context(), e.ID)
	if err != nil || deref(e.SourceID) != p.source.ID || len(seen) != 1 || seen[0].SourceID != p.owner.ID || seen[0].URL != p.post.Permalink {
		t.Errorf("event of %v, sightings = %+v %v", e.SourceID, seen, err)
	}
}
