//go:build integration

package ingest_test

import (
	"testing"
	"time"
	"uuid"

	"koro/internal/audit/audittest"
	"koro/internal/ingest"
	"koro/internal/platform/clock"
	"koro/internal/platform/obs"
)

// TestSharedClub_TakenOver_Gorm (BE-261): over PostgreSQL the event of a shared
// post moves to the club of its owner when the owner's account becomes a
// source, with its poster, its record and its row of the ledger, and without
// another call of the language model. An opt-out that comes while it moves,
// the owner's or the partner's, waits for the move and then finds what it left:
// the owner's takes the event, the partner's only its sighting.
func TestSharedClub_TakenOver_Gorm(t *testing.T) {
	t.Parallel()
	for _, who := range []string{"", "robotik", sharedOwner} {
		t.Run("opt-out of "+who, func(t *testing.T) {
			t.Parallel()
			p := newPGModules(t)
			ctx := t.Context()
			uni := p.world().uni(t)
			clubs := map[string]uuid.UUID{"robotik": p.world().club(t, uni), sharedOwner: p.world().club(t, uni)}
			const img = "https://scontent-ist1-1.cdninstagram.com/v/261.jpg"
			post := igPost("POST261", t0.Add(-time.Hour), workshopCaption)
			post.Owner, post.ImageURLs = sharedOwner, []string{img}
			feed := ingest.NewFakeFeed("fake")
			feed.SetAccount("robotik", ingest.AccountOK, post)
			feed.SetAccount(sharedOwner, ingest.AccountOK, post)
			fetch := ingest.NewMemFetcher()
			fetch.Set(img, ingest.Page{ContentType: "image/jpeg", Body: posterJPEG(t)})
			store := ingest.NewGormStore(p.d.ORM)
			calls := 0
			var mod ingest.Module
			done := make(chan error, 1)
			optOut := func() error {
				_, err := mod.Service.AdminOptOutSocialAccount(ctx, admin(t), ingest.OptOutInput{Platform: ingest.PlatformInstagram, Handle: who})
				return err
			}
			moved := func() {}
			if who != "" {
				moved = func() {
					go func() { done <- optOut() }()
					waitsForLock(t, p.d)
				}
			}
			mod, err := ingest.New(ingest.Deps{
				Store: store, Tx: p.d.Tx, Directory: p.dir, Orgs: p.org, Fetcher: fetch,
				Audit: moveAudit{Recorder: &audittest.Recorder{}, moved: moved},
				Extractor: &scriptedExtractor{draftScript: func(ingest.DraftRequest) (ingest.DraftExtraction, error) {
					calls++
					return ingest.DraftExtraction{Drafts: []ingest.DraftCandidate{workshop(0.95)}, Model: "claude-haiku-5-5"}, nil
				}},
				Clock: clock.NewFake(t0), Log: obs.Discard(), Posters: pgPosters{p: p, stored: func() {}, linking: func() {}},
				Social: map[ingest.Platform]ingest.SocialFeed{ingest.PlatformInstagram: feed},
				Config: ingest.Config{FetchEnabled: true, SocialEnabled: true, SourceDefaultEnabled: true, MinConfidence: 0.5,
					Prices: map[string]ingest.Price{"claude-haiku-5-5": haikuPrice}},
			})
			if err != nil {
				t.Fatal(err)
			}
			read := func(handle string) ingest.Source {
				t.Helper()
				club := clubs[handle]
				v, err := mod.Service.AdminCreateSource(ctx, admin(t), ingest.SourceInput{Kind: ingest.KindSocial,
					Adapter: ingest.AdapterInstagramPublic, URL: "https://www.instagram.com/" + handle + "/", Label: "Kulüp",
					UniversityID: uni, ClubOrgID: &club})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := mod.Service.RunSocialPoll(ctx); err != nil {
					t.Fatal(err)
				}
				return v.Source
			}
			only := func(handle string) ingest.ImportedEvent {
				t.Helper()
				club := clubs[handle]
				evs, err := store.ListEvents(ctx, ingest.EventFilter{ClubOrgID: &club}, nil, 10)
				if err != nil || len(evs) != 1 {
					t.Fatalf("events of %s = %+v %v", handle, evs, err)
				}
				return evs[0]
			}

			partner := read("robotik")
			was := only("robotik")
			if was.Status != ingest.StatusPendingReview || was.ImageFileID == nil {
				t.Fatalf("the partner's event = %s, poster %v", was.Status, was.ImageFileID)
			}
			owner := read(sharedOwner)
			if who != "" {
				if err := <-done; err != nil {
					t.Fatalf("opt-out = %v", err)
				}
			}
			e := only(sharedOwner)
			if who != sharedOwner && calls != 1 { // the owner's opt-out forgets the ledger while the poll goes on: it may read, and store nothing
				t.Errorf("%d calls, want one", calls)
			}
			if e.ID != was.ID || deref(e.SourceID) != owner.ID || e.OwnerKey != nil || e.ImageOwnerKey != nil {
				t.Errorf("event = %+v", e)
			}
			want, poster := ingest.StatusImported, true
			if who == sharedOwner {
				want, poster = ingest.StatusHidden, false
			}
			if e.Status != want || (e.ImageFileID != nil) != poster || poster && deref(e.ImageSourceID) != owner.ID {
				t.Errorf("event = %s, poster %v of %v", e.Status, e.ImageFileID, e.ImageSourceID)
			}
			seen, err := store.ListEventSources(ctx, e.ID)
			if err != nil || (len(seen) == 1) != (who != "robotik") || len(seen) == 1 && (seen[0].SourceID != partner.ID || seen[0].URL != partner.URL) {
				t.Errorf("sightings = %+v %v", seen, err)
			}
			recs, err := store.SourceRecords(ctx, owner.ID)
			if err != nil || (len(recs) == 1) != (who != sharedOwner) {
				t.Errorf("records of the owner = %+v %v", recs, err)
			}
			rows, err := store.SeenSocialPosts(ctx, ingest.PlatformInstagram, []string{post.ExternalID})
			if row, ok := rows[post.ExternalID]; err != nil || ok != (who != sharedOwner) || ok && row.SourceID != owner.ID {
				t.Errorf("ledger = %+v %v", rows, err)
			}
		})
	}
}
