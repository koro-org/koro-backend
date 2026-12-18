package ingest

import (
	"context"
	"crypto/sha256"
	"uuid"
)

// A post two accounts share (BE-260). Instagram shows a collaboration on both
// accounts' pages, so the post of one account (its owner, SocialPost.Owner) is
// read from the source of the other, its partner, too. The owner decides:
//
//   - the owner is on the opt-out list: its post is not read on a partner's
//     page either. Nothing of it goes to the language model, no image is
//     fetched and not even its key is kept (accountPosts). One under way when
//     the opt-out comes is dropped (ownerStays);
//   - the owner opts out later: the events read from its posts are hidden and
//     the posters copied from them deleted, whichever source brought them
//     (AdminOptOutSocialAccount). The partner's source runs on: its own posts
//     are its own;
//   - a partner is on the list, the owner is not: the partner's source is not
//     read, what came from it goes, and the owner's post is read on the
//     owner's page. It is the owner's announcement; the partner can take its
//     name off it on Instagram. Otherwise any account once named as a partner
//     could silence another club, and the names of the partners of every post
//     would have to be asked for, only to look them up here.
//
// What is kept for the second case is the owner's key (accountKey), and only
// when the owner is not the source's account: on the event and beside its
// poster, gone with them. Nothing else of the post names its owner: the
// source's sighting of an event another one lists keeps the source's own page
// instead of the post's link (sighting), and the post ledger has the post's
// key for 30 days, without an account.
//
// Whose club the event goes to, the owner's or the partner's, is shared_club.go's
// (BE-261). An owner whose account is a source answers for its posts as for any
// other of its own: the key is kept only for one that is not.
//
// Both connectors name the owner (Apify ownerUsername, Business Discovery
// username). A post whose owner is not named is read as the source's own.

// accountKey is how an account is remembered that is not a source: the
// SHA-256 of its platform and its name (accountName). It tells whether a post
// is an account's, never which account's it is.
//
// The stores compute the same over the opt-out list (AccountOptedOut).
func accountKey(p Platform, handle string) []byte {
	sum := sha256.Sum256([]byte(string(p) + ":" + handle))
	return sum[:]
}

// ownerKey is the key of the account a post read from src belongs to, nil when
// it is src's own (or not known).
func ownerKey(src Source, post SocialPost) []byte {
	if post.Owner == "" {
		return nil
	}
	return accountKey(platformOf(src.Adapter), post.Owner)
}

// ownerLeft reports whether the account of key is on the opt-out list (nil:
// the source's own post, which its source answers for).
func (s *service) ownerLeft(ctx context.Context, key []byte) (bool, error) {
	if key == nil {
		return false, nil
	}
	return s.d.Store.AccountOptedOut(ctx, key)
}

// ownerStays is ownerLeft's answer for a transaction that stores something of
// the post: it locks the account first, before any source, as its opt-out
// does. The opt-out waits for this transaction and takes what it stored, or
// this one waits and sees it.
func (s *service) ownerStays(ctx context.Context, key []byte) (bool, error) {
	if key == nil {
		return true, nil
	}
	if err := s.d.Store.LockAccount(ctx, key); err != nil {
		return false, err
	}
	left, err := s.ownerLeft(ctx, key)
	return !left, err
}

// sighting keeps that the source of seen also saw the event id, with the link
// it saw it at: for another account's post, the source's own page.
func (s *service) sighting(ctx context.Context, id uuid.UUID, seen ImportedEvent) error {
	link := seen.SourceURL
	if seen.OwnerKey != nil {
		src, err := s.d.Store.GetSource(ctx, *seen.SourceID)
		if err != nil {
			return err
		}
		link = src.URL
	}
	return s.d.Store.AddEventSource(ctx, ImportedEventSource{ImportedEventID: id, SourceID: *seen.SourceID, URL: link,
		SeenAt: seen.LastSeenAt})
}
