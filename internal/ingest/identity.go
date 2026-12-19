package ingest

import (
	"cmp"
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

// A withdrawal hides the event. Only a positive cancellation signal may
// tell a visitor why. Privacy changes, postponements and moves stay opaque.
type withdrawal struct {
	start     time.Time // only for a date outside the import window
	cancelled bool
	// The source may reuse a URL or an identifier for another event.
	// These hints are compared in memory only, never persisted or displayed.
	title, day string
}

// cancellation keeps only evidence that agrees. A postponed title beats a
// conflicting cancellation flag; two markers in one title are ambiguous.
func cancellation(title, day string) withdrawal {
	clean, mark := markedTitle(tidyTitle(title))
	if mark != "" && !cancelMark(mark) {
		return withdrawal{}
	}
	if _, another := offTitle(clean); another {
		return withdrawal{}
	}
	return withdrawal{cancelled: true, title: maskPersonalData(clip(clean, maxStructTitle)), day: day}
}

func cancelMark(mark string) bool {
	word := textx.LowerTR(mark)
	return strings.HasPrefix(word, "iptal") || strings.HasPrefix(word, "ıptal") || strings.HasPrefix(word, "cancel")
}

// confirms compares an explicit cancellation with the last statement of the
// same record. A bare calendar UID is valid in a METHOD:CANCEL message.
func (w withdrawal) confirms(rec EventRecord, loc *time.Location) bool {
	if !w.cancelled || w.day != "" && w.day != rec.StartsAt.In(loc).Format(time.DateOnly) {
		return false
	}
	if w.title == "" || w.title == rec.Title {
		return true
	}
	// Similar titles may identify different editions. Ignore only spelling
	// and punctuation differences, not a changed word or number.
	key := textx.Slug(w.title, 0)
	return key != "" && key == textx.Slug(rec.Title, 0)
}

func (s *eventSet) withdraw(id string, w withdrawal) {
	if id == "" {
		return
	}
	if s.out.Gone == nil {
		s.out.Gone = map[string]withdrawal{}
	}
	if prev, ok := s.out.Gone[id]; ok && prev != w {
		w = withdrawal{} // conflicting signals for one ID
	}
	s.out.Gone[id] = w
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
	for old, w := range out.Gone {
		delete(out.Gone, old)
		out.Gone[id] = w
	}
}

// A title that says itself that the event is off: "İPTAL: …", "[Ertelendi] …",
// "… (iptal edildi)". The word must stand apart (brackets, a colon, a dash): a
// talk named "İptal Kültürü" is not cancelled.
const offWord = `([iıİ]ptal(?:\s+(?:ed[iıİ]ld[iıİ]|ed[iıİ]lm[iıİ]şt[iıİ]r|oldu))?|ertelend[iıİ]|ertelenm[iıİ]şt[iıİ]r|cancell?ed|postponed)`

var (
	offPrefixRe = regexp.MustCompile(`(?i)^\s*(?:[\[(*]+\s*` + offWord + `\s*[\])*]+\s*[:!|–—-]*|` + offWord + `\s*[:!|–—-]+)\s*(\S.*)$`)
	offSuffixRe = regexp.MustCompile(`(?i)^(.*\S)\s*(?:[\[(*]+\s*` + offWord + `\s*[\])*]+|\s[:|–—-]+\s*` + offWord + `)[\s!.]*$`)
)

// offTitle returns a title without the mark that the event is cancelled or
// postponed, and whether it had one.
func offTitle(title string) (string, bool) {
	clean, mark := markedTitle(title)
	return clean, mark != ""
}

// markedTitle separates the marker from the title so that "postponed"
// never produces a cancellation notice, even for a talk about cancellation.
func markedTitle(title string) (string, string) {
	if m := offPrefixRe.FindStringSubmatch(title); m != nil {
		return tidyTitle(m[3]), cmp.Or(m[1], m[2])
	}
	if m := offSuffixRe.FindStringSubmatch(title); m != nil {
		return tidyTitle(m[1]), cmp.Or(m[2], m[3])
	}
	return title, ""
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
