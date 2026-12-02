package ingest

import (
	"testing"
	"time"
)

// pageDocs reads a club site fixture with the htmlpage adapter, masked as
// the pipeline sends it to the extractor.
func pageDocs(t *testing.T, name, url string) []Document {
	t.Helper()
	p, err := defaultAdapters()[AdapterHTMLPage].Parse(t.Context(), Source{}, fixture(t, name, url, "text/html"))
	if err != nil || len(p.Docs) != 1 {
		t.Fatalf("parse %s = %+v %v", name, p, err)
	}
	p.Docs[0].Text = maskPersonalData(p.Docs[0].Text)
	return p.Docs
}

// TestYearRule_StalePageGivesNoGhostEvent (B-06): a club site whose newest
// post is from 2020 announces "17 Aralık" without a year; the year rule
// used to make it the coming December. It is rejected now, also when the
// model claims the year is written (the page does not write 2026).
func TestYearRule_StalePageGivesNoGhostEvent(t *testing.T) {
	t.Parallel()
	loc := istanbul(t)
	today := time.Date(2026, 11, 20, 10, 0, 0, 0, loc)
	docs := pageDocs(t, "club_site_old_posts.html", "https://cevre.example.org/")
	c := Candidate{Doc: 0, Title: "Belgesel Gösterimi", StartDate: "2026-12-17", StartTime: "18:00",
		Evidence: "17 Aralık günü saat 18.00'de Kültür Kongre Merkezi'nde belgesel gösterimi", Confidence: 0.9}
	if ev, reason := validateCandidate(c, docs, today, loc, 0.6); reason != rejectStale {
		t.Fatalf("yearless date on a 2020 page = %+v %q, want %q", ev, reason, rejectStale)
	}
	c.YearStated = true // the model's claim: the page does not write 2026
	if ev, reason := validateCandidate(c, docs, today, loc, 0.6); reason != rejectStale {
		t.Fatalf("claimed year on a 2020 page = %+v %q, want %q", ev, reason, rejectStale)
	}
}

// TestYearRule_WeekdayMustMatch (B-06): "7 Nisan Perşembe" is a Thursday
// of 2022; the nearest 7 April (2027) is a Wednesday, so it is rejected;
// "15 Ocak Cuma" falls on a Friday in 2027 and stands, at the confidence
// the extractor gave (the page writes a current year).
func TestYearRule_WeekdayMustMatch(t *testing.T) {
	t.Parallel()
	loc := istanbul(t)
	today := time.Date(2026, 11, 20, 10, 0, 0, 0, loc)
	docs := pageDocs(t, "club_site_weekday.html", "https://eot.example.org/")
	wrong := Candidate{Doc: 0, Title: "Söyleşi", StartDate: "2027-04-07", StartTime: "17:40",
		Evidence: "Söyleşi: 7 Nisan Perşembe 17:40", Confidence: 0.9}
	if ev, reason := validateCandidate(wrong, docs, today, loc, 0.6); reason != rejectWeekday {
		t.Fatalf("weekday mismatch = %+v %q, want %q", ev, reason, rejectWeekday)
	}
	right := Candidate{Doc: 0, Title: "Kış Kampı", StartDate: "2027-01-15", Evidence: "Kış Kampı 15 Ocak Cuma günü başlıyor",
		Confidence: 0.9}
	ev, reason := validateCandidate(right, docs, today, loc, 0.6)
	if reason != "" || !ev.StartsAt.Equal(time.Date(2027, 1, 15, 0, 0, 0, 0, loc)) || ev.Confidence != 0.9 {
		t.Fatalf("matching weekday = %+v %q", ev, reason)
	}
}

// TestYearRule_PageWithoutYearWaitsForReview: a yearless date on a page
// that writes no year at all stands, but under the publish threshold.
func TestYearRule_PageWithoutYearWaitsForReview(t *testing.T) {
	t.Parallel()
	loc := istanbul(t)
	today := time.Date(2026, 11, 20, 10, 0, 0, 0, loc)
	docs := []Document{{URL: "https://kulup.example.org/", Text: "Satranç Turnuvası 28 Kasım saat 14:00"}}
	c := Candidate{Doc: 0, Title: "Satranç Turnuvası", StartDate: "2026-11-28", Evidence: "Satranç Turnuvası 28 Kasım",
		Confidence: 0.95}
	ev, reason := validateCandidate(c, docs, today, loc, 0.6)
	if reason != "" || ev.Confidence != yearlessConfidence || ev.Confidence >= 0.75 { // Q-82: INGEST_PUBLISH_CONFIDENCE
		t.Fatalf("yearless page = %+v %q", ev, reason)
	}
}

// TestYearRule_Helpers: the newest year leaves copyright lines and far
// years out; a stated year is trusted when written, also as the two digits
// of a numeric date.
func TestYearRule_Helpers(t *testing.T) {
	t.Parallel()
	if y, ok := newestYear("Yayın 2019 · Arşiv 2015-2020 · © 2026 Topluluk · Copyright 2024-2026 · 2040 hedefi", 2026); !ok ||
		y != 2020 {
		t.Errorf("newestYear = %d %v, want 2020", y, ok)
	}
	if _, ok := newestYear("17 Aralık belgesel", 2026); ok {
		t.Error("a page without a year has a newest year")
	}
	for _, tc := range []struct {
		quote, page string
		want        bool
	}{
		{"KIŞ ŞENLİĞİ 21.12.2026", "", true},
		{"Konser 21.12.26 19:00", "", true},
		{"Konser 21 Aralık", "2026 Güz Dönemi Etkinlikleri", true},
		{"DTSTART:20261221T190000", "", true},
		{"Konser 21 Aralık", "Arşiv 2019", false},
	} {
		if got := yearWritten(2026, tc.quote, tc.page); got != tc.want {
			t.Errorf("yearWritten(2026, %q, %q) = %v", tc.quote, tc.page, got)
		}
	}
	loc := istanbul(t)
	today := time.Date(2026, 12, 20, 0, 0, 0, 0, loc)
	if d, v := resolveYearless(time.January, 12, "12 Ocak Salı", "2026", today); v != yearCurrent ||
		!d.Equal(time.Date(2027, 1, 12, 0, 0, 0, 0, loc)) {
		t.Errorf("resolveYearless = %s %d", d, v)
	}
	if _, v := resolveYearless(time.January, 12, "12 Ocak - 14 Ocak Perşembe", "2026", today); v != yearCurrent {
		t.Errorf("a range naming the end's weekday = %d", v) // 14 Jan 2027 is the Thursday
	}
}

// TestDraft_WeekdayMismatchDropsStart: the quick import's draft keeps its
// title but leaves the start to the club when the quoted weekday is not
// the date's.
func TestDraft_WeekdayMismatchDropsStart(t *testing.T) {
	t.Parallel()
	loc := istanbul(t)
	today := time.Date(2026, 11, 20, 10, 0, 0, 0, loc)
	text := "Söyleşi: 7 Nisan Perşembe 17:40, Mimarlık Fakültesi"
	d, ok := validateDraft(DraftCandidate{Title: "Söyleşi", StartDate: "2027-04-07", StartTime: "17:40",
		Evidence: "Söyleşi: 7 Nisan Perşembe 17:40"}, text, false, today, loc)
	if !ok || d.StartsAt != nil {
		t.Fatalf("draft = %+v %v", d, ok)
	}
}
