package ingest

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
)

// ChainFeed is a SocialFeed made of providers tried in order (R-006 §4.2;
// INGEST_SOCIAL_INSTAGRAM_CHAIN): Business Discovery first (the official,
// free endpoint), the scraper for the accounts it cannot read. An account
// whose answer falls through (not_professional, rate_limited, error) or
// whose link failed as a whole goes to the next link; ok, private and
// not_found are final. An account with a hint starts at the link it names
// (the provider that read it last time), so a personal account does not
// cost a Business Discovery call every poll. Every link's usage is kept.
type ChainFeed struct {
	links []SocialFeed
}

var _ SocialFeed = (*ChainFeed)(nil)

// NewChainFeed builds a chain of at least one link with distinct names.
func NewChainFeed(links ...SocialFeed) (*ChainFeed, error) {
	if len(links) == 0 {
		return nil, errors.New("ingest: a social chain needs a provider")
	}
	seen := map[string]bool{}
	for _, l := range links {
		if l == nil || seen[l.Name()] {
			return nil, errors.New("ingest: a social chain needs distinct providers")
		}
		seen[l.Name()] = true
	}
	return &ChainFeed{links: links}, nil
}

// Name implements SocialFeed: the links' names joined by '_'.
func (c *ChainFeed) Name() string {
	names := make([]string, len(c.links))
	for i, l := range c.links {
		names[i] = l.Name()
	}
	return clip(strings.Join(names, "_"), 32)
}

// Recent implements SocialFeed.
func (c *ChainFeed) Recent(ctx context.Context, req FeedRequest) (FeedResult, error) {
	out := FeedResult{Accounts: map[string]AccountResult{}}
	start := map[string]int{}
	// sticky: the account cannot be read by the links before the one that
	// answers it (its hint, or a not_professional answer in this call).
	sticky := map[string]bool{}
	for _, a := range req.Accounts {
		start[a.Handle] = 0
		for i, l := range c.links {
			if a.Hint == l.Name() {
				start[a.Handle], sticky[a.Handle] = i, true
			}
		}
	}
	pending := req.Accounts
	var errs []error
	for i, link := range c.links {
		var ask, wait []SocialAccount
		for _, a := range pending {
			if start[a.Handle] <= i {
				ask = append(ask, a)
			} else {
				wait = append(wait, a)
			}
		}
		if len(ask) == 0 {
			continue
		}
		sub := req
		sub.Accounts = ask
		res, err := link.Recent(ctx, sub)
		out.Usage = append(out.Usage, res.Usage...)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", link.Name(), err))
			for _, a := range ask {
				out.Accounts[a.Handle] = AccountResult{Status: AccountError, Provider: link.Name(),
					AccountID: cmp.Or(res.Accounts[a.Handle].AccountID, out.Accounts[a.Handle].AccountID)}
			}
			pending = append(wait, ask...)
			continue
		}
		answered := map[string]bool{}
		for _, a := range ask {
			r, ok := res.Accounts[a.Handle]
			if !ok {
				r.Status = AccountError
			}
			if r.Provider == "" {
				r.Provider = link.Name()
			}
			r.Hint = ""
			if r.Status == AccountNotProfessional {
				sticky[a.Handle] = true
			} else if sticky[a.Handle] && !r.Status.fallsThrough() {
				r.Hint = link.Name()
			}
			r.AccountID = cmp.Or(r.AccountID, out.Accounts[a.Handle].AccountID)
			out.Accounts[a.Handle] = r
			if r.Status.fallsThrough() {
				wait = append(wait, a)
			} else {
				answered[a.Handle] = true
			}
		}
		for _, p := range res.Posts {
			if answered[strings.ToLower(p.Handle)] {
				out.Posts = append(out.Posts, p)
			}
		}
		pending = wait
		if ctx.Err() != nil {
			break
		}
	}
	if len(errs) > 0 && len(out.Posts) == 0 && allFailed(out.Accounts) {
		return out, errors.Join(errs...)
	}
	return out, nil
}

// allFailed reports whether no account got a final answer.
func allFailed(accounts map[string]AccountResult) bool {
	for _, r := range accounts {
		if !r.Status.fallsThrough() {
			return false
		}
	}
	return true
}
