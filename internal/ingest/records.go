package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"slices"
	"strings"
	"time"
	"uuid"

	"koro/internal/platform/textx"
)

// The records of one source during a run (BE-250; 000203): what it said of
// its events before, and which of them it states now.

// recordBook is the records of a source, read once per run.
type recordBook struct {
	scope  uuid.UUID
	known  map[string]EventRecord // by Key
	latest map[uuid.UUID]string   // the Key of the last statement about an event
	stated map[uuid.UUID]bool     // the events this run states
	fresh  []EventRecord          // the records of the events this run stored first
}

// recordScope is the source whose records an event's belong to: a one-off
// page's are the ones of the list that named it (the page's own row goes
// once its event is over).
func recordScope(src Source) uuid.UUID {
	if src.oneOff() {
		return *src.ParentID
	}
	return src.ID
}

func (s *service) openBook(ctx context.Context, src Source) (*recordBook, error) {
	b := &recordBook{scope: recordScope(src), known: map[string]EventRecord{}, latest: map[uuid.UUID]string{},
		stated: map[uuid.UUID]bool{}}
	recs, err := s.d.Store.SourceRecords(ctx, b.scope)
	if err != nil {
		return nil, err
	}
	for _, r := range recs {
		b.keep(r)
	}
	return b, nil
}

func (b *recordBook) keep(r EventRecord) {
	key := string(r.Key)
	b.known[key] = r
	if last, ok := b.latest[r.ImportedEventID]; !ok || !b.known[last].SeenAt.After(r.SeenAt) {
		b.latest[r.ImportedEventID] = key
	}
}

// key is the stored key of a source's record or series ID, nil for "". A post
// has one key whichever source read it: it is one post (shared_club.go).
func (b *recordBook) key(kind, id string) []byte {
	if id == "" {
		return nil
	}
	scope := b.scope.String()
	if strings.HasPrefix(id, recordPost) {
		scope = ""
	}
	sum := sha256.Sum256([]byte(kind + "|" + scope + "|" + id))
	return sum[:]
}

func (b *recordBook) recordKey(id string) []byte { return b.key("record", id) }
func (b *recordBook) seriesKey(id string) []byte { return b.key("series", id) }

// recordOf returns the record a statement ref of e starts or replaces.
func (b *recordBook) recordOf(ref recordRef, e ImportedEvent, event uuid.UUID) EventRecord {
	return EventRecord{Key: b.recordKey(ref.id), Kind: RecordCurrent, SourceID: b.scope, ImportedEventID: event,
		GroupKey: b.seriesKey(ref.series), Title: e.Title, StartsAt: e.StartsAt, EndsAt: e.EndsAt, AllDay: e.AllDay,
		LocationText: e.LocationText, Withdrawn: ref.off, SeenAt: e.LastSeenAt}
}

// ofEvent returns what the source last said of an event under any ID.
func (b *recordBook) ofEvent(id uuid.UUID) (EventRecord, bool) {
	r, ok := b.known[b.latest[id]]
	return r, ok && r.ImportedEventID == id
}

// ofPost returns the events a post of the source gave or was merged into, by ID.
func (b *recordBook) ofPost(id string) []uuid.UUID {
	var out []uuid.UUID
	for _, r := range b.known {
		if r.GroupKey != nil && bytes.Equal(r.GroupKey, b.seriesKey(recordPost+id)) {
			out = append(out, r.ImportedEventID)
		}
	}
	slices.SortFunc(out, uuid.UUID.Compare)
	return slices.Compact(out)
}

// note keeps a stored record for the rest of the run.
func (b *recordBook) note(r EventRecord, created bool) {
	b.keep(r)
	b.stated[r.ImportedEventID] = true
	if created {
		b.fresh = append(b.fresh, r)
	}
}

// recordRef is how a source names one statement of a run and how it was read.
type recordRef struct {
	id, series string // identity.go
	// model: the language model read it (text: the document it read), so a
	// change counts only as far as the text itself shows it (confirm).
	model bool
	text  string
	// off: the text speaks of a cancellation or a change (speaksOfChange); the
	// event waits for review.
	off bool
	// other: not the record the event was read from, but another one of the
	// source with its title on its day (a later post): only a time it states
	// against the known one counts, and as a doubt.
	other bool
}

// facts is a set of an event's facts.
type facts uint8

const (
	factTitle facts = 1 << iota
	factStart       // the day, the time, all day or not
	factEnd
	factPlace
	allFacts = factTitle | factStart | factEnd | factPlace
)

// names lists the facts of f (the audit's "changed").
func (f facts) names() []string {
	out := []string{}
	for _, x := range []struct {
		f    facts
		name string
	}{{factTitle, fieldTitle}, {factStart, fieldStartsAt}, {factEnd, fieldEndsAt}, {factPlace, fieldLocation}} {
		if f&x.f != 0 {
			out = append(out, x.name)
		}
	}
	return out
}

// stated is what a statement says of an event: a record's, or an event's own
// facts.
type stated struct {
	title  string
	start  time.Time
	allDay bool
	end    *time.Time
	place  *string
}

func (r EventRecord) says() stated {
	return stated{title: r.Title, start: r.StartsAt, allDay: r.AllDay, end: r.EndsAt, place: r.LocationText}
}

func (e ImportedEvent) says() stated {
	return stated{title: e.Title, start: e.StartsAt, allDay: e.AllDay, end: e.EndsAt, place: e.LocationText}
}

// differs returns the facts b states otherwise than a (a title or a place
// written with other capitals or punctuation is the same).
func (a stated) differs(b stated) facts {
	var f facts
	if textx.Slug(a.title, 0) != textx.Slug(b.title, 0) {
		f |= factTitle
	}
	if !a.start.Equal(b.start) || a.allDay != b.allDay {
		f |= factStart
	}
	if (a.end == nil) != (b.end == nil) || a.end != nil && !a.end.Equal(*b.end) {
		f |= factEnd
	}
	if !samePlace(a.place, b.place) {
		f |= factPlace
	}
	return f
}

func samePlace(a, b *string) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b || textx.Slug(*a, 0) == textx.Slug(*b, 0))
}

// sameDay reports whether two instants are on one day in loc.
func sameDay(a, b time.Time, loc *time.Location) bool {
	return a.In(loc).Format(time.DateOnly) == b.In(loc).Format(time.DateOnly)
}
