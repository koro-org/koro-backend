package ingest

import (
	"testing"
	"time"

	"koro/internal/platform/clock"
)

// TestAnchorToPost: a day and month without a year take the post's year
// when that day falls from 7 days before the post to 9 months after it
// (across the new year too); outside that span the date is ambiguous.
func TestAnchorToPost(t *testing.T) {
	t.Parallel()
	ist, err := time.LoadLocation("Europe/Istanbul")
	if err != nil {
		t.Fatal(err)
	}
	posted := time.Date(2026, 12, 20, 21, 30, 0, 0, ist)
	for _, c := range []struct {
		month time.Month
		day   int
		want  string // "" ambiguous
	}{
		{time.December, 24, "2026-12-24"},
		{time.December, 14, "2026-12-14"}, // 6 days before: a report of a past event
		{time.January, 5, "2027-01-05"},
		{time.September, 20, "2027-09-20"}, // 9 months on the day
		{time.December, 10, ""},            // 10 days before
		{time.October, 1, ""},              // after 9 months, long before
		{time.February, 29, ""},            // no 29 February in 2027
	} {
		d, ok := anchorToPost(c.month, c.day, posted)
		if got := map[bool]string{true: d.Format(time.DateOnly), false: ""}[ok]; got != c.want {
			t.Errorf("%d %s = %q, want %q", c.day, c.month, got, c.want)
		}
	}
}

// TestSocialEvent_AmbiguousYearWaits: without a post date to anchor it, a
// date without a year follows the pages' rule from today and is capped
// under the publish threshold (0.70: the review queue decides); the post's
// date makes the same caption certain.
func TestSocialEvent_AmbiguousYearWaits(t *testing.T) {
	t.Parallel()
	ist, err := time.LoadLocation("Europe/Istanbul")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 11, 12, 0, 0, 0, ist)
	s := &service{d: Deps{Clock: clock.NewFake(now), Config: Config{MinConfidence: 0.5}}, loc: ist}
	const caption = "Yapay Zekâ Atölyesi 14 Kasım 18:00'de B-201'de"
	c := DraftCandidate{Title: "Yapay Zekâ Atölyesi", StartDate: "2026-11-14", StartTime: "18:00", Location: "B-201",
		Evidence: caption, Confidence: DraftConfidence{Title: 0.95, Start: 0.95, Location: 0.95}}
	ev, quoted, ok := s.socialEvent(c, caption, false, SocialPost{}, "apify")
	if !ok || !quoted || ev.Confidence != yearlessConfidence {
		t.Fatalf("no post date: ok %v quoted %v confidence %v, want %v", ok, quoted, ev.Confidence, yearlessConfidence)
	}
	ev, _, ok = s.socialEvent(c, caption, false, SocialPost{PostedAt: now.Add(-time.Hour)}, "apify")
	if !ok || ev.Confidence <= yearlessConfidence || !ev.StartsAt.Equal(time.Date(2026, 11, 14, 18, 0, 0, 0, ist)) {
		t.Fatalf("anchored: ok %v confidence %v start %s", ok, ev.Confidence, ev.StartsAt)
	}
}
