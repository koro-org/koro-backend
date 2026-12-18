package ingest

import (
	"fmt"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"koro/internal/platform/textx"
)

// The event detail page reader (BE-217, saha testi B-10): one event per
// page, its facts under labels ("Tarih:", "Saat:", "Yer:"; Boğaziçi
// takvim's "ETKİNLİK BAŞLANGIÇ TARİHİ", "ETKİNLİK NEREDE ?"), its title the
// page's <h1> (else its <title> before the site name). The date must carry
// its year; otherwise the page goes to the extractor. And the list page of
// YTÜ's etkinlik takvimi, whose items carry no year: it names its detail
// pages as one-off sources (as a sitemap does), each read by this reader.

// detailLabel is what a label introduces.
type detailLabel int

const (
	labelStart detailLabel = iota + 1
	labelEnd
	labelTime
	labelPlace
	labelType
)

// detailLabels are the labels by their folded form (textx.Slug).
var detailLabels = map[string]detailLabel{
	"tarih": labelStart, "etkinlik-tarihi": labelStart, "baslangic-tarihi": labelStart,
	"etkinlik-baslangic-tarihi": labelStart, "date": labelStart, "start-date": labelStart,
	"bitis-tarihi": labelEnd, "etkinlik-bitis-tarihi": labelEnd, "end-date": labelEnd,
	"saat": labelTime, "etkinlik-saati": labelTime, "time": labelTime,
	"yer": labelPlace, "etkinlik-yeri": labelPlace, "etkinlik-nerede": labelPlace, "mekan": labelPlace,
	"konum": labelPlace, "venue": labelPlace, "location": labelPlace,
	"etkinlik-turu": labelType, "kategori": labelType, "category": labelType,
}

// labelOf returns the label a line is ("Tarih:", "ETKİNLİK NEREDE ?") and
// the value written after it on the same line.
func labelOf(line string) (detailLabel, string, bool) {
	if l, ok := detailLabels[textx.Slug(line, 0)]; ok && len([]rune(line)) <= 40 {
		return l, "", true
	}
	head, value, found := strings.Cut(line, ":")
	if !found {
		return 0, "", false
	}
	l, ok := detailLabels[textx.Slug(head, 0)]
	return l, strings.TrimSpace(value), ok && len([]rune(head)) <= 40
}

// detailEvents reads an event detail page: one event, or nothing.
func detailEvents(p Page, root *html.Node) Parsed {
	lines := strings.Split(nodeText(mainNode(root), false), "\n")
	values := map[detailLabel]string{}
	var fields [][2]string
	starts := 0
	for i, line := range lines {
		l, v, ok := labelOf(line)
		if ok && l == labelStart {
			starts++
		}
		if !ok || values[l] != "" {
			continue
		}
		label := strings.TrimSpace(strings.TrimRight(line, " :?"))
		if v == "" && i+1 < len(lines) {
			if _, _, next := labelOf(lines[i+1]); !next {
				v = lines[i+1]
			}
		} else if v != "" {
			label, _, _ = strings.Cut(line, ":")
		}
		if v = strings.TrimSpace(v); v != "" {
			values[l] = v
			fields = append(fields, [2]string{strings.TrimSpace(label), v})
		}
	}
	// One date label and another fact (a time, a place, an end): a list
	// of many events, or a news page's lone "Tarih:", is not a detail page.
	if starts != 1 || (values[labelTime] == "" && values[labelPlace] == "" && values[labelEnd] == "") {
		return Parsed{}
	}
	start, end, rest, ok := trDateRange(values[labelStart])
	if !ok {
		return Parsed{}
	}
	title := pageTitle(root)
	if title == "" {
		return Parsed{}
	}
	e := structuredEvent{Title: title, Start: start, Location: values[labelPlace],
		Fields: append([][2]string{{"Başlık", title}}, fields...)}
	if end != start {
		e.End = end
	}
	times := values[labelTime]
	if times == "" {
		times = rest // "2 Aralık 2026 19:30"
	}
	withClocks(&e, end, times)
	if s, _, restEnd, ok := trDateRange(values[labelEnd]); ok {
		e.End = s
		if h, m, ok := clockTime(restEnd); ok {
			e.End.Clock = fmt.Sprintf("%02d:%02d", h, m)
		}
	}
	e.Category = eventCategory(values[labelType], title)
	set := newEventSet(p)
	set.add(e)
	return set.parsed()
}

// pageTitle is the page's only <h1>, else its <title> cut before the site
// name ("22. İLTEK Günleri | Yıldız Teknik Üniversitesi").
func pageTitle(root *html.Node) string {
	if hs := findAll(root, byAtom(atom.H1)); len(hs) == 1 {
		if t := tidyTitle(inlineText(hs[0])); t != "" {
			return t
		}
	}
	if n := findFirst(root, byAtom(atom.Title)); n != nil {
		t := inlineText(n)
		for _, sep := range []string{" | ", " - ", " – ", " — "} {
			t, _, _ = strings.Cut(t, sep)
		}
		return tidyTitle(t)
	}
	return ""
}

// ytuListLinks reads YTÜ's etkinlik takvimi list (an item: div.event, its
// date without a year): its detail pages on the page's host, as one-off
// sources read by detailEvents.
func ytuListLinks(p Page, root *html.Node) Parsed {
	base := pageURL(p)
	var out Parsed
	seen := map[string]bool{}
	for _, ev := range findAll(root, byClass("event")) {
		for _, a := range findAll(ev, byAtom(atom.A)) {
			u := sameHostURL(base, attr(a, "href"))
			if u == "" || seen[u] || !strings.Contains(u, "/ytu-etkinlik-takvimi/") || len(out.Links) >= maxLinks {
				continue
			}
			seen[u] = true
			out.Links = append(out.Links, Link{URL: u})
		}
	}
	return out
}
