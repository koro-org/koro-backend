package ingest

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"path"
	"slices"
	"strings"
	"uuid"
)

// Whose event a shared post gives (BE-261; shared_posts.go says what a shared
// post is). It is the owner's, whichever page the post is read on:
//
//   - the owner's account is a source: the post is read as that source's own,
//     also on a partner's page (postReader). Its club, its record, its poster,
//     its row of the post ledger: the owner's page gives nothing to read or pay
//     twice. Of the partner remains that its page showed the event (partnerSaw);
//   - that source is not enabled (an admin paused it, the account could not be
//     read, the club claimed its profile): the event is the owner's club's all
//     the same, but waits for review (unverified_club). Nobody vouches for the
//     account while its source is off, and dropping the event would lose it;
//   - the account is no source: whose event it is is not known. It waits for
//     review under the partner's club (unverified_club), never public as the
//     partner's until a platform admin says it is;
//   - the account becomes a source later: its first reading takes over the
//     events its posts gave elsewhere (takeOver), without another call of the
//     language model: the facts are the post's, only the club was not known.
//
// What somebody decided stays where it is: an event the partner's club made its
// own or declined, one an admin hid or rejected. If the decision was about the
// club and not about the event (the club's own, wrong_club), the owner's
// account has its post read once more for its own club (missed).
//
// No account name is kept for any of this: the events of an owner without a
// source are found by its key (owner_key, BE-260).

// postReader is an account its posts are read for.
type postReader struct {
	src  Source
	book *recordBook
	// left are the events its posts gave another club and that somebody decided
	// on there (takeOver).
	left []ImportedEvent
}

// readerOf returns the reader of a social source's own posts, once it has
// taken over the events they gave elsewhere.
func (s *service) readerOf(ctx context.Context, src Source) (*postReader, error) {
	left, err := s.takeOver(ctx, src)
	if err != nil {
		return nil, err
	}
	book, err := s.openBook(ctx, src)
	if err != nil {
		return nil, err
	}
	return &postReader{src: src, book: book, left: left}, nil
}

// readerFor returns the reader of the posts of another account, nil when it is
// no source. Its source is as the page src was read: by the same provider; and
// not verified while it is off (a copy, never stored).
func (s *service) readerFor(ctx context.Context, src Source, owner string) (*postReader, error) {
	srcs, err := s.accountSources(ctx, platformOf(src.Adapter), owner)
	if err != nil || len(srcs) == 0 {
		return nil, err
	}
	// An account may have two (BE-226: its public page and the club's
	// connection; a Facebook page's posts and its events): the one that is read.
	of := srcs[0]
	if i := slices.IndexFunc(srcs, func(x Source) bool { return x.Enabled && x.Adapter != AdapterFacebookEvents }); i > 0 {
		of = srcs[i]
	}
	of.ProviderHint, of.ClubVerified = src.ProviderHint, of.ClubVerified && of.Enabled
	return s.readerOf(ctx, of)
}

// ownPost returns a shared post as its owner's own.
func ownPost(post SocialPost) SocialPost {
	post.Handle, post.Owner, post.owned = post.Owner, "", true
	return post
}

// missed reports whether a post that was read before, as row says, has to be
// read again for its owner: another account's reading gave an event and the
// owner has none of it, for it merged into that club's own event or that club
// decided on it. Not when the decision was about the event itself.
func (r *postReader) missed(row SocialPostRow, post SocialPost) bool {
	if !post.owned || row.SourceID == r.src.ID || len(r.book.ofPost(post.ExternalID)) > 0 {
		return false
	}
	if row.Outcome != PostImported && row.Outcome != PostQueued && row.Outcome != PostMerged {
		return false
	}
	return !slices.ContainsFunc(r.left, func(e ImportedEvent) bool {
		refused := e.Status == StatusHidden && !withdrawn(e) ||
			e.Status == StatusRejected && e.RejectReason != nil && *e.RejectReason != RejectWrongClub
		return refused && postIDOf(e) == post.ExternalID
	})
}

// postIDOf is the key of the post an event was read from: the last segment of
// its link, on every platform read so far (SocialPost.ExternalID).
func postIDOf(e ImportedEvent) string {
	u, err := url.Parse(e.SourceURL)
	if err != nil {
		return ""
	}
	return path.Base(strings.TrimSuffix(u.Path, "/"))
}

// keepPost writes a processed post to the ledger, as the post of the source it
// was read for, and what the page of src keeps of it. read is false once the
// account of src opted out: its other posts are not read.
func (s *service) keepPost(ctx context.Context, src Source, as *postReader, owner []byte, row SocialPostRow) (read bool, err error) {
	row.SourceID = as.src.ID
	shared := as.src.ID != src.ID
	if shared {
		if err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
			if ok, err := s.stillRead(ctx, as.src, owner); err != nil || !ok {
				return err
			}
			return s.d.Store.UpsertSocialPost(ctx, row)
		}); err != nil {
			return false, err
		}
		return s.partnerSaw(ctx, src, as, owner, row.ExternalID)
	}
	err = s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		stays, err := s.ownerStays(ctx, owner)
		if err != nil {
			return err
		}
		if read, err = s.stillRead(ctx, src, nil); err != nil || !read || !stays {
			return err // !stays: the post's owner left meanwhile, the account's other posts are read
		}
		return s.d.Store.UpsertSocialPost(ctx, row)
	})
	return read, err
}

// partnerSaw keeps that the page of src showed the events of a post of the
// account as: at its own page, not at the post. read as keepPost's.
func (s *service) partnerSaw(ctx context.Context, src Source, as *postReader, owner []byte, post string) (read bool, err error) {
	err = s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		stays, err := s.ownerStays(ctx, owner)
		if err != nil {
			return err
		}
		if read, err = s.stillRead(ctx, src, nil); err != nil || !read || !stays {
			return err
		}
		for _, id := range as.book.ofPost(post) {
			if err := s.sawElsewhere(ctx, id, src); err != nil {
				return err
			}
		}
		return nil
	})
	return read, err
}

// sawElsewhere keeps the page of src as another place the event id was seen at
// (not for an event of its own, nor one that is gone).
func (s *service) sawElsewhere(ctx context.Context, id uuid.UUID, src Source) error {
	e, err := s.d.Store.LockEvent(ctx, id)
	if errors.Is(err, errNotFound) || err == nil && e.SourceID != nil && *e.SourceID == src.ID {
		return nil
	}
	if err != nil {
		return err
	}
	return s.d.Store.AddEventSource(ctx, ImportedEventSource{ImportedEventID: id, SourceID: src.ID, URL: src.URL, SeenAt: s.now()})
}

// ---- an account that becomes a source

// takeOver gives the events that the posts of the account of src gave another
// club to the club of src, and returns the ones somebody decided on, which stay.
func (s *service) takeOver(ctx context.Context, src Source) ([]ImportedEvent, error) {
	key := accountKey(platformOf(src.Adapter), deref(src.Handle))
	var left []ImportedEvent
	var after *EventAfter
	for {
		evs, err := s.d.Store.ListEvents(ctx, EventFilter{OwnerKey: key}, after, purgeBatch)
		if err != nil {
			return nil, err
		}
		for _, e := range evs {
			if !listed(e) {
				left = append(left, e)
				continue
			}
			if err := s.takeEvent(ctx, src, key, e); err != nil {
				return nil, err
			}
		}
		if len(evs) < purgeBatch {
			return left, nil
		}
		last := evs[len(evs)-1]
		after = &EventAfter{StartsAt: last.StartsAt, ID: last.ID}
	}
}

// takeEvent moves one event to the club of src, as a change of its source
// (BE-250, rewrite): the facts and the poster stay, the club's reasons are the
// new club's. Onto an event that club lists already, it goes and that one
// stays. The other account keeps that it saw it, and src its record and its row
// of the ledger, so that an edit of the post changes this event.
func (s *service) takeEvent(ctx context.Context, src Source, key []byte, seen ImportedEvent) error {
	reasons, err := s.clubReasons(ctx, *src.ClubOrgID, src.ClubVerified)
	if err != nil {
		return err
	}
	done := changeNone
	err = s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		if stays, err := s.ownerStays(ctx, key); err != nil || !stays {
			return err
		}
		if ok, err := s.lockBoth(ctx, src.ID, seen.SourceID); err != nil || !ok {
			return err
		}
		old, err := s.d.Store.LockEvent(ctx, seen.ID)
		if errors.Is(err, errNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !listed(old) || !bytes.Equal(old.OwnerKey, key) || deref(old.SourceID) != deref(seen.SourceID) {
			return nil // decided on, or changed, meanwhile: the next reading sees it
		}
		rec := EventRecord{ImportedEventID: old.ID}
		done, err = s.rewrite(ctx, src, old, handedOver(old, src, reasons), &rec, &recordBook{scope: src.ID}, changeUpdated)
		if err != nil {
			return err
		}
		if old.ImageFileID != nil && rec.ImportedEventID == old.ID && bytes.Equal(old.ImageOwnerKey, key) {
			if err := s.d.Store.SetEventImage(ctx, old.ID, old.ImageFileID, &src.ID, nil); err != nil {
				return err
			}
		}
		if old.SourceID == nil {
			return nil // the account that read it is gone, with its records
		}
		return s.handOver(ctx, src, old, rec.ImportedEventID)
	})
	if err == nil {
		s.count(done)
	}
	return err
}

// lockBoth locks the source an event goes to and the one it comes from, by ID;
// ok is false when the first is gone.
func (s *service) lockBoth(ctx context.Context, to uuid.UUID, from *uuid.UUID) (ok bool, err error) {
	ids := []uuid.UUID{to}
	if from != nil && *from != to {
		ids = append(ids, *from)
	}
	slices.SortFunc(ids, uuid.UUID.Compare)
	ok = true
	for _, id := range ids {
		switch _, err := s.d.Store.LockSource(ctx, id); {
		case errors.Is(err, errNotFound):
			ok = ok && id != to
		case err != nil:
			return false, err
		}
	}
	return ok, nil
}

// handedOver is old as the event of src, whose club has these reasons to wait
// (none: public, unless the facts give one that is not decided yet).
func handedOver(old ImportedEvent, src Source, club []ReviewReason) ImportedEvent {
	next := old
	next.SourceID, next.UniversityID, next.ClubOrgID, next.OwnerKey = &src.ID, src.UniversityID, src.ClubOrgID, nil
	if next.SourceKind == SourceKindInstagram {
		next.SourceHandle = src.Handle
	}
	var reasons []string
	for _, r := range old.ReviewReasons {
		if r != string(ReviewPossibleDuplicate) && !slices.Contains(clubReasons, ReviewReason(r)) {
			reasons = append(reasons, r)
		}
	}
	if len(club) > 0 {
		next.Status = StatusPendingReview
	} else if len(reasons) == 0 {
		next.Status = StatusImported
	}
	for _, r := range club {
		reasons = append(reasons, string(r))
	}
	next.ReviewReasons = sortedReasons(reasons)
	return next
}

// handOver gives src what the source of old keeps of the post behind it: its
// records, which name the event id from now on, and its row of the ledger.
func (s *service) handOver(ctx context.Context, src Source, old ImportedEvent, id uuid.UUID) error {
	from, err := s.d.Store.GetSource(ctx, *old.SourceID)
	if err != nil {
		return err
	}
	if id != old.ID {
		if err := s.sawElsewhere(ctx, id, from); err != nil {
			return err
		}
	}
	book, err := s.openBook(ctx, from)
	if err != nil {
		return err
	}
	post := postIDOf(old)
	for _, r := range book.known {
		if r.ImportedEventID != old.ID || !bytes.Equal(r.GroupKey, book.seriesKey(recordPost+post)) {
			continue
		}
		r.SourceID, r.ImportedEventID = src.ID, id
		if err := s.d.Store.UpsertRecord(ctx, r); err != nil {
			return err
		}
	}
	rows, err := s.d.Store.SeenSocialPosts(ctx, platformOf(src.Adapter), []string{post})
	if err != nil {
		return err
	}
	row, ok := rows[post]
	if !ok || row.SourceID != from.ID {
		return nil
	}
	row.SourceID = src.ID
	return s.d.Store.UpsertSocialPost(ctx, row)
}
