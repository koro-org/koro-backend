package ingest

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"regexp"
	"strings"
	"time"

	"koro/internal/platform/clock"
)

// The YouTube channel reader (BE-225; BE-262 reads the same videos through
// the Data API): a channel's video is not an event. It announces an event
// only when its title and description together write exactly one day, whole
// (with its year), not before the day the video was published, and not as a deadline; everything
// else (a recording, a date without a year, two dates) gives nothing. No
// entry goes to the language model. What is read is a sentence about an
// event, not an event's own record, so it always waits for review
// (doubtfulConfidence).

type youtubeFeed struct {
	Entries []struct {
		ID          string `xml:"http://www.youtube.com/xml/schemas/2015 videoId"`
		Title       string `xml:"title"`
		Published   string `xml:"published"`
		Description string `xml:"http://search.yahoo.com/mrss/ group>description"`
	} `xml:"entry"`
}

// maxVideoTitle bounds a video's title (bytes; YouTube's own limit is 100
// characters): an entry over it is not a video's.
const maxVideoTitle = 1000

var youtubeVideoRe = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)

// deadlineRe marks a line whose date is not an event's: an application's end,
// the video's own showing.
var deadlineRe = regexp.MustCompile(`(?i)son\s+(başvuru|kayıt|katılım|gün|tarih|teslim)|başvuru|deadline|apply|yayında|yayınlan|premiere`)

// youtubeEvents reads the announcements of a channel: its feed (Atom, the
// way BE-225 read it) or the uploads a VideoFeed answered with (BE-262,
// videosMediaType). Both go through the same rule (videoEvents).
func youtubeEvents(p Page) (Parsed, error) {
	if p.ContentType == videosMediaType {
		var up ChannelUploads
		if err := json.Unmarshal(p.Body, &up); err != nil {
			return Parsed{}, fmt.Errorf("%w: %w", errParse, err)
		}
		return videoEvents(p, up.Videos), nil
	}
	var f youtubeFeed
	if err := xml.NewDecoder(bytes.NewReader(p.Body)).Decode(&f); err != nil {
		return Parsed{}, fmt.Errorf("%w: %w", errParse, err)
	}
	videos := make([]Video, 0, len(f.Entries))
	for _, v := range f.Entries {
		published, err := time.Parse(time.RFC3339, strings.TrimSpace(v.Published))
		if err != nil {
			continue
		}
		videos = append(videos, Video{ID: v.ID, Title: v.Title, Description: v.Description, PublishedAt: published})
	}
	return videoEvents(p, videos), nil
}

// videoEvents is the rule of a channel's videos: the one day a video
// announces becomes a doubtful event linked to the video.
func videoEvents(p Page, videos []Video) Parsed {
	set := newEventSet(p)
	for _, v := range videos {
		if v.PublishedAt.IsZero() || len(v.Title) > maxVideoTitle {
			continue
		}
		a, ok := announcedDay(v.Title, v.Description)
		if !ok || a.day < v.PublishedAt.In(clock.Istanbul()).Format(time.DateOnly) {
			continue
		}
		title := strings.Join(strings.Fields(v.Title), " ")
		e := structuredEvent{Title: timeRangeRe.ReplaceAllString(withoutDates(title), " "), Start: eventTime{Date: a.day}, Category: eventCategory(title),
			Confidence: doubtfulConfidence, Fields: [][2]string{{"", title}}}
		if a.line != title {
			e.Fields = append(e.Fields, [2]string{"", a.line})
		}
		if m := timeRangeRe.FindAllString(withoutDates(a.line), -1); len(m) == 1 {
			withClocks(&e, e.Start, m[0])
		}
		if youtubeVideoRe.MatchString(v.ID) {
			e.URL = "https://www.youtube.com/watch?v=" + v.ID
			e.Record = recordID(recordURL, e.URL)
		}
		set.add(e)
	}
	set.out.Quiet = true
	return set.parsed()
}

// announcement is the one day a text announces and the line that writes it.
type announcement struct{ day, line string }

// announcedDay returns the only day a video's title and description write;
// ok=false when they write none, more than one, one without its year, or it
// stands on a deadline's line.
func announcedDay(title, description string) (announcement, bool) {
	var out announcement
	for line := range strings.SplitSeq(title+"\n"+description, "\n") {
		line = strings.Join(strings.Fields(line), " ")
		found, whole := writtenDays(line)
		if !whole || len(found) > 0 && deadlineRe.MatchString(line) {
			return announcement{}, false
		}
		for _, d := range found {
			if out.day != "" && out.day != d {
				return announcement{}, false
			}
			if out.day == "" {
				out = announcement{day: d, line: line}
			}
		}
	}
	return out, out.day != ""
}

// writtenDays returns the days a line writes; whole=false when one of them
// has no year, is a range or is no real day.
func writtenDays(line string) (found []string, whole bool) {
	add := func(y, m, d int) {
		day, ok := civilDate(y, time.Month(m), d)
		whole = whole && ok && m >= 1 && m <= 12
		found = append(found, day)
	}
	whole = true
	for _, m := range isoDateRe.FindAllStringSubmatch(line, -1) {
		add(atoi(m[1]), atoi(m[2]), atoi(m[3]))
	}
	for _, m := range dottedRe.FindAllStringSubmatch(line, -1) {
		add(atoi(m[3]), atoi(m[2]), atoi(m[1]))
	}
	for _, m := range namedDateRe.FindAllStringSubmatch(line, -1) {
		month, ok := trMonth(m[2])
		if !ok {
			continue
		}
		if m[3] == "" || strings.ContainsAny(m[0], "-–") {
			return nil, false
		}
		add(atoi(m[3]), int(month), atoi(m[1]))
	}
	return found, whole
}

// withoutDates cuts the whole dates and the times out of a line.
func withoutDates(line string) string {
	line = isoDateRe.ReplaceAllString(line, " ")
	line = dottedRe.ReplaceAllString(line, " ")
	return namedDateRe.ReplaceAllStringFunc(line, func(m string) string {
		if _, ok := trMonth(namedDateRe.FindStringSubmatch(m)[2]); ok {
			return " "
		}
		return m
	})
}
