package ingest

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// The SocialFeed contract's values (ports.go; R-006 §4.2) and the checks the
// service applies to every provider's answer.

// Platform is a social network whose public accounts a SocialFeed reads.
type Platform string

// Platforms.
const (
	PlatformInstagram Platform = "instagram"
	PlatformX         Platform = "x"
	PlatformFacebook  Platform = "facebook"
	PlatformTikTok    Platform = "tiktok"
	PlatformLinkedIn  Platform = "linkedin"
)

// Platforms lists the platforms (ingest_social_posts_platform_chk).
func Platforms() []Platform {
	return []Platform{PlatformInstagram, PlatformX, PlatformFacebook, PlatformTikTok, PlatformLinkedIn}
}

// Valid reports whether p is a known platform.
func (p Platform) Valid() bool { return slices.Contains(Platforms(), p) }

// SocialAccount is one account of a FeedRequest.
type SocialAccount struct {
	// Handle is the account name, lower case.
	Handle string
	// Since: only posts published after it (the account's cursor, else
	// the oldest post age the poll reads).
	Since time.Time
	// AccountID is the account's numeric ID on its platform when a provider
	// named it before (AccountResult.AccountID; "" not known).
	AccountID string
	// Hint is the provider that last read the account
	// (ingest_sources.provider_hint): a ChainFeed starts at that link.
	Hint string
}

// FeedRequest is one provider call: many accounts of one platform at once
// (one Apify run for all of them: its cost is per run and per post).
type FeedRequest struct {
	Platform Platform
	Accounts []SocialAccount
	// MaxPosts bounds the posts returned per account (newest first).
	MaxPosts int
}

// AccountStatus is how an account answered a provider.
type AccountStatus string

// Account statuses. A ChainFeed passes an account that is not_professional,
// rate_limited or error to its next link; ok, private and not_found are
// final.
const (
	AccountOK              AccountStatus = "ok"
	AccountNotProfessional AccountStatus = "not_professional" // Business Discovery reads business/creator accounts only
	AccountPrivate         AccountStatus = "private"
	AccountNotFound        AccountStatus = "not_found"
	AccountRateLimited     AccountStatus = "rate_limited"
	AccountError           AccountStatus = "error"
)

// fallsThrough reports whether another provider may read an account the
// status was given for.
func (st AccountStatus) fallsThrough() bool {
	return st == AccountNotProfessional || st == AccountRateLimited || st == AccountError
}

// AccountResult is how one account answered.
type AccountResult struct {
	Status AccountStatus
	// Provider is the provider that gave Status (a ChainFeed's link).
	Provider string
	// Hint is the link the account's next poll starts at
	// (ingest_sources.provider_hint; BE-222): a ChainFeed sets it to the
	// link that answered when an earlier link could not read the account
	// at all (not_professional: a personal account for Business Discovery)
	// or when the account came with that hint. A link skipped for a
	// passing reason (rate limit, error, not configured) leaves it "": the
	// account is tried from the first link again, so it is classified once
	// Business Discovery is on.
	Hint string
	// AccountID is the account's numeric ID on its platform, when the provider
	// reads by it (X: looked up once, then kept in
	// ingest_sources.platform_account_id; BE-224). "" not said.
	AccountID string
}

// FeedUsage is what one provider's call cost (the usage ledger; Q-76).
type FeedUsage struct {
	Provider      string
	Calls         int
	CostUSDMicros int64
}

// FeedResult is a provider's answer.
type FeedResult struct {
	Posts []SocialPost
	// Accounts by handle; an account asked for without an entry counts as
	// AccountError.
	Accounts map[string]AccountResult
	// Usage lists every provider call made (a ChainFeed: one per link it
	// called), billed or free.
	Usage []FeedUsage
}

// SocialPost is one post. Its caption and images are never stored: they go,
// masked, to the extractor and are forgotten (R-006 §6); only its key, time,
// caption hash and outcome are kept (ingest_social_posts).
type SocialPost struct {
	// Handle is the account asked for on whose page it is (lower case).
	Handle string
	// Owner is the account the post belongs to, as the provider names it. A
	// post two accounts share is on both pages (shared_posts.go). cleanPosts
	// leaves it only when it is another account than Handle; "" also when the
	// provider does not say.
	Owner string
	// ExternalID is the post's key on its platform, the same whichever
	// provider read it: Instagram's shortcode (Graph and the scrapers
	// agree on it, R-006 §4.9), X's tweet id.
	ExternalID string
	// Permalink is the post's public https link.
	Permalink string
	PostedAt  time.Time
	// Caption is the post's text (untrusted).
	Caption string
	// ImageURLs are the post's images on the platform's CDN (a carousel's
	// first ones; at most maxPostImages kept).
	ImageURLs []string
	// Pinned: the account pinned it (it comes back on every read).
	Pinned bool
	// owned: the provider named Handle as the owner (cleanPosts), where an
	// empty Owner alone may mean that it named none.
	owned bool
}

// Post limits.
const (
	maxPostImages   = 3
	maxCaptionRunes = 5000
	// maxPostAge: an older post is never read (R-006 §4.5: 45 days).
	maxPostAge = 45 * 24 * time.Hour
	// maxPostsPerAccount bounds the posts of an account per poll.
	maxPostsPerAccount = 12
	// maxAccountsPerCall bounds the accounts of one provider call.
	maxAccountsPerCall = 50
)

// externalIDRe is a post key (shortcode, numeric id).
var externalIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// handleRe is an account name as stored (ingest_sources_handle_chk).
var handleRe = regexp.MustCompile(`^[a-z0-9._-]{1,64}$`)

// providerRe is a provider name (ingest_sources_provider_hint_chk, the
// usage ledger's provider).
var providerRe = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)

// platformAccountIDRe is an account's numeric ID as stored
// (ingest_sources_platform_account_id_chk).
var platformAccountIDRe = regexp.MustCompile(`^[0-9]{1,19}$`)

// platformHosts are the hosts of a platform's permalinks.
var platformHosts = map[Platform][]string{
	PlatformInstagram: {"instagram.com", "www.instagram.com"},
	PlatformX:         {"x.com", "twitter.com", "www.x.com", "www.twitter.com"},
	PlatformFacebook:  {"facebook.com", "www.facebook.com", "m.facebook.com"},
	PlatformTikTok:    {"tiktok.com", "www.tiktok.com"},
	PlatformLinkedIn:  {"linkedin.com", "www.linkedin.com"},
}

// cdnHosts are the image hosts a post's images may be read from (the
// platforms' CDNs; R-006 §4.5): a suffix after a dot, or the host itself.
var cdnHosts = []string{"cdninstagram.com", "fbcdn.net", "pbs.twimg.com", "tiktokcdn.com", "licdn.com"}

// cdnImage reports whether raw is an https image URL on a platform CDN.
func cdnImage(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || len(raw) > 2048 {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, h := range cdnHosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

// permalinkOK reports whether raw is an https link on the platform.
func permalinkOK(p Platform, raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || len(raw) > 2048 {
		return false
	}
	return slices.Contains(platformHosts[p], strings.ToLower(u.Hostname()))
}

// cleanPosts keeps the posts of a provider's answer that belong to an
// account asked for, carry a key, an https permalink on the platform and a
// time no later than now (plus a minute), one per account and key (the first;
// a shared post is on each account's page), the
// owner only when it is another account (accountName), captions cut to maxCaptionRunes, images only on the platform CDNs and at
// most maxPostImages. It returns them by handle, oldest first (the cursor
// moves with each processed post).
func cleanPosts(p Platform, posts []SocialPost, asked map[string]bool, now time.Time) map[string][]SocialPost {
	out := map[string][]SocialPost{}
	seen := map[string]bool{}
	for _, post := range posts {
		post.Handle = strings.ToLower(strings.TrimSpace(post.Handle))
		switch {
		case !asked[post.Handle], !externalIDRe.MatchString(post.ExternalID), seen[post.Handle+"/"+post.ExternalID],
			!permalinkOK(p, post.Permalink), post.PostedAt.IsZero(), post.PostedAt.After(now.Add(time.Minute)),
			!utf8.ValidString(post.Caption):
			continue
		}
		seen[post.Handle+"/"+post.ExternalID] = true
		post.PostedAt = post.PostedAt.UTC().Truncate(time.Microsecond)
		post.Caption = clip(post.Caption, maxCaptionRunes)
		post.Owner = accountName(post.Owner)
		if post.owned = post.Owner == post.Handle; post.owned || !handleRe.MatchString(post.Owner) {
			post.Owner = ""
		}
		var imgs []string
		for _, u := range post.ImageURLs {
			if len(imgs) < maxPostImages && cdnImage(u) {
				imgs = append(imgs, u)
			}
		}
		post.ImageURLs = imgs
		out[post.Handle] = append(out[post.Handle], post)
	}
	for h := range out {
		slices.SortStableFunc(out[h], func(a, b SocialPost) int { return a.PostedAt.Compare(b.PostedAt) })
	}
	return out
}
