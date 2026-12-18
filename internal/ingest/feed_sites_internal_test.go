package ingest

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

const testChannel = "UCabcdefghijklmnopqrst-_"

// feedNow is the fetch of these tests: 2026-11-11 12:00 in Istanbul.
var feedNow = time.Date(2026, 11, 11, 9, 0, 0, 0, time.UTC)

func readFeed(t *testing.T, name, url, contentType string) Parsed {
	t.Helper()
	p := fixture(t, name, url, contentType)
	p.At = feedNow
	out, err := rssAdapter{}.Parse(t.Context(), Source{}, p)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestFeedSourceURL (BE-225): the address a feed is stored with: webcal is
// https, a platform's public feed is canonical; a person's feed, a page that
// is no feed and YouTube outside its channel feeds are refused.
func TestFeedSourceURL(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"webcal://kulup.example.org/takvim.ics":                         "https://kulup.example.org/takvim.ics",
		"https://kulup.example.org/feed":                                "https://kulup.example.org/feed",
		"webcal://api.lu.ma/ics/get?entity=calendar&id=cal-AbC1":        "https://api.lu.ma/ics/get?entity=calendar&id=cal-AbC1",
		"https://api2.luma.com/ics/get?id=cal-AbC1&entity=calendar&x=1": "https://api2.luma.com/ics/get?entity=calendar&id=cal-AbC1",
		"webcal://www.meetup.com/tr-TR/Ornek-Grup/events/ical/":         "https://www.meetup.com/ornek-grup/events/ical/",
		"https://www.youtube.com/feeds/videos.xml?channel_id=" + testChannel: "https://www.youtube.com/feeds/videos.xml?channel_id=" +
			testChannel,
		// BE-270: a channel's page (and its tabs, on any of YouTube's hosts)
		// is its feed.
		"https://www.youtube.com/channel/" + testChannel:                    "https://www.youtube.com/feeds/videos.xml?channel_id=" + testChannel,
		"https://youtube.com/channel/" + testChannel + "/videos?view=0#top": "https://www.youtube.com/feeds/videos.xml?channel_id=" + testChannel,
		"https://m.youtube.com/channel/" + testChannel + "/":                "https://www.youtube.com/feeds/videos.xml?channel_id=" + testChannel,
	} {
		if got, err := feedSourceURL(raw); err != nil || got != want {
			t.Errorf("feedSourceURL(%q) = %q %v, want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{
		"https://api.lu.ma/ics/get?entity=user&id=usr-AbC1", // what a person attends
		"https://api.lu.ma/ics/get?entity=user&id=cal-AbC1",
		"https://luma.com/ornek-takvim",
		"https://www.meetup.com/events/ical/12345/anahtar/going", // a member's own
		"https://www.meetup.com/ornek-grup/",
		"https://user:pw@www.meetup.com/ornek-grup/events/ical/",
		"https://www.meetup.com:8443/ornek-grup/events/ical/",
		"https://www.youtube.com/@ornek", // a handle: channelFeedURL asks the VideoFeed
		"https://user:pw@www.youtube.com/@ornek", "https://www.youtube.com:8443/@ornek", "http://www.youtube.com/@ornek",
		"https://www.youtube.com/channel/UCkisa", "https://www.youtube.com/channel/" + testChannel + "/videos/x",
		"http://www.youtube.com/channel/" + testChannel, "https://user:pw@www.youtube.com/channel/" + testChannel,
		"https://www.youtube.com:8443/channel/" + testChannel,
		"https://www.youtube.com/feeds/videos.xml?channel_id=x", "https://www.youtube.com/robots.txt",
	} {
		if got, err := feedSourceURL(raw); !errors.Is(err, ErrBlocked) {
			t.Errorf("feedSourceURL(%q) = %q %v, want ErrBlocked", raw, got, err)
		}
	}
	// The guard opens for nothing else of YouTube.
	for _, raw := range []string{"https://www.youtube.com/watch?v=ornek000001", "http://www.youtube.com/robots.txt",
		"https://m.youtube.com/robots.txt", "https://www.youtube.com/feeds/videos.xml", "https://www.youtube.com/"} {
		if _, _, err := ParseSourceURL(raw); !errors.Is(err, ErrBlocked) {
			t.Errorf("ParseSourceURL(%q) = %v, want ErrBlocked", raw, err)
		}
	}
	if _, _, err := ParseSourceURL("https://www.youtube.com/robots.txt"); err != nil {
		t.Errorf("YouTube's robots.txt must be readable: %v", err)
	}
	for raw, want := range map[string]string{
		"https://www.meetup.com/Ornek-Grup/events/123/": "meetup/ornek-grup", "https://lu.ma/Ornek": "luma/ornek",
		"https://api.lu.ma/ics/get?entity=calendar&id=cal-AbC1": "luma/cal-abc1",
		"https://www.youtube.com/channel/" + testChannel:        "youtube/" + strings.ToLower(testChannel),
		"https://notmeetup.com/ornek":                           "/", "https://www.meetup.com/": "meetup/",
		"https://www.meetup.com/events/ical/12345/anahtar/going": "meetup/",
	} {
		if p, h, _ := feedAccountOf(raw); string(p)+"/"+h != want {
			t.Errorf("feedAccountOf(%q) = %s/%s, want %s", raw, p, h, want)
		}
	}
}

// TestICal_PlatformCalendar (BE-225): a Luma calendar: the event's page (on
// another host than the calendar) without the guest's key, DURATION, an
// online place without its join link, a hidden address, a tentative event
// held by its confidence; a private event, the past, a person, an alarm's
// title and the description's text are not read.
func TestICal_PlatformCalendar(t *testing.T) {
	t.Parallel()
	const feed = "https://api.lu.ma/ics/get?entity=calendar&id=cal-Ornek"
	p := readFeed(t, "luma_calendar.ics", feed, "text/calendar")
	if got := titles(p); !slices.Equal(got, []string{"Robotik Atölyesi: İlk Adım", "Çevrim İçi Tanışma", "Adresi Gizli Buluşma"}) {
		t.Fatalf("titles = %q", got)
	}
	if !p.Quiet || p.Rolling {
		t.Fatalf("quiet %v rolling %v", p.Quiet, p.Rolling)
	}
	ws, online, hidden := p.Events[0], p.Events[1], p.Events[2]
	if ws.StartDate != "2026-11-20" || ws.StartTime != "18:00" || ws.EndTime != "20:00" || ws.Location != "Örnek Salon, Ankara" ||
		ws.Confidence != structuredConfidence || p.Docs[0].URL != "https://luma.com/robotik-ilk-adim" {
		t.Fatalf("workshop = %+v doc %+v", ws, p.Docs[0])
	}
	if online.Location != "online" || online.StartTime != "19:00" || online.EndTime != "20:30" || p.Docs[1].URL != feed {
		t.Fatalf("online = %+v doc %+v", online, p.Docs[1])
	}
	if hidden.Location != "" || hidden.Confidence != doubtfulConfidence || p.Docs[2].URL != "https://lu.ma/event/evt-Ornek3" {
		t.Fatalf("hidden = %+v doc %+v", hidden, p.Docs[2])
	}
	for _, d := range p.Docs {
		for _, s := range []string{"Deneme", "pwd", "pk=", "Hatırlatma", "bilgi"} {
			if strings.Contains(d.Text+d.URL, s) {
				t.Fatalf("%q was read: %+v", s, d)
			}
		}
	}
}

func icalPage(events ...string) Page {
	return Page{URL: "https://k.example.org/t.ics", At: feedNow,
		Body: []byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\n" + strings.Join(events, "\r\nEND:VEVENT\r\nBEGIN:VEVENT\r\n") +
			"\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")}
}

func starts(p Parsed) []string {
	out := make([]string, len(p.Events))
	for i, c := range p.Events {
		out[i] = strings.TrimSpace(c.StartDate + " " + c.StartTime)
	}
	return out
}

// TestICal_Recurrence (BE-225, RFC 5545): the next occurrences of a series
// from yesterday on, at most maxOccurrences; its exceptions and the ones
// with a VEVENT of their own; a rule not known whole gives DTSTART only.
func TestICal_Recurrence(t *testing.T) {
	t.Parallel()
	const tz = "DTSTART;TZID=Europe/Istanbul:"
	for name, tc := range map[string]struct {
		events  []string
		want    []string
		rolling bool
	}{
		"weekly on two days, to a date": {
			events: []string{"SUMMARY:Seri\n" + tz + "20261006T180000\nRRULE:FREQ=WEEKLY;BYDAY=TU,TH;UNTIL=20261120"},
			want:   []string{"2026-11-10 18:00", "2026-11-12 18:00", "2026-11-17 18:00", "2026-11-19 18:00"},
		},
		"every other week": {
			events: []string{"SUMMARY:Seri\n" + tz + "20261104T180000\nRRULE:FREQ=WEEKLY;INTERVAL=2;COUNT=4"},
			want:   []string{"2026-11-18 18:00", "2026-12-02 18:00", "2026-12-16 18:00"},
		},
		"every other week, the week from Sunday": { // from Monday the Sundays would be 11-15 and 11-29
			events: []string{"SUMMARY:Seri\n" + tz + "20261110T180000\nRRULE:FREQ=WEEKLY;INTERVAL=2;COUNT=4;BYDAY=TU,SU;WKST=SU"},
			want:   []string{"2026-11-10 18:00", "2026-11-22 18:00", "2026-11-24 18:00", "2026-12-06 18:00"},
		},
		"daily count counts the past": {
			events: []string{"SUMMARY:Seri\n" + tz + "20261109T180000\nRRULE:FREQ=DAILY;COUNT=3"},
			want:   []string{"2026-11-10 18:00", "2026-11-11 18:00"},
		},
		"second Tuesday and last Friday": {
			events: []string{"SUMMARY:Seri\n" + tz + "20261110T180000\nRRULE:FREQ=MONTHLY;BYDAY=2TU,-1FR;UNTIL=20261231T000000Z"},
			want:   []string{"2026-11-10 18:00", "2026-11-27 18:00", "2026-12-08 18:00", "2026-12-25 18:00"},
		},
		"the 31st skips short months, the last day does not": {
			events: []string{"SUMMARY:Ay sonu\n" + tz + "20261231T180000\nRRULE:FREQ=MONTHLY;COUNT=2",
				"SUMMARY:Son gün\n" + tz + "20261130T180000\nRRULE:FREQ=MONTHLY;BYMONTHDAY=-1;COUNT=4"},
			want: []string{"2026-11-30 18:00", "2026-12-31 18:00", "2026-12-31 18:00", "2027-01-31 18:00", "2027-01-31 18:00",
				"2027-02-28 18:00"},
		},
		"exceptions, a moved and a cancelled occurrence, an extra day": {
			events: []string{
				"UID:s\nSUMMARY:Seri\n" + tz + "20261111T180000\nRRULE:FREQ=WEEKLY;COUNT=6\n" +
					"EXDATE;TZID=Europe/Istanbul:20261118T180000\nRDATE;TZID=Europe/Istanbul:20261120T180000",
				"UID:s\nSUMMARY:Seri (salon değişti)\n" + tz + "20261126T190000\nRECURRENCE-ID:20261125T150000Z",
				"UID:s\nSUMMARY:Seri\n" + tz + "20261202T180000\nRECURRENCE-ID:20261202T150000Z\nSTATUS:CANCELLED"},
			want: []string{"2026-11-11 18:00", "2026-11-20 18:00", "2026-11-26 19:00", "2026-12-09 18:00", "2026-12-16 18:00"},
		},
		"all day": {
			events: []string{"SUMMARY:Seri\nDTSTART;VALUE=DATE:20261112\nDTEND;VALUE=DATE:20261114\nRRULE:FREQ=WEEKLY;COUNT=2"},
			want:   []string{"2026-11-12", "2026-11-19"},
		},
		"a rule with a part not known": {
			events: []string{"SUMMARY:Seri\n" + tz + "20261112T180000\nRRULE:FREQ=MONTHLY;BYDAY=TU;BYSETPOS=1"},
			want:   []string{"2026-11-12 18:00"},
		},
		"another zone's summer time": { // 18:00 in Berlin is 20:00, after 28 March 19:00 in Istanbul
			events: []string{"SUMMARY:Seri\nDTSTART;TZID=Europe/Berlin:20270302T180000\nRRULE:FREQ=MONTHLY;COUNT=2"},
			want:   []string{"2027-03-02 20:00", "2027-04-02 19:00"},
		},
		"an event after the window": {
			events: []string{"SUMMARY:Uzak\n" + tz + "20271201T180000"}, want: []string{}, rolling: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := icalEvents(icalPage(tc.events...))
			if got := starts(p); !slices.Equal(got, tc.want) || p.Rolling != tc.rolling {
				t.Fatalf("starts = %q rolling %v, want %q %v", got, p.Rolling, tc.want, tc.rolling)
			}
			checkStructuredFeed(t, p)
		})
	}

	endless := icalEvents(icalPage("SUMMARY:Haftalık\n" + tz + "20200107T180000\nRRULE:FREQ=WEEKLY"))
	if len(endless.Events) != maxOccurrences || !endless.Rolling || endless.Events[0].StartDate != "2026-11-10" {
		t.Fatalf("endless = %q rolling %v", starts(endless), endless.Rolling)
	}
	if ev := endless.Events[1].Evidence; !strings.Contains(ev, "DTSTART: 2020-01-07 18:00") ||
		!strings.Contains(ev, "RRULE: WEEKLY") || !strings.Contains(ev, "OCCURRENCE: 2026-11-17 18:00") {
		t.Fatalf("evidence = %q", ev)
	}
	many := make([]string, maxItems+20)
	for i := range many {
		many[i] = "SUMMARY:Eski\n" + tz + "20240101T180000"
	}
	if p := icalEvents(icalPage(append(many, "SUMMARY:Yeni\n"+tz+"20261120T180000")...)); !slices.Equal(titles(p), []string{"Yeni"}) {
		t.Fatalf("a calendar's history took the place of what comes: %q", titles(p))
	}
}

// checkStructuredFeed: every event passes the pipeline's validation and its
// evidence shows its facts.
func checkStructuredFeed(t *testing.T, p Parsed) {
	t.Helper()
	loc := time.FixedZone("TRT", 3*3600)
	for _, c := range p.Events {
		docs := []Document{{Text: maskPersonalData(p.Docs[c.Doc].Text)}}
		c.Doc, c.Evidence = 0, docs[0].Text
		ev, reason := validateCandidate(c, docs, feedNow, loc, 0.6)
		if reason != "" {
			t.Fatalf("%q rejected: %s", c.Evidence, reason)
		}
		e := ImportedEvent{Title: ev.Title, StartsAt: ev.StartsAt, EndsAt: ev.EndsAt, AllDay: ev.AllDay, Evidence: ev.Evidence}
		if !evidenceHolds(e, docs[0].Text, loc) {
			t.Fatalf("the evidence does not show the facts: %q", c.Evidence)
		}
	}
}

// TestICal_TimeZones (BE-225): a zone's name behind a vendor's prefix and
// Outlook's name of Turkey's are read; a name nobody knows is no guess: the
// event waits for review.
func TestICal_TimeZones(t *testing.T) {
	t.Parallel()
	for tzid, want := range map[string]struct {
		start string
		conf  float64
	}{
		"Europe/Istanbul":             {"18:00", structuredConfidence},
		"/example.org/Europe/Berlin":  {"20:00", structuredConfidence},
		"Turkey Standard Time":        {"18:00", structuredConfidence},
		"W. Europe Standard Time":     {"18:00", doubtfulConfidence},
		"Local":                       {"18:00", doubtfulConfidence},
		`"America/Argentina/Ushuaia"`: {"00:00", structuredConfidence},
	} {
		p := icalEvents(icalPage("SUMMARY:Etkinlik\nDTSTART;TZID=" + tzid + ":20261120T180000"))
		if len(p.Events) != 1 || p.Events[0].StartTime != want.start || p.Events[0].Confidence != want.conf {
			t.Errorf("%s: %+v", tzid, p.Events)
		}
	}
	if p := icalEvents(Page{At: feedNow, Body: []byte("BEGIN:VCALENDAR\nMETHOD:CANCEL\nBEGIN:VEVENT\nSUMMARY:X\nDTSTART:20261120T180000\nEND:VEVENT\nEND:VCALENDAR")}); len(p.Events) != 0 {
		t.Errorf("a cancellation was read: %+v", p.Events)
	}
}

// TestYouTube_Announcements (BE-225): only a video that writes one whole day,
// not before it was published and not as a deadline, announces an event, and
// it never has the confidence to be public at once; nothing goes to the
// language model.
func TestYouTube_Announcements(t *testing.T) {
	t.Parallel()
	p := readFeed(t, "youtube_channel.xml", "https://www.youtube.com/feeds/videos.xml?channel_id="+testChannel, "text/xml")
	if got := titles(p); !slices.Equal(got, []string{"Robotik Zirvesi 2026"}) || len(p.Docs) != 1 {
		t.Fatalf("titles = %q docs %d", got, len(p.Docs))
	}
	c := p.Events[0]
	if c.StartDate != "2026-12-12" || c.StartTime != "10:00" || c.Confidence != doubtfulConfidence ||
		p.Docs[0].URL != "https://www.youtube.com/watch?v=ornek000001" || !p.Quiet {
		t.Fatalf("event = %+v doc %+v", c, p.Docs[0])
	}
	checkStructuredFeed(t, p)
	for text, want := range map[string]string{
		"Zirve 2027-01-05":                "2027-01-05",
		"Zirve 05.01.2027, saat 10.30":    "2027-01-05",
		"Zirve 5 Ocak 2027":               "2027-01-05",
		"Zirve 5 Ocak":                    "",
		"Zirve 5-7 Ocak 2027":             "",
		"Zirve 5 Ocak - 7 Ocak 2027":      "",
		"Zirve 31.02.2027":                "",
		"Zirve 5 Ocak 2027\n6 Ocak 2027":  "",
		"Zirve\nBaşvurular 5 Ocak 2027":   "",
		"Zirve 5 Ocak 2027'de yayındayız": "",
	} {
		title, desc, _ := strings.Cut(text, "\n")
		if a, ok := announcedDay(title, desc); a.day != want || ok != (want != "") {
			t.Errorf("announcedDay(%q) = %+v %v, want %q", text, a, ok, want)
		}
	}
}

// TestYouTubeHandleOf (BE-270): the handle of a channel's page on any of
// YouTube's hosts, its tabs included; nothing of a URL the guard refuses, of
// another page or of another site.
func TestYouTubeHandleOf(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"https://www.youtube.com/@ornek.robotik":         "@ornek.robotik",
		" https://m.youtube.com/@Ornek/videos?view=0#x ": "@Ornek",
		"https://www.youtube.com/@x":                     "@x", // checked by channelFeedURL
		"http://www.youtube.com/@ornek":                  "",
		"https://user:pw@www.youtube.com/@ornek":         "",
		"https://www.youtube.com:8443/@ornek":            "",
		"https://www.youtube.com/channel/" + testChannel: "",
		"https://www.youtube.com/watch?v=@ornek":         "",
		"https://www.tiktok.com/@ornek":                  "",
		"https://youtube.com.example.org/@ornek":         "",
	} {
		if got := youtubeHandleOf(raw); got != want {
			t.Errorf("youtubeHandleOf(%q) = %q, want %q", raw, got, want)
		}
	}
}
