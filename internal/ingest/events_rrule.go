package ingest

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"koro/internal/platform/clock"
)

// Recurring iCalendar events (RFC 5545 §3.8.5; BE-225): RRULE with DAILY,
// WEEKLY, MONTHLY and YEARLY, INTERVAL, COUNT, UNTIL, WKST, BYDAY (with
// ordinals by month), BYMONTHDAY and BYMONTH; RDATE, EXDATE and the
// occurrences with a VEVENT of their own (RECURRENCE-ID). A rule with any
// other part is not guessed: the event gives its first occurrence only, which
// DTSTART states.

const (
	// maxOccurrences bounds the occurrences one series gives a run (the
	// nearest ones; a weekly meeting: about three months). The rest comes
	// with later runs (Parsed.Rolling).
	maxOccurrences = 12
	// maxSeriesAge bounds the walk of one rule from its first occurrence,
	// maxSeries the rules walked per calendar (untrusted input).
	maxSeriesAge = 15 * 366 * 24 * time.Hour
	maxSeries    = 500
	// maxSeriesDates bounds the RDATE and the EXDATE values of one series. A
	// series over it is refused whole: a part of its EXDATEs would show a day
	// its owner cancelled.
	maxSeriesDates = 1000
	// maxRuleValues bounds a list of a rule (BYDAY, BYMONTHDAY, BYMONTH).
	maxRuleValues = 100
)

// seriesSpan is the span of time a calendar's events are taken from: from
// yesterday to futureWindow after the fetch, as validateCandidate's. The zero
// from: the time of the fetch is not known.
type seriesSpan struct {
	from, to time.Time
	zones    icalZones
	walked   int  // the rules walked (maxSeries)
	refused  int  // the series refused (maxSeriesDates)
	more     bool // an event after the span, or an occurrence over the bound
}

func newSeriesSpan(at time.Time) *seriesSpan {
	if at.IsZero() {
		return &seriesSpan{zones: icalZones{}}
	}
	l := at.In(clock.Istanbul())
	today := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, l.Location())
	return &seriesSpan{from: today.Add(-pastWindow), to: today.Add(futureWindow), zones: icalZones{}}
}

// occurrences are a VEVENT's times within the span.
type occurrences struct {
	at      []icalMoment // by time
	repeats bool         // the VEVENT states more than its own start
	refused bool         // a series over its bounds
	// until is the time until which at holds every occurrence of the series
	// (an event without a rule is its own only one); zero when that is not
	// known: a rule not read whole, an exception nobody can read.
	until time.Time
}

// occurrences returns the occurrences of v within the span, by time;
// replaced are the ones with a VEVENT of their own. An EXDATE that cannot be read for sure
// makes every occurrence unsure: any of them may be the cancelled one.
func (s *seriesSpan) occurrences(v vevent, start icalMoment, replaced map[int64]bool) (out occurrences) {
	if s.from.IsZero() {
		out.at = []icalMoment{start}
		return out
	}
	single := len(v["RECURRENCE-ID"]) > 0
	if !single && (dateCount(v["RDATE"]) > maxSeriesDates || dateCount(v["EXDATE"]) > maxSeriesDates) {
		s.refused++
		out.refused = true
		return out
	}
	times := []time.Time{start.t}
	whole := !single && v.line("RRULE").value == ""
	if r, ok := parseRRule(v.line("RRULE").value, start.t.Location()); ok && !single && s.walked < maxSeries &&
		s.to.Sub(start.t) < maxSeriesAge {
		s.walked++
		var more bool
		times, more = r.expand(start.t, s.to)
		s.more, out.repeats, whole = s.more || more, true, true
	}
	skip := map[int64]bool{}      // the instants left out or given already
	skipDays := map[string]bool{} // the local days a timed series leaves out whole
	unsure := start.unsure
	if single {
		replaced = nil
	} else {
		added, read := s.moments(v["RDATE"])
		whole = whole && read
		for _, m := range added {
			times, out.repeats = append(times, m.t), true
		}
		left, sure := s.moments(v["EXDATE"])
		unsure = unsure || !sure
		for _, m := range left {
			skip[m.t.Unix()] = true
			if m.allDay && !start.allDay {
				skipDays[m.local().Date] = true
			}
		}
	}
	if whole && !unsure {
		out.until = s.to
	}
	slices.SortFunc(times, time.Time.Compare)
	for _, t := range times {
		at := t.Unix()
		switch {
		case t.Before(s.from) || skip[at] || replaced[at] || len(skipDays) > 0 && skipDays[icalMoment{t: t}.local().Date]:
		case t.After(s.to):
			s.more = true
			return out
		case len(out.at) == maxOccurrences:
			s.more = true
			if !out.until.IsZero() {
				out.until = out.at[len(out.at)-1].t
			}
			return out
		default:
			skip[at] = true // an RDATE of the rule's own day
			out.at = append(out.at, icalMoment{t: t, allDay: start.allDay, unsure: unsure})
		}
	}
	return out
}

// dateCount is how many values RDATE or EXDATE lines list, none read yet.
func dateCount(lines []icalLine) int {
	n := 0
	for _, l := range lines {
		n += strings.Count(l.value, ",") + 1
	}
	return n
}

// moments reads the values of RDATE or EXDATE lines; sure=false when one of
// them cannot be read (a PERIOD) or names a time zone nobody knows.
func (s *seriesSpan) moments(lines []icalLine) (out []icalMoment, sure bool) {
	sure = true
	for _, l := range lines {
		for v := range strings.SplitSeq(l.value, ",") {
			if strings.TrimSpace(v) == "" {
				continue
			}
			m, ok := s.zones.time(icalLine{params: l.params, value: v})
			sure = sure && ok && !m.unsure
			if ok {
				out = append(out, m)
			}
		}
	}
	return out, sure
}

// rrule is a recurrence rule this reader knows entirely.
type rrule struct {
	freq     string
	interval int
	count    int       // 0: none
	until    time.Time // the last instant allowed (zero: none)
	weekday  time.Weekday
	byDay    []ordinalDay
	byMDay   []int
	byMonth  []int
}

// ordinalDay is a BYDAY value: every such weekday (n 0), or the n-th of the
// month from its start (2TU) or its end (-1FR).
type ordinalDay struct {
	n   int
	day time.Weekday
}

var byDayRe = regexp.MustCompile(`^([+-]?[1-5])?(SU|MO|TU|WE|TH|FR|SA)$`)

var icalWeekdays = map[string]time.Weekday{"SU": time.Sunday, "MO": time.Monday, "TU": time.Tuesday,
	"WE": time.Wednesday, "TH": time.Thursday, "FR": time.Friday, "SA": time.Saturday}

// parseRRule reads an RRULE value; ok=false for none, a malformed one or one
// with a part or a combination expand does not know. loc is the start's zone
// (a floating UNTIL).
func parseRRule(v string, loc *time.Location) (rrule, bool) {
	r := rrule{interval: 1, weekday: time.Monday}
	ordinals := false
	for k, x := range rruleParts(v) {
		ok := true
		switch k {
		case "FREQ":
			r.freq = x
		case "INTERVAL", "COUNT":
			n, err := strconv.Atoi(x)
			ok = err == nil && n >= 1 && n <= 10000
			if k == "COUNT" {
				r.count = n
			} else {
				r.interval = n
			}
		case "UNTIL":
			r.until, ok = untilOf(x, loc)
		case "WKST":
			r.weekday, ok = icalWeekdays[x]
		case "BYDAY":
			if strings.Count(x, ",") >= maxRuleValues {
				return rrule{}, false
			}
			for d := range strings.SplitSeq(x, ",") {
				m := byDayRe.FindStringSubmatch(strings.TrimSpace(d))
				if m == nil {
					return rrule{}, false
				}
				n, _ := strconv.Atoi(m[1])
				ordinals = ordinals || n != 0
				r.byDay = append(r.byDay, ordinalDay{n: n, day: icalWeekdays[m[2]]})
			}
		case "BYMONTHDAY":
			r.byMDay, ok = intList(x, 31)
		case "BYMONTH":
			r.byMonth, ok = intList(x, 12)
		default:
			ok = false // BYSETPOS, BYWEEKNO, BYYEARDAY, BYHOUR …
		}
		if !ok {
			return rrule{}, false
		}
	}
	switch r.freq {
	case "DAILY":
		return r, !ordinals
	case "WEEKLY":
		return r, !ordinals && r.byMDay == nil
	case "MONTHLY":
		return r, true
	case "YEARLY": // without BYMONTH the by-days are counted over the year
		return r, r.byMonth != nil || r.byDay == nil && r.byMDay == nil
	}
	return rrule{}, false
}

// untilOf is the last instant UNTIL allows: a date allows its whole day.
func untilOf(v string, loc *time.Location) (time.Time, bool) {
	if t, err := time.ParseInLocation("20060102", v, loc); err == nil {
		return t.AddDate(0, 0, 1).Add(-time.Second), true
	}
	if t, err := time.Parse("20060102T150405Z", v); err == nil {
		return t, true
	}
	t, err := time.ParseInLocation("20060102T150405", v, loc)
	return t, err == nil
}

// expand returns the occurrences from start (always the first) to to; more
// says that the rule may go on after it. The wall clock of start is kept over
// a change of its zone's offset.
func (r rrule) expand(start, to time.Time) (out []time.Time, more bool) {
	for i := 0; ; i++ {
		t := time.Date(start.Year(), start.Month(), start.Day()+i, start.Hour(), start.Minute(), start.Second(), 0, start.Location())
		switch {
		case !r.until.IsZero() && t.After(r.until):
			return out, false
		case t.After(to):
			return out, true
		case i > 0 && !r.matches(start, t):
			continue
		}
		out = append(out, t)
		if len(out) == r.count {
			return out, false
		}
	}
}

// matches reports whether the rule of a series that began on start falls on
// t's day.
func (r rrule) matches(start, t time.Time) bool {
	s, d := civilDay(start), civilDay(t)
	if r.byMonth != nil && !slices.Contains(r.byMonth, int(d.Month())) {
		return false
	}
	months := (d.Year()-s.Year())*12 + int(d.Month()) - int(s.Month())
	switch r.freq {
	case "DAILY":
		return days(s, d)%r.interval == 0 && (r.byMDay == nil || r.onMonthDay(d)) && (r.byDay == nil || r.onWeekday(d))
	case "WEEKLY":
		if days(r.weekStart(s), r.weekStart(d))/7%r.interval != 0 {
			return false
		}
		if r.byDay == nil {
			return d.Weekday() == s.Weekday()
		}
		return r.onWeekday(d)
	case "MONTHLY":
		if months%r.interval != 0 {
			return false
		}
	case "YEARLY":
		if (d.Year()-s.Year())%r.interval != 0 || r.byMonth == nil && d.Month() != s.Month() {
			return false
		}
	}
	if r.byDay == nil && r.byMDay == nil {
		return d.Day() == s.Day() // a month without the day has no occurrence
	}
	return (r.byMDay == nil || r.onMonthDay(d)) && (r.byDay == nil || r.onWeekday(d))
}

// onMonthDay reports whether d is one of BYMONTHDAY's (-1: the last day).
func (r rrule) onMonthDay(d time.Time) bool {
	last := time.Date(d.Year(), d.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
	return slices.Contains(r.byMDay, d.Day()) || slices.Contains(r.byMDay, d.Day()-last-1)
}

// onWeekday reports whether d is one of BYDAY's, an ordinal within its month.
func (r rrule) onWeekday(d time.Time) bool {
	last := time.Date(d.Year(), d.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
	return slices.ContainsFunc(r.byDay, func(o ordinalDay) bool {
		return o.day == d.Weekday() && (o.n == 0 || o.n == (d.Day()-1)/7+1 || o.n == -((last-d.Day())/7+1))
	})
}

// weekStart is the first day of d's week (WKST).
func (r rrule) weekStart(d time.Time) time.Time {
	return d.AddDate(0, 0, -(int(d.Weekday()-r.weekday)+7)%7)
}

// civilDay is t's calendar day at UTC midnight, days the days between two.
func civilDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func days(from, to time.Time) int { return int(to.Sub(from) / (24 * time.Hour)) }
