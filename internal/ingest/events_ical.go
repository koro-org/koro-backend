package ingest

import (
	"bytes"
	"iter"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"koro/internal/platform/clock"
)

// The iCalendar reader (RFC 5545; BE-217, BE-225): a calendar export (.ics)
// of a university, a club, a Luma calendar or a Meetup group is read by the
// rss adapter (a feed of events) in code: SUMMARY, DTSTART, DTEND or
// DURATION, LOCATION, URL and CATEGORIES of each VEVENT; never ORGANIZER or
// ATTENDEE (people), and of DESCRIPTION only the event's own link on the
// calendar's platform (icalLink). A cancelled or private event is noted as
// gone (BE-250: one Koro lists already leaves), a
// tentative one or one in a time zone nobody knows waits for review. A
// recurring one gives its next occurrences (events_rrule.go) when the time
// of the fetch is known (Page.At), else its first only.

// isICal reports whether a body is an iCalendar stream.
func isICal(body []byte) bool {
	b := bytes.TrimSpace(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")))
	return len(b) >= 15 && strings.EqualFold(string(b[:15]), "BEGIN:VCALENDAR")
}

// icalLine is one unfolded content line: name, parameters, value.
type icalLine struct {
	name   string
	params map[string]string
	value  string
}

// icalUnfold joins the folded content lines (a line starting with a space or
// a tab continues the previous one) in one pass: a body of nothing but
// folds costs no more than another.
var icalUnfold = strings.NewReplacer("\r\n ", "", "\r\n\t", "", "\n ", "", "\n\t", "")

// icalLines yields the unfolded content lines, one at a time: what the
// reader does not keep takes no memory.
func icalLines(body []byte) iter.Seq[icalLine] {
	return func(yield func(icalLine) bool) {
		for l := range strings.SplitSeq(icalUnfold.Replace(string(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")))), "\n") {
			parts, value, ok := splitICalLine(strings.TrimRight(l, "\r"))
			if !ok {
				continue
			}
			il := icalLine{name: strings.ToUpper(strings.TrimSpace(parts[0])), value: value}
			for _, p := range parts[1:] {
				if k, v, ok := strings.Cut(p, "="); ok {
					if il.params == nil {
						il.params = map[string]string{}
					}
					il.params[strings.ToUpper(k)] = strings.Trim(v, `"`)
				}
			}
			if !yield(il) {
				return
			}
		}
	}
}

// splitICalLine splits a content line into its name and parameters and its
// value; a ':' or a ';' inside a quoted parameter (ALTREP="https://…")
// separates nothing.
func splitICalLine(l string) (parts []string, value string, ok bool) {
	quoted, from := false, 0
	for i := range len(l) {
		switch {
		case l[i] == '"':
			quoted = !quoted
		case quoted:
		case l[i] == ';':
			parts, from = append(parts, l[from:i]), i+1
		case l[i] == ':':
			return append(parts, l[from:i]), l[i+1:], true
		}
	}
	return nil, "", false
}

// icalText unescapes a TEXT value (\n, \, \; \\).
var icalText = strings.NewReplacer(`\n`, " ", `\N`, " ", `\,`, ",", `\;`, ";", `\\`, `\`)

// vevent is one VEVENT: its content lines by name, of the properties read
// (icalProps).
type vevent map[string][]icalLine

// icalProps are the properties read; true: every line of it counts, else the
// first.
var icalProps = map[string]bool{"UID": false, "SUMMARY": false, "DTSTART": false, "DTEND": false, "DURATION": false,
	"LOCATION": false, "URL": false, "CATEGORIES": false, "DESCRIPTION": false, "STATUS": false, "CLASS": false,
	"RECURRENCE-ID": false, "RRULE": false, "RDATE": true, "EXDATE": true}

// maxICalText bounds a TEXT value as read (runes): an event shows far less.
const maxICalText = 4000

// line is the first line of a property (zero without one).
func (v vevent) line(name string) icalLine {
	if ls := v[name]; len(ls) > 0 {
		return ls[0]
	}
	return icalLine{}
}

// text is a property's TEXT value.
func (v vevent) text(name string) string {
	return strings.TrimSpace(clip(icalText.Replace(v.line(name).value), maxICalText))
}

// uid names the event a VEVENT is (a part of).
func (v vevent) uid() string { return strings.TrimSpace(v.line("UID").value) }

// vevents returns the VEVENTs of a calendar (the lines of a component inside
// one, a VALARM's, left out) and whether the calendar is a cancellation of
// them (METHOD:CANCEL).
func vevents(body []byte) (out []vevent, cancelled bool) {
	var cur vevent
	nested := 0
	for l := range icalLines(body) {
		comp := strings.ToUpper(strings.TrimSpace(l.value))
		switch {
		case cur == nil && l.name == "METHOD" && comp == "CANCEL":
			cancelled = true
		case cur == nil && l.name == "BEGIN" && comp == "VEVENT":
			cur, nested = vevent{}, 0
		case cur == nil:
		case l.name == "BEGIN":
			nested++
		case l.name == "END" && nested > 0:
			nested--
		case l.name == "END":
			out, cur = append(out, cur), nil
		case nested == 0:
			if all, read := icalProps[l.name]; read && (all || len(cur[l.name]) == 0) {
				cur[l.name] = append(cur[l.name], l)
			}
		}
	}
	return out, cancelled
}

// icalMoment is a DATE or DATE-TIME value.
type icalMoment struct {
	t      time.Time // in its own zone; a date: its midnight in Europe/Istanbul
	allDay bool
	// unsure: the value names a time zone nobody knows; it was read as
	// Istanbul's wall clock.
	unsure bool
}

// local is the moment in Europe/Istanbul.
func (m icalMoment) local() eventTime {
	t := m.t.In(clock.Istanbul())
	if m.allDay {
		return eventTime{Date: t.Format(time.DateOnly)}
	}
	return eventTime{Date: t.Format(time.DateOnly), Clock: t.Format("15:04")}
}

// minute is the moment as an event stores it.
func (m icalMoment) minute() time.Time { return m.t.Truncate(time.Minute) }

// icalZones are the time zones of one calendar by TZID (nil: not known): a
// zone is looked up once, however many values name it.
type icalZones map[string]*time.Location

// Bounds of the zones of one calendar (untrusted input: each name is looked
// up part by part). What is over them is a zone nobody knows.
const (
	maxICalZones = 64
	maxTZID      = 100
)

// time reads a DATE or DATE-TIME value: UTC ("Z"), a TZID's wall clock, or a
// floating time, which is Istanbul's wall clock.
func (z icalZones) time(l icalLine) (icalMoment, bool) {
	v := strings.TrimSpace(l.value)
	if l.params["VALUE"] == "DATE" || len(v) == 8 {
		t, err := time.ParseInLocation("20060102", v, clock.Istanbul())
		return icalMoment{t: t, allDay: true}, err == nil
	}
	loc, known := z.zone(l.params["TZID"])
	if strings.HasSuffix(v, "Z") {
		v, loc, known = strings.TrimSuffix(v, "Z"), time.UTC, true
	}
	t, err := time.ParseInLocation("20060102T150405", v, loc)
	return icalMoment{t: t, unsure: !known}, err == nil
}

// zone returns the zone a TZID names (icalZone), Istanbul's for one nobody
// knows.
func (z icalZones) zone(tzid string) (loc *time.Location, known bool) {
	loc, seen := z[tzid]
	if !seen && len(z) < maxICalZones && len(tzid) <= maxTZID {
		loc = icalZone(tzid)
		z[tzid] = loc
	}
	if loc == nil {
		return clock.Istanbul(), false
	}
	return loc, true
}

// icalZone returns the zone a TZID names: an IANA name, also after a
// vendor's prefix ("/example.org/Europe/Istanbul"), or Outlook's name of
// Turkey's; nil for another name: its offset would be a guess.
func icalZone(tzid string) *time.Location {
	if tzid == "" || strings.EqualFold(tzid, "Turkey Standard Time") {
		return clock.Istanbul()
	}
	for name := tzid; name != ""; {
		if name != "Local" { // LoadLocation's name of the server's own zone
			if z, err := time.LoadLocation(name); err == nil {
				return z
			}
		}
		_, name, _ = strings.Cut(name, "/")
	}
	return nil
}

// durationRe is a DURATION value ("PT1H30M", "P1D", "P2W"; never negative).
var durationRe = regexp.MustCompile(`^\+?P(?:(\d{1,3})W)?(?:(\d{1,3})D)?(?:T(?:(\d{1,3})H)?(?:(\d{1,4})M)?(?:\d{1,5}S)?)?$`)

// icalDuration reads a DURATION value (its seconds dropped).
func icalDuration(v string) (time.Duration, bool) {
	m := durationRe.FindStringSubmatch(strings.ToUpper(strings.TrimSpace(v)))
	if m == nil {
		return 0, false
	}
	var d time.Duration
	for i, unit := range []time.Duration{7 * 24 * time.Hour, 24 * time.Hour, time.Hour, time.Minute} {
		d += time.Duration(atoi(m[i+1])) * unit
	}
	return d, d > 0
}

// icalEvents reads the VEVENTs of a calendar, by start. With Page.At known,
// what started before yesterday is left out (a calendar keeps its whole
// history, and the page's maxItems must not go to it) and Parsed.Rolling
// says that the calendar holds later events than the pipeline takes now.
//
// The calendar is untrusted: the work grows with its size, never with its
// square (TestFeeds_HostileInput), and every list is bounded.
func icalEvents(p Page) Parsed {
	base := pageURL(p)
	evs, cancelled := vevents(p.Body)
	span := newSeriesSpan(p.At)
	replaced := map[string]map[int64]bool{} // UID → the occurrences that have a VEVENT of their own
	ids := newICalIDs(evs)
	for _, v := range evs {
		if m, ok := span.zones.time(v.line("RECURRENCE-ID")); ok {
			uid := v.uid()
			if replaced[uid] == nil {
				replaced[uid] = map[int64]bool{}
			}
			replaced[uid][m.t.Unix()] = true
		}
	}
	set := newEventSet(p)
	whole := map[string]time.Time{} // series → until when its occurrences are read whole
	var found []structuredEvent
	for _, v := range evs {
		series, record := ids.of(v, span.zones)
		single := len(v["RECURRENCE-ID"]) > 0
		private := v.private()
		if private || cancelled || strings.EqualFold(v.text("STATUS"), "CANCELLED") {
			var w withdrawal
			if !private {
				start, ok := span.zones.time(v.line("DTSTART"))
				switch {
				case v.line("DTSTART").value == "":
					w = cancellation(v.text("SUMMARY"), "")
				case ok && !start.unsure:
					w = cancellation(v.text("SUMMARY"), start.local().Date)
				}
			}
			set.withdraw(record, w)
			if !single && series != "" {
				whole[series] = span.to
			}
			continue
		}
		e, ok := readVEvent(v, span.zones)
		if !ok {
			ids.unread(series)
			continue
		}
		e.facts.URL, e.facts.Series, e.facts.Record = icalLink(v, base), series, record
		oc := span.occurrences(v, e.start, replaced[v.uid()])
		if !single && series != "" && !oc.until.IsZero() {
			whole[series] = oc.until
		}
		if len(oc.at) == 0 && !oc.repeats && !oc.refused {
			set.withdraw(record, withdrawal{start: e.start.minute()}) // outside the span: moved there, or the calendar's history
		}
		for _, m := range oc.at {
			found = append(found, e.at(m, oc.repeats))
		}
	}
	slices.SortStableFunc(found, func(a, b structuredEvent) int {
		return strings.Compare(a.Start.String(), b.Start.String())
	})
	for _, e := range found {
		set.add(e)
	}
	set.out.Series = ids.spans(whole, span.from, set.cut)
	set.out.Quiet, set.out.Refused = true, span.refused
	set.out.Rolling = span.more || len(found) > maxItems
	return set.parsed()
}

// icalIDs names the events of one calendar (identity.go): the UID, which a
// series shares among its occurrences, each named by its own day too. A UID
// that two events of the calendar claim names neither.
type icalIDs struct {
	masters map[string]int
	holes   map[string]bool // the series with a VEVENT nobody could read
}

func newICalIDs(evs []vevent) icalIDs {
	ids := icalIDs{masters: map[string]int{}, holes: map[string]bool{}}
	for _, v := range evs {
		if len(v["RECURRENCE-ID"]) == 0 {
			ids.masters[v.uid()]++
		}
	}
	return ids
}

// of returns the series and the record ID of a VEVENT, "" for none. The
// occurrences of a series get their own by their day (icalItem.at).
func (ids icalIDs) of(v vevent, zones icalZones) (series, record string) {
	uid := v.uid()
	series = recordID(recordUID, uid)
	if series == "" || ids.masters[uid] > 1 {
		return "", ""
	}
	if len(v["RECURRENCE-ID"]) == 0 {
		return series, series
	}
	m, ok := zones.time(v.line("RECURRENCE-ID"))
	if !ok || m.unsure {
		ids.unread(series)
		return series, ""
	}
	return series, series + "|" + m.local().Date
}

func (ids icalIDs) unread(series string) { ids.holes[series] = true }

// spans are the spans of the series read whole: from the window's start until
// the time of each, or until the day the list was cut on.
func (ids icalIDs) spans(whole map[string]time.Time, from time.Time, cut string) map[string]dateSpan {
	if from.IsZero() {
		return nil
	}
	var last time.Time
	if cut != "" {
		if day, err := time.ParseInLocation(time.DateOnly, cut, clock.Istanbul()); err == nil {
			last = day.Add(-time.Second)
		}
	}
	out := map[string]dateSpan{}
	for series, until := range whole {
		if ids.holes[series] {
			continue
		}
		if !last.IsZero() && until.After(last) {
			until = last
		}
		out[series] = dateSpan{from: from, to: until}
	}
	return out
}

// private takes precedence even if the same VEVENT also says CANCELLED.
func (v vevent) private() bool {
	class := strings.ToUpper(v.text("CLASS"))
	return class == "PRIVATE" || class == "CONFIDENTIAL"
}

// icalItem is a VEVENT as read: its facts and its own start and length.
type icalItem struct {
	facts  structuredEvent // Title, URL, Location, Category, Confidence
	start  icalMoment
	length time.Duration // 0: no end stated
	freq   string        // the RRULE's FREQ or ""
	// place and cats are the LOCATION and the CATEGORIES as the evidence
	// shows them.
	place, cats string
}

// doubtfulConfidence is the confidence of an event a structured source
// states with a doubt (a tentative event, a time zone nobody knows, a video's
// announcement): under the publish threshold (Q-82, 0.75), so it waits in the
// review queue.
const doubtfulConfidence = 0.7

// readVEvent reads one VEVENT that is not off: ok=false without a title or a
// start.
func readVEvent(v vevent, zones icalZones) (icalItem, bool) {
	title := v.text("SUMMARY")
	start, ok := zones.time(v.line("DTSTART"))
	if !ok || title == "" {
		return icalItem{}, false
	}
	it := icalItem{start: start, cats: v.text("CATEGORIES")}
	end, hasEnd := zones.time(v.line("DTEND"))
	if d, ok := icalDuration(v.line("DURATION").value); ok {
		it.length = d
	} else if hasEnd && end.allDay == start.allDay && end.t.After(start.t) {
		it.length = end.t.Sub(start.t)
	}
	if r := v.line("RRULE").value; r != "" {
		it.freq = rruleParts(r)["FREQ"]
	}
	it.facts = structuredEvent{Title: title, Category: eventCategory(it.cats, title)}
	it.facts.Location, it.place = icalPlace(v.text("LOCATION"))
	if strings.EqualFold(v.text("STATUS"), "TENTATIVE") || start.unsure || hasEnd && end.unsure {
		it.facts.Confidence = doubtfulConfidence
	}
	return it, true
}

// at is the event of one occurrence: its times and its evidence (the
// calendar's own fields; a later occurrence of a series names the series'
// first start and its rule too).
func (it icalItem) at(m icalMoment, repeats bool) structuredEvent {
	e := it.facts
	if m.unsure {
		e.Confidence = doubtfulConfidence
	}
	e.Start = m.local()
	e.Fields = [][2]string{{"SUMMARY", e.Title}, {"DTSTART", it.start.local().String()}}
	if repeats {
		if e.Series != "" {
			e.Record = e.Series + "|" + e.Start.Date
		}
		e.Fields = append(e.Fields, [2]string{"RRULE", it.freq}, [2]string{"OCCURRENCE", e.Start.String()})
	}
	if it.length > 0 && (!m.allDay || it.length >= 24*time.Hour) {
		end := icalMoment{t: m.t.Add(it.length), allDay: m.allDay}
		if m.allDay {
			end.t = end.t.Add(-12 * time.Hour) // an all-day end is exclusive: within the last day
		}
		if l := end.local(); l != e.Start {
			e.End = l
			e.Fields = append(e.Fields, [2]string{"DTEND", l.String()})
		}
	}
	return withField(withField(e, "LOCATION", it.place), "CATEGORIES", it.cats)
}

func withField(e structuredEvent, name, value string) structuredEvent {
	if value != "" {
		e.Fields = append(e.Fields, [2]string{name, value})
	}
	return e
}

// meetingHosts are the sites an online event is held on.
var meetingHosts = []string{"zoom.us", "meet.google.com", "teams.microsoft.com", "teams.live.com", "webex.com",
	"youtube.com", "youtu.be", "twitch.tv", "discord.gg", "discord.com"}

// icalPlace returns the place a LOCATION names and how the evidence shows
// it: the text without its links. A link alone is a meeting ("online"; the
// join link is never shown) or says nothing of the place (Luma gives the
// event's page while the address is hidden).
func icalPlace(v string) (place, shown string) {
	links := captionURLRe.FindAllString(v, -1)
	place = strings.Trim(strings.Join(strings.Fields(captionURLRe.ReplaceAllString(v, " ")), " "), " ,;|-–()")
	if place != "" {
		return place, place
	}
	for _, l := range links {
		u, err := url.Parse(l)
		if err != nil {
			continue
		}
		for _, h := range meetingHosts {
			if onDomain(u.Hostname(), h) {
				return "online", "online (" + h + ")"
			}
		}
	}
	return "", ""
}

// icalLink is the event's own page: URL, or a LOCATION that is a link, on the
// calendar's host or platform; on a platform's calendar also the first such
// link of DESCRIPTION (Luma writes it only there). "" when there is none: the
// calendar is the source_url.
func icalLink(v vevent, base *url.URL) string {
	if u := sameHostURL(base, v.line("URL").value); v.line("URL").value != "" && u != "" {
		return u
	}
	candidates := []string{v.line("URL").value}
	candidates = append(candidates, captionURLRe.FindAllString(v.text("LOCATION"), -1)...)
	candidates = append(candidates, captionURLRe.FindAllString(v.text("DESCRIPTION"), -1)...)
	for _, c := range candidates {
		if u := platformEventPage(base, strings.TrimRight(c, ".,;:!?)]}")); u != "" {
			return u
		}
	}
	return ""
}

// rruleParts splits an RRULE value into its parts, upper case.
func rruleParts(v string) map[string]string {
	out := map[string]string{}
	for p := range strings.SplitSeq(strings.ToUpper(strings.TrimSpace(v)), ";") {
		if k, x, ok := strings.Cut(p, "="); ok {
			out[strings.TrimSpace(k)] = strings.TrimSpace(x)
		}
	}
	return out
}

// intList reads a comma separated list of integers within [-limit, limit], 0
// left out; ok=false for anything else or a list over maxRuleValues.
func intList(v string, limit int) ([]int, bool) {
	if strings.Count(v, ",") >= maxRuleValues {
		return nil, false
	}
	var out []int
	for p := range strings.SplitSeq(v, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || n == 0 || n > limit || n < -limit {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}
