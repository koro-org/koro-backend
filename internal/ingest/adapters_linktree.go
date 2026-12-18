package ingest

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// linktreeAdapter reads a club's Linktree page once (BE-223, R-006 §4.4
// discovery path 3): the social accounts it links, never an event. The page
// is server-rendered; its links are both <a href> and the page data
// (__NEXT_DATA__'s "url" values: a link drawn by script). Linktree's
// robots.txt refuses every robot, so no page is read unless that is turned on
// (Config.LinktreeEnabled, off by default: Q-122, BE-273). Turned on, the page is
// read anyway (R-006 §8 K-8), once, for discovery only (RunDue), and the guard
// admits it for this adapter only (checkURL, checkSource).
type linktreeAdapter struct{}

func (linktreeAdapter) Name() AdapterName { return AdapterLinktree }
func (linktreeAdapter) Kind() Kind        { return KindEvents }
func (linktreeAdapter) Accept() []string  { return acceptHTML }

func (linktreeAdapter) Parse(_ context.Context, _ Source, p Page) (Parsed, error) {
	root, err := parseHTML(p.Body)
	if err != nil {
		return Parsed{}, fmt.Errorf("%w: %w", errParse, err)
	}
	links := profileLinks(root, p, false)
	for _, n := range findAll(root, byAtom(atom.Script)) {
		if attr(n, "id") != "__NEXT_DATA__" || n.FirstChild == nil {
			continue
		}
		var v any
		if json.Unmarshal([]byte(n.FirstChild.Data), &v) != nil {
			continue
		}
		walkURLs(v, func(u string) {
			if len(links) < maxDiscoveredLinks && profileLink(u, false) && !slices.Contains(links, u) {
				links = append(links, u)
			}
		})
	}
	return Parsed{Profiles: links, Quiet: true}, nil
}

// walkURLs calls fn with every string value under a "url" key of a JSON
// value (depth-first, bounded by the value itself).
func walkURLs(v any, fn func(string)) {
	switch x := v.(type) {
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(x)) {
			e := x[k]
			if s, ok := e.(string); ok && strings.EqualFold(k, "url") {
				fn(strings.TrimSpace(s))
				continue
			}
			walkURLs(e, fn)
		}
	case []any:
		for _, e := range x {
			walkURLs(e, fn)
		}
	}
}

// profileLinks returns the social profile links of a page (<a href> and
// <link rel=me>), in page order, each once, at most maxDiscoveredLinks;
// withLinktree keeps the Linktree pages too.
func profileLinks(root *html.Node, p Page, withLinktree bool) []string {
	base := pageURL(p)
	var out []string
	for _, n := range findAll(root, func(n *html.Node) bool {
		return n.DataAtom == atom.A || (n.DataAtom == atom.Link && containsWord(strings.ToLower(attr(n, "rel")), "me"))
	}) {
		if len(out) >= maxDiscoveredLinks {
			break
		}
		u := resolve(base, attr(n, "href"))
		if u != "" && profileLink(u, withLinktree) && !slices.Contains(out, u) {
			out = append(out, u)
		}
	}
	return out
}

// profileLink reports whether a URL is on a platform discovery reads: a
// social network a feed reads, or (withLinktree) a Linktree page.
func profileLink(raw string, withLinktree bool) bool {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > maxSocialRaw {
		return false
	}
	key := socialHost(u)
	_, social := hostPlatform[key]
	return social || (withLinktree && key == "linktree")
}
