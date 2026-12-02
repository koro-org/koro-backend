package ingest

import (
	"context"
	"slices"
	"strings"
	"sync"
)

// FakeFeed is the in-memory SocialFeed (tests, development: no network, no
// cost unless set): the accounts it knows answer with their status and
// their posts, every other account is not_found.
type FakeFeed struct {
	name string

	mu       sync.Mutex
	accounts map[string]fakeAccount
	cost     int64
	err      error
	requests []FeedRequest
}

type fakeAccount struct {
	status AccountStatus
	posts  []SocialPost
}

var _ SocialFeed = (*FakeFeed)(nil)

// NewFakeFeed returns an empty fake named name ("fake" when empty).
func NewFakeFeed(name string) *FakeFeed {
	if name == "" {
		name = "fake"
	}
	return &FakeFeed{name: name, accounts: map[string]fakeAccount{}}
}

// Name implements SocialFeed.
func (f *FakeFeed) Name() string { return f.name }

// SetAccount sets an account's status and posts (any order).
func (f *FakeFeed) SetAccount(handle string, status AccountStatus, posts ...SocialPost) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accounts[strings.ToLower(handle)] = fakeAccount{status: status, posts: slices.Clone(posts)}
}

// AddPosts adds posts to a known account.
func (f *FakeFeed) AddPosts(handle string, posts ...SocialPost) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.accounts[strings.ToLower(handle)]
	a.posts = append(a.posts, posts...)
	f.accounts[strings.ToLower(handle)] = a
}

// SetCost sets what each call costs in micro-USD.
func (f *FakeFeed) SetCost(micros int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cost = micros
}

// Fail makes every call fail with err (nil: answer again).
func (f *FakeFeed) Fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// Requests returns the requests received so far.
func (f *FakeFeed) Requests() []FeedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// Recent implements SocialFeed: each known ok account's posts published
// after its Since, newest first, at most MaxPosts (0: all).
func (f *FakeFeed) Recent(_ context.Context, req FeedRequest) (FeedResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	out := FeedResult{Accounts: map[string]AccountResult{},
		Usage: []FeedUsage{{Provider: f.name, Calls: 1, CostUSDMicros: f.cost}}}
	if f.err != nil {
		return out, f.err
	}
	for _, a := range req.Accounts {
		acc, ok := f.accounts[a.Handle]
		if !ok {
			out.Accounts[a.Handle] = AccountResult{Status: AccountNotFound, Provider: f.name}
			continue
		}
		out.Accounts[a.Handle] = AccountResult{Status: acc.status, Provider: f.name}
		if acc.status != AccountOK {
			continue
		}
		var posts []SocialPost
		for _, p := range acc.posts {
			if p.PostedAt.After(a.Since) || p.Pinned {
				p.Handle = a.Handle
				posts = append(posts, p)
			}
		}
		slices.SortStableFunc(posts, func(x, y SocialPost) int { return y.PostedAt.Compare(x.PostedAt) })
		if req.MaxPosts > 0 && len(posts) > req.MaxPosts {
			posts = posts[:req.MaxPosts]
		}
		out.Posts = append(out.Posts, posts...)
	}
	return out, nil
}
