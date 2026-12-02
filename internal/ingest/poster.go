package ingest

import (
	"context"
	"errors"
	"log/slog"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/files"
	"koro/internal/platform/db"
)

// Poster copies (BE-238; user decision Q-84, K-7 changed). An event read
// from a club's social post shows a copy of the post's image, never the
// platform's CDN address (Meta brand rules: no hotlinking, no embed):
//
//   - only for an event that is public or waits for review (a new one, or
//     a known one without a poster the post merged into); a rejected,
//     hidden or promoted event gets none;
//   - the image is the first one of the post, read only from the
//     platform's CDN (cdnImage) through the SSRF-guarded fetcher, at most
//     once per post: the bytes the extractor already read (a poster-only
//     post) are reused, and a post whose caption did not change is never
//     processed again (the post ledger), so an Instagram shortcode is not
//     downloaded twice;
//   - files stores it as untrusted content (PutFetched: quarantine, the
//     virus scan, rewritten as a JPEG of at most 1080 pixels without
//     EXIF/GPS) and the event refers to it (image_file_id) once attached,
//     in one transaction;
//   - the public media copy exists only while the event is public
//     (imported; BE-239): files asks MayPublish before every copy, so a
//     poster of an event waiting for review gets none; hiding, rejecting
//     or promoting the event removes the copy in its transaction
//     (unpublishPoster) and restoring or approving it makes the copy again
//     after the commit (publishPoster). The file itself stays for the
//     admin, who reads it through a short-lived signed URL (adminImage);
//   - a failure is logged and leaves the event without a poster (the cards
//     show the fallback cover): the copy is never worth losing the event;
//   - the poster is deleted with its reference: at the end of the event's
//     retention (ingest.purge_expired), on an admin's delete, on a removal
//     request and on the account's opt-out (dropPoster, same transaction;
//     files removes the objects after the commit).
//
// A poster may show faces or names: it is personal data of the people on
// it, public only while the event is public, gone with the event.

// posterPreviewTTL is how long the admin's signed URL of a poster without
// a public copy lives (BE-239): files' longest signed read
// (storage.MaxGetTTL); the panel reads the list again for a fresh one.
const posterPreviewTTL = 5 * time.Minute

// MayPublish implements files.PublicGate (BE-239): a poster of ingest may
// have a public copy only while its event is public. Another module's
// file, or a gone event, may not.
func (m Module) MayPublish(ctx context.Context, module string, eventID uuid.UUID) (bool, error) {
	if module != ownerModule || m.svc == nil {
		return false, nil
	}
	e, err := m.svc.d.Store.GetEvent(ctx, eventID)
	switch {
	case errors.Is(err, errNotFound):
		return false, nil
	case err != nil:
		return false, err
	}
	return e.Status == StatusImported, nil
}

// unpublishPoster removes e's poster's public copy in the caller's
// transaction, the one that takes e off the public list (BE-239).
func (s *service) unpublishPoster(ctx context.Context, a authz.Actor, e ImportedEvent) error {
	if e.ImageFileID == nil || s.d.Posters == nil {
		return nil
	}
	return s.d.Posters.Unpublish(ctx, a, *e.ImageFileID)
}

// publishPoster makes e's poster's public copy again after the commit that
// put e back on the public list (BE-239); a failure is logged, and
// files.publish_public makes it later.
func (s *service) publishPoster(ctx context.Context, e ImportedEvent) {
	if e.ImageFileID == nil || s.d.Posters == nil {
		return
	}
	id := *e.ImageFileID
	db.AfterCommit(ctx, func(ctx context.Context) {
		if err := s.d.Posters.Publish(ctx, id); err != nil {
			s.d.Log.LogAttrs(ctx, slog.LevelWarn, "poster public copy deferred to files.publish_public",
				slog.String("file_id", id.String()), slog.String("err", err.Error()))
		}
	})
}

// adminImage is the poster as the admin sees it: the public copy of a
// public event, a short-lived signed URL otherwise (BE-239).
func (s *service) adminImage(ctx context.Context, r ImportedEvent) string {
	if r.Status == StatusImported || r.ImageFileID == nil || s.d.Media == nil {
		return s.imageURL(ctx, r)
	}
	d, err := s.d.Media.PresignGet(ctx, *r.ImageFileID, posterPreviewTTL)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			s.d.Log.LogAttrs(ctx, slog.LevelDebug, "imported event poster not signed",
				slog.String("imported_event_id", r.ID.String()), slog.String("err", err.Error()))
		}
		return ""
	}
	return d.URL
}

// posterName is the display name of a copied poster (never the source URL).
const posterName = "poster"

// ownerModule is the files owner module of the posters.
const ownerModule = "ingest"

// removalJob is the system actor that deletes a poster on an anonymous
// removal request (files audits a user or a system job).
const removalJob = "ingest.request_removal"

// wantsPoster reports whether an event of status st may get a poster.
func wantsPoster(st Status) bool { return st == StatusImported || st == StatusPendingReview }

// posterCache is a post's poster, fetched at most once for all its events.
type posterCache struct {
	tried bool
	img   *DraftImage
}

// poster returns the post's poster: the first image the extractor already
// read, else the first CDN image, fetched now (once per post).
func (s *service) poster(ctx context.Context, src Source, post SocialPost, read []DraftImage, c *posterCache) *DraftImage {
	if c.tried {
		return c.img
	}
	c.tried = true
	switch {
	case len(read) > 0:
		c.img = &read[0]
	case len(post.ImageURLs) > 0:
		if imgs := s.postImages(ctx, src, post.ImageURLs[:1]); len(imgs) > 0 {
			c.img = &imgs[0]
		}
	}
	return c.img
}

// copyPoster stores the post's poster for the event eventID and links it.
// It runs outside a transaction (files writes object storage first); an
// unused or unlinked copy is deleted at once.
func (s *service) copyPoster(ctx context.Context, src Source, post SocialPost, read []DraftImage, c *posterCache,
	eventID uuid.UUID) {
	if s.d.Posters == nil {
		return
	}
	img := s.poster(ctx, src, post, read, c)
	if img == nil {
		return
	}
	a := authz.SystemActor(SocialPollJobName)
	id, err := s.d.Posters.PutFetched(ctx, a, files.FetchedFile{Purpose: files.PurposeIngestPoster, Name: posterName, Content: img.Data})
	if err != nil {
		s.d.Log.LogAttrs(ctx, slog.LevelWarn, "ingest poster not stored", slog.String("imported_event_id", eventID.String()),
			slog.String("err", err.Error()))
		return
	}
	linked := false
	err = s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		e, err := s.d.Store.LockEvent(ctx, eventID)
		switch {
		case errors.Is(err, errNotFound):
			return nil // deleted meanwhile
		case err != nil:
			return err
		case e.ImageFileID != nil || !wantsPoster(e.Status):
			return nil // another poster won, or the event left the public/review lists
		}
		if err := s.d.Posters.Attach(ctx, a, id, files.Owner{Module: ownerModule, EntityID: eventID,
			Purpose: files.PurposeIngestPoster}); err != nil {
			return err
		}
		if err := s.d.Store.SetEventImage(ctx, eventID, &id); err != nil {
			return err
		}
		linked = true
		return nil
	})
	if err != nil {
		linked = false // rolled back
		s.d.Log.LogAttrs(ctx, slog.LevelWarn, "ingest poster not linked", slog.String("imported_event_id", eventID.String()),
			slog.String("file_id", id.String()), slog.String("err", err.Error()))
	}
	if linked {
		s.m.posters.Add(1)
		return
	}
	// Unused: delete it now (files' orphan cleanup would within a day).
	if err := s.d.Posters.Delete(ctx, a, id); err != nil {
		s.d.Log.LogAttrs(ctx, slog.LevelWarn, "ingest unused poster not deleted, left to the orphan cleanup",
			slog.String("file_id", id.String()), slog.String("err", err.Error()))
	}
}

// dropPoster unlinks e's poster and deletes it in the caller's transaction
// (a acts: a user or a system job). An event without a poster is left
// alone; a gone event is no error.
func (s *service) dropPoster(ctx context.Context, a authz.Actor, e ImportedEvent) error {
	if e.ImageFileID == nil {
		return nil
	}
	if err := s.d.Store.SetEventImage(ctx, e.ID, nil); err != nil && !errors.Is(err, errNotFound) {
		return err
	}
	if s.d.Posters == nil {
		return nil // the reference is gone; files' poster stays (no files wired)
	}
	return s.d.Posters.Delete(ctx, a, *e.ImageFileID)
}

// posterActor is who deletes a poster on behalf of a: the user, else the
// system job (an anonymous removal request).
func posterActor(a authz.Actor, job string) authz.Actor {
	if a.IsUser() {
		return a
	}
	return authz.SystemActor(job)
}

// dropExpiredPosters deletes up to purgeBatch posters of events past their
// retention (ingest.purge_expired, before the events themselves).
func (s *service) dropExpiredPosters(ctx context.Context, a authz.Actor, now time.Time) (int, error) {
	refs, err := s.d.Store.ExpiredEventImages(ctx, now, purgeBatch)
	if err != nil {
		return 0, err
	}
	for _, r := range refs {
		if err := s.dropPoster(ctx, a, ImportedEvent{ID: r.EventID, ImageFileID: &r.FileID}); err != nil {
			return 0, err
		}
	}
	return len(refs), nil
}
