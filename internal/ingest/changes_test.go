package ingest_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/ingest"
	"koro/internal/platform/problem/problemtest"
)

// An event follows its source (BE-250, changes.go). Before BE-250 a cancelled
// event and one with another time or place stayed as first read, and one moved
// to another day was listed twice.

const jsonLDPage = "https://robotik.example.org/etkinlikler"

// calendar is an iCalendar of the test club with these VEVENTs.
func calendar(vevents ...string) ingest.Page {
	return ingest.Page{ContentType: "text/calendar", Body: []byte("BEGIN:VCALENDAR\nX-WR-CALNAME:Örnek Robotik Topluluğu\n" +
		"BEGIN:VEVENT\n" + strings.Join(vevents, "\nEND:VEVENT\nBEGIN:VEVENT\n") + "\nEND:VEVENT\nEND:VCALENDAR")}
}

func jsonLD(events ...string) ingest.Page {
	return ingest.Page{ContentType: "text/html", Body: []byte(`<html><body><h1>Örnek Robotik Topluluğu</h1>` +
		`<script type="application/ld+json">[` + strings.Join(events, ",") + `]</script></body></html>`)}
}

func ldEvent(url, title, start, place, status string) string {
	return fmt.Sprintf(`{"@type":"Event","url":%q,"name":%q,"startDate":%q,"location":%q,"eventStatus":"https://schema.org/%s"}`,
		url, title, start, place, status)
}

// next serves p at url and reads it seven hours later.
func (e *env) next(t *testing.T, url string, p ingest.Page) {
	t.Helper()
	e.fetch.Set(url, p)
	e.clk.Advance(7 * time.Hour)
	e.run(t)
}

// all describes every event, by start: title, local start, place, status
// (with its hidden reason or review reasons).
func (e *env) all(t *testing.T) []string {
	t.Helper()
	evs, err := e.store.ListEvents(t.Context(), ingest.EventFilter{}, nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		at := ev.StartsAt.Add(3 * time.Hour).Format("01-02 15:04")
		if ev.AllDay {
			at = at[:5]
		}
		st := string(ev.Status)
		if ev.HiddenReason != nil {
			st += ":" + string(*ev.HiddenReason)
		}
		if ev.Status == ingest.StatusPendingReview {
			st += ":" + strings.Join(ev.ReviewReasons, ",")
		}
		out = append(out, strings.Join([]string{ev.Title, at, deref(ev.LocationText), st}, "|"))
	}
	return out
}

func (e *env) want(t *testing.T, step string, want ...string) {
	t.Helper()
	if got := e.all(t); !slices.Equal(got, want) {
		t.Fatalf("%s:\n got %q\nwant %q", step, got, want)
	}
}

func (e *env) onlyEvent(t *testing.T) ingest.ImportedEvent {
	t.Helper()
	evs, err := e.store.ListEvents(t.Context(), ingest.EventFilter{}, nil, 10)
	if err != nil || len(evs) != 1 {
		t.Fatalf("events = %+v %v", evs, err)
	}
	return evs[0]
}

const (
	atolye       = "UID:1@k\nSUMMARY:Robotik Atölyesi\nDTSTART:20261120T150000Z\nDTEND:20261120T170000Z\nLOCATION:A Salonu"
	atolyeBefore = "Robotik Atölyesi|11-20 18:00|A Salonu|imported"
)

// TestChanges_ExactRecord: what a source's own record of a listed event says
// now is what Koro shows, from a calendar and from JSON-LD alike: a new day
// (no second event), time, place or title; a cancellation, a postponement, a
// private mark or a title that says so takes it off the public list (404), and
// the source may bring it back.
func TestChanges_ExactRecord(t *testing.T) {
	t.Parallel()
	const own = "https://robotik.example.org/e/1"
	ld := func(title, start, place, status string) ingest.Page {
		return jsonLD(ldEvent(own, title, start, place, status))
	}
	at := func(s string) string {
		return strings.Replace(atolye, "20261120T150000Z\nDTEND:20261120T170000Z", s, 1)
	}
	const gone = "Robotik Atölyesi|11-20 18:00|A Salonu|hidden:source_withdrawn"
	const cancelled = "Robotik Atölyesi|11-20 18:00|A Salonu|hidden:source_cancelled"
	for name, tc := range map[string]struct {
		url         string
		first, then ingest.Page
		want        string
	}{
		"calendar: day":                        {lumaFeed, calendar(atolye), calendar(at("20261127T150000Z")), "Robotik Atölyesi|11-27 18:00|A Salonu|imported"},
		"calendar: time":                       {lumaFeed, calendar(atolye), calendar(at("20261120T163000Z")), "Robotik Atölyesi|11-20 19:30|A Salonu|imported"},
		"calendar: all day":                    {lumaFeed, calendar(atolye), calendar(strings.Replace(at("20261120"), "DTSTART:", "DTSTART;VALUE=DATE:", 1)), "Robotik Atölyesi|11-20|A Salonu|imported"},
		"calendar: place":                      {lumaFeed, calendar(atolye), calendar(strings.Replace(atolye, "A Salonu", "B Salonu", 1)), "Robotik Atölyesi|11-20 18:00|B Salonu|imported"},
		"calendar: title":                      {lumaFeed, calendar(atolye), calendar(strings.Replace(atolye, "Atölyesi", "Atölyesi 2", 1)), "Robotik Atölyesi 2|11-20 18:00|A Salonu|imported"},
		"calendar: cancelled":                  {lumaFeed, calendar(atolye), calendar(atolye + "\nSTATUS:CANCELLED"), cancelled},
		"calendar: confidential and cancelled": {lumaFeed, calendar(atolye), calendar(atolye + "\nSTATUS:CANCELLED\nCLASS:CONFIDENTIAL"), gone},
		"calendar: title postponed":            {lumaFeed, calendar(atolye), calendar(strings.Replace(atolye, "Robotik", "[ERTELENDİ] Robotik", 1)), gone},
		"calendar: private":                    {lumaFeed, calendar(atolye), calendar(atolye + "\nCLASS:PRIVATE"), gone},
		"calendar: title off":                  {lumaFeed, calendar(atolye), calendar(strings.Replace(atolye, "Robotik", "İPTAL: Robotik", 1)), cancelled},
		"calendar: next year":                  {lumaFeed, calendar(atolye), calendar(at("20271120T150000Z")), gone},
		"json-ld: day": {jsonLDPage, ld("Robotik Atölyesi", "2026-11-20T18:00:00+03:00", "A Salonu", "EventScheduled"),
			ld("Robotik Atölyesi", "2026-11-27T18:00:00+03:00", "A Salonu", "EventRescheduled"), "Robotik Atölyesi|11-27 18:00|A Salonu|imported"},
		"json-ld: time and place": {jsonLDPage, ld("Robotik Atölyesi", "2026-11-20T18:00:00+03:00", "A Salonu", "EventScheduled"),
			ld("Robotik Atölyesi", "2026-11-20T20:00:00+03:00", "B Salonu", "EventScheduled"), "Robotik Atölyesi|11-20 20:00|B Salonu|imported"},
		"json-ld: online": {jsonLDPage, ld("Robotik Atölyesi", "2026-11-20T18:00:00+03:00", "A Salonu", "EventScheduled"),
			ld("Robotik Atölyesi", "2026-11-20T18:00:00+03:00", "A Salonu", "EventMovedOnline"), "Robotik Atölyesi|11-20 18:00|online|imported"},
		"json-ld: cancelled": {jsonLDPage, ld("Robotik Atölyesi", "2026-11-20T18:00:00+03:00", "A Salonu", "EventScheduled"),
			ld("Robotik Atölyesi", "2026-11-20T18:00:00+03:00", "A Salonu", "EventCancelled"), cancelled},
		"json-ld: day and title": {jsonLDPage, jsonLD(ldEvent("", "Robotik Atölyesi", "2026-11-20T18:00:00+03:00", "A Salonu", "EventScheduled")),
			jsonLD(ldEvent("", "İPTAL: Robotik Atölyesi", "2026-11-20T18:00:00+03:00", "A Salonu", "EventCancelled")), cancelled},
		"json-ld: rescheduled with cancellation marker": {jsonLDPage, ld("Robotik Atölyesi", "2026-11-20T18:00:00+03:00", "A Salonu", "EventScheduled"),
			ld("İPTAL: Robotik Atölyesi", "2026-11-20T18:00:00+03:00", "A Salonu", "EventRescheduled"), gone},
		"json-ld: reused URL": {jsonLDPage, ld("Robotik Atölyesi", "2026-11-20T18:00:00+03:00", "A Salonu", "EventScheduled"),
			ld("Şiir Gecesi", "2026-11-27T18:00:00+03:00", "B Salonu", "EventCancelled"), gone},
		"json-ld: conflicting signals": {jsonLDPage, ld("Robotik Atölyesi", "2026-11-20T18:00:00+03:00", "A Salonu", "EventScheduled"),
			ld("Ertelendi: Robotik Atölyesi", "2026-11-20T18:00:00+03:00", "A Salonu", "EventCancelled"), gone},
		"calendar: another edition":     {lumaFeed, calendar(atolye), calendar(strings.Replace(atolye, "Atölyesi", "Atölyesi 2", 1) + "\nSTATUS:CANCELLED"), gone},
		"calendar: reused UID":          {lumaFeed, calendar(atolye), calendar(strings.Replace(atolye, "Robotik Atölyesi", "Şiir Gecesi", 1) + "\nSTATUS:CANCELLED"), gone},
		"calendar: conflicting markers": {lumaFeed, calendar(atolye), calendar(strings.Replace(atolye, "Robotik Atölyesi", "İPTAL: Robotik Atölyesi (ertelendi)", 1)), gone},
		"json-ld: postponed": {jsonLDPage, ld("Robotik Atölyesi", "2026-11-20T18:00:00+03:00", "A Salonu", "EventScheduled"),
			ld("Robotik Atölyesi", "2026-11-20T18:00:00+03:00", "A Salonu", "EventPostponed"), gone},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, uni, club := feedEnv(t)
			in := rssSource(uni, &club, tc.url)
			if tc.url == jsonLDPage {
				in.Adapter = ingest.AdapterHTMLPage
			}
			e.source(t, in)
			e.fetch.Set(tc.url, tc.first)
			e.run(t)
			e.want(t, "first", atolyeBefore)
			id := e.onlyEvent(t).ID

			e.next(t, tc.url, tc.then)
			e.want(t, "changed", tc.want)
			ev := e.onlyEvent(t)
			if ev.ID != id || !ev.ExpiresAt.Equal(ev.End().Add(7*24*time.Hour)) {
				t.Fatalf("event = %+v", ev)
			}
			_, err := e.svc.GetImportedEvent(t.Context(), authz.Anonymous(), id)
			switch tc.want {
			case gone:
				problemtest.WantProblem(t, err, 404, "ingest.not_found")
			case cancelled:
				problemtest.WantProblem(t, err, 404, "ingest.source_cancelled")
			default:
				if err != nil {
					t.Fatalf("public read = %v", err)
				}
			}
			decision := "source_changed"
			if ev.Status == ingest.StatusHidden {
				decision = "source_withdrawn"
			}
			if got := e.decisions(); !slices.Equal(got, []string{decision}) {
				t.Fatalf("audit = %q", got)
			}

			// The same again is no change; the first version back is one.
			again := tc.then
			again.Body = append(slices.Clone(again.Body), '\n')
			e.next(t, tc.url, again)
			e.want(t, "unchanged", tc.want)
			if n := len(e.decisions()); n != 1 {
				t.Fatalf("audit after an unchanged run = %d", n)
			}
			e.next(t, tc.url, tc.first)
			e.want(t, "back", atolyeBefore)
			if restored, err := e.svc.GetImportedEvent(t.Context(), authz.Anonymous(), id); err != nil || restored.Event.ID != id {
				t.Fatalf("public read after restoration = %s, %v", restored.Event.ID, err)
			}
		})
	}
}

// decisions are the audited decisions of the sources.
func (e *env) decisions() []string {
	var out []string
	for _, a := range e.audit.All() {
		if a.SystemJob != "" && a.Action == string(authz.IngestImportedEventModerate) {
			out = append(out, a.Metadata["decision"].(string))
		}
	}
	return out
}

// TestChanges_DecisionsStand: an event an admin hid or rejected, a visitor had
// removed or the club rejected or took over keeps its state and its facts when
// the source moves, cancels or lists it again, and never comes back as a new
// event; an event an admin restored after a cancellation stays.
func TestChanges_DecisionsStand(t *testing.T) {
	t.Parallel()
	moved := calendar(strings.ReplaceAll(atolye, "20261120", "20261127"))
	doubtful := atolye + "\nSTATUS:TENTATIVE" // waits in the queue
	for name, tc := range map[string]struct {
		first  string
		decide func(t *testing.T, e *env, club, id uuid.UUID) error
	}{
		"hidden by an admin": {atolye, func(t *testing.T, e *env, _, id uuid.UUID) error {
			_, err := e.svc.AdminSetEventStatus(t.Context(), admin(t), id, ingest.StatusHidden)
			return err
		}},
		"rejected by an admin": {doubtful, func(t *testing.T, e *env, _, id uuid.UUID) error {
			_, err := e.svc.AdminRejectImportedEvent(t.Context(), admin(t), id, ingest.RejectNotAnEvent)
			return err
		}},
		"reported as cancelled": {atolye, func(t *testing.T, e *env, _, id uuid.UUID) error {
			return e.svc.RequestRemoval(t.Context(), authz.Anonymous(), id, ingest.RemovalCancelled)
		}},
		"removed on request": {atolye, func(t *testing.T, e *env, _, id uuid.UUID) error {
			return e.svc.RequestRemoval(t.Context(), authz.Anonymous(), id, ingest.RemovalIncorrect)
		}},
		"rejected by the club": {atolye, func(t *testing.T, e *env, club, id uuid.UUID) error {
			return e.svc.RejectSuggestion(t.Context(), clubAdmin(club), club, id)
		}},
		"made the club's own": {atolye, func(t *testing.T, e *env, club, id uuid.UUID) error {
			_, err := e.svc.PromoteSuggestion(t.Context(), clubAdmin(club), club, id)
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, uni, club := feedEnv(t)
			e.source(t, rssSource(uni, &club, lumaFeed))
			e.fetch.Set(lumaFeed, calendar(tc.first))
			e.run(t)
			if err := tc.decide(t, e, club, e.onlyEvent(t).ID); err != nil {
				t.Fatal(err)
			}
			before := e.all(t)
			e.next(t, lumaFeed, moved)
			e.want(t, "moved", before...)
			e.next(t, lumaFeed, calendar(atolye+"\nSTATUS:CANCELLED"))
			e.want(t, "cancelled", before...)
			_, err := e.svc.GetImportedEvent(t.Context(), authz.Anonymous(), e.onlyEvent(t).ID)
			problemtest.WantProblem(t, err, 404, "ingest.not_found")
			e.next(t, lumaFeed, moved)
			e.want(t, "listed again", before...)
			if d := e.decisions(); len(d) != 0 {
				t.Fatalf("the source changed a decided event: %q", d)
			}
		})
	}

	cancelled := atolye + "\nSTATUS:CANCELLED"
	start := func(t *testing.T) (*env, uuid.UUID) {
		e, uni, club := feedEnv(t)
		e.source(t, rssSource(uni, &club, lumaFeed))
		e.fetch.Set(lumaFeed, calendar(atolye))
		e.run(t)
		id := e.onlyEvent(t).ID
		e.next(t, lumaFeed, calendar(cancelled))
		return e, id
	}
	t.Run("restored by an admin", func(t *testing.T) {
		t.Parallel()
		e, id := start(t)
		if _, err := e.svc.AdminSetEventStatus(t.Context(), admin(t), id, ingest.StatusImported); err != nil {
			t.Fatal(err)
		}
		e.next(t, lumaFeed, calendar(cancelled, "UID:2@k\nSUMMARY:Başka Bir Buluşma\nDTSTART:20261125T150000Z"))
		if ev, _ := e.store.GetEvent(t.Context(), id); ev.Status != ingest.StatusImported {
			t.Fatalf("the next run undid the admin's restore: %+v", ev)
		}
	})
	t.Run("hidden by an admin after its source", func(t *testing.T) {
		t.Parallel()
		e, id := start(t)
		if _, err := e.svc.AdminSetEventStatus(t.Context(), admin(t), id, ingest.StatusHidden); err != nil {
			t.Fatal(err)
		}
		e.next(t, lumaFeed, calendar(atolye))
		e.want(t, "listed again", "Robotik Atölyesi|11-20 18:00|A Salonu|hidden:admin")
	})
}

// TestChanges_AbsenceIsNotCancellation: an event missing from its source, a
// source that fails, a title that only speaks of cancelling and an event that
// is over change nothing.
func TestChanges_AbsenceIsNotCancellation(t *testing.T) {
	t.Parallel()
	e, uni, club := feedEnv(t)
	e.source(t, rssSource(uni, &club, lumaFeed))
	culture := "UID:3@k\nSUMMARY:İptal Kültürü Paneli\nDTSTART:20261121T150000Z\nLOCATION:C Salonu"
	e.fetch.Set(lumaFeed, calendar(atolye, culture))
	e.run(t)
	want := []string{atolyeBefore, "İptal Kültürü Paneli|11-21 18:00|C Salonu|imported"}
	e.want(t, "first", want...)
	e.next(t, lumaFeed, calendar("UID:9@k\nSUMMARY:Geçmiş\nDTSTART:20200101T150000Z"))
	e.want(t, "missing", want...)
	e.next(t, lumaFeed, ingest.Page{Status: 503, ContentType: "text/calendar"})
	e.next(t, lumaFeed, ingest.Page{ContentType: "text/calendar", Body: []byte("BEGIN:VCALENDAR\nEND:VCALENDAR")})
	e.want(t, "failed and empty", want...)
	e.clk.Advance(9 * 24 * time.Hour) // 20 November is over
	e.next(t, lumaFeed, calendar(atolye+"\nSTATUS:CANCELLED", culture))
	e.want(t, "cancelled when over", want...)
	// The address or the ID of an event that is over may serve the next one.
	e.next(t, lumaFeed, calendar(strings.ReplaceAll(atolye, "20261120", "20261220")))
	e.want(t, "used again", append(want, "Robotik Atölyesi|12-20 18:00|A Salonu|imported")...)
}

// TestChanges_Series: a series read whole names its occurrences: the one that
// is excluded, cancelled or moved on its own, the ones after an earlier end
// and the ones of an hour it left go or move; the others stay, and so do the
// ones of a rule that cannot be read whole.
func TestChanges_Series(t *testing.T) {
	t.Parallel()
	const head = "UID:s@k\nSUMMARY:Haftalık Buluşma\nLOCATION:A Salonu\n"
	const series = head + "DTSTART;TZID=Europe/Istanbul:20261112T180000\nRRULE:FREQ=WEEKLY;COUNT=4"
	const own = head + "RECURRENCE-ID;TZID=Europe/Istanbul:20261119T180000\n"
	day := func(d, st string) string { return "Haftalık Buluşma|" + d + "|A Salonu|" + st }
	const off = "hidden:source_withdrawn"
	const cancelled = "hidden:source_cancelled"
	all := []string{day("11-12 18:00", "imported"), day("11-19 18:00", "imported"), day("11-26 18:00", "imported"), day("12-03 18:00", "imported")}
	oneGone := []string{all[0], day("11-19 18:00", off), all[2], all[3]}
	for name, tc := range map[string]struct {
		then []string
		want []string
	}{
		"excluded":      {[]string{series + "\nEXDATE;TZID=Europe/Istanbul:20261119T180000"}, oneGone},
		"cancelled":     {[]string{series, own + "DTSTART;TZID=Europe/Istanbul:20261119T180000\nSTATUS:CANCELLED"}, []string{all[0], day("11-19 18:00", cancelled), all[2], all[3]}},
		"moved":         {[]string{series, own + "DTSTART;TZID=Europe/Istanbul:20261120T190000"}, []string{all[0], day("11-20 19:00", "imported"), all[2], all[3]}},
		"ends earlier":  {[]string{strings.Replace(series, "COUNT=4", "UNTIL=20261119T235959Z", 1)}, []string{all[0], all[1], day("11-26 18:00", off), day("12-03 18:00", off)}},
		"another hour":  {[]string{strings.Replace(series, "T180000", "T190000", 1)}, []string{day("11-12 19:00", "imported"), day("11-19 19:00", "imported"), day("11-26 19:00", "imported"), day("12-03 19:00", "imported")}},
		"all cancelled": {[]string{series + "\nSTATUS:CANCELLED"}, []string{day("11-12 18:00", cancelled), day("11-19 18:00", cancelled), day("11-26 18:00", cancelled), day("12-03 18:00", cancelled)}},

		"private series with a cancelled exception": {[]string{series + "\nCLASS:PRIVATE", own + "DTSTART;TZID=Europe/Istanbul:20261119T180000\nSTATUS:CANCELLED"},
			[]string{day("11-12 18:00", off), day("11-19 18:00", off), day("11-26 18:00", off), day("12-03 18:00", off)}},
		"a rule not known":              {[]string{strings.Replace(series, "COUNT=4", "BYSETPOS=1", 1)}, all},
		"an unread exception":           {[]string{series + "\nEXDATE;TZID=Uydurma:20261119T180000"}, all},
		"an occurrence nobody can read": {[]string{series, "UID:s@k\nRECURRENCE-ID;TZID=Europe/Istanbul:20261119T180000"}, all},
		"split in two": {[]string{strings.Replace(series, "COUNT=4", "UNTIL=20261120T000000Z", 1),
			strings.NewReplacer("UID:s@k", "UID:s2@k", "20261112T18", "20261126T19", "COUNT=4", "COUNT=2").Replace(series)},
			[]string{all[0], all[1], day("11-26 19:00", "imported"), day("12-03 19:00", "imported")}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, uni, club := feedEnv(t)
			e.source(t, rssSource(uni, &club, lumaFeed))
			e.fetch.Set(lumaFeed, calendar(series))
			e.run(t)
			e.want(t, "first", all...)
			e.next(t, lumaFeed, calendar(tc.then...))
			e.want(t, "changed", tc.want...)
		})
	}
}

// TestChanges_SeriesBeyondTheRun: an occurrence beyond the ones a run takes is
// not gone, and neither is an event that began before the window and goes on.
func TestChanges_SeriesBeyondTheRun(t *testing.T) {
	t.Parallel()
	e, uni, club := feedEnv(t)
	e.source(t, rssSource(uni, &club, lumaFeed))
	const weekly = "UID:s@k\nSUMMARY:Haftalık Buluşma\nDTSTART;TZID=Europe/Istanbul:20261112T180000\nRRULE:FREQ=WEEKLY"
	const camp = "UID:c@k\nSUMMARY:Uzun Kamp\nDTSTART;VALUE=DATE:20261112\nDTEND;VALUE=DATE:20261126"
	e.fetch.Set(lumaFeed, calendar(weekly, camp))
	e.run(t)
	first := e.all(t)
	if len(first) != 13 {
		t.Fatalf("events = %q", first)
	}
	extra := "\nRDATE;TZID=Europe/Istanbul:20261113T180000,20261114T180000,20261115T180000"
	e.next(t, lumaFeed, calendar(weekly+extra, camp))
	if got := e.all(t); len(got) != 16 || strings.Contains(strings.Join(got, " "), "hidden") {
		t.Fatalf("with three more days = %q", got)
	}
	e.clk.Advance(6 * 24 * time.Hour) // the camp began six days ago
	e.next(t, lumaFeed, calendar(weekly+extra, camp+"\nX-N:1"))
	for _, ev := range e.all(t) {
		if !strings.HasSuffix(ev, "|imported") {
			t.Errorf("gone: %q", ev)
		}
	}
}

// TestChanges_DoubtWaitsForReview: a new date the source states with a doubt
// takes the event off the public list, with the new facts, until an admin
// decides; a page that reads like spam changes nothing; a club that became
// special holds a change back, unless an admin approved the event despite it.
func TestChanges_DoubtWaitsForReview(t *testing.T) {
	t.Parallel()
	e, uni, club := feedEnv(t)
	e.source(t, rssSource(uni, &club, lumaFeed))
	e.fetch.Set(lumaFeed, calendar(atolye))
	e.run(t)
	later := strings.ReplaceAll(atolye, "20261120", "20261127")
	e.next(t, lumaFeed, calendar(later+"\nCATEGORIES:bahis\\, casino"))
	e.want(t, "a spam page", atolyeBefore)
	e.next(t, lumaFeed, calendar(atolye+"\nSTATUS:CANCELLED\nCATEGORIES:bahis\\, casino"))
	e.want(t, "a spam page's cancellation", atolyeBefore)
	e.next(t, lumaFeed, calendar(atolye+"\nSTATUS:TENTATIVE"))
	e.want(t, "a doubt without a change", atolyeBefore)
	e.next(t, lumaFeed, calendar(later+"\nSTATUS:TENTATIVE"))
	e.want(t, "a doubtful day", "Robotik Atölyesi|11-27 18:00|A Salonu|pending_review:low_confidence,source_changed")
	id := e.onlyEvent(t).ID
	if _, err := e.svc.AdminApproveImportedEvent(t.Context(), admin(t), id); err != nil {
		t.Fatal(err)
	}
	e.next(t, lumaFeed, calendar(later+"\nSTATUS:TENTATIVE\nX-N:1"))
	e.want(t, "after the approval", "Robotik Atölyesi|11-27 18:00|A Salonu|imported")
	if !hasCounter(e.mod.Counters(), "items", "event_held", 1) {
		t.Fatalf("counters = %+v", e.mod.Counters())
	}

	dc, err := e.dirMem.GetClub(t.Context(), club)
	if err != nil {
		t.Fatal(err)
	}
	reason, since := directory.SensitiveReason("other"), t0
	dc.IsSensitive, dc.SensitiveReason, dc.SensitivitySetAt = true, &reason, &since
	if _, err := e.dirMem.UpdateClub(t.Context(), dc); err != nil {
		t.Fatal(err)
	}
	at := func(clock string) ingest.Page {
		return calendar(strings.Replace(later, "T150000Z", "T"+clock+"00Z", 1))
	}
	e.next(t, lumaFeed, at("1530"))
	e.want(t, "a special club", "Robotik Atölyesi|11-27 18:30|A Salonu|pending_review:sensitive_club,source_changed")
	if _, err := e.svc.AdminApproveImportedEvent(t.Context(), admin(t), id); err != nil {
		t.Fatal(err)
	}
	e.next(t, lumaFeed, at("1600"))
	e.want(t, "a special club's approved event", "Robotik Atölyesi|11-27 19:00|A Salonu|imported")
	_, err = e.svc.AdminApproveImportedEvent(t.Context(), admin(t), id)
	problemtest.WantErr(t, err, ingest.ErrInvalidState)
}

// TestChanges_AcrossSources: the calendar corrects the event a page gave
// first and becomes its source; a source that still names the old day adds
// nothing; an event moved onto one Koro lists already leaves one of them; a
// cancelled event made anew under another ID is one event.
func TestChanges_AcrossSources(t *testing.T) {
	t.Parallel()
	e, uni, club := feedEnv(t)
	ctx := t.Context()
	site := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage, URL: jsonLDPage,
		UniversityID: uni, ClubOrgID: &club, Label: "Örnek Robotik Topluluğu"})
	ld := ldEvent("", "Robotik Atölyesi", "2026-11-20T18:00:00+03:00", "", "EventScheduled")
	e.fetch.Set(site.URL, jsonLD(ld))
	e.run(t)
	first := e.onlyEvent(t)
	cal := e.source(t, rssSource(uni, &club, lumaFeed))
	e.next(t, lumaFeed, calendar(atolye))
	e.want(t, "completed", atolyeBefore)
	e.next(t, lumaFeed, calendar(strings.ReplaceAll(atolye, "20261120", "20261127")))
	e.want(t, "moved", "Robotik Atölyesi|11-27 18:00|A Salonu|imported")
	ev := e.onlyEvent(t)
	if ev.ID != first.ID || *ev.SourceID != cal.ID || ev.SourceURL != lumaFeed {
		t.Fatalf("source = %+v", ev)
	}
	if srcs, _ := e.store.ListEventSources(ctx, ev.ID); !slices.ContainsFunc(srcs, func(s ingest.ImportedEventSource) bool {
		return s.SourceID == site.ID
	}) {
		t.Fatalf("the first source is lost: %+v", srcs)
	}
	e.next(t, site.URL, jsonLD(ld+" "))
	e.want(t, "the old day again", "Robotik Atölyesi|11-27 18:00|A Salonu|imported")
	third := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage,
		URL: "https://duyuru.example.org/", UniversityID: uni, ClubOrgID: &club, Label: "Örnek Robotik Topluluğu"})
	e.next(t, third.URL, jsonLD(ld))
	e.want(t, "a source read first after the move", "Robotik Atölyesi|11-27 18:00|A Salonu|imported")

	// Another event of the calendar moves onto the same day and title.
	second := strings.NewReplacer("UID:1@k", "UID:2@k", "20261120", "20261204").Replace(atolye)
	e.next(t, lumaFeed, calendar(strings.ReplaceAll(atolye, "20261120", "20261127"), second))
	e.want(t, "two", "Robotik Atölyesi|11-27 18:00|A Salonu|imported", "Robotik Atölyesi|12-04 18:00|A Salonu|imported")
	e.next(t, lumaFeed, calendar(strings.NewReplacer("UID:1@k", "UID:2@k", "20261120", "20261127").Replace(atolye)))
	e.want(t, "moved onto the other", "Robotik Atölyesi|11-27 18:00|A Salonu|imported",
		"Robotik Atölyesi|12-04 18:00|A Salonu|hidden:source_withdrawn")

	// The calendar that moved it may hold another one on the old day.
	e, uni, club = feedEnv(t)
	e.source(t, rssSource(uni, &club, lumaFeed))
	e.fetch.Set(lumaFeed, calendar(atolye))
	e.run(t)
	moved := strings.ReplaceAll(atolye, "20261120", "20261127")
	e.next(t, lumaFeed, calendar(moved))
	e.next(t, lumaFeed, calendar(moved, strings.Replace(atolye, "UID:1@k", "UID:5@k", 1)))
	e.want(t, "another on the old day", atolyeBefore, "Robotik Atölyesi|11-27 18:00|A Salonu|imported")

	e, uni, club = feedEnv(t)
	e.source(t, rssSource(uni, &club, lumaFeed))
	e.fetch.Set(lumaFeed, calendar(atolye))
	e.run(t)
	e.next(t, lumaFeed, calendar(atolye+"\nSTATUS:CANCELLED"))
	e.next(t, lumaFeed, calendar(atolye+"\nSTATUS:CANCELLED", strings.Replace(atolye, "UID:1@k", "UID:7@k", 1)))
	e.want(t, "made anew", atolyeBefore)
}

// TestChanges_WithoutAnIdentifier: a list that gives its events no identifier
// knows them by day and title: the time and the place follow it, its
// cancellation mark hides; another day is a new event, and the old one waits
// for review only when it may be the one that moved.
func TestChanges_WithoutAnIdentifier(t *testing.T) {
	t.Parallel()
	kim := func(lines ...string) ingest.Page {
		return ingest.Page{ContentType: "text/html", Body: []byte("<main><p>" + strings.Join(lines, "</p><p>") + "</p></main>")}
	}
	const film = `20 KASIM 2026 18:00-20:00 / ETKİNLİK: "FİLM GÖSTERİMİ" / YER: U-2`
	const before = "FİLM GÖSTERİMİ|11-20 18:00|U-2|imported"
	for name, tc := range map[string]struct {
		then []string
		want []string
	}{
		"time and place": {[]string{strings.NewReplacer("18:00-20:00", "19:00-21:00", "U-2", "U-3").Replace(film)}, []string{"FİLM GÖSTERİMİ|11-20 19:00|U-3|imported"}},
		"cancelled":      {[]string{strings.Replace(film, `GÖSTERİMİ"`, `GÖSTERİMİ (İPTAL)"`, 1)}, []string{"FİLM GÖSTERİMİ|11-20 18:00|U-2|hidden:source_cancelled"}},
		"another day": {[]string{strings.Replace(film, "20 KASIM", "27 KASIM", 1)}, []string{
			"FİLM GÖSTERİMİ|11-20 18:00|U-2|pending_review:source_changed", "FİLM GÖSTERİMİ|11-27 18:00|U-2|imported"}},
		"one more day": {[]string{film, strings.Replace(film, "20 KASIM", "27 KASIM", 1)}, []string{before, "FİLM GÖSTERİMİ|11-27 18:00|U-2|imported"}},
		"gone, another event": {[]string{strings.NewReplacer("20 KASIM", "27 KASIM", "FİLM GÖSTERİMİ", "ŞİİR DİNLETİSİ").Replace(film)},
			[]string{before, "ŞİİR DİNLETİSİ|11-27 18:00|U-2|imported"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, uni, _ := feedEnv(t)
			e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage, URL: metuEvents, UniversityID: uni})
			e.fetch.Set(metuEvents, kim(film))
			e.run(t)
			e.want(t, "first", before)
			e.next(t, metuEvents, kim(tc.then...))
			e.want(t, "changed", tc.want...)
		})
	}
}

// TestChanges_RecurringTitle: a title the list states on several days says
// nothing of the day that left it.
func TestChanges_RecurringTitle(t *testing.T) {
	t.Parallel()
	list := func(days ...string) ingest.Page {
		var b strings.Builder
		for _, d := range days {
			b.WriteString("<p>" + d + ` 2026 18:00-20:00 / ETKİNLİK: "FİLM GÖSTERİMİ" / YER: U-2</p>`)
		}
		return ingest.Page{ContentType: "text/html", Body: []byte("<main>" + b.String() + "</main>")}
	}
	e, uni, _ := feedEnv(t)
	e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage, URL: metuEvents, UniversityID: uni})
	e.fetch.Set(metuEvents, list("20 KASIM", "27 KASIM"))
	e.run(t)
	e.next(t, metuEvents, list("27 KASIM", "4 ARALIK"))
	e.want(t, "the next week's list", "FİLM GÖSTERİMİ|11-20 18:00|U-2|imported", "FİLM GÖSTERİMİ|11-27 18:00|U-2|imported",
		"FİLM GÖSTERİMİ|12-04 18:00|U-2|imported")
}

// TestChanges_ModelReading: a page the language model reads changes an event
// only as far as its text shows the change: a time the quote writes instead of
// the old one; a quote without the new time or with a word of a cancellation
// sends it to review; other words for the place or a missed time change
// nothing.
func TestChanges_ModelReading(t *testing.T) {
	t.Parallel()
	const first = "Satranç Turnuvası 21 Kasım 2026 14:00 Kantin"
	const before = "Satranç Turnuvası|11-21 14:00|Kantin|imported"
	for name, tc := range map[string]struct {
		text                      string
		date, clock, place, quote string
		want                      []string
	}{
		"the time": {"Satranç Turnuvası 21 Kasım 2026 16:00 Kantin", "2026-11-21", "16:00", "Kantin", "",
			[]string{"Satranç Turnuvası|11-21 16:00|Kantin|imported"}},
		"the place": {"Satranç Turnuvası 21 Kasım 2026 14:00 Kütüphane", "2026-11-21", "14:00", "Kütüphane", "",
			[]string{"Satranç Turnuvası|11-21 14:00|Kütüphane|imported"}},
		"other words for the place": {first + " (zemin kat)", "2026-11-21", "14:00", "Kantin (zemin kat)", "", []string{before}},
		"a missed time":             {first + " Bekleriz", "2026-11-21", "", "Kantin", "", []string{before}},
		"a time the quote does not write": {"Satranç Turnuvası 21 Kasım 2026. Kapılar 13:30, başlama 14:00. Kantin", "2026-11-21", "13:30", "Kantin",
			"Satranç Turnuvası 21 Kasım 2026", []string{"Satranç Turnuvası|11-21 13:30|Kantin|pending_review:source_changed"}},
		"cancelled": {"Satranç Turnuvası 21 Kasım 2026 14:00 Kantin iptal edildi", "2026-11-21", "14:00", "Kantin", "",
			[]string{"Satranç Turnuvası|11-21 14:00|Kantin|pending_review:source_changed"}},
		"another day": {"Satranç Turnuvası 28 Kasım 2026 14:00 Kantin", "2026-11-28", "14:00", "Kantin", "",
			[]string{"Satranç Turnuvası|11-21 14:00|Kantin|pending_review:source_changed", "Satranç Turnuvası|11-28 14:00|Kantin|imported"}},
		"an event the model missed": {first + " — Satranç Turnuvası 28 Kasım 2026 14:00 Kantin", "2026-11-28", "14:00", "Kantin",
			"Satranç Turnuvası 28 Kasım 2026 14:00 Kantin", []string{before, "Satranç Turnuvası|11-28 14:00|Kantin|imported"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, ingest.Config{})
			uni := e.university(t, "ORNEK250", "Örnek Üniversitesi", "ornek250.example.org")
			read := func(text, date, clock, place, quote string) ingest.Page {
				if quote == "" {
					quote = text
				}
				e.ext.script = func(ingest.ExtractRequest) (ingest.Extraction, error) {
					return ingest.Extraction{Candidates: []ingest.Candidate{{Title: "Satranç Turnuvası", StartDate: date, StartTime: clock,
						YearStated: true, Location: place, Evidence: quote, Confidence: 0.95}}}, nil
				}
				return ingest.Page{ContentType: "text/html", Body: []byte("<main><p>" + text + "</p></main>")}
			}
			e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage, URL: proseEvents, UniversityID: uni.ID})
			e.fetch.Set(proseEvents, read(first, "2026-11-21", "14:00", "Kantin", ""))
			e.run(t)
			e.want(t, "first", before)
			e.next(t, proseEvents, read(tc.text, tc.date, tc.clock, tc.place, tc.quote))
			e.want(t, "changed", tc.want...)
		})
	}
}

// TestChanges_SocialPosts: an edited caption changes the post's own event; a
// later post that speaks of a cancellation or a new date sends the event to
// review, another post's other time too; a reminder changes nothing. The
// poster of the old day goes with it.
func TestChanges_SocialPosts(t *testing.T) {
	t.Parallel()
	const before = "Yapay Zekâ Atölyesi|11-14 18:00|B-201|imported"
	read := func(caption, date, clock string) (string, func(ingest.DraftRequest) ([]ingest.DraftCandidate, error)) {
		return caption, func(ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
			c := workshop(0.95)
			c.StartDate, c.StartTime, c.Evidence = date, clock, strings.TrimSpace(strings.SplitN(caption, "!", 2)[0])
			return []ingest.DraftCandidate{c}, nil
		}
	}
	for name, tc := range map[string]struct {
		code, caption, date, clock string
		want                       []string
		poster                     bool // the old poster stays
	}{
		"edited to another day": {"P1", "Yapay Zekâ Atölyesi 15 Kasım 2026 18:00'de B-201'de! Kayıt açık.", "2026-11-15", "18:00",
			[]string{"Yapay Zekâ Atölyesi|11-15 18:00|B-201|imported"}, false},
		"edited, both days written": {"P1", "Yapay Zekâ Atölyesi 15 Kasım 2026 18:00'de B-201'de! 14 Kasım değil.", "2026-11-15", "18:00",
			[]string{"Yapay Zekâ Atölyesi|11-15 18:00|B-201|pending_review:source_changed"}, false},
		"edited to cancelled": {"P1", "İPTAL: Yapay Zekâ Atölyesi 14 Kasım 2026 18:00'de B-201'de!", "2026-11-14", "18:00",
			[]string{"Yapay Zekâ Atölyesi|11-14 18:00|B-201|pending_review:source_changed"}, true},
		"a post that cancels it": {"P2", "Yapay Zekâ Atölyesi 14 Kasım 2026 18:00'de B-201'de! Ne yazık ki iptal edilmiştir.", "2026-11-14", "18:00",
			[]string{"Yapay Zekâ Atölyesi|11-14 18:00|B-201|pending_review:source_changed"}, true},
		"a post that postpones it": {"P2", "Yapay Zekâ Atölyesi 21 Kasım 2026 18:00'de B-201'de! 14 Kasım'daki ertelendi.", "2026-11-21", "18:00",
			[]string{"Yapay Zekâ Atölyesi|11-14 18:00|B-201|pending_review:source_changed",
				"Yapay Zekâ Atölyesi|11-21 18:00|B-201|pending_review:source_changed"}, true},
		"a post with another time": {"P2", "Yapay Zekâ Atölyesi 14 Kasım 2026 19:00'da B-201'de!", "2026-11-14", "19:00",
			[]string{"Yapay Zekâ Atölyesi|11-14 19:00|B-201|pending_review:source_changed"}, false},
		"a reminder": {"P2", "Yapay Zekâ Atölyesi 14 Kasım 2026'da B-201'de! Kaydınızı iptal edebilirsiniz.", "2026-11-14", "", []string{before}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPosterEnv(t, ingest.Config{})
			caption, script := read("Yapay Zekâ Atölyesi 14 Kasım 2026 18:00'de B-201'de! Herkes davetli.", "2026-11-14", "18:00")
			p.setScript(script)
			post := igPost("P1", t0.Add(-time.Hour), caption)
			post.ImageURLs = []string{p.img}
			p.feed.SetAccount("robotik", ingest.AccountOK, post)
			p.poll(t)
			p.want(t, "first", before)
			old := p.posterOf(t, p.only(t))

			caption, script = read(tc.caption, tc.date, tc.clock)
			p.setScript(script)
			then := igPost(tc.code, t0, caption)
			then.Pinned = true // read again past the cursor
			if tc.code == "P1" {
				then.PostedAt, then.ImageURLs = post.PostedAt, post.ImageURLs
			}
			p.feed.SetAccount("robotik", ingest.AccountOK, then)
			p.clk.Advance(7 * time.Hour)
			p.poll(t)
			p.want(t, "changed", tc.want...)
			if ev := p.events(t)[0]; tc.poster != (ev.ImageFileID != nil) {
				t.Fatalf("poster = %v, want kept %v", ev.ImageFileID, tc.poster)
			}
			if !tc.poster {
				p.gone(t, old.ID)
			}
		})
	}
}

// TestChanges_EventPageIsReadAgain: the page of a listed event is read again
// the next day: its cancellation hides the event, its new date moves it.
func TestChanges_EventPageIsReadAgain(t *testing.T) {
	t.Parallel()
	e, uni, _ := feedEnv(t)
	const page = "https://takvim.example.org/etkinlik/1"
	sm := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterSitemap, URL: "https://takvim.example.org/sitemap.xml", UniversityID: uni})
	e.fetch.Set(sm.URL, ingest.Page{ContentType: "text/xml", Body: []byte("<urlset><url><loc>" + page + "</loc></url></urlset>")})
	detail := func(title, date string) ingest.Page {
		return ingest.Page{ContentType: "text/html", Body: []byte("<h1>" + title + "</h1><main><p>Tarih: " + date + "</p><p>Saat: 19:30</p><p>Yer: A Salonu</p></main>")}
	}
	e.fetch.Set(page, detail("Kış Konseri", "2 Aralık 2026"))
	e.run(t)
	e.run(t)
	e.want(t, "first", "Kış Konseri|12-02 19:30|A Salonu|imported")
	again := func(p ingest.Page) {
		e.fetch.Set(page, p)
		e.clk.Advance(25 * time.Hour)
		e.run(t)
		e.run(t)
	}
	again(detail("Kış Konseri", "9 Aralık 2026"))
	e.want(t, "moved", "Kış Konseri|12-09 19:30|A Salonu|imported")
	again(detail("[ERTELENDİ] Kış Konseri", "9 Aralık 2026"))
	e.want(t, "postponed", "Kış Konseri|12-09 19:30|A Salonu|hidden:source_withdrawn")
	again(detail("Kış Konseri", "16 Aralık 2026"))
	e.want(t, "a new date", "Kış Konseri|12-16 19:30|A Salonu|imported")
}
