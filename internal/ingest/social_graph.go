package ingest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"koro/internal/platform/httpclient"
)

// GraphDiscoveryConfig configures GraphDiscoveryFeed (INGEST_META_*;
// BE-222).
type GraphDiscoveryConfig struct {
	// IGUserID is Koro's own Instagram professional account
	// (INGEST_META_IG_USER_ID) that asks.
	IGUserID string
	// Token is its user access token (INGEST_META_ACCESS_TOKEN_FILE).
	Token string
	// Version is the Graph API version (INGEST_META_GRAPH_VERSION).
	Version string
	// BaseURL replaces https://graph.facebook.com (tests).
	BaseURL string
	// HTTPClient replaces the default client (tests).
	HTTPClient *http.Client
	// Backoff is the first retry wait (0: 2 s).
	Backoff time.Duration
}

// GraphDiscoveryFeed is the SocialFeed of Meta's Business Discovery (R-006
// §2.1, the first link: official and free, professional accounts only):
// one GET /{ig-user-id}?fields=business_discovery.username(x){…} per
// account, asking only for the posts' public facts (owner, caption, time,
// link, shortcode, images). Its answers:
//   - the account's media: ok (posts after Since, at most MaxPosts);
//   - "cannot find user" (code 110 / subcode 2207013), which is what a
//     personal account, a private one and a missing one all give:
//     not_professional, so the chain's next link (apify) decides and the
//     poll keeps it as the account's provider_hint;
//   - a rate limit (HTTP 429, codes 4, 17, 32, 613, 80001, 80002): this
//     account and every one after it rate_limited, without another call
//     (they fall through to the next link this time);
//   - a token or permission error (codes 10, 102, 190, 200–299): the call
//     fails as a whole (every account falls through) — the token is Koro's
//     and needs an operator.
type GraphDiscoveryFeed struct {
	cfg  GraphDiscoveryConfig
	http providerHTTP
}

var _ SocialFeed = (*GraphDiscoveryFeed)(nil)

// GraphDiscoveryProvider is the provider name of GraphDiscoveryFeed.
const GraphDiscoveryProvider = "graph_discovery"

var (
	igUserIDRe     = regexp.MustCompile(`^[0-9]{5,32}$`)
	graphVersionRe = regexp.MustCompile(`^v[0-9]{1,3}\.[0-9]{1,2}$`)
)

// NewGraphDiscoveryFeed builds the adapter; no account, no token or a
// malformed version is an error.
func NewGraphDiscoveryFeed(cfg GraphDiscoveryConfig) (*GraphDiscoveryFeed, error) {
	if cfg.Version == "" {
		cfg.Version = "v24.0"
	}
	switch {
	case !igUserIDRe.MatchString(cfg.IGUserID):
		return nil, errors.New("ingest: the graph_discovery feed needs Koro's Instagram user id")
	case strings.TrimSpace(cfg.Token) == "":
		return nil, errors.New("ingest: the graph_discovery feed needs an access token")
	case !graphVersionRe.MatchString(cfg.Version):
		return nil, fmt.Errorf("ingest: %q is not a Graph API version", cfg.Version)
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://graph.facebook.com"
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.Backoff <= 0 {
		cfg.Backoff = providerBackoff
	}
	client := cfg.HTTPClient
	if client == nil {
		client = httpclient.New(30*time.Second, nil)
	}
	return &GraphDiscoveryFeed{cfg: cfg, http: providerHTTP{client: client, token: cfg.Token, retries: providerRetries,
		backoff: cfg.Backoff, maxBody: 4 << 20}}, nil
}

// Name implements SocialFeed.
func (*GraphDiscoveryFeed) Name() string { return GraphDiscoveryProvider }

// graphAnswer is the part of a Business Discovery answer read.
type graphAnswer struct {
	BusinessDiscovery struct {
		Media struct {
			Data []graphMedia `json:"data"`
		} `json:"media"`
	} `json:"business_discovery"`
}

type graphMedia struct {
	Username     string `json:"username"` // who created it: another account for a collaboration
	Caption      string `json:"caption"`
	Timestamp    string `json:"timestamp"`
	Permalink    string `json:"permalink"`
	Shortcode    string `json:"shortcode"`
	MediaType    string `json:"media_type"`
	MediaURL     string `json:"media_url"`
	ThumbnailURL string `json:"thumbnail_url"`
	Children     struct {
		Data []struct {
			MediaType string `json:"media_type"`
			MediaURL  string `json:"media_url"`
		} `json:"data"`
	} `json:"children"`
}

// graphError is a Graph API error answer.
type graphError struct {
	Error struct {
		Code    int `json:"code"`
		Subcode int `json:"error_subcode"`
	} `json:"error"`
}

// Graph error codes.
var (
	graphRateCodes = []int{4, 17, 32, 613, 80001, 80002}
	graphAuthCodes = []int{10, 102, 190}
)

// graphMediaFields are the post fields asked for (public facts only).
const graphMediaFields = "username,caption,timestamp,permalink,shortcode,media_type,media_url,thumbnail_url,children{media_type,media_url}"

// graphTimeLayout is the Graph API's timestamp ("2026-11-20T10:00:00+0000").
const graphTimeLayout = "2006-01-02T15:04:05-0700"

// Recent implements SocialFeed.
func (f *GraphDiscoveryFeed) Recent(ctx context.Context, req FeedRequest) (FeedResult, error) {
	out := FeedResult{Accounts: map[string]AccountResult{}}
	usage := FeedUsage{Provider: GraphDiscoveryProvider}
	limit := req.MaxPosts
	if limit <= 0 || limit > maxPostsPerAccount {
		limit = maxPostsPerAccount
	}
	limited := false
	for _, a := range req.Accounts {
		if limited || ctx.Err() != nil {
			st := AccountRateLimited
			if !limited {
				st = AccountError
			}
			out.Accounts[a.Handle] = AccountResult{Status: st, Provider: GraphDiscoveryProvider}
			continue
		}
		posts, st, err := f.account(ctx, a, limit)
		usage.Calls++
		if err != nil {
			out.Usage = []FeedUsage{usage}
			return out, err
		}
		limited = st == AccountRateLimited
		out.Accounts[a.Handle] = AccountResult{Status: st, Provider: GraphDiscoveryProvider}
		out.Posts = append(out.Posts, posts...)
	}
	out.Usage = []FeedUsage{usage}
	return out, nil
}

// account reads one account; err only for a failure of the whole feed
// (the token).
func (f *GraphDiscoveryFeed) account(ctx context.Context, a SocialAccount, limit int) ([]SocialPost, AccountStatus, error) {
	q := url.Values{"fields": {"business_discovery.username(" + a.Handle + "){media.limit(" + strconv.Itoa(limit) +
		"){" + graphMediaFields + "}}"}}
	u := f.cfg.BaseURL + "/" + f.cfg.Version + "/" + url.PathEscape(f.cfg.IGUserID) + "?" + q.Encode()
	var ans graphAnswer
	var ge graphError
	status, err := f.http.do(ctx, http.MethodGet, u, nil, &ans, &ge)
	switch {
	case err == nil:
	case status == http.StatusTooManyRequests || slices.Contains(graphRateCodes, ge.Error.Code):
		return nil, AccountRateLimited, nil
	case slices.Contains(graphAuthCodes, ge.Error.Code) || ge.Error.Code >= 200 && ge.Error.Code <= 299:
		return nil, "", fmt.Errorf("graph_discovery: token or permission refused (code %d)", ge.Error.Code)
	case ge.Error.Code == 110 || ge.Error.Subcode == 2207013:
		return nil, AccountNotProfessional, nil
	default:
		return nil, AccountError, nil
	}
	posts := graphPosts(ans.BusinessDiscovery.Media.Data, a.Since, limit)
	for i := range posts {
		posts[i].Handle = a.Handle
	}
	return posts, AccountOK, nil
}

// graphPosts are the posts of a media answer published after since, newest
// first, at most limit; their page's account (Handle) is the caller's to set.
func graphPosts(media []graphMedia, since time.Time, limit int) []SocialPost {
	var posts []SocialPost
	for _, m := range media {
		at, err := time.Parse(graphTimeLayout, m.Timestamp)
		if err != nil {
			if at, err = time.Parse(time.RFC3339, m.Timestamp); err != nil {
				continue
			}
		}
		if !at.After(since) {
			continue
		}
		code := m.Shortcode
		if code == "" {
			code = shortcodeOf(m.Permalink)
		}
		posts = append(posts, SocialPost{Owner: m.Username, ExternalID: code, Permalink: m.Permalink, PostedAt: at,
			Caption: m.Caption, ImageURLs: graphImages(m)})
	}
	slices.SortStableFunc(posts, func(x, y SocialPost) int { return y.PostedAt.Compare(x.PostedAt) })
	return posts[:min(len(posts), limit)]
}

// graphImages are a post's images: a carousel's image children, else its
// image (a video's thumbnail).
func graphImages(m graphMedia) []string {
	var out []string
	for _, c := range m.Children.Data {
		if c.MediaType == "IMAGE" && c.MediaURL != "" && len(out) < maxPostImages {
			out = append(out, c.MediaURL)
		}
	}
	switch {
	case len(out) > 0:
	case m.MediaType == "VIDEO" && m.ThumbnailURL != "":
		out = append(out, m.ThumbnailURL)
	case m.MediaURL != "":
		out = append(out, m.MediaURL)
	}
	return out
}

// shortcodeOf reads the shortcode of an Instagram permalink (/p/<code>/,
// /reel/<code>/).
func shortcodeOf(permalink string) string {
	u, err := url.Parse(permalink)
	if err != nil {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) >= 2 && (parts[0] == "p" || parts[0] == "reel" || parts[0] == "tv") {
		return parts[1]
	}
	return ""
}
