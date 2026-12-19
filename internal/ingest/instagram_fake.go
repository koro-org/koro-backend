package ingest

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// fakeInstagramKey signs FakeInstagramLogin's requests: no secret, the fake
// is refused outside development.
const fakeInstagramKey = "fake-instagram-app"

// FakeInstagramLogin is the in-memory InstagramLogin (tests, development: no
// network, no Meta app). The consent page is skipped: AuthorizeURL is the web
// page the owner comes back to, with a code already. The code "fake-<name>"
// stands for the consent of the account <name>, which a development
// environment needs no SetAccount for.
type FakeInstagramLogin struct {
	redirect string

	mu       sync.Mutex
	accounts map[string]*fakeInstagramAccount // by account ID
	access   map[string]string                // a live token's account ID
	issued   int
	codes    map[string]bool // used
	fail     error
	keeps    bool
	noScope  bool
	calls    map[string]int
}

type fakeInstagramAccount struct {
	account InstagramAccount
	posts   []SocialPost
}

var _ InstagramLogin = (*FakeInstagramLogin)(nil)

// fakeInstagramName is the account of the consent page a development
// environment shows.
const fakeInstagramName = "ornek.kulup"

// NewFakeInstagramLogin returns a fake whose owners come back to redirect.
func NewFakeInstagramLogin(redirect string) *FakeInstagramLogin {
	return &FakeInstagramLogin{redirect: redirect, accounts: map[string]*fakeInstagramAccount{}, access: map[string]string{},
		codes: map[string]bool{}, calls: map[string]int{}}
}

// SetAccount sets an account by its ID: its name, its app-scoped ID and its
// posts (any order); a name it had before is gone.
func (f *FakeInstagramLogin) SetAccount(a InstagramAccount, posts ...SocialPost) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a.Username = accountName(a.Username)
	f.accounts[a.ID] = &fakeInstagramAccount{account: a, posts: slices.Clone(posts)}
}

// Fail makes every call but Signed and AuthorizeURL fail with err (nil: answer
// again).
func (f *FakeInstagramLogin) Fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = err
}

// RemoveApp is what an account's owner does in Instagram's settings: every
// token of the account is dead.
func (f *FakeInstagramLogin) RemoveApp(accountID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for t, id := range f.access {
		if id == accountID {
			delete(f.access, t)
		}
	}
}

// RefuseWithdrawal makes Withdraw fail, as Instagram's host does (true), or work.
func (f *FakeInstagramLogin) RefuseWithdrawal(refuse bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keeps = refuse
}

// DenyScope makes the owners untick the permission (true), or not.
func (f *FakeInstagramLogin) DenyScope(deny bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.noScope = deny
}

// Forget makes the codes used so far good for another consent.
func (f *FakeInstagramLogin) Forget() {
	f.mu.Lock()
	defer f.mu.Unlock()
	clear(f.codes)
}

// Live returns how many tokens of an account still work.
func (f *FakeInstagramLogin) Live(accountID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, id := range f.access {
		if id == accountID {
			n++
		}
	}
	return n
}

// Calls returns how often a method was called ("Exchange", "Renew", "Account",
// "Media", "Withdraw").
func (f *FakeInstagramLogin) Calls(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[method]
}

// Sign returns a signed request about an account.
func (*FakeInstagramLogin) Sign(s InstagramSigned) string { return signRequest(fakeInstagramKey, s) }

// AuthorizeURL implements InstagramLogin.
func (f *FakeInstagramLogin) AuthorizeURL(state string) string {
	return f.redirect + "?" + url.Values{"code": {"fake-" + fakeInstagramName}, "state": {state}}.Encode()
}

// call counts a call and reports the failure set.
func (f *FakeInstagramLogin) call(method string) error {
	f.calls[method]++
	return f.fail
}

// Exchange implements InstagramLogin.
func (f *FakeInstagramLogin) Exchange(_ context.Context, code string) (InstagramGrant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("Exchange"); err != nil {
		return InstagramGrant{}, err
	}
	name, ok := strings.CutPrefix(code, "fake-")
	name = accountName(name)
	if !ok || !namesAccount(PlatformInstagram, name) || f.codes[code] && name != fakeInstagramName {
		return InstagramGrant{}, errInstagramCode
	}
	f.codes[code] = true
	if f.noScope {
		return InstagramGrant{}, errInstagramScope
	}
	for id, a := range f.accounts {
		if a.account.Username == name {
			return InstagramGrant{Access: f.issue(id), Account: a.account}, nil
		}
	}
	if name != fakeInstagramName {
		return InstagramGrant{}, errInstagramCode
	}
	a := InstagramAccount{ID: "17841400000000001", ScopedID: "26000000000000001", Username: name}
	f.accounts[a.ID] = &fakeInstagramAccount{account: a}
	return InstagramGrant{Access: f.issue(a.ID), Account: a}, nil
}

func (f *FakeInstagramLogin) issue(id string) InstagramAccess {
	f.issued++
	value := "fake-access-" + id + "-" + strings.Repeat("x", f.issued)
	f.access[value] = id
	return NewInstagramAccess(value, instagramAccessLife)
}

// of returns the account of a live token.
func (f *FakeInstagramLogin) of(a InstagramAccess) (*fakeInstagramAccount, error) {
	acc := f.accounts[f.access[a.Reveal()]]
	if acc == nil {
		return nil, errInstagramRefused
	}
	return acc, nil
}

// Renew implements InstagramLogin: the old token stays alive, as Meta's does.
func (f *FakeInstagramLogin) Renew(_ context.Context, a InstagramAccess) (InstagramAccess, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("Renew"); err != nil {
		return InstagramAccess{}, err
	}
	acc, err := f.of(a)
	if err != nil {
		return InstagramAccess{}, err
	}
	return f.issue(acc.account.ID), nil
}

// Account implements InstagramLogin.
func (f *FakeInstagramLogin) Account(_ context.Context, a InstagramAccess) (InstagramAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("Account"); err != nil {
		return InstagramAccount{}, err
	}
	acc, err := f.of(a)
	if err != nil {
		return InstagramAccount{}, err
	}
	return acc.account, nil
}

// Media implements InstagramLogin.
func (f *FakeInstagramLogin) Media(_ context.Context, a InstagramAccess, accountID string, since time.Time,
	limit int) ([]SocialPost, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("Media"); err != nil {
		return nil, err
	}
	acc, err := f.of(a)
	if err != nil {
		return nil, err
	}
	if acc.account.ID != accountID {
		return nil, errors.New("ingest: not the token's account")
	}
	var out []SocialPost
	for _, p := range acc.posts {
		if p.PostedAt.After(since) {
			p.Handle = ""
			out = append(out, p)
		}
	}
	slices.SortStableFunc(out, func(x, y SocialPost) int { return y.PostedAt.Compare(x.PostedAt) })
	return out[:min(len(out), limit)], nil
}

// Withdraw implements InstagramLogin.
func (f *FakeInstagramLogin) Withdraw(_ context.Context, a InstagramAccess) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("Withdraw"); err != nil {
		return err
	}
	if f.keeps {
		return errors.New("ingest: instagram does not take a token back")
	}
	delete(f.access, a.Reveal())
	return nil
}

// Signed implements InstagramLogin.
func (*FakeInstagramLogin) Signed(raw string) (InstagramSigned, error) {
	return parseSignedRequest(fakeInstagramKey, raw)
}
