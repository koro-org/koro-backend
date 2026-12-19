package ingest

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/platform/problem"
)

// Social sources (BE-221; R-006 §4.4): a club's public account on a
// platform, one ingest_sources row of kind social whose adapter names the
// platform and whose handle names the account. A platform admin adds one
// with adminCreateIngestSource (the profile URL); discovery adds them in
// BE-223; the club itself opens its Instagram account's by connecting it
// (adapter instagram_graph, BE-226: instagram.go). It is read by ingest.social_poll through the platform's
// SocialFeed, never by ingest.fetch_due, and only for a club: its events
// are the club's (R-006 §4.7).

// socialAdapter is the SourceAdapter of a platform's public accounts: it
// yields KindSocial and parses nothing (the feed reads the posts, or the
// events: adapter facebook_events, an EventFeed).
type socialAdapter struct {
	name     AdapterName
	platform Platform
}

func (a socialAdapter) Name() AdapterName { return a.name }
func (socialAdapter) Kind() Kind          { return KindSocial }
func (socialAdapter) Accept() []string    { return nil }
func (socialAdapter) Parse(context.Context, Source, Page) (Parsed, error) {
	return Parsed{}, errUnsupported
}

// socialAdapters are the social adapters by platform; the first of a platform
// is the one discovery adds (adapterOf).
var socialAdapters = []socialAdapter{
	{AdapterInstagramPublic, PlatformInstagram}, {AdapterInstagramGraph, PlatformInstagram}, {AdapterXPublic, PlatformX},
	{AdapterFacebookPublic, PlatformFacebook}, {AdapterFacebookEvents, PlatformFacebook},
	{AdapterTikTokPublic, PlatformTikTok}, {AdapterLinkedInPublic, PlatformLinkedIn},
}

// statesEvents reports whether the adapter's answer is events (an EventFeed),
// not posts.
func (a socialAdapter) statesEvents() bool { return a.name == AdapterFacebookEvents }

// platformOf returns the platform of a social adapter ("" another adapter).
func platformOf(a AdapterName) Platform {
	for _, s := range socialAdapters {
		if s.name == a {
			return s.platform
		}
	}
	return ""
}

// runnable reports whether a source of the adapter can be enabled: an
// adapter that fetches, or a social one (its feed reads it).
func runnable(a SourceAdapter) bool {
	return a != nil && (a.Accept() != nil || a.Kind() == KindSocial)
}

// Handle shapes of the platforms (lower case).
var (
	xHandleRe        = regexp.MustCompile(`^[a-z0-9_]{1,15}$`)
	facebookHandleRe = regexp.MustCompile(`^[a-z0-9.]{5,50}$|^[0-9]{5,20}$`)
	tiktokHandleRe   = regexp.MustCompile(`^@[a-z0-9._]{2,24}$`)
	linkedinHandleRe = regexp.MustCompile(`^[a-z0-9-]{2,64}$`)
)

// facebookPaths are first path segments that are not a page.
var facebookPaths = []string{"events", "groups", "pages", "watch", "login", "share", "sharer", "people", "hashtag",
	"photo", "photos", "story.php", "permalink.php"}

// socialProfile reads the account of a profile URL on the adapter's
// platform and returns the canonical profile URL and the handle; ok is
// false for another host or a link that names no account.
func socialProfile(a AdapterName, raw string) (link, handle string, ok bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil {
		return "", "", false
	}
	p := platformOf(a)
	if p == "" || socialHost(u) != map[Platform]string{PlatformInstagram: "instagram", PlatformX: "twitter",
		PlatformFacebook: "facebook", PlatformTikTok: "tiktok", PlatformLinkedIn: "linkedin"}[p] {
		return "", "", false
	}
	seg := strings.ToLower(firstSegment(u.Path))
	switch p {
	case PlatformInstagram:
		h, found := instagramAccount(u)
		if !found {
			return "", "", false
		}
		return "https://www.instagram.com/" + h + "/", h, true
	case PlatformX:
		if !namesAccount(p, seg) {
			return "", "", false
		}
		return "https://x.com/" + seg, seg, true
	case PlatformFacebook:
		if seg == "profile.php" {
			seg = u.Query().Get("id")
		}
		if !namesAccount(p, seg) {
			return "", "", false
		}
		if a == AdapterFacebookEvents { // a source of its own: another address than the posts'
			return facebookURL + seg + hostedEventsPath, seg, true
		}
		return facebookURL + seg, seg, true
	case PlatformTikTok:
		if !strings.HasPrefix(seg, "@") || !namesAccount(p, seg[1:]) {
			return "", "", false
		}
		return "https://www.tiktok.com/" + seg, strings.TrimPrefix(seg, "@"), true
	case PlatformLinkedIn:
		parts := strings.Split(strings.Trim(strings.ToLower(u.Path), "/"), "/")
		if len(parts) < 2 || parts[0] != "company" || !namesAccount(p, parts[1]) {
			return "", "", false
		}
		return "https://www.linkedin.com/company/" + parts[1] + "/", parts[1], true
	}
	return "", "", false
}

// checkSocialSource reads the account of a social source's URL: the
// canonical profile URL, its host and the handle. A social source belongs
// to a club, and an account that opted out is never added again.
func (s *service) checkSocialSource(ctx context.Context, in SourceInput) (link, host, handle string, err error) {
	link, handle, ok := socialProfile(in.Adapter, in.URL)
	if !ok {
		return "", "", "", ErrURLNotAllowed.WithFields(ErrURLNotAllowed.At("body.url"))
	}
	if in.ClubOrgID == nil {
		return "", "", "", problem.Field("body.club_id", "a social account is a club's")
	}
	out, err := s.d.Store.OptedOut(ctx, platformOf(in.Adapter), []string{handle})
	if err != nil {
		return "", "", "", err
	}
	if out[handle] {
		return "", "", "", ErrAccountOptedOut
	}
	u, _ := url.Parse(link)
	return link, u.Hostname(), handle, nil
}

// OptOutInput is the body of adminOptOutSocialAccount.
type OptOutInput struct {
	Platform Platform
	Handle   string
}

// OptOutResult says what an opt-out changed.
type OptOutResult struct {
	Platform      Platform
	Handle        string
	Created       bool // false: the account had opted out already
	SourcesPaused int
	EventsHidden  int
}

// AdminOptOutSocialAccount records that an account's owner asked that it
// not be read, a social account or one of a feed platform (feed_sites.go: a
// Luma calendar, a Meetup group, a YouTube channel; R-006 §4.8;
// ingest.source.update: a platform admin acting on the owner's request): the
// opt-out holds until it is taken back (AdminWithdrawOptOut), the account's sources
// pause (optout), their events that are public or waiting are hidden
// (removal_request) and what they left elsewhere (the processed posts, the
// sightings of other sources' events, the posters those events show: BE-257)
// is deleted. What its posts left on another account's page goes the same way,
// though that account's source runs on (shared_posts.go, BE-260). All in one
// transaction with the audit records (one per paused source; the opt-out's own
// record names the platform only). The request's contact details are never
// stored here. A name the platform does not give (a YouTube @name) would stop
// nothing: 422 on the field.
func (s *service) AdminOptOutSocialAccount(ctx context.Context, a authz.Actor, in OptOutInput) (OptOutResult, error) {
	if err := authz.Can(ctx, a, authz.IngestSourceUpdate, adminSurface); err != nil {
		return OptOutResult{}, err
	}
	handle := accountName(in.Handle)
	switch {
	case !slices.Contains(OptOutPlatforms(), in.Platform):
		return OptOutResult{}, problem.Field("body.platform", "unknown platform")
	case !namesAccount(in.Platform, handle):
		return OptOutResult{}, problem.Field("body.handle", accountShapes[in.Platform])
	}
	out := OptOutResult{Platform: in.Platform, Handle: handle}
	var ended []InstagramConnection // BE-226: the club's connection to the account goes too
	err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		ended = nil
		created, err := s.d.Store.InsertOptOut(ctx, SocialOptOut{Platform: in.Platform, Handle: handle})
		if err != nil {
			return err
		}
		out.Created = created
		key := accountKey(in.Platform, handle)
		if err := s.d.Store.LockAccount(ctx, key); err != nil {
			return err
		}
		srcs, err := s.accountSources(ctx, in.Platform, handle)
		if err != nil {
			return err
		}
		ids := make([]uuid.UUID, len(srcs))
		for i, src := range srcs {
			ids[i] = src.ID
		}
		if out.SourcesPaused, err = s.lockOptedOut(ctx, ids, key); err != nil {
			return err
		}
		posters, err := s.dropSourcePosters(ctx, a, ids, key)
		if err != nil {
			return err
		}
		for _, src := range srcs {
			if src.Adapter == AdapterInstagramGraph {
				was, err := s.endConnection(ctx, a, src.ID, EndedOptOut, nil)
				if err != nil {
					return err
				}
				if was != nil {
					ended = append(ended, *was)
				}
			}
			n, err := s.hideEvents(ctx, a, EventFilter{SourceID: &src.ID})
			if err != nil {
				return err
			}
			if _, err := s.d.Store.ForgetSourcePosts(ctx, src.ID); err != nil {
				return err
			}
			out.EventsHidden += n
			if err := s.auditSource(ctx, a, authz.IngestSourceUpdate, src, map[string]any{
				"optout": true, "events_hidden": n}); err != nil {
				return err
			}
		}
		shared, err := s.hideEvents(ctx, a, EventFilter{OwnerKey: key})
		if err != nil {
			return err
		}
		out.EventsHidden += shared
		return s.d.Audit.Log(ctx, audit.Event{
			Action: string(authz.IngestSourceUpdate), Outcome: audit.Success, ResourceType: resourceOptOut,
			Metadata: map[string]any{"platform": string(in.Platform), "created": created, "sources_paused": out.SourcesPaused,
				"posters_deleted": posters, "shared_events_hidden": shared},
		}.By(a))
	})
	if err != nil {
		return OptOutResult{}, err
	}
	for _, was := range ended {
		s.revokeSealed(ctx, was)
	}
	return out, nil
}

// resourceOptOut is the audit resource type of an opt-out.
const resourceOptOut = "ingest_social_optout"

// maxAccountSources bounds the sources of one account (one per adapter).
const maxAccountSources = 20

// lockOptedOut locks every source an opt-out touches before any event, the
// order of the runs (stillRead), and by ID, the order of another opt-out: the
// account's own (ids), which it pauses, and those that read its posts on
// another account's page (key), which run on. It returns how many it paused.
func (s *service) lockOptedOut(ctx context.Context, ids []uuid.UUID, key []byte) (int, error) {
	shared, err := s.d.Store.SharedEventSources(ctx, key)
	if err != nil {
		return 0, err
	}
	all := slices.Concat(ids, shared)
	slices.SortFunc(all, uuid.UUID.Compare)
	n := 0
	for _, id := range slices.Compact(all) {
		if !slices.Contains(ids, id) {
			if _, err := s.d.Store.LockSource(ctx, id); err != nil && !errors.Is(err, errNotFound) {
				return n, err
			}
			continue
		}
		paused, err := s.pauseOptedOut(ctx, id)
		if err != nil {
			return n, err
		}
		if paused {
			n++
		}
	}
	return n, nil
}

// pauseOptedOut pauses a source while its opt-out holds (optout).
func (s *service) pauseOptedOut(ctx context.Context, id uuid.UUID) (bool, error) {
	src, err := s.d.Store.LockSource(ctx, id)
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if src.PausedReason != nil && *src.PausedReason == PausedOptOut {
		return false, nil
	}
	reason := PausedOptOut
	src.Enabled, src.PausedReason, src.NextRunAt = false, &reason, nil
	return true, s.d.Store.UpdateSource(ctx, src)
}

// hideEvents hides the events of an account that opted out, a source's or the
// ones read from its shared posts (of), that are public or waiting for review
// (removal_request: the account's owner asked) and returns how many. One the
// source had withdrawn is hidden by the request too, or another source that
// states it could bring it back (BE-253). A poster another account gave them
// goes too (BE-238; a acts; the account's own are gone already,
// dropSourcePosters); an event the club made its own is the club's.
func (s *service) hideEvents(ctx context.Context, a authz.Actor, of EventFilter) (int, error) {
	n := 0
	var after *EventAfter
	reason := HiddenByRequest
	of.Statuses = []Status{StatusImported, StatusPendingReview, StatusHidden, StatusRejected}
	for {
		evs, err := s.d.Store.ListEvents(ctx, of, after, purgeBatch)
		if err != nil {
			return n, err
		}
		for _, e := range evs {
			if listed(e) || withdrawn(e) {
				if err := s.d.Store.SetEventStatus(ctx, e.ID, StatusHidden, &reason, nil); err != nil {
					return n, err
				}
			}
			if err := s.dropPoster(ctx, a, e); err != nil {
				return n, err
			}
			if listed(e) {
				n++
			}
		}
		if len(evs) < purgeBatch {
			return n, nil
		}
		last := evs[len(evs)-1]
		after = &EventAfter{StartsAt: last.StartsAt, ID: last.ID}
	}
}
