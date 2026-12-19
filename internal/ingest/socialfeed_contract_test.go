package ingest_test

import (
	"cmp"
	"errors"
	"regexp"
	"slices"
	"testing"
	"time"

	"koro/internal/ingest"
)

// seedFeed makes a feed's account answer with a status and posts (an
// adapter's fixture: BE-222's adapters seed an httptest server).
type seedFeed func(handle string, st ingest.AccountStatus, posts ...ingest.SocialPost)

// igPost is a synthetic Instagram post (no real account, no real person).
func igPost(code string, at time.Time, caption string) ingest.SocialPost {
	return ingest.SocialPost{ExternalID: code, Permalink: "https://www.instagram.com/p/" + code + "/", PostedAt: at,
		Caption: caption}
}

var providerNameRe = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)

// feedUnderTest is an adapter with its fixture.
type feedUnderTest struct {
	feed ingest.SocialFeed
	seed seedFeed
	// unreadable is what the provider says of an account it cannot read,
	// private or missing alike ("": it tells them apart). Business
	// Discovery says not_professional for both (BE-222): the chain's next
	// link decides.
	unreadable ingest.AccountStatus
	// platform is what the adapter reads ("": Instagram).
	platform ingest.Platform
	// ownerless: the provider does not say whose a shared post is (BE-224).
	ownerless bool
	// handle turns the contract's account names into the platform's (nil: as
	// they are).
	handle func(h string) string
}

// socialFeedContract is the SocialFeed contract every adapter passes
// (ports.go): a valid name; every account asked for answered; a private
// account private and an unknown one not_found (or, for a provider that
// cannot tell, its unreadable status, which falls through); only an ok
// account's posts, published after its Since (a pinned one may be older),
// at most MaxPosts, each with its handle and, when it is another account's,
// its owner (BE-260); a usage entry per call under a valid provider name.
func socialFeedContract(t *testing.T, mk func(t *testing.T) feedUnderTest) {
	t.Run("answers", func(t *testing.T) {
		t.Parallel()
		ft := mk(t)
		feed, seed := ft.feed, ft.seed
		name := ft.handle
		if name == nil {
			name = func(h string) string { return h }
		}
		clubA, clubB, missing := name("kulup_a"), name("kulup_b"), name("kulup_yok")
		private, unknown := ingest.AccountPrivate, ingest.AccountNotFound
		if ft.unreadable != "" {
			if !slices.Contains([]ingest.AccountStatus{ingest.AccountNotProfessional, ingest.AccountRateLimited,
				ingest.AccountError}, ft.unreadable) {
				t.Fatalf("unreadable %s does not fall through", ft.unreadable)
			}
			private, unknown = ft.unreadable, ft.unreadable
		}
		if !providerNameRe.MatchString(feed.Name()) {
			t.Fatalf("name %q", feed.Name())
		}
		since := t0.Add(-48 * time.Hour)
		shared := igPost("NEW2", since.Add(2*time.Hour), "yeni 2")
		shared.Owner = "ortak_kulup"
		seed(clubA, ingest.AccountOK,
			igPost("OLD1", since.Add(-time.Hour), "eski"), igPost("NEW1", since.Add(time.Hour), "yeni 1"),
			shared, igPost("NEW3", since.Add(3*time.Hour), "yeni 3"))
		seed(clubB, ingest.AccountPrivate)
		res, err := feed.Recent(t.Context(), ingest.FeedRequest{Platform: cmp.Or(ft.platform, ingest.PlatformInstagram), MaxPosts: 2,
			Accounts: []ingest.SocialAccount{{Handle: clubA, Since: since}, {Handle: clubB, Since: since},
				{Handle: missing, Since: since}}})
		if err != nil {
			t.Fatal(err)
		}
		for h, want := range map[string]ingest.AccountStatus{clubA: ingest.AccountOK, clubB: private,
			missing: unknown} {
			if r := res.Accounts[h]; r.Status != want || !providerNameRe.MatchString(r.Provider) {
				t.Errorf("%s = %+v, want %s", h, r, want)
			}
		}
		var codes []string
		for _, p := range res.Posts {
			if p.Handle != clubA || !p.PostedAt.After(since) {
				t.Errorf("post %+v", p)
			}
			if other := p.Owner != "" && p.Owner != p.Handle; ft.ownerless && other || !ft.ownerless && other != (p.ExternalID == "NEW2") || other && p.Owner != "ortak_kulup" {
				t.Errorf("%s on the page of %s belongs to %q", p.ExternalID, p.Handle, p.Owner)
			}
			codes = append(codes, p.ExternalID)
		}
		slices.Sort(codes)
		if !slices.Equal(codes, []string{"NEW2", "NEW3"}) {
			t.Fatalf("posts = %v, want the two newest after since", codes)
		}
		if len(res.Usage) == 0 || !providerNameRe.MatchString(res.Usage[0].Provider) || res.Usage[0].CostUSDMicros < 0 {
			t.Fatalf("usage = %+v", res.Usage)
		}
	})
}

func TestSocialFeed_Contract_Fake(t *testing.T) {
	t.Parallel()
	socialFeedContract(t, func(*testing.T) feedUnderTest {
		f := ingest.NewFakeFeed("")
		return feedUnderTest{feed: f, seed: f.SetAccount}
	})
}

// TestSocialFeed_Contract_Chain: a chain behaves as one feed.
func TestSocialFeed_Contract_Chain(t *testing.T) {
	t.Parallel()
	socialFeedContract(t, func(t *testing.T) feedUnderTest {
		first, second := ingest.NewFakeFeed("first"), ingest.NewFakeFeed("second")
		c, err := ingest.NewChainFeed(first, second)
		if err != nil {
			t.Fatal(err)
		}
		// The first link cannot read any account (a personal account for
		// Business Discovery): the second answers.
		return feedUnderTest{feed: c, seed: func(h string, st ingest.AccountStatus, posts ...ingest.SocialPost) {
			first.SetAccount(h, ingest.AccountNotProfessional)
			second.SetAccount(h, st, posts...)
		}}
	})
}

// TestChainFeed_FallsThroughAndStartsAtTheHint (R-006 §4.2): an account the
// first link cannot read (not_professional) is read by the next one, which
// is named as its provider; an account whose hint names the second link
// never costs a call of the first; private and not_found are final; a link
// that fails as a whole hands its accounts on; the usage of every link is
// kept; all links failing is an error.
func TestChainFeed_FallsThroughAndStartsAtTheHint(t *testing.T) {
	t.Parallel()
	discovery, scraper := ingest.NewFakeFeed("graph_discovery"), ingest.NewFakeFeed("apify")
	scraper.SetCost(2300)
	since := t0.Add(-time.Hour)
	discovery.SetAccount("pro_club", ingest.AccountOK, igPost("P1", t0, "pro"))
	discovery.SetAccount("personal_club", ingest.AccountNotProfessional)
	discovery.SetAccount("hidden_club", ingest.AccountPrivate)
	scraper.SetAccount("personal_club", ingest.AccountOK, igPost("S1", t0, "kişisel hesap"))
	scraper.SetAccount("hinted_club", ingest.AccountOK, igPost("H1", t0, "ipucu"))
	scraper.SetAccount("hidden_club", ingest.AccountOK, igPost("X1", t0, "never asked"))
	chain, err := ingest.NewChainFeed(discovery, scraper)
	if err != nil {
		t.Fatal(err)
	}
	res, err := chain.Recent(t.Context(), ingest.FeedRequest{Platform: ingest.PlatformInstagram, Accounts: []ingest.SocialAccount{
		{Handle: "pro_club", Since: since}, {Handle: "personal_club", Since: since},
		{Handle: "hinted_club", Since: since, Hint: "apify"}, {Handle: "hidden_club", Since: since}}})
	if err != nil {
		t.Fatal(err)
	}
	// BE-222: the hint is kept for an account the first link cannot read
	// (not_professional now, or its hint), never for one it read.
	for h, want := range map[string]ingest.AccountResult{
		"pro_club":      {Status: ingest.AccountOK, Provider: "graph_discovery"},
		"personal_club": {Status: ingest.AccountOK, Provider: "apify", Hint: "apify"},
		"hinted_club":   {Status: ingest.AccountOK, Provider: "apify", Hint: "apify"},
		"hidden_club":   {Status: ingest.AccountPrivate, Provider: "graph_discovery"},
	} {
		if res.Accounts[h] != want {
			t.Errorf("%s = %+v, want %+v", h, res.Accounts[h], want)
		}
	}
	var codes []string
	for _, p := range res.Posts {
		codes = append(codes, p.ExternalID)
	}
	slices.Sort(codes)
	if !slices.Equal(codes, []string{"H1", "P1", "S1"}) {
		t.Fatalf("posts = %v", codes)
	}
	for _, r := range discovery.Requests() {
		for _, a := range r.Accounts {
			if a.Handle == "hinted_club" {
				t.Fatal("the hinted account cost a call of the first link")
			}
		}
	}
	if len(res.Usage) != 2 || res.Usage[1].Provider != "apify" || res.Usage[1].CostUSDMicros != 2300 {
		t.Fatalf("usage = %+v", res.Usage)
	}

	discovery.Fail(errors.New("graph down"))
	res, err = chain.Recent(t.Context(), ingest.FeedRequest{Platform: ingest.PlatformInstagram,
		Accounts: []ingest.SocialAccount{{Handle: "personal_club", Since: since}}})
	if err != nil || res.Accounts["personal_club"].Provider != "apify" || len(res.Posts) != 1 {
		t.Fatalf("first link down = %+v %v", res, err)
	}
	if h := res.Accounts["personal_club"].Hint; h != "" {
		// The first link was down, not unable: the account is tried
		// from the top again next time.
		t.Fatalf("hint after a failed first link = %q, want none", h)
	}
	scraper.Fail(errors.New("apify down"))
	if _, err := chain.Recent(t.Context(), ingest.FeedRequest{Platform: ingest.PlatformInstagram,
		Accounts: []ingest.SocialAccount{{Handle: "pro_club", Since: since}}}); err == nil {
		t.Fatal("every link failed without an error")
	}
	if _, err := ingest.NewChainFeed(discovery, ingest.NewFakeFeed("graph_discovery")); err == nil {
		t.Fatal("a chain with a name twice was built")
	}
}
