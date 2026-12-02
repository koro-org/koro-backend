package ingest

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"koro/internal/directory"
	"koro/internal/platform/textx"
)

// The club list adapters of the pilot universities (research §2). Each one
// is deterministic over the structure of one official page (the fixtures
// in testdata/ are trimmed copies of 2026-11-11): names, the university's
// own category label, the club's site, its group address and its profile
// links. Board members, advisors and contact persons on those pages are
// never read: the adapters select the name, category, link and e-mail
// elements only.

// clubParse runs one structural parser over the page.
func clubParse(p Page, read func(root *html.Node, base *url.URL) []ClubCandidate) (Parsed, error) {
	root, err := parseHTML(p.Body)
	if err != nil {
		return Parsed{}, fmt.Errorf("%w: %w", errParse, err)
	}
	clubs := read(root, pageURL(p))
	out := make([]ClubCandidate, 0, len(clubs))
	for _, c := range clubs {
		c.Name = strings.Join(strings.Fields(c.Name), " ")
		c.Name, c.Abbr = dropStatusAbbr(c.Name, c.Abbr)
		if len([]rune(c.Name)) < 2 {
			continue
		}
		if i := sameClubIndex(out, c); i >= 0 { // a club listed twice: keep what each copy adds
			out[i] = mergeClub(out[i], c)
			continue
		}
		out = append(out, c)
	}
	return Parsed{Clubs: out}, nil
}

// sameClubIndex returns the entry of out that is the same club as c, or
// -1 (B-11: one page spells a club two ways): the same name key
// (directory.ClubNameKey), the same abbreviation, or a key one or two
// typos away (similarClubKeys).
func sameClubIndex(out []ClubCandidate, c ClubCandidate) int {
	key, abbr := directory.ClubNameKey(c.Name), abbrKey(c.Abbr)
	for i, o := range out {
		ok := directory.ClubNameKey(o.Name)
		if ok == key || abbr != "" && abbr == abbrKey(o.Abbr) || similarClubKeys(ok, key) {
			return i
		}
	}
	return -1
}

// abbrKey folds an abbreviation for comparison ("" for none or one
// letter).
func abbrKey(abbr string) string {
	k := textx.Slug(abbr, 0)
	if len(k) < 2 {
		return ""
	}
	return k
}

// statusWords are what a list writes where an abbreviation goes but that
// is the club's status (B-13: Boğaziçi's "ADAY" is a candidate club).
var statusWords = map[string]bool{"aday": true, "candidate": true}

// dropStatusAbbr drops a status written as an abbreviation, apart or in
// parentheses at the end of the name ("Bilim Kulübü (ADAY)").
func dropStatusAbbr(name, abbr string) (string, string) {
	if statusWords[textx.Slug(abbr, 0)] {
		abbr = ""
	}
	if n, a := splitAbbr(name); a != "" && statusWords[textx.Slug(a, 0)] {
		name = n
	}
	return name, abbr
}

func mergeClub(a, b ClubCandidate) ClubCandidate {
	if a.Website == "" {
		a.Website = b.Website
	}
	if a.Email == "" {
		a.Email = b.Email
	}
	if a.SourceCategory == "" {
		a.SourceCategory = b.SourceCategory
	}
	if a.Abbr == "" {
		a.Abbr = b.Abbr
	}
	for k, v := range b.Social {
		if a.Social == nil {
			a.Social = map[string]string{}
		}
		if _, ok := a.Social[k]; !ok {
			a.Social[k] = v
		}
	}
	return a
}

// ytuClubList: yildiz.edu.tr/kampus/kampus-yasami/ogrenci-kulupleri —
// Bootstrap accordion items; the header button is "<Kategori> Kulüpleri —
// N Kulüp", the body an <ol> of names.
type ytuClubList struct{}

func (ytuClubList) Name() AdapterName { return AdapterClubListYTU }
func (ytuClubList) Kind() Kind        { return KindClubList }
func (ytuClubList) Accept() []string  { return acceptHTML }

var countSuffixRe = regexp.MustCompile(`\s*[—–-]\s*\d+\s*\p{L}*\s*$`)

func (ytuClubList) Parse(_ context.Context, _ Source, p Page) (Parsed, error) {
	return clubParse(p, func(root *html.Node, _ *url.URL) []ClubCandidate {
		var out []ClubCandidate
		for _, item := range findAll(root, byClass("accordion-item")) {
			cat := ""
			if b := findFirst(item, byClass("accordion-button")); b != nil {
				cat = countSuffixRe.ReplaceAllString(inlineText(b), "")
			}
			body := findFirst(item, byClass("accordion-body"))
			if body == nil {
				continue
			}
			for _, li := range findAll(body, byAtom(atom.Li)) {
				out = append(out, ClubCandidate{Name: inlineText(li), SourceCategory: cat})
			}
		}
		return out
	})
}

// bounClubList: kultursanat.bogazici.edu.tr/tr/pages/kulupler-ve-topluluklar —
// .club-card items: a.club-name (its href is the club's site when not "#"),
// .club-abbr, .club-email mailto. No category on the page.
type bounClubList struct{}

func (bounClubList) Name() AdapterName { return AdapterClubListBOUN }
func (bounClubList) Kind() Kind        { return KindClubList }
func (bounClubList) Accept() []string  { return acceptHTML }

func (bounClubList) Parse(_ context.Context, _ Source, p Page) (Parsed, error) {
	return clubParse(p, func(root *html.Node, base *url.URL) []ClubCandidate {
		var out []ClubCandidate
		for _, card := range findAll(root, byClass("club-card")) {
			a := findFirst(card, byClass("club-name"))
			if a == nil {
				continue
			}
			c := ClubCandidate{Name: titleCaseTR(inlineText(a))}
			if ab := findFirst(card, byClass("club-abbr")); ab != nil {
				c.Abbr = inlineText(ab)
			}
			c.Website, c.Social = siteOrSocial(base, attr(a, "href"), nil)
			if em := findFirst(card, byClass("club-email")); em != nil {
				c.Email = mailtoOf(em)
			}
			out = append(out, c)
		}
		return out
	})
}

// sabanciClubList: studentlife.sabanciuniv.edu/kulupler[?c=<id>] — Drupal
// view rows (.person-item: h5 > a name, .clubs-social > .clubs_<network> > a).
// The category is the exposed filter's option whose value is the page's
// "c" query parameter (one source per category); without it, none. The
// club detail pages (board members' names and e-mails) are not fetched.
type sabanciClubList struct{}

func (sabanciClubList) Name() AdapterName { return AdapterClubListSU }
func (sabanciClubList) Kind() Kind        { return KindClubList }
func (sabanciClubList) Accept() []string  { return acceptHTML }

func (sabanciClubList) Parse(_ context.Context, src Source, p Page) (Parsed, error) {
	cat := ""
	if u, err := url.Parse(src.URL); err == nil {
		cat = u.Query().Get("c")
	}
	return clubParse(p, func(root *html.Node, base *url.URL) []ClubCandidate {
		label := ""
		if sel := findFirst(root, func(n *html.Node) bool { return n.DataAtom == atom.Select && attr(n, "name") == "c" }); sel != nil && cat != "" {
			for _, o := range findAll(sel, byAtom(atom.Option)) {
				if attr(o, "value") == cat {
					label = inlineText(o)
				}
			}
		}
		var out []ClubCandidate
		for _, item := range findAll(root, byClass("person-item")) {
			h := findFirst(item, byAtom(atom.H5))
			if h == nil {
				continue
			}
			c := ClubCandidate{Name: inlineText(h), SourceCategory: label, Social: map[string]string{}}
			if soc := findFirst(item, byClass("clubs-social")); soc != nil {
				for _, a := range findAll(soc, byAtom(atom.A)) {
					if k, link, ok := socialKey(resolve(base, attr(a, "href"))); ok {
						c.Social[k] = link
					}
				}
			}
			out = append(out, c)
		}
		return out
	})
}

// metuClubList: kim.metu.edu.tr/tr/ogrenci-topluluklari — one flat run of
// paragraphs: an upper-case name ending in "TOPLULUĞU" (an index first,
// then each club with its aims, advisor, room and "Web Sayfası" link). The
// advisor line is never read; only the name and the web link are.
type metuClubList struct{}

func (metuClubList) Name() AdapterName { return AdapterClubListMETU }
func (metuClubList) Kind() Kind        { return KindClubList }
func (metuClubList) Accept() []string  { return acceptHTML }

func (metuClubList) Parse(_ context.Context, _ Source, p Page) (Parsed, error) {
	return clubParse(p, func(root *html.Node, base *url.URL) []ClubCandidate {
		var out []ClubCandidate
		cur := -1
		paras := findAll(mainNode(root), byAtom(atom.P))
		body := metuBodyNames(paras)
		for i, para := range paras {
			text := inlineText(para)
			if metuName(text) {
				cur = -1
				if !body[i] {
					continue // the index at the top spells names its own way (B-11)
				}
				name, abbr := splitAbbr(text)
				out = append(out, ClubCandidate{Name: titleCaseTR(name), Abbr: abbr})
				cur = len(out) - 1
				continue
			}
			if cur < 0 || !strings.HasPrefix(textx.LowerTR(text), "web sayfası") {
				continue
			}
			for _, a := range findAll(para, byAtom(atom.A)) {
				site, social := siteOrSocial(base, attr(a, "href"), out[cur].Social)
				if site != "" && out[cur].Website == "" {
					out[cur].Website = site
				}
				out[cur].Social = social
			}
		}
		return out
	})
}

// metuName reports whether a paragraph of the ODTÜ page is a club's name.
func metuName(text string) bool { return isUpperName(text) && strings.Contains(text, "TOPLULU") }

// metuBodyNames marks the name paragraphs of the page's body: a name
// followed by a paragraph that is not a name (its aims, advisor, room or
// web link). The index at the top is names in a row; when the page has no
// body entry at all, every name counts.
func metuBodyNames(paras []*html.Node) map[int]bool {
	names := map[int]bool{}
	for i, p := range paras {
		if metuName(inlineText(p)) {
			names[i] = true
		}
	}
	body := map[int]bool{}
	for i := range names {
		if i+1 < len(paras) && !names[i+1] && strings.TrimSpace(inlineText(paras[i+1])) != "" {
			body[i] = true
		}
	}
	if len(body) == 0 {
		return names
	}
	return body
}

// ituClubList: kulupler.itu.edu.tr answered 403 on 2026-11-11 (research §2):
// the page could not be seen, so the adapter is a generic reading of a
// club list (list items, headings and links whose text names a club). Its
// source starts disabled and the 403 shows in the run log.
type ituClubList struct{}

func (ituClubList) Name() AdapterName { return AdapterClubListITU }
func (ituClubList) Kind() Kind        { return KindClubList }
func (ituClubList) Accept() []string  { return acceptHTML }

var clubWordRe = regexp.MustCompile(`(?i)(kulüb[üu]|kulup|toplulu[ğg]u|club|society)\b`)

func (ituClubList) Parse(_ context.Context, _ Source, p Page) (Parsed, error) {
	return clubParse(p, func(root *html.Node, base *url.URL) []ClubCandidate {
		var out []ClubCandidate
		for _, n := range findAll(mainNode(root), func(n *html.Node) bool {
			return n.DataAtom == atom.Li || n.DataAtom == atom.H3 || n.DataAtom == atom.H4 || n.DataAtom == atom.H5
		}) {
			text := inlineText(n)
			if len([]rune(text)) > 120 || !clubWordRe.MatchString(text) {
				continue
			}
			c := ClubCandidate{Name: text}
			if isUpperName(text) {
				c.Name = titleCaseTR(text)
			}
			if a := findFirst(n, byAtom(atom.A)); a != nil {
				c.Website, c.Social = siteOrSocial(base, attr(a, "href"), nil)
			}
			out = append(out, c)
		}
		return out
	})
}

// siteOrSocial sorts a club link: a social profile goes to social (a copy
// of the map), another link on a social network is dropped, any other
// absolute http(s) URL is the club's site.
func siteOrSocial(base *url.URL, href string, social map[string]string) (string, map[string]string) {
	out := map[string]string{}
	for k, v := range social {
		out[k] = v
	}
	u := resolve(base, href)
	if u == "" {
		return "", out
	}
	if k, link, ok := socialKey(u); ok {
		out[k] = link
		return "", out
	}
	if isSocial(u) {
		return "", out // a login wall or a post: not an account, not a site either
	}
	if base != nil && strings.EqualFold(pageHost(u), base.Hostname()) {
		return "", out // a link back to the list's own site is not the club's
	}
	return u, out
}

func pageHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// mailtoOf returns the first mailto: address under n (lower case).
func mailtoOf(n *html.Node) string {
	for _, a := range findAll(n, byAtom(atom.A)) {
		if h := strings.TrimSpace(attr(a, "href")); strings.HasPrefix(strings.ToLower(h), "mailto:") {
			addr, _, _ := strings.Cut(h[len("mailto:"):], "?")
			return strings.ToLower(strings.TrimSpace(addr))
		}
	}
	return ""
}

// isUpperName reports whether s is written in capitals (letters only
// counted, at least three of them).
func isUpperName(s string) bool {
	letters := 0
	for _, r := range s {
		if unicode.IsLetter(r) {
			if unicode.IsLower(r) {
				return false
			}
			letters++
		}
	}
	return letters >= 3
}

var abbrRe = regexp.MustCompile(`\s*\(([^()]{1,30})\)\s*$`)

// splitAbbr splits "ÇAĞDAŞ DANS TOPLULUĞU (ÇDT)" into the name and "ÇDT".
func splitAbbr(s string) (string, string) {
	if m := abbrRe.FindStringSubmatchIndex(s); m != nil {
		return strings.TrimSpace(s[:m[0]]), s[m[2]:m[3]]
	}
	return s, ""
}

// keepUpper are the words a Turkish title case leaves in capitals.
var keepUpper = map[string]bool{"IEEE": true, "ACM": true, "AIESEC": true, "IAESTE": true, "TEDX": true, "AR-GE": true,
	"ODTÜ": true, "İTÜ": true, "YTÜ": true, "BÜ": true, "SU": true, "AEGEE": true, "ESN": true, "BEST": true, "UNICEF": true,
	"METU": true, "ITU": true, "YTU": true, "BOUN": true, "SIAM": true, "EESTEC": true, "IFMSA": true, "IAAS": true,
	"AIAA": true, "ASME": true, "MUN": true, "UNESCO": true, "NATO": true, "AI": true, "IT": true, "UAV": true}

// lowerWords are the conjunctions written in lower case.
var lowerWords = map[string]bool{"ve": true, "ile": true, "ya": true, "da": true, "de": true, "için": true,
	"and": true, "of": true, "the": true, "for": true}

// englishClubWords mark a name in English (with no Turkish letter, it is
// lowered the Latin way: "IEEE COMPUTER SOCIETY").
var englishClubWords = map[string]bool{"CLUB": true, "SOCIETY": true, "COMMUNITY": true, "CHAPTER": true, "TEAM": true,
	"STUDENT": true, "STUDENTS": true}

// titleCaseTR turns an upper-case name into title case with the Turkish
// rules ("BİLİM VE TEKNİK TOPLULUĞU" → "Bilim ve Teknik Topluluğu"). B-12:
// an acronym stays in capitals (a known one, or a word without a vowel:
// "LC", "ÇDT"), and a word written the Latin way is lowered the Latin way
// ("BLOCKCHAIN" → "Blockchain", not "Blockchaın"): a word with a sign
// Turkish words do not have, or every word of an English name without a
// Turkish letter.
func titleCaseTR(s string) string {
	if !isUpperName(s) {
		return s
	}
	words := strings.Fields(s)
	latinName := !strings.ContainsAny(s, "ÇĞİÖŞÜ") && slices.ContainsFunc(words, func(w string) bool {
		return latinWord(w) || englishClubWords[w]
	})
	for i, w := range words {
		if keepUpper[w] || strings.HasPrefix(w, "(") || strings.HasPrefix(w, "TEDX") || acronym(w) {
			continue
		}
		lw := textx.LowerTR(w)
		if latinName || latinWord(w) {
			lw = strings.ToLower(w)
		}
		if i > 0 && lowerWords[lw] {
			words[i] = lw
			continue
		}
		r := []rune(lw)
		first := textx.UpperTR(string(r[0]))
		if latinName || latinWord(w) {
			first = strings.ToUpper(string(r[0]))
		}
		words[i] = first + string(r[1:])
	}
	return strings.Join(words, " ")
}

// acronym reports whether an upper-case word is an abbreviation: two or
// more letters, none of them a vowel ("LC", "ÇDT", "BDT").
func acronym(w string) bool {
	letters := 0
	for _, r := range w {
		if !unicode.IsLetter(r) {
			continue
		}
		if strings.ContainsRune("AEIİOÖUÜ", r) {
			return false
		}
		letters++
	}
	return letters >= 2
}

// latinMarks are spellings a Turkish word does not have (letters, letter
// pairs, an I next to another vowel, endings): such a word in capitals is
// lowered the Latin way. Only a word with a dotless "I" differs.
var (
	latinMarks   = []string{"Q", "W", "X", "CK", "CH", "TH", "PH", "SH", "AI", "IA", "EI", "IE", "OI", "IO", "UI", "IU"}
	latinEndings = []string{"TION", "ING", "ICS", "ITY"}
)

// latinWord reports whether an upper-case word without a Turkish letter
// is spelled the Latin way.
func latinWord(w string) bool {
	if !strings.Contains(w, "I") || strings.ContainsAny(w, "ÇĞİÖŞÜ") {
		return false
	}
	for _, m := range latinMarks {
		if strings.Contains(w, m) {
			return true
		}
	}
	for _, e := range latinEndings {
		if strings.HasSuffix(w, e) {
			return true
		}
	}
	return false
}
