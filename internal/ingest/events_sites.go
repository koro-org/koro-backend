package ingest

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"golang.org/x/net/html"
)

// The structured readers of the JSON lists and of fixed page layouts
// (events_structured.go). Each recognises its source by its shape, not by
// its host: a list or a page of the same shape elsewhere is read the same
// way.

// jsonShape names the fields of one kind of JSON event list.
type jsonShape struct {
	name                                       string
	id                                         string // the item's own identifier
	title, start, end, category, location, url string
	endExclusive                               bool // an all-day end is the day after (FullCalendar)
}

// jsonShapes are the JSON event lists read without the extractor, the
// first whose title and start fields an item has wins.
var jsonShapes = []jsonShape{
	// İTÜ's etkinlik embed (saha testi B-04): EtkinlikList1 (recent) and
	// EtkinlikList2 (upcoming) share items; the date window drops the past.
	{name: "itu", id: "EtkinlikId", title: "EtkinlikAdı", start: "EtkinlikBaslangicTarihi", end: "EtkinlikBitisTarihi",
		category: "EtkinlikKategoriAdi"},
	// FullCalendar's event source format (many university calendars).
	{name: "fullcalendar", id: "id", title: "title", start: "start", end: "end", location: "location", url: "url", endExclusive: true},
	// schema.org-shaped JSON.
	{name: "schema", title: "name", start: "startDate", end: "endDate", location: "location", url: "url"},
}

// jsonStructuredEvents reads the items of a JSON list that match a known
// shape; nil when none does (the items go to the extractor).
func jsonStructuredEvents(p Page, items []map[string]any) Parsed {
	set := newEventSet(p)
	base := pageURL(p)
	for _, m := range items {
		for _, sh := range jsonShapes {
			title, ok1 := m[sh.title].(string)
			start, ok2 := m[sh.start].(string)
			if !ok1 || !ok2 {
				continue
			}
			st, ok := parseISOTime(start)
			if !ok {
				break
			}
			e := structuredEvent{Title: title, Start: st, Fields: [][2]string{{sh.title, title}, {sh.start, start}}}
			if raw, ok := m[sh.end].(string); ok && sh.end != "" {
				if end, ok := parseISOTime(raw); ok {
					if sh.endExclusive && end.Clock == "" && end.Date > st.Date {
						end.Date = dayBefore(end.Date)
					}
					e.End = end
					e.Fields = append(e.Fields, [2]string{sh.end, raw})
				}
			}
			if v, ok := m[sh.location].(string); ok && sh.location != "" {
				e.Location = stripTags(v)
				e.Fields = append(e.Fields, [2]string{sh.location, e.Location})
			}
			label := ""
			if v, ok := m[sh.category].(string); ok && sh.category != "" {
				label = v
				e.Fields = append(e.Fields, [2]string{sh.category, v})
			}
			e.Category = eventCategory(label, title)
			if v, ok := m[sh.url].(string); ok && sh.url != "" {
				e.URL = sameHostURL(base, v)
			}
			e.Record = cmp.Or(recordID(recordItem, jsonID(m[sh.id])), ownRecord(p, e.URL))
			if status, _ := m["eventStatus"].(string); offStatus(status) {
				set.withdraw(cmp.Or(e.Record, recordOfDay(st.Date, tidyTitle(title))), time.Time{})
				break
			}
			set.add(e)
			break
		}
	}
	return set.parsed()
}

// jsonID is a JSON identifier: a string or a number.
func jsonID(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	}
	return ""
}

// ownRecord is the record ID of an event by its own page u; "" when it names
// none but the page it is listed on.
func ownRecord(p Page, u string) string {
	if u == p.URL {
		return ""
	}
	return recordID(recordURL, u)
}

// sameHostURL resolves href against the page and keeps it only on the
// page's host (an event's own page; a link elsewhere is never a
// source_url).
func sameHostURL(base *url.URL, href string) string {
	u := resolve(base, href)
	if u == "" || base == nil {
		return ""
	}
	_, host, err := ParseSourceURL(u)
	if err != nil || !strings.EqualFold(host, base.Hostname()) {
		return ""
	}
	return u
}

// kimLineRe is one event line of ODTÜ KİM's events page (saha testi
// B-05): `7 - 11 ARALIK 2026 10:00-22:30 / ETKİNLİK: "KİTAP FUARI" / YER:
// FİZİK FUAYE ALANI`, the club's name on the line before.
var kimLineRe = regexp.MustCompile(`(?i)^(` + trDateRangePattern + `)\s*(.*?)\s*/\s*` +
	`ETK[İI]NL[İI]K\s*:\s*(.+?)(?:\s*/\s*YER\s*:\s*(.+?))?\s*$`)

// trDateRangePattern is a Turkish date or day range with its year: "11
// KASIM 2026", "7 - 11 ARALIK 2026", "28 Kasım - 2 Aralık 2026", "1–2
// Aralık 2026".
const trDateRangePattern = `\d{1,2}(?:\s+\p{L}+)?(?:\s*[-–]\s*\d{1,2})?\s+\p{L}+\s+\d{4}`

var trDateRangeRe = regexp.MustCompile(`(?i)^(\d{1,2})(?:\s+(\p{L}+))?(?:\s*[-–]\s*(\d{1,2}))?\s+(\p{L}+)\s+(\d{4})`)

// clockRangeRe is a time or a time range ("18:00-21:30", "10.00").
var clockRangeRe = regexp.MustCompile(`^(\d{1,2}[:.]\d{2})(?:\s*[-–]\s*(\d{1,2}[:.]\d{2}))?$`)

// trDateRange reads a Turkish date range with its year at the start of s
// and returns the start and end days (equal for one day) and the rest of
// s; ok=false when s does not start with one. A range that crosses the
// year takes the start from the year before ("28 Aralık - 2 Ocak 2027").
func trDateRange(s string) (start, end eventTime, rest string, ok bool) {
	m := trDateRangeRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return eventTime{}, eventTime{}, "", false
	}
	endMonth, ok := trMonth(m[4])
	if !ok {
		return eventTime{}, eventTime{}, "", false
	}
	startMonth := endMonth
	if m[2] != "" {
		if startMonth, ok = trMonth(m[2]); !ok {
			return eventTime{}, eventTime{}, "", false
		}
	}
	year := atoi(m[5])
	startYear := year
	if startMonth > endMonth {
		startYear--
	}
	endDay := atoi(m[1])
	if m[3] != "" {
		endDay = atoi(m[3])
	}
	sd, okS := civilDate(startYear, startMonth, atoi(m[1]))
	ed, okE := civilDate(year, endMonth, endDay)
	if !okS || !okE || ed < sd {
		return eventTime{}, eventTime{}, "", false
	}
	return eventTime{Date: sd}, eventTime{Date: ed}, strings.TrimSpace(strings.TrimSpace(s)[len(m[0]):]), true
}

// withClocks sets the start and end times of an event from a time or a
// time range; anything else leaves the event all-day (a time the page
// mistypes, KİM's "08300-22:30", is not guessed).
func withClocks(e *structuredEvent, end eventTime, times string) {
	t := clockRangeRe.FindStringSubmatch(strings.TrimSpace(times))
	if t == nil {
		return
	}
	if h, mi, ok := clockTime(t[1]); ok {
		e.Start.Clock = fmt.Sprintf("%02d:%02d", h, mi)
	}
	if h, mi, ok := clockTime(t[2]); ok {
		e.End = eventTime{Date: end.Date, Clock: fmt.Sprintf("%02d:%02d", h, mi)}
	}
}

// kimEvents reads the "date / ETKİNLİK: … / YER: …" lines of a page.
func kimEvents(p Page, root *html.Node) Parsed {
	set := newEventSet(p)
	lines := strings.Split(nodeText(mainNode(root), false), "\n")
	for i, line := range lines {
		m := kimLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		start, end, _, ok := trDateRange(m[1])
		if !ok {
			continue
		}
		e := structuredEvent{Title: m[3], Start: start, Location: m[4]}
		if end != start {
			e.End = end
		}
		withClocks(&e, end, m[2])
		if i > 0 && !kimLineRe.MatchString(lines[i-1]) && len([]rune(lines[i-1])) <= 120 {
			e.Organizer = lines[i-1]
			e.Fields = append(e.Fields, [2]string{"", lines[i-1]})
		}
		e.Fields = append(e.Fields, [2]string{"", line})
		e.Category = eventCategory(m[3])
		set.add(e)
	}
	return set.parsed()
}

// civilDate returns y-m-d as an ISO date when it is a real day.
func civilDate(y int, m time.Month, d int) (string, bool) {
	t := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	if t.Year() != y || t.Month() != m || t.Day() != d {
		return "", false
	}
	return t.Format(time.DateOnly), true
}

// atoi reads the digits of s (the regexps guarantee them).
func atoi(s string) int {
	n := 0
	for _, r := range s {
		if r >= '0' && r <= '9' {
			n = n*10 + int(r-'0')
		}
	}
	return n
}
