package ingest

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/platform/page"
	"koro/internal/platform/problem"
)

// What an opt-out holds (BE-253; recorded by AdminOptOutSocialAccount,
// social_source.go). While an account is on the list (ingest_social_optouts),
// nothing of it becomes public again:
//
//   - its sources are not read (claim) nor enabled (AdminUpdateSource), and a
//     run that was under way when the opt-out came stores nothing more
//     (stillRead);
//   - a platform admin cannot publish one of its events, from any state
//     (lockToPublish);
//   - its source cannot bring an event back: what it had withdrawn itself is
//     hidden by the request from then on (hideEvents);
//   - the posters copied from it are deleted, also from another source's event,
//     which stays (dropSourcePosters), and a copy under way is dropped
//     (copyPoster; BE-257);
//   - its posts are not read on another account's page either, and what they
//     left there goes the same way (shared_posts.go; BE-260).
//
// Who writes about an account locks in one order: the account (LockAccount),
// the sources by ID, the events.
//
// The club's own acts are not the collection's and are never held: its quick
// import, and making a listed event its own draft. An event hidden by an
// anonymous removal request (RequestRemoval) is another matter: anyone may ask,
// nobody checks who asked, and the request is about one event, so a platform
// admin who finds it unfounded still restores it.
//
// The list itself is the admin's: it is read here, and an entry is taken back
// when it was mistyped or the owner returned (AdminWithdrawOptOut), which
// makes nothing public and starts nothing.

// ---- account names

var (
	// youtubeHandleRe is youtubeChannelRe in lower case, as opt-outs keep it.
	youtubeHandleRe = regexp.MustCompile(`^uc[a-z0-9_-]{22}$`)
	// lumaIDRe are Luma's IDs of an event and of a person: no calendar.
	lumaIDRe = regexp.MustCompile(`^(evt|usr)-`)
)

// First path segments that are no account.
var (
	xPaths      = []string{"home", "i", "search"}
	lumaPaths   = []string{"calendar", "create", "discover", "embed", "event", "home", "ics", "signin", "user"}
	meetupPaths = []string{"events", "find", "home", "login", "topics"}
)

// accountShapes says what an account's name is on each platform (the 422 of a
// name that is none).
var accountShapes = map[Platform]string{
	PlatformInstagram: "is not an Instagram account name",
	PlatformX:         "is not an X account name",
	PlatformFacebook:  "is not a Facebook page's name or numeric ID",
	PlatformTikTok:    "is not a TikTok account name",
	PlatformLinkedIn:  "is not a LinkedIn company page's name",
	PlatformYouTube:   "must be the channel's ID (UC and 22 characters), not its @name",
	PlatformLuma:      "is neither a Luma calendar's ID (cal-…) nor its page's name",
	PlatformMeetup:    "is not a Meetup group's name in its address",
}

// accountName is how an account's name is kept: lower case, without "@".
func accountName(raw string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(raw)), "@")
}

// namesAccount reports whether name (accountName) can be an account of the
// platform: the shape its sources are matched by. Whether the account exists
// is not asked: nothing is fetched for it.
func namesAccount(p Platform, name string) bool {
	if !handleRe.MatchString(name) {
		return false
	}
	switch p {
	case PlatformInstagram:
		return instagramAccountRe.MatchString(name) && !slices.Contains(instagramPaths, name)
	case PlatformX:
		return xHandleRe.MatchString(name) && !slices.Contains(xPaths, name)
	case PlatformFacebook:
		return facebookHandleRe.MatchString(name) && !slices.Contains(facebookPaths, name)
	case PlatformTikTok:
		return tiktokHandleRe.MatchString("@" + name)
	case PlatformLinkedIn:
		return linkedinHandleRe.MatchString(name)
	case PlatformYouTube:
		return youtubeHandleRe.MatchString(name)
	case PlatformLuma:
		return !lumaIDRe.MatchString(name) && !slices.Contains(lumaPaths, name)
	case PlatformMeetup:
		return !slices.Contains(meetupPaths, name)
	}
	return false
}

// ---- what an opt-out holds

// accountOf is the account a source reads ("" a site of its own).
func accountOf(src Source) (Platform, string) {
	if p := platformOf(src.Adapter); p != "" {
		return p, deref(src.Handle)
	}
	p, handle, _ := feedAccountOf(src.URL)
	return p, handle
}

// sourceOptedOut reports whether the account of a source is on the list, or
// the account of the page that named it (a Luma page's event pages do not say
// whose they are).
func (s *service) sourceOptedOut(ctx context.Context, src Source) (bool, error) {
	for {
		if p, handle := accountOf(src); handle != "" {
			out, err := s.d.Store.OptedOut(ctx, p, []string{handle})
			if err != nil || out[handle] {
				return out[handle], err
			}
		}
		if src.ParentID == nil {
			return false, nil
		}
		parent, err := s.d.Store.GetSource(ctx, *src.ParentID)
		if errors.Is(err, errNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		src = parent
	}
}

// stillRead locks a source in the caller's transaction, the one that stores
// what a run read, and reports whether it may: not once its account opted out
// while the run was under way, nor the owner of the post it read (nil: the
// source's own, shared_posts.go). The opt-out locks the source too: it waits
// for this transaction and hides what it stored, or this one waits and sees it.
func (s *service) stillRead(ctx context.Context, src Source, owner []byte) (bool, error) {
	if stays, err := s.ownerStays(ctx, owner); err != nil || !stays {
		return false, err
	}
	if p, _ := accountOf(src); p == "" {
		return true, nil // a site of its own has no account to leave
	}
	cur, err := s.d.Store.LockSource(ctx, src.ID)
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if cur.Adapter == AdapterInstagramGraph && !cur.Enabled {
		return false, nil // its connection ended meanwhile (BE-226)
	}
	out, err := s.sourceOptedOut(ctx, cur)
	return !out, err
}

// lockToPublish locks an event that an admin is about to make public and
// reports whether its account opted out. The owner of its post and its source
// are locked first, in the opt-out's order, so that one of the two sees the
// other's work.
func (s *service) lockToPublish(ctx context.Context, id uuid.UUID) (e ImportedEvent, optedOut bool, err error) {
	seen, err := s.d.Store.GetEvent(ctx, id)
	if err != nil {
		return seen, false, err
	}
	if seen.OwnerKey != nil {
		if err := s.d.Store.LockAccount(ctx, seen.OwnerKey); err != nil {
			return seen, false, err
		}
	}
	if seen.SourceID != nil {
		if _, err := s.d.Store.LockSource(ctx, *seen.SourceID); err != nil && !errors.Is(err, errNotFound) {
			return seen, false, err
		}
	}
	if e, err = s.d.Store.LockEvent(ctx, id); err != nil {
		return e, false, err
	}
	optedOut, err = s.eventOptedOut(ctx, e)
	return e, optedOut, err
}

// eventOptedOut reports whether the account an event was read from opted out:
// the owner of its post or its source's; for an event whose source is gone (a
// one-off page), the one its link names.
func (s *service) eventOptedOut(ctx context.Context, e ImportedEvent) (bool, error) {
	if left, err := s.ownerLeft(ctx, e.OwnerKey); err != nil || left {
		return left, err
	}
	if e.SourceID != nil {
		src, err := s.d.Store.GetSource(ctx, *e.SourceID)
		if err == nil {
			return s.sourceOptedOut(ctx, src)
		}
		if !errors.Is(err, errNotFound) {
			return false, err
		}
	}
	return s.feedOptedOut(ctx, e.SourceURL)
}

// ---- the list

// OptOutAfter is the keyset position of the opt-out list, newest first
// (created_at, platform, handle, all descending).
type OptOutAfter struct {
	Platform  Platform
	Handle    string
	CreatedAt time.Time
}

// OptOutFilter narrows the opt-out list ("" any platform).
type OptOutFilter struct {
	Platform Platform
}

// OptOutQuery narrows adminListSocialOptOuts.
type OptOutQuery struct {
	Filter OptOutFilter
	Limit  int
	After  *OptOutAfter
}

// OptOutItem is an opt-out with the number of sources it holds: none for an
// account that was never a source, or whose name was mistyped.
type OptOutItem struct {
	OptOut  SocialOptOut
	Sources int
}

// OptOutPage is a page of opt-outs.
type OptOutPage struct {
	Items []OptOutItem
	Next  *OptOutAfter
}

// AdminListOptOuts implements Service.
func (s *service) AdminListOptOuts(ctx context.Context, a authz.Actor, q OptOutQuery) (OptOutPage, error) {
	if err := authz.Can(ctx, a, authz.IngestSourceList, adminSurface); err != nil {
		return OptOutPage{}, err
	}
	if q.Filter.Platform != "" && !slices.Contains(OptOutPlatforms(), q.Filter.Platform) {
		return OptOutPage{}, problem.Field("query.platform", "unknown platform")
	}
	limit := page.ClampLimit(q.Limit)
	rows, err := s.d.Store.ListOptOuts(ctx, q.Filter, q.After, limit+1)
	if err != nil {
		return OptOutPage{}, err
	}
	rows, more := page.Cut(rows, limit)
	out := OptOutPage{Items: make([]OptOutItem, len(rows))}
	for i, o := range rows {
		srcs, err := s.accountSources(ctx, o.Platform, o.Handle)
		if err != nil {
			return OptOutPage{}, err
		}
		out.Items[i] = OptOutItem{OptOut: o, Sources: len(srcs)}
	}
	if more {
		out.Next = ptr(OptOutAfter(rows[len(rows)-1]))
	}
	return out, nil
}

// WithdrawReason is why an opt-out is taken back.
type WithdrawReason string

// Withdraw reasons.
const (
	WithdrawMistyped WithdrawReason = "mistyped"       // the wrong account was recorded
	WithdrawReturned WithdrawReason = "owner_returned" // the owner wants it read again
)

// WithdrawReasons lists the withdraw reasons.
func WithdrawReasons() []WithdrawReason { return []WithdrawReason{WithdrawMistyped, WithdrawReturned} }

// WithdrawInput is the body of adminWithdrawSocialOptOut.
type WithdrawInput struct {
	Platform Platform
	Handle   string
	Reason   WithdrawReason
}

// WithdrawResult says what taking an opt-out back left.
type WithdrawResult struct {
	Platform Platform
	Handle   string
	// SourcesPaused are the account's sources an admin may enable now.
	SourcesPaused int
}

// AdminWithdrawOptOut implements Service: the row is deleted (Q-97: it is kept
// while the objection holds), in one transaction with the audit records, which
// name the platform and the reason but not the account. Nothing becomes public
// and nothing is read by itself: the account's sources stay paused (admin, no
// longer optout) and its events stay hidden until an admin enables or restores
// them one by one. A source another opt-out holds too stays held. The name is
// not checked against its platform's shape: an entry older than the check is
// taken back all the same.
func (s *service) AdminWithdrawOptOut(ctx context.Context, a authz.Actor, in WithdrawInput) (WithdrawResult, error) {
	if err := authz.Can(ctx, a, authz.IngestSourceUpdate, adminSurface); err != nil {
		return WithdrawResult{}, err
	}
	out := WithdrawResult{Platform: in.Platform, Handle: accountName(in.Handle)}
	switch {
	case !slices.Contains(OptOutPlatforms(), in.Platform):
		return WithdrawResult{}, problem.Field("body.platform", "unknown platform")
	case !slices.Contains(WithdrawReasons(), in.Reason):
		return WithdrawResult{}, problem.Field("body.reason", "unknown reason")
	}
	err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		deleted, err := s.d.Store.DeleteOptOut(ctx, in.Platform, out.Handle)
		if err != nil {
			return err
		}
		if !deleted {
			return ErrNotFound
		}
		srcs, err := s.accountSources(ctx, in.Platform, out.Handle)
		if err != nil {
			return err
		}
		for _, src := range srcs {
			released, err := s.releaseOptedOut(ctx, a, src.ID, in.Reason)
			if err != nil {
				return err
			}
			if released {
				out.SourcesPaused++
			}
		}
		return s.d.Audit.Log(ctx, audit.Event{
			Action: string(authz.IngestSourceUpdate), Outcome: audit.Success, ResourceType: resourceOptOut,
			Reason:   string(in.Reason),
			Metadata: map[string]any{"platform": string(in.Platform), "withdrawn": true, "sources_paused": out.SourcesPaused},
		}.By(a))
	})
	if err != nil {
		return WithdrawResult{}, err
	}
	return out, nil
}

// releaseOptedOut turns a source's permanent pause (optout) into an admin's,
// unless another opt-out still holds it.
func (s *service) releaseOptedOut(ctx context.Context, a authz.Actor, id uuid.UUID, why WithdrawReason) (bool, error) {
	src, err := s.d.Store.LockSource(ctx, id)
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	if err != nil || src.PausedReason == nil || *src.PausedReason != PausedOptOut {
		return false, err
	}
	if out, err := s.sourceOptedOut(ctx, src); err != nil || out {
		return false, err
	}
	src.PausedReason = ptr(PausedAdmin)
	if err := s.d.Store.UpdateSource(ctx, src); err != nil {
		return false, err
	}
	return true, s.auditSource(ctx, a, authz.IngestSourceUpdate, src, map[string]any{"optout": false, "why": string(why)})
}
