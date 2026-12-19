package ingest

import (
	"context"
	"errors"
	"path"
	"regexp"
	"strings"
	"time"
)

// Facebook pages through Apify (BE-224; R-006 §2.3): the page's hosted events,
// stated field by field (FacebookEventsFeed, an EventFeed: no language model),
// and its posts (NewFacebookPostsFeed, a SocialFeed). Meta's own way to read
// another page's posts, Page Public Content Access, needs its App Review and
// Business Verification: graph_ppca is a name in the configuration without an
// adapter until then (cmd/koro facebookFeeds).

// facebookURL is a page's address.
const facebookURL = "https://www.facebook.com/"

// hostedEventsPath is the tab of a page that lists the events it hosts, as the
// events scraper wants it (a page's /events tab is for signed-in users).
const hostedEventsPath = "/upcoming_hosted_events"

// facebookPage is the page a Facebook URL of an item names, when it was asked
// for ("" otherwise).
func facebookPage(raw string, asked map[string]bool) string {
	if _, h, ok := socialProfile(AdapterFacebookPublic, raw); ok && asked[h] {
		return h
	}
	return ""
}

// ---- posts

// NewFacebookPostsFeed builds the SocialFeed of Apify's Facebook post scraper
// (default actor apify~facebook-posts-scraper).
func NewFacebookPostsFeed(cfg ApifyConfig) (*ApifyFeed, error) {
	a, err := newApifyActor(cfg, "apify~facebook-posts-scraper")
	if err != nil {
		return nil, err
	}
	return &ApifyFeed{actor: a, read: readFacebookPosts}, nil
}

// facebookPostsInput is the post scraper's input.
type facebookPostsInput struct {
	StartURLs          []apifyURL `json:"startUrls"`
	ResultsLimit       int        `json:"resultsLimit"`
	OnlyPostsNewerThan string     `json:"onlyPostsNewerThan"`
}

type apifyURL struct {
	URL string `json:"url"`
}

// facebookPost is the part of a dataset item read.
type facebookPost struct {
	PostID      string `json:"postId"`
	Text        string `json:"text"`
	Time        string `json:"time"`
	URL         string `json:"url"`
	TopLevelURL string `json:"topLevelUrl"`
	InputURL    string `json:"inputUrl"`
	FacebookURL string `json:"facebookUrl"`
	Media       []struct {
		Thumbnail  string `json:"thumbnail"`
		PhotoImage struct {
			URI string `json:"uri"`
		} `json:"photo_image"`
	} `json:"media"`
	apifyFailure
}

// facebookPostFields are the only dataset fields fetched (KVKK: no comments,
// reactions, counts, collaborators, nor the author's profile).
const facebookPostFields = "postId,text,time,url,topLevelUrl,inputUrl,facebookUrl,media,error,errorDescription"

// readFacebookPosts runs the Facebook post scraper.
func readFacebookPosts(ctx context.Context, a apifyActor, accounts []SocialAccount, limit int) ([]apifyPost, int, error) {
	in := facebookPostsInput{ResultsLimit: limit, OnlyPostsNewerThan: newerThan(accounts)}
	asked := map[string]bool{}
	for _, x := range accounts {
		in.StartURLs = append(in.StartURLs, apifyURL{URL: facebookURL + x.Handle})
		asked[x.Handle] = true
	}
	items, err := runApify[facebookPost](ctx, a, in, facebookPostFields, maxApifyItems(len(accounts), limit))
	var out []apifyPost
	for _, it := range items {
		h := facebookPage(it.InputURL, asked)
		if h == "" {
			h = facebookPage(it.FacebookURL, asked)
		}
		switch {
		case h == "":
			continue
		case it.Error != "":
			out = append(out, apifyPost{post: SocialPost{Handle: h}, failure: it.text()})
			continue
		}
		p := SocialPost{Handle: h, ExternalID: it.PostID, Permalink: it.URL, PostedAt: apifyTime(it.Time), Caption: it.Text}
		// The link that ends in the post's key (postIDOf), not the pfbid one.
		if path.Base(it.TopLevelURL) == it.PostID {
			p.Permalink = it.TopLevelURL
		}
		for _, m := range it.Media {
			img := m.PhotoImage.URI
			if img == "" {
				img = m.Thumbnail
			}
			if img != "" && len(p.ImageURLs) < maxPostImages {
				p.ImageURLs = append(p.ImageURLs, img)
			}
		}
		out = append(out, apifyPost{post: p})
	}
	if err == nil {
		err = unnamedItems(len(items), len(out))
	}
	return out, len(items), err
}

// errUnnamedItems: a run gave results and none names a page that was asked
// for: the actor's answer changed, its pages are not to be taken for empty.
var errUnnamedItems = errors.New("ingest: no result of the apify run names a page asked for")

func unnamedItems(items, named int) error {
	if items > 0 && named == 0 {
		return errUnnamedItems
	}
	return nil
}

// ---- events

// FacebookEventsFeed is the EventFeed of Apify's Facebook event scraper: one
// run for all the pages, paid per event, every time it is listed.
type FacebookEventsFeed struct{ actor apifyActor }

var _ EventFeed = (*FacebookEventsFeed)(nil)

// NewFacebookEventsFeed builds the adapter (default actor
// apify~facebook-events-scraper); no token, a malformed actor or no price is an
// error.
func NewFacebookEventsFeed(cfg ApifyConfig) (*FacebookEventsFeed, error) {
	a, err := newApifyActor(cfg, "apify~facebook-events-scraper")
	if err != nil {
		return nil, err
	}
	return &FacebookEventsFeed{actor: a}, nil
}

// Name implements EventFeed.
func (*FacebookEventsFeed) Name() string { return ApifyProvider }

// facebookEventsInput is the event scraper's input.
type facebookEventsInput struct {
	StartURLs []string `json:"startUrls"`
	MaxEvents int      `json:"maxEvents"` // per page
}

// facebookEvent is the part of a dataset item read.
type facebookEvent struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	UTCStartDate   string `json:"utcStartDate"`
	InputURL       string `json:"inputUrl"`
	EventType      string `json:"eventType"`
	IsCanceled     bool   `json:"isCanceled"`
	IsPast         bool   `json:"isPast"`
	IsOnline       bool   `json:"isOnline"`
	HasChildEvents bool   `json:"hasChildEvents"`
	Address        string `json:"address"`
	Location       *struct {
		Name string `json:"name"`
	} `json:"location"`
	apifyFailure
}

// facebookEventFields are the only dataset fields fetched (KVKK: no organizers,
// who may be persons, no guests' counts, no description).
const facebookEventFields = "id,name,utcStartDate,inputUrl,eventType,isCanceled,isPast,isOnline,hasChildEvents,address," +
	"location,error,errorDescription"

// facebookEventIDRe is an event's ID (the last segment of its address).
var facebookEventIDRe = regexp.MustCompile(`^[0-9]{5,20}$`)

// Upcoming implements EventFeed.
func (f *FacebookEventsFeed) Upcoming(ctx context.Context, req EventsRequest) (EventsResult, error) {
	out := EventsResult{Accounts: map[string]AccountResult{}}
	if len(req.Handles) == 0 {
		return out, nil
	}
	limit := req.MaxEvents
	if limit <= 0 || limit > maxHostedEvents {
		limit = maxHostedEvents
	}
	in := facebookEventsInput{MaxEvents: limit}
	asked := map[string]bool{}
	for _, h := range req.Handles {
		in.StartURLs = append(in.StartURLs, facebookURL+h+hostedEventsPath)
		asked[h] = true
	}
	items, err := runApify[facebookEvent](ctx, f.actor, in, facebookEventFields, maxApifyItems(len(req.Handles), limit))
	out.Usage = []FeedUsage{{Provider: ApifyProvider, Calls: 1, CostUSDMicros: f.actor.cost(len(items))}}
	named := 0
	found := map[string]int{}
	failed := map[string]AccountStatus{}
	for _, it := range items {
		h := facebookPage(it.InputURL, asked)
		if h == "" {
			continue
		}
		named++
		if it.Error != "" {
			failed[h] = apifyErrorStatus(it.text())
			continue
		}
		found[h]++
		if ev, ok := it.hosted(h); ok && found[h] <= limit {
			out.Events = append(out.Events, ev)
		}
	}
	if err == nil {
		err = unnamedItems(len(items), named)
	}
	for _, h := range req.Handles {
		st, bad := failed[h]
		out.Accounts[h] = AccountResult{Status: apifyStatus(found[h] > 0, bad, st, err == nil), Provider: ApifyProvider}
	}
	if err != nil && len(out.Events) == 0 {
		return out, err
	}
	return out, nil
}

// hosted reads an item as an event of the page handle; ok=false for one that
// is over, not public, or without an ID or a start.
func (e facebookEvent) hosted(handle string) (HostedEvent, bool) {
	start := apifyTime(e.UTCStartDate)
	if e.IsPast || start.IsZero() || !facebookEventIDRe.MatchString(e.ID) ||
		e.EventType != "" && !strings.EqualFold(e.EventType, "public") {
		return HostedEvent{}, false
	}
	out := HostedEvent{Handle: handle, ExternalID: e.ID, URL: facebookURL + "events/" + e.ID + "/", Title: e.Name,
		StartsAt: start.Truncate(time.Minute), Online: e.IsOnline, Canceled: e.IsCanceled, Doubtful: e.HasChildEvents}
	if e.Location != nil {
		out.Place = strings.TrimSpace(e.Location.Name)
	}
	if out.Place == "" {
		out.Place = strings.TrimSpace(e.Address)
	}
	return out, true
}
