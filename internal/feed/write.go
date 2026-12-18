package feed

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/files"
	"koro/internal/orgs"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/httpx"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/outbox"
)

// CreatePost implements Service. Order: the org (404) → authz on its
// management surface (404/403) → the author kind → the org status (403)
// → the feed trust level (403 when suspended, BE-032) → the body (422) →
// in one transaction: the draft, its media and their attachment, the
// audit record and, with in.Publish, its publication (BE-243).
func (s *service) CreatePost(ctx context.Context, a authz.Actor, orgID uuid.UUID, in PostInput) (PostView, error) {
	o, err := s.org(ctx, orgID)
	if err != nil {
		return PostView{}, err
	}
	if err := authz.Can(ctx, a, authz.FeedPostCreate, authz.OrgResource(o.ID, string(o.Kind), string(o.Status))); err != nil {
		return PostView{}, err
	}
	kind, ok := authorKinds[o.Kind]
	if !ok {
		return PostView{}, authz.ErrForbidden
	}
	if in.Publish {
		if err := s.mayPublish(ctx, a, o); err != nil {
			return PostView{}, err
		}
	}
	if err := writable(a, o); err != nil {
		return PostView{}, err
	}
	if err := s.notSuspended(ctx, o); err != nil {
		return PostView{}, err
	}
	base := Post{
		OrgID: o.ID, AuthorOrgKind: kind, AuthorUserID: a.UserID, Status: StatusDraft, AudienceKind: AudiencePublic,
		AudienceKeys: []string{KeyAll}, AudienceDimCount: 1, SchemaVersion: 1,
	}
	if in.AudienceKind == "" {
		in.AudienceKind = AudiencePublic
	}
	ap, err := s.apply(ctx, a, o, base, in.patch(), nil)
	if err != nil {
		return PostView{}, err
	}
	hash, err := idempotency.Hash(struct {
		Op  string
		Org uuid.UUID
		In  PostInput
	}{"create", o.ID, in})
	if err != nil {
		return PostView{}, err
	}
	id, _, err := idempotency.Do(ctx, s.d.Idempotency, hash, func(ctx context.Context) (uuid.UUID, error) {
		p := ap.next
		p.ID = uuid.NewV7()
		p, err := s.posts().InsertPost(ctx, p)
		if err != nil {
			return uuid.Nil(), err
		}
		if _, err := s.writeMedia(ctx, a, p, nil, ap.media); err != nil {
			return uuid.Nil(), err
		}
		if err := s.d.Audit.Log(ctx, auditEvent(a, authz.FeedPostCreate, p, map[string]any{
			"kind": string(p.Kind), "audience_kind": string(p.AudienceKind), "commercial": p.CommercialFlag,
		})); err != nil {
			return uuid.Nil(), err
		}
		if in.Publish {
			return p.ID, s.publish(ctx, a, p.ID)
		}
		return p.ID, nil
	})
	if err != nil {
		return PostView{}, err
	}
	return s.managedView(ctx, a, id)
}

// mayPublish is the feed.post.publish decision on the draft a is about to
// write for o (PostInput.Publish), before the body is read: without the
// right nothing is written, not even the draft. The caller already acts on
// the org's management surface, so a refusal is 403, never 404. publish
// decides again on the stored row.
func (s *service) mayPublish(ctx context.Context, a authz.Actor, o orgs.OrgSummary) error {
	err := s.authorize(ctx, a, authz.FeedPostPublish, Post{OrgID: o.ID, Status: StatusDraft})
	if errors.Is(err, authz.ErrNotFound) {
		return authz.ErrForbidden
	}
	return err
}

// writeMedia replaces the media of p (before) by media and attaches every
// image to the post in the transaction (files k30: the upload was
// authorised for post_media; checkMedia checked its owner). nil media
// leaves them as they are. It returns the files of before that media no
// longer lists:
//
//   - a draft or a post in review (never seen by readers nor reported)
//     loses them for good: they are deleted after its rows (BE-155);
//   - a published post keeps them for the moderators (BE-158, the security
//     review's G-1): they leave post_media (no reader nor the author org
//     sees them again; post_media has no public copy, a signed URL lives
//     5 minutes) and stay attached to the post in post_dropped_media until
//     the post is purged or post_media_dropped takes them, so an edit
//     cannot destroy what was reported. An image listed again comes back
//     from there.
func (s *service) writeMedia(ctx context.Context, a authz.Actor, p Post, before []Media, media []MediaInput) ([]uuid.UUID, error) {
	if media == nil {
		return nil, nil
	}
	kept := make([]uuid.UUID, 0, len(media))
	for _, m := range media {
		kept = append(kept, m.FileID)
	}
	if p.Status == StatusPublished {
		// An image dropped by an earlier edit and listed again leaves the
		// dropped rows first (the retention sweep locks them in the same
		// order: the row, then the file).
		if _, err := s.media().ForgetDroppedMedia(ctx, kept); err != nil {
			return nil, err
		}
	}
	for _, id := range kept {
		if err := s.d.Files.Attach(ctx, a, id, files.Owner{Module: mediaOwner, EntityID: p.ID, Purpose: files.PurposePostMedia}); err != nil {
			return nil, err
		}
	}
	if err := s.media().ReplaceMedia(ctx, p.OrgID, p.ID, mediaRows(media)); err != nil {
		return nil, err
	}
	gone := files.Dropped(mediaFiles(before), kept)
	if p.Status != StatusPublished {
		return gone, files.DeleteDropped(ctx, s.d.Files, a, gone, nil)
	}
	if len(gone) == 0 {
		return nil, nil
	}
	now := s.now()
	dropped := make([]DroppedMedia, 0, len(gone))
	for _, m := range before {
		if slices.Contains(gone, m.FileID) {
			dropped = append(dropped, DroppedMedia{FileID: m.FileID, AltText: m.AltText, Width: m.Width, Height: m.Height, DroppedAt: now})
		}
	}
	// org_id from the locked posts row (06 H-38).
	return gone, s.media().DropMedia(ctx, p.OrgID, p.ID, dropped)
}

// mediaFiles returns the files of media in order.
func mediaFiles(media []Media) []uuid.UUID {
	out := make([]uuid.UUID, len(media))
	for i, m := range media {
		out[i] = m.FileID
	}
	return out
}

// droppedFiles returns the files of dropped images in order.
func droppedFiles(dropped []DroppedMedia) []uuid.UUID {
	out := make([]uuid.UUID, len(dropped))
	for i, m := range dropped {
		out[i] = m.FileID
	}
	return out
}

// locked reads the post for a change in the transaction carried by ctx:
// the row (locked; 404) → authz (404 invisible, 403 without the role) →
// the author org's status (403). org_id comes from the row (06 H-38).
func (s *service) locked(ctx context.Context, a authz.Actor, act authz.Action, id uuid.UUID) (Post, orgs.OrgSummary, error) {
	p, err := s.posts().LockPost(ctx, id)
	if err != nil {
		return Post{}, orgs.OrgSummary{}, err
	}
	if err := s.authorize(ctx, a, act, p); err != nil {
		return Post{}, orgs.OrgSummary{}, err
	}
	o, err := s.org(ctx, p.OrgID)
	if err != nil {
		return Post{}, orgs.OrgSummary{}, err
	}
	if err := writable(a, o); err != nil {
		return Post{}, orgs.OrgSummary{}, err
	}
	return p, o, nil
}

// UpdatePost implements Service. Order: the post (404) → authz (404/403) →
// the org status (403) → the post status (409: hidden and removed posts
// take no edit) → If-Match (428/412) → the patch (422; 409 for the kind,
// audience or label of a published post). An edit of a published post
// stamps edited_at.
func (s *service) UpdatePost(ctx context.Context, a authz.Actor, id uuid.UUID, ifMatch string, p PostPatch) (PostView, error) {
	err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		cur, o, err := s.locked(ctx, a, authz.FeedPostUpdate, id)
		if err != nil {
			return err
		}
		switch cur.Status {
		case StatusDraft, StatusPendingReview, StatusPublished:
		default:
			return ErrInvalidState
		}
		if err := httpx.CheckIfMatch(ifMatch, httpx.ETag(cur.UpdatedAt)); err != nil {
			return err
		}
		if p.empty() {
			return ErrEmptyPatch
		}
		media, err := s.media().MediaOf(ctx, []uuid.UUID{cur.ID})
		if err != nil {
			return err
		}
		ap, err := s.apply(ctx, a, o, cur, p, media[cur.ID])
		if err != nil {
			return err
		}
		next := ap.next
		if cur.Status == StatusPublished {
			now := s.now()
			next.EditedAt = &now
		}
		if next, err = s.posts().UpdatePost(ctx, next); err != nil {
			return err
		}
		gone, err := s.writeMedia(ctx, a, next, media[cur.ID], ap.media)
		if err != nil {
			return err
		}
		if err := s.changed(ctx, cur, next); err != nil {
			return err
		}
		meta := map[string]any{"status": string(next.Status), "media_replaced": ap.media != nil}
		if len(gone) > 0 {
			// The dropped images (IDs only): deleted for a draft, kept
			// for the moderators for a published post (BE-158).
			meta["dropped_file_ids"] = idStrings(gone)
			meta["dropped_kept"] = next.Status == StatusPublished
		}
		return s.d.Audit.Log(ctx, auditEvent(a, authz.FeedPostUpdate, next, meta))
	})
	if err != nil {
		return PostView{}, err
	}
	return s.managedView(ctx, a, id)
}

// emit publishes a feed event after the commit (mechanism A, 01 §6.2). A
// failure is logged, never returned: the business write stands.
func (s *service) emit(ctx context.Context, p domainevent.Payload, postID uuid.UUID) {
	s.emitFor(ctx, p, postAggType, postID)
}

// emitFor is emit for an aggregate of another type (a content report).
func (s *service) emitFor(ctx context.Context, p domainevent.Payload, aggType string, id uuid.UUID) {
	if err := outbox.EmitAfterCommit(ctx, s.d.Outbox, p, aggType, id); err != nil {
		s.d.Log.LogAttrs(ctx, slog.LevelWarn, "feed event not emitted",
			slog.String("topic", p.Topic()), slog.String("aggregate_id", id.String()), slog.String("err", err.Error()))
	}
}

// Changes of post.changed (BE-149).
const (
	changePublished = "published"
	changeEdited    = "edited"
	changeHidden    = "hidden"
	changeRemoved   = "removed"
	changeRestored  = "restored"
)

// changed writes post.changed (O, in the caller's transaction) when the
// write from prev to next touches what readers see: the post is or becomes
// published. Public is the anonymous read rule itself (authz, 03 §3.6) on
// the published post: the page koro-web caches (webcache, BE-149).
func (s *service) changed(ctx context.Context, prev, next Post) error {
	change := readerChange(prev.Status, next.Status)
	if change == "" {
		return nil
	}
	published := next
	published.Status = StatusPublished
	return outbox.Emit(ctx, s.d.Outbox, domainevent.PostChanged{
		PostID: next.ID, OrgID: next.OrgID, Public: anonymousReads(ctx, published), Change: change,
	}, postAggType, next.ID)
}

// readerChange names the change of a post's status for its readers; ""
// when it was and stays out of their sight (a draft, a post in review, a
// hidden post removed).
func readerChange(prev, next Status) string {
	switch {
	case prev == StatusPublished && next == StatusPublished:
		return changeEdited
	case next == StatusPublished && (prev == StatusHidden || prev == StatusRemoved):
		return changeRestored
	case next == StatusPublished:
		return changePublished
	case prev == StatusPublished && next == StatusHidden:
		return changeHidden
	case prev == StatusPublished:
		return changeRemoved
	}
	return ""
}

// needsReview is the pre-moderation rule of 02 §12.1 and T-15: a new org
// (no settings row) with fewer approved posts than the threshold, and a
// restricted org until its restriction ends, publish into review; a
// suspended org cannot publish. The platform org is always trusted.
func (s *service) needsReview(ctx context.Context, o orgs.OrgSummary, now time.Time) (bool, error) {
	if o.Kind == orgs.KindPlatform {
		return false, nil
	}
	st, ok, err := s.settings().OrgSettings(ctx, o.ID)
	if err != nil {
		return false, err
	}
	if !ok {
		return true, nil
	}
	switch st.TrustLevel {
	case TrustTrusted:
		return false, nil
	case TrustSuspended:
		return false, ErrPostingSuspended
	case TrustRestricted:
		if st.RestrictedUntil == nil || st.RestrictedUntil.After(now) {
			return true, nil
		}
	}
	return st.ApprovedPostsCount < s.d.ReviewThreshold, nil
}

// PublishPost implements Service: draft → published (trusted org,
// post.published) or pending_review (new or restricted org,
// post.submitted_for_review). Every image must be cleared by the scan
// (409 files.not_clean) and a shared event must still be a published
// public event (422).
func (s *service) PublishPost(ctx context.Context, a authz.Actor, id uuid.UUID) (PostView, error) {
	hash, err := idempotency.Hash(struct {
		Op   string
		Post uuid.UUID
	}{"publish", id})
	if err != nil {
		return PostView{}, err
	}
	_, _, err = idempotency.Do(ctx, s.d.Idempotency, hash, func(ctx context.Context) (uuid.UUID, error) {
		return id, s.publish(ctx, a, id)
	})
	if err != nil {
		return PostView{}, err
	}
	return s.managedView(ctx, a, id)
}

// publish moves the draft id to published or pending_review in the
// transaction carried by ctx: publishPost, and the creation that publishes
// at once (PostInput.Publish). A refusal rolls the caller's writes back.
func (s *service) publish(ctx context.Context, a authz.Actor, id uuid.UUID) error {
	p, o, err := s.locked(ctx, a, authz.FeedPostPublish, id)
	if err != nil {
		return err
	}
	if p.Status != StatusDraft {
		return ErrInvalidState
	}
	if err := s.publishable(ctx, o, p); err != nil {
		return err
	}
	now := s.now()
	review, err := s.needsReview(ctx, o, now)
	if err != nil {
		return err
	}
	next := p
	if review {
		next.Status = StatusPendingReview
	} else {
		next.Status, next.PublishedAt = StatusPublished, &now
	}
	if next, err = s.posts().UpdatePost(ctx, next); err != nil {
		return err
	}
	if err := s.changed(ctx, p, next); err != nil {
		return err
	}
	if review {
		s.emit(ctx, domainevent.PostSubmittedForReview{PostID: p.ID, OrgID: p.OrgID}, p.ID)
	} else {
		s.emit(ctx, domainevent.PostPublished{PostID: p.ID, OrgID: p.OrgID, Kind: string(p.Kind),
			Commercial: p.CommercialFlag}, p.ID)
	}
	return s.d.Audit.Log(ctx, auditEvent(a, authz.FeedPostPublish, next, map[string]any{
		"status": string(next.Status),
	}))
}

// publishable checks what publication needs besides the draft status: the
// shape of the kind, clean images and a shareable event.
func (s *service) publishable(ctx context.Context, o orgs.OrgSummary, p Post) error {
	media, err := s.media().MediaOf(ctx, []uuid.UUID{p.ID})
	if err != nil {
		return err
	}
	if err := shape(p, len(media[p.ID])); err != nil {
		return err
	}
	for _, m := range media[p.ID] {
		if s.d.Files == nil {
			return files.ErrNotClean
		}
		f, err := s.d.Files.Get(ctx, m.FileID)
		switch {
		case errors.Is(err, files.ErrNotFound):
			return files.ErrNotClean
		case err != nil:
			return err
		case !clean(f):
			return files.ErrNotClean
		}
	}
	if p.EventID != nil {
		if err := s.checkEvent(ctx, o, *p.EventID); err != nil {
			return err
		}
	}
	return s.checkTargets(ctx, p)
}

// DeletePost implements Service: a post that was never published (draft,
// pending_review) is deleted with its media rows and its targeted_post
// unit goes back to the company (04 §2.7 "+ hak iadesi", same
// transaction); a published or hidden one becomes removed (04 §2.7; kept
// 12 months, then purged: BE-057) and keeps its unit, which was used. A
// removed post is 404 for the author org (it sees it in its management
// list only). The deleted draft's image files go after its media rows, in
// the transaction (BE-155, T-247); a removed post keeps them until the
// purge.
func (s *service) DeletePost(ctx context.Context, a authz.Actor, id uuid.UUID) error {
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		p, _, err := s.locked(ctx, a, authz.FeedPostDelete, id)
		if err != nil {
			return err
		}
		switch p.Status {
		case StatusDraft, StatusPendingReview:
			if err := s.releaseUnit(ctx, p); err != nil {
				return err
			}
			if err := s.discardDispatch(ctx, a, p); err != nil { // BE-035: before the post (FK)
				return err
			}
			media, err := s.media().MediaOf(ctx, []uuid.UUID{p.ID})
			if err != nil {
				return err
			}
			if err := s.posts().DeletePost(ctx, p.OrgID, p.ID); err != nil { // media rows cascade
				return err
			}
			if err := files.DeleteDropped(ctx, s.d.Files, a, mediaFiles(media[p.ID]), nil); err != nil {
				return err
			}
		case StatusPublished, StatusHidden:
			now := s.now()
			next := p
			next.Status, next.RemovedAt = StatusRemoved, &now
			if _, err := s.posts().UpdatePost(ctx, next); err != nil {
				return err
			}
			if err := s.changed(ctx, p, next); err != nil {
				return err
			}
		default:
			return ErrInvalidState
		}
		return s.d.Audit.Log(ctx, auditEvent(a, authz.FeedPostDelete, p, map[string]any{
			"previous_status": string(p.Status),
			"quota_released":  p.EntitlementUsageID != nil && (p.Status == StatusDraft || p.Status == StatusPendingReview),
		}))
	})
}
