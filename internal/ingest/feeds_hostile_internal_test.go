package ingest

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// hostileBytes is the size of a hostile feed: INGEST_MAX_BYTES' default.
const hostileBytes = 2 << 20

// fill repeats the lines line gives until a body of hostileBytes is full.
func fill(line func(i int) string) string {
	var b strings.Builder
	for i := 0; b.Len() < hostileBytes-1<<10; i++ {
		b.WriteString(line(i))
	}
	return b.String()
}

func same(s string) func(int) string { return func(int) string { return s } }

// TestFeeds_HostileInput (BE-225): a feed as large as a fetch may be, built to
// make the reader's work grow with the square of its size, is read with work
// that grows with it. The work is counted by the memory allocated on the way,
// which no machine's speed changes: a square that copies (folds, the
// occurrences of one UID) allocates many gigabytes. The time bound only ends
// a square that allocates nothing. One case after the other, so none counts
// another's.
func TestFeeds_HostileInput(t *testing.T) {
	t.Parallel()
	const bound = time.Minute
	const maxAlloc = 2 << 30
	allocated := func() uint64 {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.TotalAlloc
	}
	const series = "SUMMARY:Seri\nDTSTART;TZID=Europe/Istanbul:20150101T180000\nRRULE:FREQ=DAILY\n"
	const good = "BEGIN:VEVENT\nSUMMARY:Gerçek\nDTSTART:20261120T150000Z\nEND:VEVENT\n"
	vevent := func(s string) string { return "BEGIN:VEVENT\n" + s + "END:VEVENT\n" }
	ical := func(body string) func() Parsed {
		return func() Parsed {
			return icalEvents(Page{URL: "https://k.example.org/t.ics", At: feedNow,
				Body: []byte("BEGIN:VCALENDAR\n" + body + good + "END:VCALENDAR\n")})
		}
	}
	for _, tc := range []struct {
		name            string
		read            func() Parsed
		events, refused int
	}{
		{"EXDATE values on one line", ical(vevent(series + "EXDATE;VALUE=DATE:20261112" + fill(same(",20261112")) + "\n")), 1, 1},
		{"EXDATE lines", ical(vevent(series + fill(same("EXDATE:20261112\n")))), 1, 1},
		{"RDATE values", ical(vevent(series + "RDATE:20261112T180000" + fill(same(",20261112T180000")) + "\n")), 1, 1},
		{"many series at the bound", ical(fill(func(i int) string {
			return vevent(fmt.Sprintf("UID:%d\n", i) + series + "EXDATE;VALUE=DATE:20261112" +
				strings.Repeat(",20261112", maxSeriesDates-1) + "\n")
		})), maxOccurrences + 1, 0},
		{"folds", ical(vevent("DTSTART:20261121T150000Z\nSUMMARY:Uzun\n" + fill(same(" a\n")))), 2, 0},
		{"one UID's own occurrences", ical(fill(func(i int) string {
			s := "UID:u\nSUMMARY:Seri\nDTSTART:20261112T180000Z\n"
			if i%2 == 0 {
				s += "RECURRENCE-ID:" + feedNow.Add(time.Duration(i)*time.Minute).Format("20060102T150405Z") + "\n"
			}
			return vevent(s)
		})), 2, 0},
		{"a long history of cancelled events", ical(fill(func(i int) string {
			return vevent(fmt.Sprintf("UID:%d\nSUMMARY:Eski\nSTATUS:CANCELLED\nRRULE:FREQ=DAILY\nDTSTART:20200101T180000Z\n", i))
		})), 1, 0},
		{"a title of marks", ical(vevent("SUMMARY:" + fill(same("[iptal] ")) + "\nDTSTART:20261112T180000Z\n")), 1, 0},
		{"time zones", ical(fill(func(i int) string {
			return vevent(fmt.Sprintf("SUMMARY:Dilim\nDTSTART;TZID=%s%d:20261112T180000\n", strings.Repeat("a/", 40), i))
		})), 2, 0},
		{"one long time zone", ical(vevent("SUMMARY:Dilim\nDTSTART;TZID=" + fill(same("a/")) + ":20261112T180000\n")), 2, 0},
		{"BYDAY values", ical(vevent("SUMMARY:Uzun kural\nDTSTART:20150101T180000Z\nRRULE:FREQ=WEEKLY;BYDAY=MO" +
			fill(same(",MO")) + "\n")), 1, 0},
		{"lines of nothing", ical(fill(same(":\n"))), 1, 0},
		{"dates of one video", func() Parsed {
			p, err := youtubeEvents(Page{At: feedNow, Body: []byte("<feed><entry><title>Zirve</title><published>2026-11-10T12:00:00Z</published>" +
				`<group xmlns="http://search.yahoo.com/mrss/"><description>` + fill(same("12.12.2026 ")) + "</description></group></entry></feed>")})
			if err != nil {
				t.Error(err)
			}
			return p
		}, 1, 0},
	} {
		done := make(chan Parsed, 1)
		before := allocated()
		go func() { done <- tc.read() }()
		select {
		case p := <-done:
			if n := allocated() - before; n > maxAlloc {
				t.Errorf("%s: %d MiB allocated, want at most %d", tc.name, n>>20, maxAlloc>>20)
			} else {
				t.Logf("%s: %d MiB allocated", tc.name, n>>20)
			}
			if len(p.Events) != tc.events || p.Refused != tc.refused {
				t.Errorf("%s: %d events, %d refused, want %d and %d", tc.name, len(p.Events), p.Refused, tc.events, tc.refused)
			}
		case <-time.After(bound):
			t.Fatalf("%s: not read within %s", tc.name, bound)
		}
	}
}

// TestICal_ExcludedDates (BE-225): an EXDATE at the bound still counts; a
// series over it is refused whole, never read with a part of its exceptions;
// an EXDATE that cannot be read for sure sends the series to review.
func TestICal_ExcludedDates(t *testing.T) {
	t.Parallel()
	const series = "SUMMARY:Seri\nDTSTART;TZID=Europe/Istanbul:20261111T180000\nRRULE:FREQ=DAILY;COUNT=3\n"
	const last = ",20261112" // the day that must not be shown, last in the list
	pad := func(n int) string { return "EXDATE;VALUE=DATE:20200101" + strings.Repeat(",20200101", n-2) + last }
	for name, tc := range map[string]struct {
		ex      string
		want    string
		conf    float64
		refused int
	}{
		"at the bound":                {pad(maxSeriesDates), "2026-11-11 18:00,2026-11-13 18:00", structuredConfidence, 0},
		"over the bound":              {pad(maxSeriesDates + 1), "", 0, 1},
		"a zone nobody knows":         {"EXDATE;TZID=Uydurma:20261112T170000", "2026-11-11 18:00,2026-11-12 18:00,2026-11-13 18:00", doubtfulConfidence, 0},
		"no date":                     {"EXDATE:yarın", "2026-11-11 18:00,2026-11-12 18:00,2026-11-13 18:00", doubtfulConfidence, 0},
		"a trailing comma is nothing": {"EXDATE;TZID=Europe/Istanbul:20261112T180000,", "2026-11-11 18:00,2026-11-13 18:00", structuredConfidence, 0},
	} {
		p := icalEvents(icalPage(series + tc.ex))
		if got := strings.Join(starts(p), ","); got != tc.want || p.Refused != tc.refused {
			t.Errorf("%s: %q refused %d", name, got, p.Refused)
		}
		for _, c := range p.Events {
			if c.Confidence != tc.conf {
				t.Errorf("%s: confidence %v, want %v", name, c.Confidence, tc.conf)
			}
		}
	}
}
