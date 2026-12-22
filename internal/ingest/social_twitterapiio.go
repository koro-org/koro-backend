package ingest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"koro/internal/platform/httpclient"
)

// TwitterAPIIOConfig configures TwitterAPIIOFeed (INGEST_TWITTERAPIIO_*;
// BE-224).
type TwitterAPIIOConfig struct {
	// APIKey is the service's key (INGEST_TWITTERAPIIO_API_KEY_FILE).
	APIKey string
	// PostPricePer1000Micros and UserPricePer1000Micros are what 1,000 posts
	// and 1,000 profiles cost in micro-USD; an empty answer costs one post.
	PostPricePer1000Micros int64
	UserPricePer1000Micros int64
	// BaseURL replaces https://api.twitterapi.io (tests).
	BaseURL string
	// HTTPClient replaces the default client (tests).
	HTTPClient *http.Client
	// Backoff is the first retry wait (0: 2 s).
	Backoff time.Duration
}

// TwitterAPIIOFeed is the SocialFeed of twitterapi.io, a third party that
// resells X's public posts without being X's (R-006 §2.2, the backup of XFeed).
// It is off unless INGEST_TWITTERAPIIO_ENABLED says so: X's terms do not allow
// collection by other means than its API. An account is looked up once
// (GET /twitter/user/info: missing, suspended, protected; its ID, the same as
// the official API's, goes back in AccountResult.AccountID), then searched for
// its posts after its Since (GET /twitter/tweet/advanced_search), without
// replies and reposts. The service documents no image of a post: the text only.
// It also answers with the author's profile and the posts' counts; they are not
// decoded (KVKK).
type TwitterAPIIOFeed struct {
	cfg  TwitterAPIIOConfig
	http providerHTTP
}

var _ SocialFeed = (*TwitterAPIIOFeed)(nil)

// TwitterAPIIOProvider is the provider name of TwitterAPIIOFeed.
const TwitterAPIIOProvider = "twitterapiio"

// NewTwitterAPIIOFeed builds the adapter; no key or no prices is an error.
func NewTwitterAPIIOFeed(cfg TwitterAPIIOConfig) (*TwitterAPIIOFeed, error) {
	switch {
	case strings.TrimSpace(cfg.APIKey) == "":
		return nil, errors.New("ingest: the twitterapiio feed needs an API key")
	case cfg.PostPricePer1000Micros <= 0 || cfg.UserPricePer1000Micros <= 0:
		return nil, errors.New("ingest: the twitterapiio feed needs the prices per 1,000 posts and users")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.twitterapi.io"
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.Backoff <= 0 {
		cfg.Backoff = providerBackoff
	}
	client := cfg.HTTPClient
	if client == nil {
		client = httpclient.New(30*time.Second, nil)
	}
	return &TwitterAPIIOFeed{cfg: cfg, http: providerHTTP{client: client, token: strings.TrimSpace(cfg.APIKey),
		keyHeader: "X-API-Key", retries: providerRetries, backoff: cfg.Backoff, maxBody: 8 << 20}}, nil
}

// Name implements SocialFeed.
func (*TwitterAPIIOFeed) Name() string { return TwitterAPIIOProvider }

// twitterAPIUser is the part of a profile answer read.
type twitterAPIUser struct {
	Status string `json:"status"`
	Msg    string `json:"msg"`
	Data   struct {
		ID          string `json:"id"`
		Protected   bool   `json:"protected"`
		Unavailable bool   `json:"unavailable"`
	} `json:"data"`
}

// twitterAPISearch is the part of a search answer read.
type twitterAPISearch struct {
	Tweets []struct {
		ID        string    `json:"id"`
		Text      string    `json:"text"`
		CreatedAt string    `json:"createdAt"`
		IsReply   bool      `json:"isReply"`
		IsRetweet bool      `json:"isRetweet"`
		Entities  xEntities `json:"entities"`
		Author    struct {
			ID string `json:"id"`
		} `json:"author"`
	} `json:"tweets"`
}

// Recent implements SocialFeed.
func (f *TwitterAPIIOFeed) Recent(ctx context.Context, req FeedRequest) (FeedResult, error) {
	out := FeedResult{Accounts: map[string]AccountResult{}}
	usage := FeedUsage{Provider: TwitterAPIIOProvider}
	limit := req.MaxPosts
	if limit <= 0 || limit > maxPostsPerAccount {
		limit = maxPostsPerAccount
	}
	var failed error
	limited, read := false, false
	for _, a := range req.Accounts {
		r := AccountResult{Provider: TwitterAPIIOProvider, Status: AccountError, AccountID: a.AccountID}
		switch {
		case failed != nil || ctx.Err() != nil:
		case limited:
			r.Status = AccountRateLimited
		case !xHandleRe.MatchString(a.Handle):
			r.Status = AccountNotFound
		default:
			r.Status = AccountOK
			if !platformAccountIDRe.MatchString(r.AccountID) {
				r.AccountID, r.Status, failed = f.user(ctx, a.Handle, &usage)
			}
			if r.Status == AccountOK && failed == nil {
				var posts []SocialPost
				posts, r.Status, failed = f.search(ctx, a, r.AccountID, limit, &usage)
				out.Posts = append(out.Posts, posts...)
			}
			limited = r.Status == AccountRateLimited
			read = read || failed == nil && !r.Status.fallsThrough()
		}
		out.Accounts[a.Handle] = r
	}
	if usage.Calls > 0 {
		out.Usage = []FeedUsage{usage}
	}
	if failed != nil && !read {
		return out, failed
	}
	return out, nil
}

// get reads one endpoint: st as XFeed's.
func (f *TwitterAPIIOFeed) get(ctx context.Context, endpoint string, q url.Values, usage *FeedUsage, out any) (AccountStatus, error) {
	usage.Calls++
	status, err := f.http.do(ctx, http.MethodGet, f.cfg.BaseURL+endpoint+"?"+q.Encode(), nil, out, nil)
	switch {
	case err == nil:
		return AccountOK, nil
	case status == http.StatusUnauthorized, status == http.StatusPaymentRequired, status == http.StatusForbidden:
		return AccountError, fmt.Errorf("twitterapiio: the key or the credits were refused (HTTP %d)", status)
	case status == http.StatusTooManyRequests:
		return AccountRateLimited, nil
	}
	return AccountError, nil // nilerr: the account's own failure, read again at the next poll
}

// user looks an account up: its ID and whether it can be read.
func (f *TwitterAPIIOFeed) user(ctx context.Context, handle string, usage *FeedUsage) (string, AccountStatus, error) {
	var ans twitterAPIUser
	st, err := f.get(ctx, "/twitter/user/info", url.Values{"userName": {handle}}, usage, &ans)
	if err != nil || st != AccountOK {
		return "", st, err
	}
	usage.CostUSDMicros += perThousand(1, f.cfg.UserPricePer1000Micros)
	switch {
	case ans.Data.Unavailable, ans.Status == "error" && strings.Contains(strings.ToLower(ans.Msg), "not found"):
		return "", AccountNotFound, nil
	case !platformAccountIDRe.MatchString(ans.Data.ID):
		return "", AccountError, nil
	case ans.Data.Protected:
		return ans.Data.ID, AccountPrivate, nil
	}
	return ans.Data.ID, AccountOK, nil
}

// search reads an account's posts after its Since, newest first.
func (f *TwitterAPIIOFeed) search(ctx context.Context, a SocialAccount, id string, limit int,
	usage *FeedUsage) ([]SocialPost, AccountStatus, error) {
	q := url.Values{"queryType": {"Latest"}, "query": {"from:" + a.Handle + " -filter:replies -filter:retweets since_time:" +
		strconv.FormatInt(a.Since.Unix()+1, 10)}}
	var ans twitterAPISearch
	st, err := f.get(ctx, "/twitter/tweet/advanced_search", q, usage, &ans)
	if err != nil || st != AccountOK {
		return nil, st, err
	}
	usage.CostUSDMicros += perThousand(max(len(ans.Tweets), 1), f.cfg.PostPricePer1000Micros)
	var posts []SocialPost
	for _, t := range ans.Tweets {
		at, err := time.Parse(time.RubyDate, t.CreatedAt)
		if err != nil || !at.After(a.Since) || t.IsReply || t.IsRetweet || t.Author.ID != id {
			continue // another author: the name changed hands
		}
		posts = append(posts, newXPost(a.Handle, t.ID, at, t.Text, t.Entities.URLs))
	}
	return newestPosts(posts, limit), AccountOK, nil
}
