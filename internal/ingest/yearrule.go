package ingest

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"koro/internal/platform/textx"
)

// The year rule (BE-218, saha testi B-06): a date a page writes without a
// year is the nearest one not before yesterday only when the page itself
// says it is current. Old pages turned "17 Aralık" into a ghost event of
// the coming December (a page whose last post was 2020) and "7 Nisan
// Perşembe" into a Wednesday of next year. One helper for every road that
// reads dates: the extractor's candidates (validateCandidate), the quick
// import's drafts (draftStart) and the structured readers (a reader of a
// list without years calls resolveYearless with the list page's text).

// yearVerdict is what the year rule says of a date written without a year.
type yearVerdict uint8

const (
	// yearCurrent: the page writes a recent year (this one, the last one
	// or the next one): the nearest date stands.
	yearCurrent yearVerdict = iota
	// yearUnknown: the page writes no year at all: the nearest date
	// stands, but nothing says the page is current, so the event waits
	// for a platform admin (its confidence is capped, yearlessConfidence).
	yearUnknown
	// yearStale: the newest year the page writes is older than last year:
	// an old page, its yearless dates are not this year's (rejected).
	yearStale
	// yearWeekday: the quote names a weekday the nearest date does not
	// fall on (written next to its day): the date belongs to another year
	// (rejected).
	yearWeekday
)

// yearlessConfidence is the highest confidence of an event whose date has
// no year on a page that writes no year: under the publish threshold
// (Q-82, INGEST_PUBLISH_CONFIDENCE 0.75), so it waits for review.
const yearlessConfidence = 0.7

// Rejection reasons of the year rule.
const (
	rejectStale   = "stale"
	rejectWeekday = "weekday"
)

// resolveYearless applies the year rule to month/day written without a
// year: the nearest date not before yesterday (today is the local
// midnight of the run), checked against the weekdays the quote names and
// the newest year the page writes.
func resolveYearless(month time.Month, day int, quote, page string, today time.Time) (time.Time, yearVerdict) {
	d := nearestFuture(time.Date(today.Year(), month, day, 0, 0, 0, 0, today.Location()), today)
	if days := weekdaysOf(quote, day); len(days) > 0 && !days[d.Weekday()] {
		return d, yearWeekday
	}
	newest, ok := newestYear(page, today.Year())
	switch {
	case !ok:
		return d, yearUnknown
	case newest < today.Year()-1:
		return d, yearStale
	}
	return d, yearCurrent
}

// weekdayWords are the weekday names a date may carry (folded with
// textx.Slug), Turkish and English.
var weekdayWords = map[string]time.Weekday{
	"pazartesi": time.Monday, "sali": time.Tuesday, "carsamba": time.Wednesday, "persembe": time.Thursday,
	"cuma": time.Friday, "cumartesi": time.Saturday, "pazar": time.Sunday,
	"monday": time.Monday, "tuesday": time.Tuesday, "wednesday": time.Wednesday, "thursday": time.Thursday,
	"friday": time.Friday, "saturday": time.Saturday, "sunday": time.Sunday,
}

// monthWords are the month names between a day and its weekday ("7 Nisan
// Perşembe"), folded.
var monthWords = map[string]bool{
	"ocak": true, "subat": true, "mart": true, "nisan": true, "mayis": true, "haziran": true, "temmuz": true,
	"agustos": true, "eylul": true, "ekim": true, "kasim": true, "aralik": true, "january": true, "february": true,
	"march": true, "april": true, "may": true, "june": true, "july": true, "august": true, "september": true,
	"october": true, "november": true, "december": true,
}

// weekdaysOf returns the weekdays a quote writes next to the given day of
// month ("7 Nisan Perşembe", "Perşembe 7 Nisan", "Perşembe, 07.04"): a
// weekday is bound to the day number just before it (a month name may
// stand between), else to the one just after it. A range naming only the
// end's weekday says nothing of the start.
func weekdaysOf(quote string, day int) map[time.Weekday]bool {
	toks := strings.Split(textx.Slug(quote, 0), "-")
	dayAt := func(i int) (int, bool) {
		if i < 0 || i >= len(toks) {
			return 0, false
		}
		n, err := strconv.Atoi(toks[i])
		return n, err == nil && n >= 1 && n <= 31
	}
	out := map[time.Weekday]bool{}
	for i, w := range toks {
		wd, ok := weekdayWords[w]
		if !ok {
			continue
		}
		j := i - 1
		if j >= 0 && monthWords[toks[j]] {
			j--
		}
		n, ok := dayAt(j)
		if !ok {
			n, ok = dayAt(i + 1)
		}
		if ok && n == day {
			out[wd] = true
		}
	}
	return out
}

// yearRe finds the runs of digits, a year of this century being one of
// four ("2026", "2025-2026", "17.12.2026"); copyrightRe the footer years
// that say nothing of the page's posts.
var (
	yearRe      = regexp.MustCompile(`\d+`)
	copyrightRe = regexp.MustCompile(`(?i)(©|\(c\)|copyright|telif)\s*(20\d\d\s*[-–]\s*)?20\d\d`)
)

// newestYear returns the newest year a page writes (a copyright line
// left out, a year after next year ignored as a target or a number), or
// ok=false when it writes none.
func newestYear(page string, thisYear int) (int, bool) {
	page = copyrightRe.ReplaceAllString(page, " ")
	newest, ok := 0, false
	for _, m := range yearRe.FindAllString(page, -1) {
		if len(m) != 4 || !strings.HasPrefix(m, "20") {
			continue
		}
		y, err := strconv.Atoi(m)
		if err != nil || y > thisYear+1 {
			continue
		}
		if y > newest {
			newest, ok = y, true
		}
	}
	return newest, ok
}

// yearWritten reports whether the year an extractor says the text states
// is written: in the quote (also as the two digits of a numeric date,
// "17.12.26") or anywhere in the page. A year the model added to a
// yearless date is not trusted (B-06: the model's year_stated is a claim).
func yearWritten(year int, quote, page string) bool {
	y := strconv.Itoa(year)
	if len(y) != 4 {
		return false
	}
	if strings.Contains(quote, y) || strings.Contains(page, y) {
		return true
	}
	short := regexp.MustCompile(`\d[./-]\d{1,2}[./-]` + y[2:] + `(\D|$)`)
	return short.MatchString(quote)
}
