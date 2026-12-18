package ingest_test

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"slices"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/files"
	"koro/internal/ingest"
	"koro/internal/platform/clock"
	"koro/internal/platform/db"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/obs"
	"koro/internal/platform/outbox"
	"koro/internal/platform/queue"
	"koro/internal/platform/storage"
)

// posterEnv is the social module with the real files module (in-memory)
// as its poster store (BE-238).
type posterEnv struct {
	*socialEnv
	files   files.Service
	fs      files.Store
	fileMod files.Module
	objects *storage.Mem
	img     string // the post image on the platform CDN
	// during runs while a poster is stored, before its event refers to it
	// (BE-257); nil: nothing happens.
	during func()
}

// PutFetched implements ingest.Posters: files', with during after it.
func (p *posterEnv) PutFetched(ctx context.Context, a authz.Actor, in files.FetchedFile) (uuid.UUID, error) {
	id, err := p.files.PutFetched(ctx, a, in)
	if p.during != nil {
		p.during()
	}
	return id, err
}

func (p *posterEnv) Attach(ctx context.Context, a authz.Actor, id uuid.UUID, o files.Owner) error {
	return p.files.Attach(ctx, a, id, o)
}
func (p *posterEnv) Delete(ctx context.Context, a authz.Actor, id uuid.UUID) error {
	return p.files.Delete(ctx, a, id)
}
func (p *posterEnv) Unpublish(ctx context.Context, a authz.Actor, id uuid.UUID) error {
	return p.files.Unpublish(ctx, a, id)
}
func (p *posterEnv) Publish(ctx context.Context, id uuid.UUID) error { return p.files.Publish(ctx, id) }

// MayPublish implements files.PublicGate: the ingest module's own.
func (p *posterEnv) MayPublish(ctx context.Context, module string, id uuid.UUID) (bool, error) {
	return p.mod.MayPublish(ctx, module, id)
}

// posterMedia is the public media bucket of posterEnv.
var posterMedia = files.PublicMedia{Bucket: "public", BaseURL: "https://media.example.org"}

// posterJPEG is a small synthetic JPEG (a red square; no person, no EXIF).
func posterJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 32, 32))
	for i := range img.Pix {
		img.Pix[i] = 0xFF
	}
	img.Set(0, 0, color.RGBA{0xFF, 0, 0, 0xFF})
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func newPosterEnv(t *testing.T, cfg ingest.Config, opts ...func(*ingest.Deps)) *posterEnv {
	t.Helper()
	clk := clock.NewFake(t0)
	fs := files.NewMemStore(clk.Now)
	p := &posterEnv{fs: fs, objects: storage.NewMem(clk), img: "https://scontent-ist1-1.cdninstagram.com/v/" + next() + ".jpg"}
	fm, err := files.New(files.Deps{
		Store: fs, Objects: p.objects, Public: posterMedia, PublicGate: p, Tx: db.NopTx{}, Outbox: outbox.NewMem(clk), Queue: queue.NewMem(),
		Idempotency: idempotency.New(idempotency.Deps{Tx: db.NopTx{}, Store: idempotency.NewMemStore(), Clock: clk, Log: obs.Discard()}),
		Clock:       clk, Log: obs.Discard(), Buckets: files.Buckets{Files: "files", Quarantine: "quarantine"},
		Audit: audit.New(audit.Deps{Store: audit.NewMemStore(), Tx: db.NopTx{}, Clock: clk, Log: obs.Discard()}).Service,
	})
	if err != nil {
		t.Fatal(err)
	}
	p.fileMod, p.files = fm, fm.Service
	p.socialEnv = newSocialEnv(t, cfg, "robotik", append(opts, func(d *ingest.Deps) { d.Posters = p })...)
	p.fetch.Set(p.img, ingest.Page{ContentType: "image/jpeg", Body: posterJPEG(t)})
	p.setScript(func(ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
		return []ingest.DraftCandidate{workshop(0.95)}, nil
	})
	return p
}

// fetches counts the downloads of the post image.
func (p *posterEnv) fetches() int {
	n := 0
	for _, u := range p.fetch.Fetched() {
		if u == p.img {
			n++
		}
	}
	return n
}

// only returns the club's single event.
func (p *posterEnv) only(t *testing.T) ingest.ImportedEvent {
	t.Helper()
	evs := p.events(t)
	if len(evs) != 1 {
		t.Fatalf("events = %+v", evs)
	}
	return evs[0]
}

// posterOf checks that e has a poster attached to it and returns its file.
func (p *posterEnv) posterOf(t *testing.T, e ingest.ImportedEvent) files.File {
	t.Helper()
	if e.ImageFileID == nil {
		t.Fatalf("event %q has no poster", e.Title)
	}
	f, err := p.fs.Get(t.Context(), *e.ImageFileID)
	if err != nil {
		t.Fatalf("poster file: %v", err)
	}
	if f.Purpose != files.PurposeIngestPoster || f.AttachedModule == nil || *f.AttachedModule != "ingest" ||
		*f.AttachedEntityID != e.ID || f.ScanStatus != files.ScanPending || f.UploadedBy != nil {
		t.Fatalf("poster file = %+v", f)
	}
	return f
}

func (p *posterEnv) gone(t *testing.T, fileID uuid.UUID) {
	t.Helper()
	if _, err := p.fs.Get(t.Context(), fileID); !errors.Is(err, files.ErrNotFound) {
		t.Fatalf("poster %s still stored (%v)", fileID, err)
	}
}

// TestSocialPoster_CopiedOncePerPost (BE-238, Q-84): a public event read
// from a post gets a copy of the post's first CDN image — stored by files
// as untrusted content (quarantine, scan pending) and attached to the
// event — downloaded once: an edited caption merges into the same event,
// which keeps its poster and costs no download.
func TestSocialPoster_CopiedOncePerPost(t *testing.T) {
	t.Parallel()
	p := newPosterEnv(t, ingest.Config{})
	post := igPost("POST1", t0.Add(-time.Hour), workshopCaption)
	post.ImageURLs = []string{p.img}
	p.feed.SetAccount("robotik", ingest.AccountOK, post)
	p.poll(t)
	e := p.only(t)
	if e.Status != ingest.StatusImported {
		t.Fatalf("status = %s", e.Status)
	}
	f := p.posterOf(t, e)
	if p.fetches() != 1 {
		t.Fatalf("image downloads = %d, want 1", p.fetches())
	}
	if !hasCounter(p.mod.Counters(), "items", "poster_copied", 1) {
		t.Error("poster_copied counter not 1")
	}

	post.Caption, post.Pinned = workshopCaption+"\nYer değişmedi.", true // pinned: read again past the cursor
	p.feed.SetAccount("robotik", ingest.AccountOK, post)
	p.clk.Advance(7 * time.Hour)
	if res := p.poll(t); res.Posts != 1 {
		t.Fatalf("edited poll = %+v", res)
	}
	if again := p.only(t); again.ImageFileID == nil || *again.ImageFileID != f.ID {
		t.Fatalf("poster after the edit = %v, want %s", again.ImageFileID, f.ID)
	}
	if p.fetches() != 1 {
		t.Fatalf("image downloads after the edit = %d, want 1 (same shortcode)", p.fetches())
	}
}

// TestSocialPoster_ReusesTheImageTheExtractorRead: a poster-only post (no
// date in the caption) waits for review (BE-233: its evidence is not the
// caption's) and keeps the very bytes the extractor read as its poster:
// one download in all; a waiting event gets its poster too.
func TestSocialPoster_ReusesTheImageTheExtractorRead(t *testing.T) {
	t.Parallel()
	p := newPosterEnv(t, ingest.Config{SocialImages: true})
	p.setScript(func(req ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
		c := workshop(0.99)
		c.Title, c.StartDate, c.Evidence, c.Location = "Robot Kol Atölyesi", "2026-11-20", "ROBOT KOL ATÖLYESİ 20 KASIM", ""
		return []ingest.DraftCandidate{c}, nil
	})
	post := igPost("POSTER", t0.Add(-time.Hour), "Yeni atölyemiz geliyor, detaylar afişte!")
	post.ImageURLs = []string{p.img}
	p.feed.SetAccount("robotik", ingest.AccountOK, post)
	p.poll(t)
	e := p.only(t)
	if e.Status != ingest.StatusPendingReview || !slices.Contains([]string(e.ReviewReasons), string(ingest.ReviewEvidenceIncomplete)) {
		t.Fatalf("status = %s %v, want pending_review with evidence_incomplete", e.Status, e.ReviewReasons)
	}
	p.posterOf(t, e)
	if p.fetches() != 1 || len(p.ext.drafts) != 1 || len(p.ext.drafts[0].Images) != 1 {
		t.Fatalf("downloads = %d, drafts = %d; want 1 and 1", p.fetches(), len(p.ext.drafts))
	}
}

// TestSocialPoster_NoneWithoutACDNImage: an image off the platform CDN is
// never read, and an image the CDN does not serve leaves the event without
// a poster (the cards show the fallback cover); no file is left behind.
func TestSocialPoster_NoneWithoutACDNImage(t *testing.T) {
	t.Parallel()
	p := newPosterEnv(t, ingest.Config{})
	off := igPost("OFFCDN", t0.Add(-2*time.Hour), workshopCaption)
	off.ImageURLs = []string{"https://evil.example.org/x.jpg"}
	p.feed.SetAccount("robotik", ingest.AccountOK, off)
	p.poll(t)
	if e := p.only(t); e.ImageFileID != nil {
		t.Fatalf("poster from off the CDN: %v", e.ImageFileID)
	}
	for _, u := range p.fetch.Fetched() {
		if u == "https://evil.example.org/x.jpg" {
			t.Fatal("an image off the platform CDN was fetched")
		}
	}

	q := newPosterEnv(t, ingest.Config{})
	q.fetch.Fail(q.img, errors.New("cdn down"))
	post := igPost("FAILED", t0.Add(-time.Hour), workshopCaption)
	post.ImageURLs = []string{q.img}
	q.feed.SetAccount("robotik", ingest.AccountOK, post)
	q.poll(t)
	if e := q.only(t); e.ImageFileID != nil || e.Status != ingest.StatusImported {
		t.Fatalf("event after a failed download = %+v", e)
	}
	if n, _ := q.fs.Orphans(t.Context(), t0.Add(time.Hour), uuid.Nil(), 10); len(n) != 0 {
		t.Fatalf("files left = %+v", n)
	}
}

// TestSocialPoster_DeletedWithItsReference: the poster goes with a removal
// request (anonymous), the account's opt-out, an admin's delete and the end
// of the event's retention (ingest.purge_expired); the event's reference is
// cleared in the same transaction.
func TestSocialPoster_DeletedWithItsReference(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) (*posterEnv, ingest.ImportedEvent, uuid.UUID) {
		t.Helper()
		p := newPosterEnv(t, ingest.Config{})
		post := igPost("DEL"+next(), t0.Add(-time.Hour), workshopCaption)
		post.ImageURLs = []string{p.img}
		p.feed.SetAccount("robotik", ingest.AccountOK, post)
		p.poll(t)
		e := p.only(t)
		return p, e, p.posterOf(t, e).ID
	}
	t.Run("removal request", func(t *testing.T) {
		t.Parallel()
		p, e, f := setup(t)
		if err := p.svc.RequestRemoval(t.Context(), authz.Anonymous(), e.ID, ingest.RemovalPersonalData); err != nil {
			t.Fatal(err)
		}
		p.gone(t, f)
		if got, _ := p.store.GetEvent(t.Context(), e.ID); got.ImageFileID != nil || got.Status != ingest.StatusHidden {
			t.Fatalf("event = %+v", got)
		}
	})
	t.Run("opt-out", func(t *testing.T) {
		t.Parallel()
		p, e, f := setup(t)
		if _, err := p.svc.AdminOptOutSocialAccount(t.Context(), admin(t), ingest.OptOutInput{Platform: ingest.PlatformInstagram,
			Handle: "robotik"}); err != nil {
			t.Fatal(err)
		}
		p.gone(t, f)
		if got, _ := p.store.GetEvent(t.Context(), e.ID); got.ImageFileID != nil {
			t.Fatalf("event = %+v", got)
		}
	})
	t.Run("opt-out after a rejection", func(t *testing.T) { // BE-253
		t.Parallel()
		p, e, f := setup(t)
		if err := p.store.SetReviewDecision(t.Context(), e.ID, ingest.StatusRejected, new(ingest.RejectOther)); err != nil {
			t.Fatal(err)
		}
		p.optOut(t, ingest.PlatformInstagram, "robotik")
		p.gone(t, f)
		if got := p.event(t, e.ID); got.ImageFileID != nil || got.Status != ingest.StatusRejected {
			t.Fatalf("event = %+v", got)
		}
	})
	t.Run("admin delete", func(t *testing.T) {
		t.Parallel()
		p, e, f := setup(t)
		if err := p.svc.AdminDeleteImportedEvent(t.Context(), admin(t), e.ID); err != nil {
			t.Fatal(err)
		}
		p.gone(t, f)
	})
	t.Run("end of retention", func(t *testing.T) {
		t.Parallel()
		p, e, f := setup(t)
		if err := p.mod.PurgeForTest(t.Context()); err != nil {
			t.Fatal(err)
		}
		p.posterOf(t, p.only(t)) // not expired yet
		p.clk.Advance(e.ExpiresAt.Sub(p.clk.Now()) + time.Hour)
		if err := p.mod.PurgeForTest(t.Context()); err != nil {
			t.Fatal(err)
		}
		p.gone(t, f)
		if evs := p.events(t); len(evs) != 0 {
			t.Fatalf("events after the purge = %+v", evs)
		}
	})
}
