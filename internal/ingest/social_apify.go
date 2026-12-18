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
)

// ApifyConfig configures ApifyFeed (INGEST_APIFY_*; BE-222).
type ApifyConfig struct {
	// Token is the Apify API token (INGEST_APIFY_TOKEN_FILE).
	Token string
	// Actor is the scraper (INGEST_APIFY_ACTOR): "<owner>~<name>" or an
	// actor ID; default apify~instagram-post-scraper.
	Actor string
	// PricePer1000Micros is what 1,000 dataset items cost in micro-USD
	// (INGEST_APIFY_USD_PER_1000_POSTS): every item of a run is billed to
	// the usage ledger, post or not (fail closed for the spend cap).
	PricePer1000Micros int64
	// Timeout bounds one run, start to dataset (INGEST_APIFY_TIMEOUT).
	Timeout time.Duration
	// BaseURL replaces https://api.apify.com (tests).
	BaseURL string
	// HTTPClient replaces the default client (tests).
	HTTPClient *http.Client
	// Wait is the waitForFinish of a run poll (≤ 60 s; 0 in tests: the
	// fake answers at once).
	Wait time.Duration
	// Backoff is the first retry wait (0: 2 s).
	Backoff time.Duration
	// PollGap is the least time between two polls of a run (0: 2 s), so a
	// run that answers at once is not polled in a tight loop.
	PollGap time.Duration
}

// ApifyFeed is the SocialFeed of Apify's Instagram post scraper (R-006
// §2.1, the fallback: public accounts Business Discovery cannot read; paid
// per result). One Recent is one run per group of accounts whose Since are
// close (onlyPostsNewerThan is per run: an account polled 45 days back
// must not make the whole call pay for 45 days of every account's posts),
// many user names per run. The run is started, awaited and its dataset
// read with only the post's facts (fields=): no comments, likers, tagged
// people or counts are ever fetched (KVKK). A run past Timeout is aborted
// (it stops billing). What the items cost goes to FeedResult.Usage at the
// configured price.
type ApifyFeed struct {
	cfg  ApifyConfig
	http providerHTTP
}

var _ SocialFeed = (*ApifyFeed)(nil)

// ApifyProvider is the provider name of ApifyFeed.
const ApifyProvider = "apify"

// apifyActorRe is an actor reference: an ID or <owner>~<name>.
var apifyActorRe = regexp.MustCompile(`^[A-Za-z0-9]{17}$|^[a-z0-9._-]{1,64}~[a-z0-9._-]{1,64}$`)

// NewApifyFeed builds the adapter; no token, a malformed actor or no price
// is an error.
func NewApifyFeed(cfg ApifyConfig) (*ApifyFeed, error) {
	cfg.Actor = strings.ReplaceAll(strings.TrimSpace(cfg.Actor), "/", "~")
	if cfg.Actor == "" {
		cfg.Actor = "apify~instagram-post-scraper"
	}
	switch {
	case strings.TrimSpace(cfg.Token) == "":
		return nil, errors.New("ingest: the apify feed needs a token")
	case !apifyActorRe.MatchString(cfg.Actor):
		return nil, fmt.Errorf("ingest: %q is not an Apify actor", cfg.Actor)
	case cfg.PricePer1000Micros <= 0:
		return nil, errors.New("ingest: the apify feed needs a price per 1,000 results")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 5 * time.Minute
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.apify.com"
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	cfg.Wait = min(max(cfg.Wait, 0), time.Minute)
	if cfg.Backoff <= 0 {
		cfg.Backoff = providerBackoff
	}
	if cfg.PollGap <= 0 {
		cfg.PollGap = 2 * time.Second
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: cfg.Wait + 30*time.Second}
	}
	return &ApifyFeed{cfg: cfg, http: providerHTTP{client: client, token: cfg.Token, retries: providerRetries,
		backoff: cfg.Backoff}}, nil
}

// Name implements SocialFeed.
func (*ApifyFeed) Name() string { return ApifyProvider }

// apifyGroupSpan: accounts whose Since lie within it share a run.
const apifyGroupSpan = 48 * time.Hour

// Recent implements SocialFeed.
func (f *ApifyFeed) Recent(ctx context.Context, req FeedRequest) (FeedResult, error) {
	out := FeedResult{Accounts: map[string]AccountResult{}}
	limit := req.MaxPosts
	if limit <= 0 || limit > maxPostsPerAccount {
		limit = maxPostsPerAccount
	}
	usage := FeedUsage{Provider: ApifyProvider}
	var errs []error
	failed := 0
	groups := groupBySince(req.Accounts)
	for _, g := range groups {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			failed++
			for _, a := range g {
				out.Accounts[a.Handle] = AccountResult{Status: AccountError, Provider: ApifyProvider}
			}
			continue
		}
		items, runErr := f.run(ctx, g, limit)
		usage.Calls++
		usage.CostUSDMicros += f.cost(len(items))
		res := apifyAccounts(g, items, limit, runErr == nil)
		for h, r := range res.Accounts {
			out.Accounts[h] = r
		}
		out.Posts = append(out.Posts, res.Posts...)
		if runErr != nil {
			errs = append(errs, runErr)
			failed++
		}
	}
	out.Usage = []FeedUsage{usage}
	if len(groups) > 0 && failed == len(groups) && len(out.Posts) == 0 {
		return out, errors.Join(errs...)
	}
	return out, nil
}

// cost is what n items cost in micro-USD (rounded up).
func (f *ApifyFeed) cost(n int) int64 {
	return (int64(n)*f.cfg.PricePer1000Micros + 999) / 1000
}

// groupBySince splits the accounts, newest Since first, into groups whose
// Since lie within apifyGroupSpan of each other.
func groupBySince(accounts []SocialAccount) [][]SocialAccount {
	sorted := slices.Clone(accounts)
	slices.SortStableFunc(sorted, func(a, b SocialAccount) int { return b.Since.Compare(a.Since) })
	var out [][]SocialAccount
	for _, a := range sorted {
		if n := len(out); n > 0 && out[n-1][0].Since.Sub(a.Since) <= apifyGroupSpan {
			out[n-1] = append(out[n-1], a)
			continue
		}
		out = append(out, []SocialAccount{a})
	}
	return out
}

// apifyInput is the scraper's input: only these three fields.
type apifyInput struct {
	Username           []string `json:"username"`
	ResultsLimit       int      `json:"resultsLimit"`
	OnlyPostsNewerThan string   `json:"onlyPostsNewerThan"`
}

// apifyRun is the part of a run object read.
type apifyRun struct {
	Data struct {
		ID               string `json:"id"`
		Status           string `json:"status"`
		DefaultDatasetID string `json:"defaultDatasetId"`
	} `json:"data"`
}

// apifyItem is the part of a dataset item read: the post's facts, or the
// error item of an account. Nothing else is decoded (and the dataset
// request asks for nothing else: apifyFields).
type apifyItem struct {
	ShortCode        string   `json:"shortCode"`
	Caption          string   `json:"caption"`
	Timestamp        string   `json:"timestamp"`
	URL              string   `json:"url"`
	DisplayURL       string   `json:"displayUrl"`
	Images           []string `json:"images"`
	OwnerUsername    string   `json:"ownerUsername"`
	IsPinned         bool     `json:"isPinned"`
	InputURL         string   `json:"inputUrl"`
	Username         string   `json:"username"`
	Error            string   `json:"error"`
	ErrorDescription string   `json:"errorDescription"`
}

// apifyFields are the only dataset fields fetched (KVKK: no comments,
// likers, tagged users, co-authors, mentions, counts or owners' full names).
const apifyFields = "shortCode,caption,timestamp,url,displayUrl,images,ownerUsername,isPinned,inputUrl,username," +
	"error,errorDescription"

// Run statuses (Apify).
var apifyTerminal = []string{"SUCCEEDED", "FAILED", "ABORTED", "TIMED-OUT"}

// run starts one run for the accounts, waits for it and reads its dataset.
// A run that does not succeed still has its items read (they are billed);
// err then says so. A run past Timeout is aborted.
func (f *ApifyFeed) run(parent context.Context, accounts []SocialAccount, limit int) ([]apifyItem, error) {
	ctx, cancel := context.WithTimeout(parent, f.cfg.Timeout)
	defer cancel()
	in := apifyInput{ResultsLimit: limit,
		OnlyPostsNewerThan: accounts[len(accounts)-1].Since.UTC().Format(time.RFC3339)}
	for _, a := range accounts {
		in.Username = append(in.Username, a.Handle)
	}
	var run apifyRun
	start := f.cfg.BaseURL + "/v2/acts/" + url.PathEscape(f.cfg.Actor) + "/runs?waitForFinish=" + f.waitSeconds()
	if _, err := f.http.do(ctx, http.MethodPost, start, in, &run, nil); err != nil {
		return nil, fmt.Errorf("apify run start: %w", err)
	}
	for !slices.Contains(apifyTerminal, run.Data.Status) {
		if run.Data.ID == "" {
			return nil, errors.New("apify run start: no run id")
		}
		id := run.Data.ID
		if err := sleepCtx(ctx, f.cfg.PollGap); err != nil {
			f.abort(parent, id)
			items, _ := f.items(parent, run.Data.DefaultDatasetID, len(accounts), limit)
			return items, fmt.Errorf("apify run: %w", err)
		}
		poll := f.cfg.BaseURL + "/v2/actor-runs/" + url.PathEscape(id) + "?waitForFinish=" + f.waitSeconds()
		if _, err := f.http.do(ctx, http.MethodGet, poll, nil, &run, nil); err != nil {
			f.abort(parent, id)
			items, _ := f.items(parent, run.Data.DefaultDatasetID, len(accounts), limit)
			return items, fmt.Errorf("apify run: %w", err)
		}
		if run.Data.ID == "" {
			run.Data.ID = id
		}
	}
	items, err := f.items(parent, run.Data.DefaultDatasetID, len(accounts), limit)
	if err != nil {
		return items, fmt.Errorf("apify dataset: %w", err)
	}
	if run.Data.Status != "SUCCEEDED" {
		return items, fmt.Errorf("apify run ended %s", strings.ToLower(run.Data.Status))
	}
	return items, nil
}

func (f *ApifyFeed) waitSeconds() string { return strconv.Itoa(int(f.cfg.Wait / time.Second)) }

// abort stops a run that outlived its time (it would keep billing), on a
// context of its own.
func (f *ApifyFeed) abort(parent context.Context, id string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 15*time.Second)
	defer cancel()
	_, _ = f.http.do(ctx, http.MethodPost, f.cfg.BaseURL+"/v2/actor-runs/"+url.PathEscape(id)+"/abort", nil, nil, nil)
}

// items reads a run's dataset (its facts only), on a context of its own:
// the items of a run that timed out are billed and read all the same.
func (f *ApifyFeed) items(parent context.Context, dataset string, accounts, limit int) ([]apifyItem, error) {
	if dataset == "" {
		return nil, errors.New("no dataset")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), time.Minute)
	defer cancel()
	q := url.Values{"clean": {"true"}, "format": {"json"}, "fields": {apifyFields},
		"limit": {strconv.Itoa(accounts*(limit+1) + 10)}}
	var items []apifyItem
	_, err := f.http.do(ctx, http.MethodGet, f.cfg.BaseURL+"/v2/datasets/"+url.PathEscape(dataset)+"/items?"+q.Encode(),
		nil, &items, nil)
	return items, err
}

// apifyAccounts turns a run's items into the accounts' answers: an error
// item says how its account failed (not found, private); an account with
// posts or without any item is ok when the run succeeded, error otherwise
// (it is read again at the next poll). Each account keeps its posts
// published after its Since (a pinned one may be older), newest first, at
// most limit.
func apifyAccounts(accounts []SocialAccount, items []apifyItem, limit int, succeeded bool) FeedResult {
	out := FeedResult{Accounts: map[string]AccountResult{}}
	asked := map[string]SocialAccount{}
	for _, a := range accounts {
		asked[a.Handle] = a
	}
	posts := map[string][]SocialPost{}
	failed := map[string]AccountStatus{}
	for _, it := range items {
		h := apifyHandle(it, asked)
		if h == "" {
			continue
		}
		if it.Error != "" {
			failed[h] = apifyErrorStatus(it.Error + " " + it.ErrorDescription)
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, it.Timestamp)
		if err != nil || it.ShortCode == "" {
			continue
		}
		if !at.After(asked[h].Since) && !it.IsPinned {
			continue
		}
		imgs := it.Images
		if len(imgs) == 0 && it.DisplayURL != "" {
			imgs = []string{it.DisplayURL}
		}
		posts[h] = append(posts[h], SocialPost{Handle: h, Owner: it.OwnerUsername, ExternalID: it.ShortCode, Permalink: it.URL, PostedAt: at,
			Caption: it.Caption, ImageURLs: slices.Clone(imgs[:min(len(imgs), maxPostImages)]), Pinned: it.IsPinned})
	}
	for _, a := range accounts {
		h := a.Handle
		ps := posts[h]
		switch st, bad := failed[h]; {
		case len(ps) > 0:
			slices.SortStableFunc(ps, func(x, y SocialPost) int { return y.PostedAt.Compare(x.PostedAt) })
			out.Posts = append(out.Posts, ps[:min(len(ps), limit)]...)
			out.Accounts[h] = AccountResult{Status: AccountOK, Provider: ApifyProvider}
		case bad:
			out.Accounts[h] = AccountResult{Status: st, Provider: ApifyProvider}
		case succeeded:
			out.Accounts[h] = AccountResult{Status: AccountOK, Provider: ApifyProvider}
		default:
			out.Accounts[h] = AccountResult{Status: AccountError, Provider: ApifyProvider}
		}
	}
	return out
}

// apifyHandle is the asked account on whose page an item was found: the one its
// input names (a collaboration is on the pages of both accounts, and its
// owner's alone: SocialPost.Owner), else its owner; "" for none asked.
func apifyHandle(it apifyItem, asked map[string]SocialAccount) string {
	if it.InputURL != "" {
		if u, err := url.Parse(it.InputURL); err == nil {
			if h, ok := instagramAccount(u); ok {
				if _, ok := asked[h]; ok {
					return h
				}
			}
		}
	}
	for _, c := range []string{it.OwnerUsername, it.Username} {
		if h := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(c)), "@"); h != "" {
			if _, ok := asked[h]; ok {
				return h
			}
		}
	}
	return ""
}

// apifyErrorStatus maps a scraper's error item to an account status.
func apifyErrorStatus(text string) AccountStatus {
	t := strings.ToLower(text)
	switch {
	case strings.Contains(t, "no_items") || strings.Contains(t, "no posts") || strings.Contains(t, "no items"):
		return AccountOK
	case strings.Contains(t, "private") || strings.Contains(t, "restricted"):
		return AccountPrivate
	case strings.Contains(t, "not_found") || strings.Contains(t, "not found") || strings.Contains(t, "does not exist") ||
		strings.Contains(t, "doesn't exist"):
		return AccountNotFound
	case strings.Contains(t, "rate") && strings.Contains(t, "limit"):
		return AccountRateLimited
	}
	return AccountError
}

// sleepCtx waits d or until ctx ends (its error).
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
