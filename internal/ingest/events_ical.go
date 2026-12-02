package ingest

import (
	"bytes"
	"strings"
	"time"

	"koro/internal/platform/clock"
)

// The iCalendar reader (RFC 5545; BE-217): a calendar export (.ics) of a
// university or club calendar is read by the rss adapter (a feed of
// events) in code: SUMMARY, DTSTART, DTEND, LOCATION, URL and CATEGORIES of
// each VEVENT; never DESCRIPTION, ORGANIZER or ATTENDEE (people). A
// cancelled event is skipped; a recurring one gives its first occurrence
// only (RRULE is not expanded).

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

// icalLines unfolds and splits the content lines (a line starting with a
// space or a tab continues the previous one).
func icalLines(body []byte) []icalLine {
	raw := strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n")
	var unfolded []string
	for _, l := range raw {
		if (strings.HasPrefix(l, " ") || strings.HasPrefix(l, "\t")) && len(unfolded) > 0 {
			unfolded[len(unfolded)-1] += l[1:]
			continue
		}
		unfolded = append(unfolded, strings.TrimRight(l, "\r"))
	}
	out := make([]icalLine, 0, len(unfolded))
	for _, l := range unfolded {
		head, value, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		parts := strings.Split(head, ";")
		il := icalLine{name: strings.ToUpper(strings.TrimSpace(parts[0])), params: map[string]string{}, value: value}
		for _, p := range parts[1:] {
			if k, v, ok := strings.Cut(p, "="); ok {
				il.params[strings.ToUpper(k)] = strings.Trim(v, `"`)
			}
		}
		out = append(out, il)
	}
	return out
}

// icalText unescapes a TEXT value (\n, \, \; \\).
var icalText = strings.NewReplacer(`\n`, " ", `\N`, " ", `\,`, ",", `\;`, ";", `\\`, `\`)

// icalTime reads a DATE or DATE-TIME value: UTC ("Z") and TZID times are
// moved to Europe/Istanbul, a floating time is Istanbul's wall clock.
func icalTime(l icalLine) (eventTime, bool) {
	v := strings.TrimSpace(l.value)
	if l.params["VALUE"] == "DATE" || len(v) == 8 {
		t, err := time.Parse("20060102", v)
		if err != nil {
			return eventTime{}, false
		}
		return eventTime{Date: t.Format(time.DateOnly)}, true
	}
	loc := clock.Istanbul()
	if tz := l.params["TZID"]; tz != "" {
		if z, err := time.LoadLocation(tz); err == nil {
			loc = z
		}
	}
	layout := "20060102T150405"
	if strings.HasSuffix(v, "Z") {
		v, loc = strings.TrimSuffix(v, "Z"), time.UTC
	}
	t, err := time.ParseInLocation(layout, v, loc)
	if err != nil {
		return eventTime{}, false
	}
	t = t.In(clock.Istanbul())
	return eventTime{Date: t.Format(time.DateOnly), Clock: t.Format("15:04")}, true
}

// icalEvents reads the VEVENTs of a calendar.
func icalEvents(p Page) Parsed {
	set := newEventSet(p)
	base := pageURL(p)
	var cur map[string]icalLine
	for _, l := range icalLines(p.Body) {
		switch {
		case l.name == "BEGIN" && strings.EqualFold(l.value, "VEVENT"):
			cur = map[string]icalLine{}
		case l.name == "END" && strings.EqualFold(l.value, "VEVENT"):
			if e, ok := icalEvent(cur); ok {
				if u, ok := cur["URL"]; ok {
					e.URL = sameHostURL(base, u.value)
				}
				set.add(e)
			}
			cur = nil
		case cur != nil:
			if _, seen := cur[l.name]; !seen {
				cur[l.name] = l
			}
		}
	}
	return set.out
}

// icalEvent reads one VEVENT.
func icalEvent(v map[string]icalLine) (structuredEvent, bool) {
	if v == nil || strings.EqualFold(strings.TrimSpace(v["STATUS"].value), "CANCELLED") {
		return structuredEvent{}, false
	}
	title := icalText.Replace(v["SUMMARY"].value)
	start, ok := icalTime(v["DTSTART"])
	if !ok || strings.TrimSpace(title) == "" {
		return structuredEvent{}, false
	}
	e := structuredEvent{Title: title, Start: start,
		Fields: [][2]string{{"SUMMARY", title}, {"DTSTART", start.String()}}}
	if dt, ok := v["DTEND"]; ok {
		if end, ok := icalTime(dt); ok {
			if end.Clock == "" && end.Date > start.Date {
				end.Date = dayBefore(end.Date) // an all-day DTEND is exclusive
			}
			if end.Date != start.Date || end.Clock != "" {
				e.End = end
				e.Fields = append(e.Fields, [2]string{"DTEND", end.String()})
			}
		}
	}
	if l := icalText.Replace(v["LOCATION"].value); strings.TrimSpace(l) != "" {
		e.Location = l
		e.Fields = append(e.Fields, [2]string{"LOCATION", l})
	}
	cats := icalText.Replace(v["CATEGORIES"].value)
	if strings.TrimSpace(cats) != "" {
		e.Fields = append(e.Fields, [2]string{"CATEGORIES", cats})
	}
	e.Category = eventCategory(cats, title)
	return e, true
}
