package ingest

import (
	"cmp"
	"context"
	"regexp"
	"strings"
	"time"

	"koro/internal/platform/clock"
	"koro/internal/platform/textx"
)

// Structured event sources (BE-217, saha testi B-04/B-05). A source that
// states its events field by field (İTÜ's JSON, ODTÜ KİM's fixed layout, a
// schema.org Event in JSON-LD, an iCalendar feed) is read in code, never by
// the language model: no cost, no hallucination, and it works without a
// key. Such an adapter returns Parsed.Events: one Candidate per event,
// pointing at its own Document whose text is the source's fields as they
// were read (the evidence). The pipeline masks them and validates them like
// the extractor's candidates (sinkStructured), so the date window, the
// title rules and the masks are the same on both roads. The language model
// reads a page only when no reader finds any event in it.

// structuredConfidence is the confidence of an event read from fields: the
// fields were read, not guessed (above the publish threshold of Q-82, 0.75).
const structuredConfidence = 0.95

// Field limits of an evidence document (validateCandidate keeps a quote of
// at most maxEvidence runes).
const (
	maxStructTitle = 200
	maxStructField = 100
)

// structuredEvent is what a reader found, before it becomes a document and
// a candidate (eventDoc).
type structuredEvent struct {
	URL       string      // the event's own page or ""
	Title     string      // as written
	Start     eventTime   // required
	End       eventTime   // zero when none
	Location  string      // place text or ""
	Category  Category    // "" → other
	Organizer string      // the club as written or ""
	Fields    [][2]string // the source's own field names and values (the evidence; "" name: a line as it is)
	// Confidence is 0 (structuredConfidence) unless the source itself states
	// the event with a doubt (doubtfulConfidence).
	Confidence float64
	// Record and Series identify the event in its source (identity.go); "" when
	// the source gives no identifier.
	Record, Series string
	EventStatus    string // schema.org eventStatus, when stated
}

// eventTime is a local (Europe/Istanbul) date with an optional clock time.
type eventTime struct {
	Date  string // YYYY-MM-DD
	Clock string // HH:MM or ""
}

func (t eventTime) zero() bool { return t.Date == "" }

func (t eventTime) String() string { return strings.TrimSpace(t.Date + " " + t.Clock) }

// eventSet collects the events of one page as Parsed.Events and their
// evidence documents (at most maxItems).
type eventSet struct {
	page Page
	out  Parsed
	seen map[string]bool
	cut  string // the day of the first event left out over maxItems
}

func newEventSet(p Page) *eventSet { return &eventSet{page: p, seen: map[string]bool{}} }

// add keeps one event (a duplicate of title and start, or one without a
// title or a start, is dropped; one whose title says that it is off is noted
// as gone).
func (s *eventSet) add(e structuredEvent) {
	rawTitle := tidyTitle(e.Title)
	title, off := offTitle(rawTitle)
	e.Title = title
	if e.Record == "" && title != "" && !e.Start.zero() {
		e.Record = recordOfDay(e.Start.Date, clip(title, maxStructTitle))
	}
	if off || offStatus(e.EventStatus) {
		var w withdrawal
		// A conflicting status, a postponement, or no identifying facts
		// at a reusable URL cannot establish a cancellation.
		if title != "" || !e.Start.zero() {
			switch e.EventStatus {
			case "", "EventCancelled", "https://schema.org/EventCancelled", "http://schema.org/EventCancelled":
				w = cancellation(rawTitle, e.Start.Date)
			}
		}
		s.withdraw(e.Record, w)
		return
	}
	if title == "" || e.Start.zero() {
		return
	}
	if len(s.out.Events) >= maxItems {
		s.cut = cmp.Or(s.cut, e.Start.Date)
		return
	}
	key := textx.Slug(e.Title, 0) + "|" + e.Start.Date
	if s.seen[key] {
		return
	}
	s.seen[key] = true
	u := e.URL
	if u == "" {
		u = s.page.URL
	}
	var b strings.Builder
	for _, f := range e.Fields {
		v := strings.Join(strings.Fields(f[1]), " ")
		switch {
		case v == "":
		case f[0] == "": // a line of the page as it is
			b.WriteString(clip(v, maxStructTitle*2) + "\n")
		default:
			b.WriteString(f[0] + ": " + clip(v, maxStructTitle) + "\n")
		}
	}
	text := clip(strings.TrimSpace(b.String()), maxEvidence-20)
	c := Candidate{
		Doc: len(s.out.Docs), Title: clip(e.Title, maxStructTitle), StartDate: e.Start.Date, StartTime: e.Start.Clock,
		EndDate: e.End.Date, EndTime: e.End.Clock, YearStated: true, Location: clip(e.Location, maxStructField),
		Category: string(CategoryOther), Organizer: clip(e.Organizer, maxStructField), Evidence: text,
		Confidence: structuredConfidence, Record: e.Record, Series: e.Series,
	}
	if e.Category != "" {
		c.Category = string(e.Category)
	}
	if e.Confidence != 0 {
		c.Confidence = e.Confidence
	}
	s.out.Docs = append(s.out.Docs, Document{URL: u, Text: text})
	s.out.Events = append(s.out.Events, c)
}

// titleEdge are the separators a title may carry at its ends ("… Semineri |").
const titleEdge = " \t|-–—:·•/,;"

// tidyTitle collapses a title's spaces and trims separators and quotes
// from its ends.
func tidyTitle(s string) string {
	s = strings.Join(strings.Fields(stripTags(s)), " ")
	for {
		t := strings.Trim(s, titleEdge)
		t = strings.TrimSpace(strings.Trim(t, `"“”'‘’`))
		if t == s {
			return t
		}
		s = t
	}
}

// isoTimeLayouts are the date-time forms of JSON and JSON-LD fields.
var isoTimeLayouts = []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02T15:04Z07:00", "2006-01-02T15:04",
	"2006-01-02 15:04:05", "2006-01-02 15:04"}

// parseISOTime reads an ISO 8601 date or date-time: with an offset it is
// moved to Europe/Istanbul, without one it is Istanbul's wall clock; a
// date alone has no clock time.
func parseISOTime(s string) (eventTime, bool) {
	s = strings.TrimSpace(s)
	if t, err := time.Parse(time.DateOnly, s); err == nil {
		return eventTime{Date: t.Format(time.DateOnly)}, true
	}
	for _, l := range isoTimeLayouts {
		t, err := time.Parse(l, s)
		if err != nil {
			continue
		}
		if strings.Contains(l, "Z07") {
			t = t.In(clock.Istanbul())
		}
		return eventTime{Date: t.Format(time.DateOnly), Clock: t.Format("15:04")}, true
	}
	return eventTime{}, false
}

// trMonth returns the month of a Turkish or English month name, any case
// ("ARALIK", "Aralık", "aralik", "Dec").
func trMonth(word string) (time.Month, bool) {
	m, ok := months[textx.LowerTR(strings.Trim(word, ".,"))]
	return time.Month(m), ok
}

// categoryWords map the folded words of a source's label (textx.Slug) to a
// category, the first rule that matches wins: a word starting with one of
// the keys, or the label containing a key with a hyphen.
var categoryWords = []struct {
	cat  Category
	keys []string
}{
	{"volunteering", []string{"sosyal-sorumluluk", "gonullu", "volunteer"}},
	{"competition", []string{"yarisma", "turnuva", "hackathon", "competition", "tournament", "contest"}},
	{"career", []string{"kariyer", "profesyonel", "staj", "career", "business", "job"}},
	{"workshop", []string{"atolye", "workshop", "kurs", "egitim", "course", "training", "education"}},
	{"talk", []string{"akademik", "seminer", "konferans", "kongre", "panel", "soylesi", "sempozyum", "zirve", "summit",
		"talk", "lecture", "conference", "symposium", "seminar"}},
	{"sports", []string{"spor", "sport"}},
	{"trip", []string{"gezi", "trip", "excursion"}},
	{"culture", []string{"kultur", "sanat", "konser", "muzik", "tiyatro", "sinema", "film", "sergi", "festival",
		"senlik", "dans", "kitap", "culture", "concert", "music", "theater", "theatre", "exhibition", "screening",
		"literary", "dance", "comedy"}},
	{"social", []string{"sosyal", "social", "bulusma", "piknik", "parti", "party", "meetup"}},
}

// eventCategory maps the labels a source gives (its category field, a
// schema.org type, the title) to a category; other when none matches.
func eventCategory(labels ...string) Category {
	for _, l := range labels {
		slug := textx.Slug(camelWords.ReplaceAllString(l, "$1 $2"), 0)
		if slug == "" {
			continue
		}
		words := strings.Split(slug, "-")
		for _, r := range categoryWords {
			for _, k := range r.keys {
				if strings.Contains(k, "-") && strings.Contains(slug, k) {
					return r.cat
				}
				for _, w := range words {
					if strings.HasPrefix(w, k) {
						return r.cat
					}
				}
			}
		}
	}
	return CategoryOther
}

// camelWords splits a schema.org type name ("MusicEvent" → "Music Event").
var camelWords = regexp.MustCompile(`(\p{Ll})(\p{Lu})`)

// sinkStructured stores the events a structured source stated: their
// documents and fields masked as the extractor's input would be (a person
// in a title is masked and cleaned out), then validated and stored like the
// extractor's candidates. Nothing goes to the extractor. Last, what the
// source says is gone leaves the public list (sweep).
func (s *service) sinkStructured(ctx context.Context, src Source, parsed Parsed, st *runState) error {
	docs := make([]Document, len(parsed.Docs))
	for i, d := range parsed.Docs {
		d.Text = maskPersonalData(d.Text)
		docs[i] = d
	}
	cands := make([]Candidate, 0, len(parsed.Events))
	for _, c := range parsed.Events {
		if c.Doc >= 0 && c.Doc < len(docs) {
			c.Evidence = docs[c.Doc].Text // the whole document is the quote
		}
		c.Title, c.Location, c.Organizer = maskPersonalData(c.Title), maskPersonalData(c.Location), maskPersonalData(c.Organizer)
		cands = append(cands, c)
	}
	s.m.structured.Add(int64(len(cands)))
	return s.sinkCandidates(ctx, src, docs, cands, st, reading{publish: true, reader: "structured", gone: parsed.Gone,
		series: parsed.Series})
}

// dayBefore returns the day before an ISO date (an exclusive end:
// FullCalendar's of an all-day event).
func dayBefore(date string) string {
	t, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return date
	}
	return t.AddDate(0, 0, -1).Format(time.DateOnly)
}
