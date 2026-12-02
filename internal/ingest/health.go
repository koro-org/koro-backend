package ingest

import (
	"context"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
	"golang.org/x/net/publicsuffix"

	"koro/internal/platform/textx"
)

// Content health of a club's own site (BE-216, saha testi B-07). An official
// list names a club's site once; the domain may change hands later (a pilot
// club's old domain serves Thai football betting spam today) and the
// extractor would read the stranger's posts as the club's events, under the
// club's name (there, a sensitive one). So before a club source's page goes
// to the extractor it must still read as the club's:
//
//   - domain: the fetch did not end on another registrable domain (a
//     redirect away from the club's site);
//   - script: most of its letters are Latin (Turkish or English text);
//   - name: the page (its title and every part of its body, the header and
//     the footer included) names the club: its abbreviation as a word, or
//     at least half of the distinctive words of its name.
//
// A page that fails is not extracted and its source pauses
// (content_mismatch) until a platform admin looks at it. University pages
// (no club) are not checked: they are the university's own.

// siteCheck names the check a club site failed (logged, never shown).
type siteCheck string

// Checks.
const (
	checkDomain siteCheck = "domain"
	checkScript siteCheck = "script"
	checkName   siteCheck = "name"
)

// minLatinShare is the least share of Latin letters of a club page; below
// it the page is in another script. minScriptLetters: a page with fewer
// letters is too short to judge its script.
const (
	minLatinShare    = 0.5
	minScriptLetters = 40
)

// clubNameNoise are the name words that say nothing about which club it is
// (folded with textx.Slug).
var clubNameNoise = map[string]bool{
	"kulup": true, "kulubu": true, "kulupleri": true, "toplulugu": true, "topluluk": true, "topluluklari": true,
	"club": true, "clubs": true, "society": true, "community": true, "ogrenci": true, "student": true,
	"students": true, "ve": true, "and": true, "of": true, "the": true, "ile": true, "icin": true, "for": true,
}

// clubSiteMismatch checks a club source's page (health.go doc); "" when it
// reads as the club's or the source is not a club's. The club's current
// name (an admin may have renamed it) and the source's label are both
// accepted.
func (s *service) clubSiteMismatch(ctx context.Context, src Source, p Page, docs []Document) siteCheck {
	if src.ClubOrgID == nil {
		return ""
	}
	names := []string{src.Label}
	if o, err := s.d.Orgs.Get(ctx, *src.ClubOrgID); err == nil {
		names = append(names, o.Name)
	}
	return siteMismatch(src.Host, p, docs, names)
}

// siteMismatch runs the checks on a fetched page of host.
func siteMismatch(host string, p Page, docs []Document, names []string) siteCheck {
	if movedAway(host, p.URL) {
		return checkDomain
	}
	text := pageText(p, docs)
	if !latinScript(text) {
		return checkScript
	}
	if !namesClub(text, names) {
		return checkName
	}
	return ""
}

// movedAway reports whether finalURL is on another registrable domain than
// host (www.club.org → club.org is the same site; club.org → other.com is
// not).
func movedAway(host, finalURL string) bool {
	u, err := url.Parse(finalURL)
	if err != nil || u.Hostname() == "" {
		return false
	}
	to := strings.ToLower(u.Hostname())
	return to != host && siteOf(to) != siteOf(host)
}

// siteOf is a host's registrable domain (eTLD+1), the host itself when it
// has none.
func siteOf(host string) string {
	if d, err := publicsuffix.EffectiveTLDPlusOne(host); err == nil {
		return d
	}
	return host
}

// pageText is the text the checks read: for an HTML page its title, its
// site-name metadata and the text of the whole body (navigation, header and
// footer included: a club's name is often only there); for a feed or a
// JSON list the documents and the start of the body.
func pageText(p Page, docs []Document) string {
	var b strings.Builder
	if slices.Contains(acceptHTML, p.ContentType) {
		if root, err := parseHTML(p.Body); err == nil {
			if t := findFirst(root, byAtom(atom.Title)); t != nil {
				b.WriteString(inlineText(t) + "\n")
			}
			for _, m := range findAll(root, byAtom(atom.Meta)) {
				switch strings.ToLower(attr(m, "property") + attr(m, "name")) {
				case "og:site_name", "og:title", "application-name":
					b.WriteString(attr(m, "content") + "\n")
				}
			}
			if body := findFirst(root, byAtom(atom.Body)); body != nil {
				wordsOf(body, &b)
			}
			return b.String()
		}
	}
	for _, d := range docs {
		b.WriteString(d.Text + "\n")
	}
	// A feed names its club in its own header (an RSS channel's title, an
	// iCalendar's X-WR-CALNAME), not in its items (BE-217: a club page's
	// feed is the club's source).
	b.Write(p.Body[:min(len(p.Body), maxFeedHeadText)])
	return b.String()
}

// maxFeedHeadText bounds the raw feed text the checks read.
const maxFeedHeadText = 4096

// wordsOf writes every text node under n (scripts, styles and the other
// skipped elements left out), each followed by a space: unlike nodeText
// it never glues the text of two elements ("ADT" + "Söyleşi").
func wordsOf(n *html.Node, b *strings.Builder) {
	switch {
	case n.Type == html.TextNode:
		b.WriteString(n.Data)
		b.WriteByte(' ')
		return
	case n.Type == html.ElementNode && skipped[n.DataAtom]:
		return
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		wordsOf(c, b)
	}
}

// latinScript reports whether most letters of text are Latin (a short text
// is not judged).
func latinScript(text string) bool {
	share, letters := latinShare(text)
	return letters < minScriptLetters || share >= minLatinShare
}

// latinShare returns the share of the letters of text that are Latin and
// how many letters it has (share 1 without a letter).
func latinShare(text string) (float64, int) {
	latin, all := 0, 0
	for _, r := range text {
		if !unicode.IsLetter(r) {
			continue
		}
		all++
		if unicode.Is(unicode.Latin, r) {
			latin++
		}
	}
	if all == 0 {
		return 1, 0
	}
	return float64(latin) / float64(all), all
}

// namesClub reports whether text names one of the club's names: its
// abbreviation (written in parentheses: "(ADT)") as a word, or at least
// half of its distinctive words (a word of four letters or more may carry
// a Turkish suffix: "sinema" matches "sinemanın"). A name without any
// distinctive word cannot be checked and passes.
func namesClub(text string, names []string) bool {
	folded := "-" + textx.Slug(text, 0) + "-"
	checked := false
	for _, name := range names {
		abbrs, words := nameTokens(name)
		if len(abbrs)+len(words) == 0 {
			continue
		}
		checked = true
		for _, a := range abbrs {
			if strings.Contains(folded, "-"+a+"-") {
				return true
			}
		}
		found := 0
		for _, w := range words {
			if strings.Contains(folded, "-"+w+"-") || len(w) >= 4 && strings.Contains(folded, "-"+w) {
				found++
			}
		}
		if len(words) > 0 && 2*found >= len(words) {
			return true
		}
	}
	return !checked
}

// nameTokens folds a club name into its abbreviations (in parentheses, at
// least three letters) and its distinctive words (at least three letters,
// noise words left out).
func nameTokens(name string) (abbrs, words []string) {
	rest := name
	for {
		open, closing := strings.IndexByte(rest, '('), strings.IndexByte(rest, ')')
		if open < 0 || closing < open {
			break
		}
		if a := textx.Slug(rest[open+1:closing], 0); len(a) >= 3 && !strings.Contains(a, "-") {
			abbrs = append(abbrs, a)
		}
		rest = rest[:open] + " " + rest[closing+1:]
	}
	for _, w := range strings.Split(textx.Slug(rest, 0), "-") {
		if len(w) >= 3 && !clubNameNoise[w] && !slices.Contains(words, w) {
			words = append(words, w)
		}
	}
	return abbrs, words
}
