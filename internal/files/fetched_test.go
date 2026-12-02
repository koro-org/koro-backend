package files_test

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	stdpng "image/png"
	"regexp"
	"strings"
	"testing"
	"uuid"

	"koro/internal/authz"
	"koro/internal/files"
	"koro/internal/platform/domainevent"
)

// posterURLRe is the public URL of an imported poster: always a JPEG.
var posterURLRe = regexp.MustCompile(`^` + regexp.QuoteMeta(publicBase) + `/ingest_poster/[0-9a-f-]{36}-[0-9a-f]{32}\.jpg$`)

var pollJob = authz.SystemActor("ingest.social_poll")

func poster(content []byte) files.FetchedFile {
	return files.FetchedFile{Purpose: files.PurposeIngestPoster, Name: "poster", Content: content}
}

// transparentPNG is a w×h PNG whose left half is fully transparent and right
// half opaque red.
func transparentPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := w / 2; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{0xFF, 0, 0, 0xFF})
		}
	}
	var buf bytes.Buffer
	if err := stdpng.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestFiles_PutFetchedPoster (BE-238, Q-84): a poster the server fetched is
// untrusted like an upload — it lands in quarantine with a pending scan and
// file.uploaded, audited as the system job — and the scan rewrites it as a
// JPEG whose longest side is at most 1080 pixels, upright, without EXIF/GPS
// or comments, then copies it to public media under ingest_poster/….jpg.
func TestFiles_PutFetchedPoster(t *testing.T) {
	t.Parallel()
	e := newEnv(t, withPublic, func(d *files.Deps) { d.Scanner = &fakeScanner{verdict: files.ScanVerdict{Status: files.ScanClean}} })
	ctx := t.Context()
	in := jpegWithEXIF(t, 2000, 1000, 6) // shown rotated: 1000×2000
	id, err := e.svc.PutFetched(ctx, pollJob, poster(in))
	if err != nil {
		t.Fatalf("PutFetched: %v", err)
	}
	f := e.row(t, id)
	if f.Bucket != buckets.Quarantine || f.Status != files.StatusActive || f.ScanStatus != files.ScanPending ||
		f.UploadedBy != nil || f.OwnerUserID != nil || f.OrgID != nil || *f.DetectedMIME != files.MIMEJPEG {
		t.Fatalf("fetched row = %+v", f)
	}
	if data, _, _, ok := e.mem.Object(buckets.Quarantine, f.StorageKey); !ok || !bytes.Equal(data, in) {
		t.Fatal("the fetched bytes are not in quarantine")
	}
	var uploaded bool
	for _, ev := range e.out.Events() {
		uploaded = uploaded || ev.Topic == domainevent.TopicFileUploaded
	}
	if !uploaded {
		t.Fatal("no file.uploaded: the scan would never run")
	}
	recs := e.events(t)
	if last := recs[len(recs)-1]; last.Action != "files.file.fetch" || last.SystemJob != "ingest.social_poll" {
		t.Fatalf("last audit = %s by %q, want files.file.fetch by the poll", last.Action, last.SystemJob)
	}
	if u, err := e.svc.PublicURL(ctx, id); err == nil || u != "" {
		t.Fatalf("PublicURL before the scan = %q, %v; want an error", u, err)
	}
	// The owning module attaches it at once (before the scan).
	owner := files.Owner{Module: "ingest", EntityID: uuid.NewV7(), Purpose: files.PurposeIngestPoster}
	if err := e.svc.Attach(ctx, pollJob, id, owner); err != nil {
		t.Fatalf("Attach before the scan: %v", err)
	}

	if err := e.scan(t, id); err != nil {
		t.Fatal(err)
	}
	f = e.row(t, id)
	out, _, _, _ := e.mem.Object(buckets.Files, f.StorageKey)
	if f.ScanStatus != files.ScanClean || f.Bucket != buckets.Files || out == nil || *f.DetectedMIME != files.MIMEJPEG {
		t.Fatalf("after the scan: %+v (%d bytes)", f, len(out))
	}
	noSecrets(t, "poster", out)
	for _, m := range jpegMarkers(t, out) {
		if (m >= 0xE1 && m <= 0xEF) || m == 0xFE {
			t.Errorf("poster keeps segment 0x%X", m)
		}
	}
	img, err := jpeg.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 540 || b.Dy() != 1080 {
		t.Fatalf("poster size %v, want 540×1080 (upright, longest side 1080)", b)
	}
	if !reddish(rgba(img, 400, 100)) || !bluish(rgba(img, 100, 100)) {
		t.Errorf("orientation lost: (400,100)=%v (100,100)=%v", rgba(img, 400, 100), rgba(img, 100, 100))
	}
	if len(out) >= len(in) {
		t.Errorf("poster %d bytes, not smaller than the fetched %d", len(out), len(in))
	}
	u, err := e.svc.PublicURL(ctx, id)
	if err != nil || !posterURLRe.MatchString(u) {
		t.Fatalf("PublicURL = %q, %v", u, err)
	}
	if pub, cc, ok := e.publicObject(t, u); !ok || !bytes.Equal(pub, out) || cc != files.PublicCacheControl {
		t.Fatalf("public copy %d bytes (main %d), %q, %v", len(pub), len(out), cc, ok)
	}
	if evs := e.publishedEvents(t); len(evs) != 1 || evs[0].AttachedModule != "ingest" || evs[0].Purpose != "ingest_poster" {
		t.Fatalf("file.published = %+v", evs)
	}

	// Deleting it (the event's end of retention) removes every copy.
	if err := e.svc.Delete(ctx, pollJob, id); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := e.publicObject(t, u); ok {
		t.Error("public copy left after the deletion")
	}
}

// TestFiles_PosterTransparencyAndSmallSize: a transparent PNG poster becomes
// an opaque JPEG with its transparent pixels white (never black), and an
// image already smaller than 1080 pixels is never enlarged.
func TestFiles_PosterTransparencyAndSmallSize(t *testing.T) {
	t.Parallel()
	e := newEnv(t, withPublic)
	id, err := e.svc.PutFetched(t.Context(), pollJob, poster(transparentPNG(t, 40, 20)))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.scan(t, id); err != nil {
		t.Fatal(err)
	}
	f := e.row(t, id)
	out, _, _, _ := e.mem.Object(buckets.Files, f.StorageKey)
	if f.ScanStatus != files.ScanSkipped || *f.DetectedMIME != files.MIMEJPEG || files.DetectMIME(out) != files.MIMEJPEG {
		t.Fatalf("after the scan: %+v", f)
	}
	img, err := jpeg.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 40 || b.Dy() != 20 {
		t.Fatalf("size %v, want 40×20 (never enlarged)", b)
	}
	if c := rgba(img, 5, 10); c[0] < 0xF000 || c[1] < 0xF000 || c[2] < 0xF000 {
		t.Errorf("transparent pixel = %v, want white", c)
	}
	if c := rgba(img, 35, 10); !reddish(c) {
		t.Errorf("opaque pixel = %v, want red", c)
	}
	if u, err := e.svc.PublicURL(t.Context(), id); err != nil || !posterURLRe.MatchString(u) {
		t.Fatalf("PublicURL = %q, %v (skipped scan, not required)", u, err)
	}
}

// TestFiles_PutFetchedRefusals: only a fetched purpose, a known image type
// and a size within the limit; a fetched purpose is neither uploadable by a
// browser nor trusted by PutGenerated; the actor must be a system job or a
// user.
func TestFiles_PutFetchedRefusals(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	img := pngWithText(t, 4, 3)
	for name, c := range map[string]struct {
		in   files.FetchedFile
		a    authz.Actor
		want error
	}{
		"another purpose": {files.FetchedFile{Purpose: files.PurposeEventCover, Name: "p", Content: img}, pollJob, files.ErrInvalidUpload},
		"a PDF":           {poster(pdf), pollJob, files.ErrContentMismatch},
		"not an image":    {poster([]byte("<svg onload=alert(1)>")), pollJob, files.ErrContentMismatch},
		"empty":           {poster(nil), pollJob, files.ErrTooLarge},
		"too large":       {poster(append(bytes.Clone(img), make([]byte, 10*files.MB)...)), pollJob, files.ErrTooLarge},
		"anonymous":       {poster(img), authz.Actor{}, nil},
	} {
		_, err := e.svc.PutFetched(ctx, c.a, c.in)
		switch {
		case err == nil:
			t.Errorf("%s: PutFetched accepted", name)
		case c.want != nil && !errors.Is(err, c.want):
			t.Errorf("%s: PutFetched = %v, want %v", name, err, c.want)
		}
	}
	if _, err := e.svc.PutGenerated(ctx, files.GeneratedFile{Purpose: files.PurposeIngestPoster, Name: "p",
		ContentType: files.MIMEPNG, Content: img}); !errors.Is(err, files.ErrInvalidUpload) {
		t.Errorf("PutGenerated(ingest_poster) = %v, want ErrInvalidUpload (untrusted content is scanned)", err)
	}
	if _, err := e.svc.CreateUpload(ctx, actor(t, "student"), files.UploadRequest{Purpose: files.PurposeIngestPoster,
		Filename: "p.png", ContentType: files.MIMEPNG, SizeBytes: 10}); !errors.Is(err, files.ErrInvalidUpload) {
		t.Errorf("CreateUpload(ingest_poster) = %v, want ErrInvalidUpload", err)
	}
	p := files.PurposeIngestPoster
	if p.Uploadable() || !p.Fetched() || !p.Publishable() || p.Personal() || !p.Valid() {
		t.Error("ingest_poster: fetched, publishable, not uploadable, not a person's file")
	}
	if !strings.Contains(strings.Join(func() []string {
		var s []string
		for _, q := range files.Purposes() {
			s = append(s, string(q))
		}
		return s
	}(), ","), "ingest_poster") {
		t.Error("Purposes() misses ingest_poster")
	}
	if _, ok := files.UploadRules()[p]; ok {
		t.Error("ingest_poster is published as an upload rule")
	}
}
