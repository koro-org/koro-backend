package ingest

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"
)

// ApifyFeed is the SocialFeed of an Apify post scraper, one per platform:
// Instagram's (NewApifyFeed; R-006 §2.1, the fallback for the public accounts
// Business Discovery cannot read) and Facebook's (NewFacebookPostsFeed,
// social_facebook.go; R-006 §2.3). Both are paid per result. One Recent is one
// run per group of accounts whose Since are close (onlyPostsNewerThan is per
// run: an account polled 45 days back must not make the whole call pay for 45
// days of every account's posts), many accounts per run. The dataset is read
// with only the post's facts (fields=): no comments, likers, tagged people or
// counts are ever fetched (KVKK). What the items cost goes to FeedResult.Usage
// at the configured price.
type ApifyFeed struct {
	actor apifyActor
	// read runs the actor for the accounts (newest Since first) and returns
	// the items of their pages and how many the run was billed for.
	read func(ctx context.Context, a apifyActor, accounts []SocialAccount, limit int) ([]apifyPost, int, error)
}

var _ SocialFeed = (*ApifyFeed)(nil)

// apifyPost is one item of a run on the page of post.Handle: a post, or why
// the page could not be read (failure).
type apifyPost struct {
	post    SocialPost
	failure string
}

// NewApifyFeed builds the Instagram adapter (default actor
// apify~instagram-post-scraper); no token, a malformed actor or no price is an
// error.
func NewApifyFeed(cfg ApifyConfig) (*ApifyFeed, error) {
	a, err := newApifyActor(cfg, "apify~instagram-post-scraper")
	if err != nil {
		return nil, err
	}
	return &ApifyFeed{actor: a, read: readInstagram}, nil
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
		items, billed, runErr := f.read(ctx, f.actor, g, limit)
		usage.Calls++
		usage.CostUSDMicros += f.actor.cost(billed)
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

// apifyItem is the part of a dataset item read: the post's facts, or the
// error item of an account. Nothing else is decoded (and the dataset
// request asks for nothing else: apifyFields).
type apifyItem struct {
	ShortCode     string   `json:"shortCode"`
	Caption       string   `json:"caption"`
	Timestamp     string   `json:"timestamp"`
	URL           string   `json:"url"`
	DisplayURL    string   `json:"displayUrl"`
	Images        []string `json:"images"`
	OwnerUsername string   `json:"ownerUsername"`
	IsPinned      bool     `json:"isPinned"`
	InputURL      string   `json:"inputUrl"`
	Username      string   `json:"username"`
	apifyFailure
}

// apifyFields are the only dataset fields fetched (KVKK: no comments,
// likers, tagged users, co-authors, mentions, counts or owners' full names).
const apifyFields = "shortCode,caption,timestamp,url,displayUrl,images,ownerUsername,isPinned,inputUrl,username," +
	"error,errorDescription"

// readInstagram runs the Instagram post scraper.
func readInstagram(ctx context.Context, a apifyActor, accounts []SocialAccount, limit int) ([]apifyPost, int, error) {
	in := apifyInput{ResultsLimit: limit, OnlyPostsNewerThan: newerThan(accounts)}
	asked := map[string]SocialAccount{}
	for _, x := range accounts {
		in.Username = append(in.Username, x.Handle)
		asked[x.Handle] = x
	}
	items, err := runApify[apifyItem](ctx, a, in, apifyFields, maxApifyItems(len(accounts), limit))
	var out []apifyPost
	for _, it := range items {
		h := apifyHandle(it, asked)
		if h == "" {
			continue
		}
		if it.Error != "" {
			out = append(out, apifyPost{post: SocialPost{Handle: h}, failure: it.text()})
			continue
		}
		imgs := it.Images
		if len(imgs) == 0 && it.DisplayURL != "" {
			imgs = []string{it.DisplayURL}
		}
		out = append(out, apifyPost{post: SocialPost{Handle: h, Owner: it.OwnerUsername, ExternalID: it.ShortCode,
			Permalink: it.URL, PostedAt: apifyTime(it.Timestamp), Caption: it.Caption,
			ImageURLs: slices.Clone(imgs[:min(len(imgs), maxPostImages)]), Pinned: it.IsPinned}})
	}
	return out, len(items), err
}

// newerThan is the onlyPostsNewerThan of a group's run: its oldest Since.
func newerThan(accounts []SocialAccount) string {
	return accounts[len(accounts)-1].Since.UTC().Format(time.RFC3339)
}

// maxApifyItems bounds the dataset read of a run over pages pages of at most
// limit items (and an error item) each.
func maxApifyItems(pages, limit int) int { return pages*(limit+1) + 10 }

// apifyTime reads an item's time (the zero time: unreadable).
func apifyTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// apifyAccounts turns a run's items into the accounts' answers: an error
// item says how its account failed (not found, private); an account with
// posts or without any item is ok when the run succeeded, error otherwise
// (it is read again at the next poll). Each account keeps its posts
// published after its Since (a pinned one may be older), newest first, at
// most limit.
func apifyAccounts(accounts []SocialAccount, items []apifyPost, limit int, succeeded bool) FeedResult {
	out := FeedResult{Accounts: map[string]AccountResult{}}
	since := map[string]time.Time{}
	for _, a := range accounts {
		since[a.Handle] = a.Since
	}
	posts := map[string][]SocialPost{}
	failed := map[string]AccountStatus{}
	for _, it := range items {
		p := it.post
		switch {
		case it.failure != "":
			failed[p.Handle] = apifyErrorStatus(it.failure)
		case p.PostedAt.IsZero(), p.ExternalID == "", !p.PostedAt.After(since[p.Handle]) && !p.Pinned:
		default:
			posts[p.Handle] = append(posts[p.Handle], p)
		}
	}
	for _, a := range accounts {
		h := a.Handle
		ps := posts[h]
		st, bad := failed[h]
		if len(ps) > 0 {
			slices.SortStableFunc(ps, func(x, y SocialPost) int { return y.PostedAt.Compare(x.PostedAt) })
			out.Posts = append(out.Posts, ps[:min(len(ps), limit)]...)
			bad = false
		}
		out.Accounts[h] = AccountResult{Status: apifyStatus(len(ps) > 0, bad, st, succeeded), Provider: ApifyProvider}
	}
	return out
}

// apifyStatus is how a page answered: ok when the run gave something of it
// (found) or ended well without a word about it; failure is its error item's
// status (failed).
func apifyStatus(found, failed bool, failure AccountStatus, succeeded bool) AccountStatus {
	switch {
	case found:
		return AccountOK
	case failed:
		return failure
	case succeeded:
		return AccountOK
	}
	return AccountError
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
