package ingest

import (
	"regexp"
	"slices"
	"strings"
	"time"

	"koro/internal/platform/textx"
)

// How a source's own record of an event is found again (BE-250), so that a
// change of it changes the event and no other: a reader names each event by
// its record ID. From the surest: the calendar's UID (with the day of the
// occurrence, for a series), the item's own ID in a JSON list, the event's
// own page. A source that gives none of them, or the same one twice, is found
// by the day and the title as it writes them: its time and its place may
// change, another day is another event.

// The prefixes of the record IDs.
const (
	recordUID  = "uid:"
	recordItem = "id:"
	recordURL  = "url:"
	recordPost = "post:"
	recordDay  = "day:"
)

// maxRecordID bounds an identifier a source gives (untrusted input); a longer
// one is none.
const maxRecordID = 300

// recordOfDay is the record ID of an event its source gives no identifier.
func recordOfDay(date, title string) string { return recordDay + date + "|" + textx.Slug(title, 0) }

// recordID is a source's own identifier under its prefix, "" without one.
func recordID(prefix, id string) string {
	if id = strings.TrimSpace(id); id == "" || len(id) > maxRecordID {
		return ""
	}
	return prefix + id
}

// dateSpan is a span of time: both ends count.
type dateSpan struct{ from, to time.Time }

func (d dateSpan) holds(t time.Time) bool { return !t.Before(d.from) && !t.After(d.to) }

// withdraw notes that the source names the event id but does not list it as
// one that takes place: cancelled (start zero), or on a day the pipeline does
// not take (start: that day).
func (s *eventSet) withdraw(id string, start time.Time) {
	if id == "" {
		return
	}
	if s.out.Gone == nil {
		s.out.Gone = map[string]time.Time{}
	}
	s.out.Gone[id] = start
}

// parsed ends the page: an identifier two of its events share names neither
// (each is found by its day and title), and what the page lists is not gone.
func (s *eventSet) parsed() Parsed {
	uses := map[string]int{}
	for _, c := range s.out.Events {
		uses[c.Record]++
	}
	for i, c := range s.out.Events {
		if uses[c.Record] > 1 {
			s.out.Events[i].Record = recordOfDay(c.StartDate, c.Title)
		}
		delete(s.out.Gone, c.Record)
	}
	return s.out
}

// ownPage names the only event of an event's own page (one a list or a
// sitemap named) by that page: whatever else the page calls it, the page is
// the event's.
func ownPage(src Source, out *Parsed) {
	if !src.oneOff() || len(out.Events)+len(out.Gone) != 1 {
		return
	}
	id := recordID(recordURL, src.URL)
	if id == "" {
		return
	}
	for i := range out.Events {
		out.Events[i].Record = id
	}
	for old, start := range out.Gone {
		delete(out.Gone, old)
		out.Gone[id] = start
	}
}

// A title that says itself that the event is off: "İPTAL: …", "[Ertelendi] …",
// "… (iptal edildi)". The word must stand apart (brackets, a colon, a dash): a
// talk named "İptal Kültürü" is not cancelled.
const offWord = `(?:[iıİ]ptal(?:\s+(?:ed[iıİ]ld[iıİ]|ed[iıİ]lm[iıİ]şt[iıİ]r|oldu))?|ertelend[iıİ]|ertelenm[iıİ]şt[iıİ]r|cancell?ed|postponed)`

var (
	offPrefixRe = regexp.MustCompile(`(?i)^\s*(?:[\[(*]+\s*` + offWord + `\s*[\])*]+\s*[:!|–—-]*|` + offWord + `\s*[:!|–—-]+)\s*(\S.*)$`)
	offSuffixRe = regexp.MustCompile(`(?i)^(.*\S)\s*(?:[\[(*]+\s*` + offWord + `\s*[\])*]+|\s[:|–—-]+\s*` + offWord + `)[\s!.]*$`)
)

// offTitle returns a title without the mark that the event is cancelled or
// postponed, and whether it had one.
func offTitle(title string) (string, bool) {
	for _, re := range []*regexp.Regexp{offPrefixRe, offSuffixRe} {
		if m := re.FindStringSubmatch(title); m != nil {
			return tidyTitle(m[1]), true
		}
	}
	return title, false
}

// changeWords are the ways a text says that an event is off or has changed
// (not that a place on it can be cancelled, or that a time may change). They
// may speak of another event: the one read waits for review, never more.
var changeWords = regexp.MustCompile(`iptal\s+(?:edildi|edilmiş|oldu|ettik|etmek\s+zorunda)|ertelen(?:di|miş)|erteledik|ertelemek\s+zorunda|` +
	`ileri\s+(?:bir\s+)?tarihe|yeni\s+(?:tarih|saat)|yeni\s+(?:yer|mek[aâ]n|salon)\p{L}*\s*:|` +
	`(?:tarih|saat|yer|mek[aâ]n|salon)\p{L}*\s+(?:\S+\s+){0,3}(?:değiş(?:ti|miş|ikliğ)|güncellen(?:di|miş))|` +
	`(?:is|was|been|event)\s+(?:cancell?ed|postponed|rescheduled)`)

// speaksOfChange reports whether a text says that an event is off or changed:
// a line marked as offTitle's, or in words.
func speaksOfChange(text string) bool {
	for line := range strings.SplitSeq(text, "\n") {
		if _, off := offTitle(line); off {
			return true
		}
	}
	return changeWords.MatchString(textx.LowerTR(text))
}

// offStatus reports whether a schema.org eventStatus says that the event does
// not take place as listed: cancelled, or postponed without a new date.
func offStatus(status string) bool {
	return strings.HasSuffix(status, "EventCancelled") || strings.HasSuffix(status, "EventPostponed")
}

// modelRecords names the events the extractor read: the only event of a
// document that is a page of its own (a feed item's, or the page itself when
// a list named it) by that page, any other by its day and title.
func modelRecords(src Source, docs []Document, cands []Candidate) {
	of := make([]int, len(docs))
	for _, c := range cands {
		if c.Doc >= 0 && c.Doc < len(docs) {
			of[c.Doc]++
		}
	}
	for i, c := range cands {
		cands[i].Record = recordOfDay(strings.TrimSpace(c.StartDate), c.Title)
		if c.Doc < 0 || c.Doc >= len(docs) || of[c.Doc] != 1 {
			continue
		}
		u := docs[c.Doc].URL
		shared := slices.ContainsFunc(docs, func(d Document) bool { return d.URL == u && d.Text != docs[c.Doc].Text })
		if !shared && (src.oneOff() || u != src.URL) {
			if id := recordID(recordURL, u); id != "" {
				cands[i].Record = id
			}
		}
	}
}
