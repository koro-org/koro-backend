package ingest

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// socialHosts maps the profile hosts to the social_links key. A link to
// one of them is a profile link only: never a source, never fetched. X is
// stored under "twitter" (BE-215, saha testi B-01): directory's network
// names are 2-30 characters (02 §8.5), and "x" sank every club that had
// one.
var socialHosts = map[string]string{
	"instagram.com": "instagram", "twitter.com": "twitter", "x.com": "twitter", "facebook.com": "facebook",
	"fb.com": "facebook", "youtube.com": "youtube", "youtu.be": "youtube", "linkedin.com": "linkedin",
	"tiktok.com": "tiktok", "t.me": "telegram", "discord.gg": "discord", "discord.com": "discord",
	"linktr.ee": "linktree", "wa.me": "whatsapp", "whatsapp.com": "whatsapp", "chat.whatsapp.com": "whatsapp",
	"github.com": "github", "medium.com": "medium", "spotify.com": "spotify", "open.spotify.com": "spotify",
}

// socialQueryKeep are the query parameters that name the profile itself;
// every other one is tracking or display state (igsh, utm_*, hl, s, t,
// fref, feature, lang) and is dropped (BE-215, saha testi B-17).
var socialQueryKeep = map[string][]string{
	"facebook": {"id"},        // profile.php?id=
	"youtube":  {"v", "list"}, // watch?v=, playlist?list=
}

// maxSocialRaw bounds a profile link as it stands on the page.
const maxSocialRaw = 300

// socialHost returns the network of a URL's host ("" another host).
func socialHost(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	for _, p := range []string{"www.", "mobile.", "m."} {
		host = strings.TrimPrefix(host, p)
	}
	return socialHosts[host]
}

// socialKey returns the network of a profile URL and the link cleaned for
// clubs.social_links: https, no port, no fragment, no tracking query, an
// Instagram account as https://www.instagram.com/<account>/. ok=false for
// another host, a login wall that names no account, a link that is not an
// account, or a malformed URL.
func socialKey(raw string) (key, link string, ok bool) {
	raw = strings.TrimSpace(raw)
	if len(raw) > maxSocialRaw {
		return "", "", false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return "", "", false
	}
	key = socialHost(u)
	switch {
	case key == "":
		return "", "", false
	case key == "instagram":
		account, found := instagramAccount(u)
		if !found {
			return "", "", false
		}
		return key, "https://www.instagram.com/" + account + "/", true
	case strings.Contains(strings.ToLower(u.Path), "login"):
		return "", "", false
	}
	q := url.Values{}
	for _, p := range socialQueryKeep[key] {
		if v := u.Query().Get(p); v != "" {
			q.Set(p, v)
		}
	}
	u.Scheme, u.Host, u.RawQuery, u.Fragment, u.RawFragment = "https", strings.ToLower(u.Hostname()), q.Encode(), "", ""
	u.ForceQuery = false
	return key, u.String(), true
}

// instagramAccountRe is an Instagram user name (letters, digits, '.', '_';
// at most 30).
var instagramAccountRe = regexp.MustCompile(`^[a-z0-9._]{1,30}$`)

// instagramPaths are the first path segments that are not an account.
var instagramPaths = []string{"accounts", "explore", "p", "reel", "reels", "stories", "tv", "direct", "about",
	"developer", "legal", "web", "challenge", "privacy", "session"}

// instagramAccount returns the account an Instagram link names: the first
// path segment (/<account>/, /<account>/profilecard/), or the account a
// login wall sends to (accounts/login/?next=/<account>/, saha testi B-17).
// Instagram user names are case-insensitive; the account is lower case.
func instagramAccount(u *url.URL) (string, bool) {
	seg := firstSegment(u.Path)
	if seg == "accounts" {
		next, err := url.Parse(u.Query().Get("next"))
		if err != nil || (next.Host != "" && socialHost(next) != "instagram") {
			return "", false
		}
		seg = firstSegment(next.Path)
	}
	seg = strings.ToLower(seg)
	if !instagramAccountRe.MatchString(seg) || slices.Contains(instagramPaths, seg) {
		return "", false
	}
	return seg, true
}

// firstSegment is the first non-empty segment of a URL path.
func firstSegment(p string) string {
	for s := range strings.SplitSeq(p, "/") {
		if s != "" {
			return s
		}
	}
	return ""
}

// isSocial reports whether a URL is on a social network or a link
// aggregator: such a "website" is a profile link (or a login wall), never
// a club's site or a source.
func isSocial(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && socialHost(u) != ""
}
