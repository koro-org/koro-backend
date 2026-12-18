//go:build integration

package ingest_test

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit/audittest"
	"koro/internal/authz"
	"koro/internal/files"
	"koro/internal/ingest"
	"koro/internal/platform/clock"
	"koro/internal/platform/db"
	"koro/internal/platform/obs"
)

// pgPosters stands for files: a poster is a files row and no object. stored
// runs once it is stored, linking inside the transaction that links it.
type pgPosters struct {
	p               pgModules
	stored, linking func()
}

func (f pgPosters) PutFetched(ctx context.Context, _ authz.Actor, _ files.FetchedFile) (uuid.UUID, error) {
	id, err := f.p.insertFile(ctx)
	f.stored()
	return id, err
}

func (f pgPosters) Attach(context.Context, authz.Actor, uuid.UUID, files.Owner) error {
	f.linking()
	return nil
}

func (f pgPosters) Delete(ctx context.Context, _ authz.Actor, id uuid.UUID) error {
	return db.Conn(ctx, f.p.d.ORM).Exec(`DELETE FROM files WHERE id = ?`, id).Error
}

func (pgPosters) Unpublish(context.Context, authz.Actor, uuid.UUID) error { return nil }
func (pgPosters) Publish(context.Context, uuid.UUID) error                { return nil }

// TestPosterSource_OptOut_Gorm (BE-257): over PostgreSQL an opt-out leaves the
// event of the club's site public and no poster of the account, whenever it
// comes: after the poster is linked, between its copy and its link, or while
// the link is under way (it then waits for the source, and takes the poster).
// The same when the one who leaves is the owner of a post the account shares
// (BE-260): it waits for the owner's lock, and the account's source runs on.
func TestPosterSource_OptOut_Gorm(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"after the poll", "before the link", "during the link"} {
		for _, who := range []string{"robotik", sharedOwner} {
			testOptOutOfAPoster(t, when, who)
		}
	}
}

func testOptOutOfAPoster(t *testing.T, when, who string) {
	t.Run(when+" "+who, func(t *testing.T) {
		t.Parallel()
		p := newPGModules(t)
		ctx := t.Context()
		uni := p.world().uni(t)
		club := p.world().club(t, uni)
		const img = "https://scontent-ist1-1.cdninstagram.com/v/257.jpg"
		post := igPost("POST257", t0.Add(-time.Hour), workshopCaption)
		post.ImageURLs = []string{img}
		if who == sharedOwner {
			post.Owner = who
		}
		feed := ingest.NewFakeFeed("fake")
		feed.SetAccount("robotik", ingest.AccountOK, post)
		fetch := ingest.NewMemFetcher()
		fetch.Set(img, ingest.Page{ContentType: "image/jpeg", Body: posterJPEG(t)})
		store := ingest.NewGormStore(p.d.ORM)
		var mod ingest.Module
		optOut := func() error {
			_, err := mod.Service.AdminOptOutSocialAccount(ctx, admin(t), ingest.OptOutInput{Platform: ingest.PlatformInstagram, Handle: who})
			return err
		}
		done := make(chan error, 1)
		posters := pgPosters{p: p, stored: func() {}, linking: func() {}}
		switch when {
		case "before the link":
			posters.stored = func() { done <- optOut() }
		case "during the link":
			posters.linking = func() {
				go func() { done <- optOut() }()
				waitsForLock(t, p.d)
			}
		}
		mod, err := ingest.New(ingest.Deps{
			Store: store, Tx: p.d.Tx, Directory: p.dir, Orgs: p.org, Fetcher: fetch, Audit: &audittest.Recorder{},
			Extractor: &scriptedExtractor{draftScript: func(ingest.DraftRequest) (ingest.DraftExtraction, error) {
				return ingest.DraftExtraction{Drafts: []ingest.DraftCandidate{workshop(0.95)}, Model: "claude-haiku-5-5"}, nil
			}},
			Clock: clock.NewFake(t0), Log: obs.Discard(), Posters: posters,
			Social: map[ingest.Platform]ingest.SocialFeed{ingest.PlatformInstagram: feed},
			Config: ingest.Config{FetchEnabled: true, SocialEnabled: true, SourceDefaultEnabled: true, MinConfidence: 0.5,
				Prices: map[string]ingest.Price{"claude-haiku-5-5": haikuPrice}},
		})
		if err != nil {
			t.Fatal(err)
		}
		account, err := mod.Service.AdminCreateSource(ctx, admin(t), ingest.SourceInput{Kind: ingest.KindSocial,
			Adapter: ingest.AdapterInstagramPublic, URL: "https://www.instagram.com/robotik/", Label: "Kulüp", UniversityID: uni,
			ClubOrgID: &club})
		if err != nil {
			t.Fatal(err)
		}
		e := importedEvent(uni, &club, time.Date(2026, 11, 14, 15, 0, 0, 0, time.UTC))
		e.Title = "Yapay Zekâ Atölyesi"
		if err := store.InsertEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
		if _, err := mod.Service.RunSocialPoll(ctx); err != nil {
			t.Fatal(err)
		}
		if when == "after the poll" {
			if got, err := store.GetEvent(ctx, e.ID); err != nil || got.ImageFileID == nil || got.ImageSourceID == nil {
				t.Fatalf("after the poll: poster %v of %v, %v", got.ImageFileID, got.ImageSourceID, err)
			}
			done <- optOut()
		}
		if err := <-done; err != nil {
			t.Fatalf("opt-out = %v", err)
		}
		got, err := store.GetEvent(ctx, e.ID)
		if err != nil || got.Status != ingest.StatusImported || got.ImageFileID != nil || got.ImageSourceID != nil {
			t.Errorf("event = %s, poster %v of %v, %v", got.Status, got.ImageFileID, got.ImageSourceID, err)
		}
		if n := pgCount(t, p, `SELECT count(*) FROM files`); n != 0 {
			t.Errorf("%d poster files left", n)
		}
		if n := pgCount(t, p, `SELECT count(*) FROM imported_events WHERE club_org_id = $1`, club); n != 1 {
			t.Errorf("events = %d, want the site's alone", n)
		}
		if src, err := store.GetSource(ctx, account.Source.ID); err != nil || src.Enabled != (who == sharedOwner) {
			t.Errorf("the account's source enabled = %v %v", src.Enabled, err)
		}
	})
}

// waitsForLock returns once a session of the test's database waits for a lock.
func waitsForLock(t *testing.T, d *db.DB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for {
		var waits bool
		err := d.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waits)
		switch {
		case waits:
			return
		case errors.Is(err, context.DeadlineExceeded):
			t.Error("the opt-out did not wait for the poll's transaction")
			return
		case err != nil:
			t.Error(err)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}
