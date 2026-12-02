package ingest_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/files"
	"koro/internal/ingest"
)

// recPosters records the public-copy calls of ingest (BE-239).
type recPosters struct {
	mu                   sync.Mutex
	published, withdrawn []uuid.UUID
}

func (r *recPosters) PutFetched(context.Context, authz.Actor, files.FetchedFile) (uuid.UUID, error) {
	return uuid.NewV7(), nil
}

func (r *recPosters) Attach(context.Context, authz.Actor, uuid.UUID, files.Owner) error { return nil }

func (r *recPosters) Delete(context.Context, authz.Actor, uuid.UUID) error { return nil }

func (r *recPosters) Unpublish(_ context.Context, _ authz.Actor, id uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.withdrawn = append(r.withdrawn, id)
	return nil
}

func (r *recPosters) Publish(_ context.Context, id uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.published = append(r.published, id)
	return nil
}

func (r *recPosters) calls() (published, withdrawn []uuid.UUID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.published), slices.Clone(r.withdrawn)
}

// TestPoster_PublicOnlyWhileEventIsPublic (BE-239): files may copy a poster
// to public media only while its event is imported (MayPublish: not while
// it waits for review, is hidden or rejected, not for a gone event nor for
// another module's file). Hiding or rejecting withdraws the copy; restoring
// or approving makes it again. The admin reads a poster without a public
// copy through a short-lived signed URL.
func TestPoster_PublicOnlyWhileEventIsPublic(t *testing.T) {
	t.Parallel()
	rec := &recPosters{}
	poster, queued := uuid.NewV7(), uuid.NewV7()
	media := fakeMedia{poster: "https://media.example.org/ingest_poster/p.jpg", queued: "https://media.example.org/ingest_poster/q.jpg"}
	e := newEnv(t, ingest.Config{}, func(d *ingest.Deps) { d.Posters, d.Media = rec, media })
	ctx := t.Context()
	uni := e.university(t, "YTU", "Yıldız Teknik Üniversitesi", "ytu.example.org")
	may := func(id uuid.UUID) bool {
		t.Helper()
		ok, err := e.mod.MayPublish(ctx, "ingest", id)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}

	pub := importedEvent(uni.ID, nil, t0.Add(48*time.Hour))
	pub.ImageFileID = &poster
	pend := importedEvent(uni.ID, nil, t0.Add(48*time.Hour))
	pend.Status, pend.ReviewReasons, pend.ImageFileID = ingest.StatusPendingReview, []string{"low_confidence"}, &queued
	for _, ev := range []ingest.ImportedEvent{pub, pend} {
		if err := e.store.InsertEvent(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	if !may(pub.ID) || may(pend.ID) || may(uuid.NewV7()) {
		t.Fatal("MayPublish: want the public event only")
	}
	if ok, _ := e.mod.MayPublish(ctx, "orgs", pub.ID); ok {
		t.Fatal("MayPublish for another module's file")
	}

	// Hide → the copy goes; the admin gets a signed URL; restore → back.
	v, err := e.svc.AdminSetEventStatus(ctx, admin(t), pub.ID, ingest.StatusHidden)
	if err != nil {
		t.Fatal(err)
	}
	if p, w := rec.calls(); len(p) != 0 || !slices.Equal(w, []uuid.UUID{poster}) || may(pub.ID) {
		t.Fatalf("hide: published %v, withdrawn %v", p, w)
	}
	if v.ImageURL != signedURL(poster, 5*time.Minute) {
		t.Fatalf("hidden event's admin image = %q, want a signed URL", v.ImageURL)
	}
	if v, err = e.svc.AdminSetEventStatus(ctx, admin(t), pub.ID, ingest.StatusImported); err != nil {
		t.Fatal(err)
	}
	if p, _ := rec.calls(); !slices.Equal(p, []uuid.UUID{poster}) || !may(pub.ID) || v.ImageURL != media[poster] {
		t.Fatalf("restore: published %v, image %q", p, v.ImageURL)
	}

	// The queue: reject withdraws (no copy yet: a no-op in files), approve
	// publishes.
	if _, err := e.svc.AdminRejectImportedEvent(ctx, admin(t), pend.ID, ingest.RejectOther); err != nil {
		t.Fatal(err)
	}
	if _, w := rec.calls(); !slices.Equal(w, []uuid.UUID{poster, queued}) || may(pend.ID) {
		t.Fatalf("reject: withdrawn %v", w)
	}
	if _, err := e.svc.AdminApproveImportedEvent(ctx, admin(t), pend.ID); err != nil {
		t.Fatal(err)
	}
	if p, _ := rec.calls(); !slices.Equal(p, []uuid.UUID{poster, queued}) || !may(pend.ID) {
		t.Fatalf("approve: published %v", p)
	}
}
