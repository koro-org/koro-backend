package ingest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"koro/internal/platform/httpclient"
)

// XConfig configures XFeed (INGEST_X_*; BE-224).
type XConfig struct {
	// BearerToken is the app-only token of Koro's X developer app
	// (INGEST_X_BEARER_TOKEN_FILE).
	BearerToken string
	// PostPricePer1000Micros and UserPricePer1000Micros are what 1,000 posts
	// read and 1,000 users read cost in micro-USD: the API bills every one it
	// answers with.
	PostPricePer1000Micros int64
	UserPricePer1000Micros int64
	// BaseURL replaces https://api.x.com (tests).
	BaseURL string
	// HTTPClient replaces the default client (tests).
	HTTPClient *http.Client
	// Backoff is the first retry wait (0: 2 s).
	Backoff time.Duration
}

// XFeed is the SocialFeed of the official X API v2 (R-006 §2.2; pay per use).
// The API names an account by its numeric ID: an account without a known one
// (SocialAccount.AccountID) is looked up once, all of a call together (GET
// /2/users/by, billed per user), and its ID goes back in
// AccountResult.AccountID for the caller to keep. Then one GET
// /2/users/{id}/tweets per account, only for the posts after its Since
// (start_time: since_id by time, so no post ID has to be kept), without
// replies and reposts; only the text, the links, the time and the images are
// asked for: no metrics, no mentioned or replied-to users (KVKK). Its answers:
//   - ok, with the posts; protected: private; unknown, suspended or
//     deactivated: not_found;
//   - a rate limit (HTTP 429): this account and every one after it
//     rate_limited, without another call;
//   - the token, the app's access, its credits or its spending limit refused
//     (HTTP 401, 402, 403, problem usage-capped or spend-cap-reached): the call
//     fails, an operator's to fix. What was read before that is kept.
//
// An account is read by its ID from then on: a name that somebody else takes
// later is not read in its place.
type XFeed struct {
	cfg  XConfig
	http providerHTTP
}

var _ SocialFeed = (*XFeed)(nil)

// XProvider is the provider name of XFeed.
const XProvider = "xapi"

// The API's bounds.
const (
	xMinResults = 5   // max_results of a timeline
	xMaxLookup  = 100 // usernames of one lookup
)

// NewXFeed builds the adapter; no token or no prices is an error.
func NewXFeed(cfg XConfig) (*XFeed, error) {
	switch {
	case strings.TrimSpace(cfg.BearerToken) == "":
		return nil, errors.New("ingest: the xapi feed needs a bearer token")
	case cfg.PostPricePer1000Micros <= 0 || cfg.UserPricePer1000Micros <= 0:
		return nil, errors.New("ingest: the xapi feed needs the prices per 1,000 posts and users")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.x.com"
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.Backoff <= 0 {
		cfg.Backoff = providerBackoff
	}
	client := cfg.HTTPClient
	if client == nil {
		client = httpclient.New(30*time.Second, nil)
	}
	return &XFeed{cfg: cfg, http: providerHTTP{client: client, token: strings.TrimSpace(cfg.BearerToken),
		retries: providerRetries, backoff: cfg.Backoff, maxBody: 4 << 20}}, nil
}

// Name implements SocialFeed.
func (*XFeed) Name() string { return XProvider }

// xProblem is the part of an API problem read: its type and the name asked for.
type xProblem struct {
	Type       string `json:"type"`
	Value      string `json:"value"`
	ResourceID string `json:"resource_id"`
}

// kind is the last segment of the problem's type URI.
func (p xProblem) kind() string { return path.Base(p.Type) }

// status is how an account the problem is about answered.
func (p xProblem) status() AccountStatus {
	switch p.kind() {
	case "resource-not-found", "user-suspended", "user-deactivated":
		return AccountNotFound
	case "not-authorized-for-resource":
		return AccountPrivate
	}
	return AccountError
}

// xURL is a link of a post: its t.co form in the text and where it goes.
type xURL struct {
	URL         string `json:"url"`
	ExpandedURL string `json:"expanded_url"`
}

type xEntities struct {
	URLs []xURL `json:"urls"`
}

// xPost is the part of a post read. A long post's whole text is its note.
type xPost struct {
	ID        string    `json:"id"`
	Text      string    `json:"text"`
	CreatedAt string    `json:"created_at"`
	Entities  xEntities `json:"entities"`
	NotePost  *struct {
		Text     string    `json:"text"`
		Entities xEntities `json:"entities"`
	} `json:"note_post"`
	Attachments struct {
		MediaKeys []string `json:"media_keys"`
	} `json:"attachments"`
}

// xTimeline is the part of a timeline answer read.
type xTimeline struct {
	Data     []xPost `json:"data"`
	Includes struct {
		Media []struct {
			MediaKey        string `json:"media_key"`
			Type            string `json:"type"`
			URL             string `json:"url"`
			PreviewImageURL string `json:"preview_image_url"`
		} `json:"media"`
	} `json:"includes"`
	Errors []xProblem `json:"errors"`
}

// xUsers is the part of a lookup answer read.
type xUsers struct {
	Data []struct {
		ID        string `json:"id"`
		Username  string `json:"username"`
		Protected bool   `json:"protected"`
	} `json:"data"`
	Errors []xProblem `json:"errors"`
}

// Recent implements SocialFeed.
func (f *XFeed) Recent(ctx context.Context, req FeedRequest) (FeedResult, error) {
	out := FeedResult{Accounts: map[string]AccountResult{}}
	c := xCall{f: f, usage: FeedUsage{Provider: XProvider}}
	limit := req.MaxPosts
	if limit <= 0 || limit > maxPostsPerAccount {
		limit = maxPostsPerAccount
	}
	ids, answered, err := c.lookup(ctx, req.Accounts)
	read := false
	for _, a := range req.Accounts {
		r := AccountResult{Provider: XProvider, Status: AccountError, AccountID: ids[a.Handle]}
		st, done := answered[a.Handle]
		switch {
		case done:
			r.Status = st
			read = read || !st.fallsThrough()
		case err != nil || ctx.Err() != nil || r.AccountID == "":
		case c.limited:
			r.Status = AccountRateLimited
		default:
			var posts []SocialPost
			posts, r.Status, err = c.timeline(ctx, a, r.AccountID, limit)
			read = read || err == nil && !r.Status.fallsThrough()
			out.Posts = append(out.Posts, posts...)
		}
		out.Accounts[a.Handle] = r
	}
	if c.usage.Calls > 0 {
		out.Usage = []FeedUsage{c.usage}
	}
	if err != nil && !read {
		return out, err
	}
	return out, nil
}

// xCall is one Recent: what it spent and whether the API asked to slow down.
type xCall struct {
	f       *XFeed
	usage   FeedUsage
	limited bool
}

// get reads one endpoint. st is set for a failure of this read alone, err for
// one of the whole feed.
func (c *xCall) get(ctx context.Context, endpoint string, q url.Values, out any) (st AccountStatus, err error) {
	var p xProblem
	c.usage.Calls++
	status, err := c.f.http.do(ctx, http.MethodGet, c.f.cfg.BaseURL+endpoint+"?"+q.Encode(), nil, out, &p)
	switch {
	case err == nil:
		return AccountOK, nil
	case p.kind() == "not-authorized-for-resource", status == http.StatusNotFound && p.kind() == "resource-not-found":
		return p.status(), nil
	case slices.Contains([]int{http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden}, status),
		p.kind() == "usage-capped", p.kind() == "spend-cap-reached":
		return AccountError, fmt.Errorf("xapi: the token, the access or the credits were refused (HTTP %d)", status)
	case status == http.StatusTooManyRequests:
		c.limited = true
		return AccountRateLimited, nil
	}
	return AccountError, nil // nilerr: the account's own failure, read again at the next poll
}

// lookup returns the IDs of the accounts, asking only for the unknown ones, and
// how the accounts that cannot be read answered.
func (c *xCall) lookup(ctx context.Context, accounts []SocialAccount) (map[string]string, map[string]AccountStatus, error) {
	ids, answered := map[string]string{}, map[string]AccountStatus{}
	var unknown []string
	for _, a := range accounts {
		switch {
		case platformAccountIDRe.MatchString(a.AccountID):
			ids[a.Handle] = a.AccountID
		case !xHandleRe.MatchString(a.Handle):
			answered[a.Handle] = AccountNotFound // it would spoil the whole lookup
		default:
			unknown = append(unknown, a.Handle)
		}
	}
	for names := range slices.Chunk(unknown, xMaxLookup) {
		var ans xUsers
		st, err := c.get(ctx, "/2/users/by", url.Values{"usernames": {strings.Join(names, ",")},
			"user.fields": {"protected"}}, &ans)
		if err != nil {
			return ids, answered, err
		}
		c.usage.CostUSDMicros += perThousand(len(ans.Data), c.f.cfg.UserPricePer1000Micros)
		for _, n := range names {
			answered[n] = AccountError
			if st != AccountOK {
				answered[n] = st
			}
		}
		for _, p := range ans.Errors {
			for _, n := range []string{strings.ToLower(p.Value), strings.ToLower(p.ResourceID)} {
				if _, asked := answered[n]; asked && slices.Contains(names, n) {
					answered[n] = p.status()
				}
			}
		}
		for _, u := range ans.Data {
			n := strings.ToLower(u.Username)
			if !slices.Contains(names, n) || !platformAccountIDRe.MatchString(u.ID) {
				continue
			}
			ids[n] = u.ID
			if delete(answered, n); u.Protected {
				answered[n] = AccountPrivate
			}
		}
	}
	c.limited = false // the lookup has a limit of its own
	return ids, answered, nil
}

// timeline reads an account's posts after its Since, newest first.
func (c *xCall) timeline(ctx context.Context, a SocialAccount, id string, limit int) ([]SocialPost, AccountStatus, error) {
	q := url.Values{
		"max_results": {strconv.Itoa(max(limit, xMinResults))},
		// The times of the posts are whole seconds and start_time counts: the
		// second after Since, or the last post read would be paid for again.
		"start_time":   {a.Since.UTC().Truncate(time.Second).Add(time.Second).Format(time.RFC3339)},
		"exclude":      {"replies,retweets"},
		"post.fields":  {"attachments,created_at,entities,note_post"},
		"expansions":   {"attachments.media_keys"},
		"media.fields": {"preview_image_url,type,url"},
	}
	var ans xTimeline
	st, err := c.get(ctx, "/2/users/"+url.PathEscape(id)+"/tweets", q, &ans)
	if err != nil || st != AccountOK {
		return nil, st, err
	}
	c.usage.CostUSDMicros += perThousand(len(ans.Data), c.f.cfg.PostPricePer1000Micros)
	if len(ans.Data) == 0 && len(ans.Errors) > 0 {
		return nil, ans.Errors[0].status(), nil // a protected or a deleted account: 200 with the problem
	}
	media := map[string]string{}
	for _, m := range ans.Includes.Media {
		if media[m.MediaKey] = m.URL; m.URL == "" {
			media[m.MediaKey] = m.PreviewImageURL // a video's
		}
	}
	posts := make([]SocialPost, 0, len(ans.Data))
	for _, p := range ans.Data {
		at, err := time.Parse(time.RFC3339, p.CreatedAt)
		if err != nil || !at.After(a.Since) {
			continue
		}
		text, links := p.Text, p.Entities.URLs
		if p.NotePost != nil && p.NotePost.Text != "" {
			text, links = p.NotePost.Text, p.NotePost.Entities.URLs
		}
		post := newXPost(a.Handle, p.ID, at, text, links)
		for _, k := range p.Attachments.MediaKeys {
			if img := media[k]; img != "" && len(post.ImageURLs) < maxPostImages {
				post.ImageURLs = append(post.ImageURLs, img)
			}
		}
		posts = append(posts, post)
	}
	return newestPosts(posts, limit), AccountOK, nil
}

// newXPost is a post of an X account, its t.co links as where they go (a
// sign-up form is known by its host).
func newXPost(handle, id string, at time.Time, text string, links []xURL) SocialPost {
	for _, l := range links {
		if l.URL != "" && publicHTTPURL(l.ExpandedURL) {
			text = strings.ReplaceAll(text, l.URL, l.ExpandedURL)
		}
	}
	return SocialPost{Handle: handle, ExternalID: id, PostedAt: at, Caption: text,
		Permalink: "https://x.com/" + handle + "/status/" + url.PathEscape(id)}
}

// newestPosts sorts posts newest first and keeps at most limit.
func newestPosts(posts []SocialPost, limit int) []SocialPost {
	slices.SortStableFunc(posts, func(x, y SocialPost) int { return y.PostedAt.Compare(x.PostedAt) })
	return posts[:min(len(posts), limit)]
}
