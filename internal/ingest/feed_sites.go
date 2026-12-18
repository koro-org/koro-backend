package ingest

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"uuid"
)

// The platforms whose free feeds the rss adapter reads in code (BE-225;
// R-006 §2.4, §9 row 6): a Luma calendar's and a Meetup group's iCalendar, a
// YouTube channel's Atom feed. They are ordinary events sources: fetched
// under robots.txt, the host gap and the SSRF guard like a club's own page.
// What the platform adds is an account: its feed has one canonical address
// (a channel is added once), only a public calendar's is accepted (Luma's and
// Meetup's personal feeds list what a person attends), and its owner can opt
// out for good like a social account's (ingest_social_optouts, R-006 §4.8).
//
// YouTube's robots.txt refuses /feeds/videos.xml to every robot (2026-12-18):
// a channel's source is read through the YouTube Data API instead (BE-262,
// videos.go), its robots.txt not asked; without an API key it pauses with
// reason robots on its first run (youtube_api_off) and nothing is fetched. Kommunity is not here: it documents no API to read and
// is not used without its permission (R-006 §8 K-8).

// Feed platforms: accounts that can opt out, never read by a SocialFeed.
const (
	PlatformYouTube Platform = "youtube"
	PlatformLuma    Platform = "luma"
	PlatformMeetup  Platform = "meetup"
)

// OptOutPlatforms lists the platforms an account can opt out of
// (ingest_social_optouts_platform_chk): the social ones and the feeds'.
func OptOutPlatforms() []Platform {
	return append(Platforms(), PlatformYouTube, PlatformLuma, PlatformMeetup)
}

// feedSite is one feed platform.
type feedSite struct {
	platform Platform
	domains  []string
	// account reads the account a URL of the platform names ("" none) and,
	// when the URL is the account's public feed, the feed's canonical URL.
	account func(u *url.URL) (handle, feed string)
	// eventPage reports whether a path is an event's page.
	eventPage func(path string) bool
}

var (
	youtubeChannelRe = regexp.MustCompile(`^UC[A-Za-z0-9_-]{22}$`)
	lumaCalendarRe   = regexp.MustCompile(`^cal-[A-Za-z0-9]{1,60}$`)
	lumaCalendarPath = regexp.MustCompile(`^/(?:embed/)?calendar/(cal-[A-Za-z0-9]{1,60})(?:/events)?/?$`)
	lumaPageRe       = regexp.MustCompile(`^/(event/)?[A-Za-z0-9._-]+/?$`)
	meetupEventRe    = regexp.MustCompile(`^/([a-z]{2}-[A-Z]{2}/)?[^/]+/events/[A-Za-z0-9]+/?$`)
	localeRe         = regexp.MustCompile(`^[a-z]{2}-[A-Z]{2}$`)
)

var feedSites = []feedSite{
	{platform: PlatformYouTube, domains: []string{"youtube.com"}, account: youtubeAccount,
		eventPage: func(string) bool { return false }},
	{platform: PlatformLuma, domains: []string{"lu.ma", "luma.com"}, account: lumaAccount,
		eventPage: lumaPageRe.MatchString},
	{platform: PlatformMeetup, domains: []string{"meetup.com"}, account: meetupAccount,
		eventPage: meetupEventRe.MatchString},
}

const youtubeFeedPath = "/feeds/videos.xml"

// youtubeAccount reads /channel/<id> and the channel's feed.
func youtubeAccount(u *url.URL) (handle, feed string) {
	id, isFeed := strings.CutPrefix(strings.TrimSuffix(u.Path, "/"), "/channel/")
	isFeed = !isFeed && u.Path == youtubeFeedPath
	if isFeed {
		id = u.Query().Get("channel_id")
	}
	switch {
	case !youtubeChannelRe.MatchString(id):
		return "", ""
	case isFeed:
		return strings.ToLower(id), channelFeedOf(id)
	}
	return strings.ToLower(id), ""
}

// channelFeedOf is the canonical feed URL of a channel.
func channelFeedOf(id string) string {
	return "https://www.youtube.com" + youtubeFeedPath + "?channel_id=" + id
}

// youtubeChannelPage returns the channel ID of a channel's page on YouTube
// (/channel/<id>, and one of its tabs: /channel/<id>/videos …), "" for any
// other URL.
func youtubeChannelPage(u *url.URL) string {
	if site := feedSiteOf(u); site == nil || site.platform != PlatformYouTube {
		return ""
	}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(segs) < 2 || len(segs) > 3 || segs[0] != "channel" || !youtubeChannelRe.MatchString(segs[1]) {
		return ""
	}
	return segs[1]
}

// youtubeHandleOf returns the handle a YouTube URL names (youtube.com/@name
// and its tabs; BE-270), "" for any other URL, one the guard would refuse
// included (no https, user info, a port). It is not checked: youtubeAtHandleRe.
func youtubeHandleOf(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return ""
	}
	if site := feedSiteOf(u); site == nil || site.platform != PlatformYouTube {
		return ""
	}
	if seg := firstSegment(u.Path); strings.HasPrefix(seg, "@") {
		return seg
	}
	return ""
}

// lumaAccount reads a calendar's iCalendar (…/ics/get?entity=calendar&
// id=cal-…), its page by ID (luma.com/calendar/cal-…, also embedded) and a
// page's name (luma.com/<name>). Which name an ID has only Luma knows: a
// calendar read by both is two accounts here. A person's feed (another entity)
// names no account and is no feed.
func lumaAccount(u *url.URL) (handle, feed string) {
	if u.Path == "/ics/get" {
		id := u.Query().Get("id")
		if u.Query().Get("entity") != "calendar" || !lumaCalendarRe.MatchString(id) {
			return "", ""
		}
		return strings.ToLower(id), "https://" + strings.ToLower(u.Hostname()) + "/ics/get?entity=calendar&id=" + id
	}
	if m := lumaCalendarPath.FindStringSubmatch(u.Path); m != nil {
		return strings.ToLower(m[1]), ""
	}
	seg := strings.ToLower(firstSegment(u.Path))
	if !namesAccount(PlatformLuma, seg) {
		return "", ""
	}
	return seg, ""
}

// meetupAccount reads the group of any of its pages (/<group>/…, after a
// locale) and its iCalendar (/<group>/events/ical/). /events/ical/<member>/…
// is a person's.
func meetupAccount(u *url.URL) (handle, feed string) {
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(segs) > 1 && localeRe.MatchString(segs[0]) {
		segs = segs[1:]
	}
	group := strings.ToLower(segs[0])
	if !namesAccount(PlatformMeetup, group) {
		return "", ""
	}
	if len(segs) == 3 && segs[1] == "events" && segs[2] == "ical" {
		return group, "https://www.meetup.com/" + group + "/events/ical/"
	}
	return group, ""
}

// onDomain reports whether host is domain or a subdomain of it.
func onDomain(host, domain string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return host == domain || strings.HasSuffix(host, "."+domain)
}

// feedSiteOf returns the feed platform of a URL (nil: another site).
func feedSiteOf(u *url.URL) *feedSite {
	if u == nil {
		return nil
	}
	for i := range feedSites {
		if slices.ContainsFunc(feedSites[i].domains, func(d string) bool { return onDomain(u.Hostname(), d) }) {
			return &feedSites[i]
		}
	}
	return nil
}

// feedAccountOf returns the platform ("" another site) and the account a
// URL names, and the canonical feed URL when it is the account's feed.
func feedAccountOf(raw string) (p Platform, handle, feed string) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", ""
	}
	site := feedSiteOf(u)
	if site == nil {
		return "", "", ""
	}
	handle, feed = site.account(u)
	return site.platform, handle, feed
}

// youtubeFeedURL reports whether u is what the guard lets through of
// YouTube, a host it otherwise never fetches (profileHost): a channel's feed
// and the robots.txt that decides on it.
func youtubeFeedURL(u *url.URL) bool {
	if u.Scheme != "https" || !strings.EqualFold(u.Hostname(), "www.youtube.com") {
		return false
	}
	if u.Path == "/robots.txt" && u.RawQuery == "" {
		return true
	}
	_, feed := youtubeAccount(u)
	return feed != ""
}

// platformEventPage returns raw when it is an event's page on the platform of
// a calendar fetched from base (Luma serves calendars from api.lu.ma and
// events from luma.com), without its query: a guest's link carries their key.
func platformEventPage(base *url.URL, raw string) string {
	site := feedSiteOf(base)
	u, err := url.Parse(strings.TrimSpace(raw))
	if site == nil || err != nil || feedSiteOf(u) != site || !site.eventPage(u.Path) {
		return ""
	}
	u.RawQuery, u.Fragment, u.RawFragment, u.ForceQuery = "", "", "", false
	if out, _, err := ParseSourceURL(u.String()); err == nil {
		return out
	}
	return ""
}

// feedSourceURL is the URL a source of the rss adapter is stored with:
// webcal:// (how calendars hand out their address) is https, a YouTube
// channel's page is its channel's feed (BE-270), and a feed platform's URL
// must be an account's public feed, in its canonical form. A channel's
// handle (youtube.com/@name) is no feed here: channelFeedURL asks the
// VideoFeed for its channel first.
func feedSourceURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if scheme, rest, ok := strings.Cut(raw, "://"); ok && strings.EqualFold(scheme, "webcal") {
		raw = "https://" + rest
	}
	if u, err := url.Parse(raw); err == nil {
		if id := youtubeChannelPage(u); id != "" {
			// The feed of the same URL: the guard's checks below (scheme,
			// user info, port) still see what was given.
			u.Path, u.RawPath, u.RawQuery, u.Fragment, u.RawFragment = youtubeFeedPath, "", "channel_id="+id, "", ""
			if u.Port() == "" {
				u.Host = "www.youtube.com"
			}
			raw = u.String()
		}
	}
	p, _, feed := feedAccountOf(raw)
	if p == "" {
		return raw, nil
	}
	// The guard's own checks (scheme, user info, port) hold for the URL as
	// given, before its canonical form hides them.
	if _, _, err := ParseSourceURL(raw); err != nil {
		return "", err
	}
	if feed == "" {
		return "", ErrBlocked
	}
	return feed, nil
}

// feedOptedOut reports whether the account a URL names on a feed platform
// opted out (false for every other site).
func (s *service) feedOptedOut(ctx context.Context, raw string) (bool, error) {
	p, handle, _ := feedAccountOf(raw)
	if p == "" || handle == "" {
		return false, nil
	}
	out, err := s.d.Store.OptedOut(ctx, p, []string{handle})
	return out[handle], err
}

// accountSources returns the sources that read an account: the social
// source with its handle, or every source whose URL names it on its feed
// platform (its feed, its page) and the pages those named.
func (s *service) accountSources(ctx context.Context, p Platform, handle string) ([]Source, error) {
	i := slices.IndexFunc(feedSites, func(f feedSite) bool { return f.platform == p })
	if i < 0 {
		srcs, err := s.d.Store.ListSources(ctx, SourceFilter{Kind: KindSocial, Handle: handle}, nil, maxAccountSources)
		return slices.DeleteFunc(srcs, func(src Source) bool { return platformOf(src.Adapter) != p }), err
	}
	var out []Source
	var after *uuid.UUID
	mine := map[uuid.UUID]bool{}
	for {
		srcs, err := s.d.Store.ListSources(ctx, SourceFilter{Domains: feedSites[i].domains}, after, purgeBatch)
		if err != nil {
			return nil, err
		}
		for _, src := range srcs {
			// By ID: a page comes after the one that named it.
			q, h := accountOf(src)
			if q == p && h == handle || src.ParentID != nil && mine[*src.ParentID] {
				out, mine[src.ID] = append(out, src), true
			}
		}
		if len(srcs) < purgeBatch {
			return out, nil
		}
		after = &srcs[len(srcs)-1].ID
	}
}

// errFeedURL maps a refused source URL to the API's error.
func errFeedURL(err error) error {
	if errors.Is(err, ErrBlocked) {
		return ErrURLNotAllowed.WithFields(ErrURLNotAllowed.At("body.url"))
	}
	return err
}
