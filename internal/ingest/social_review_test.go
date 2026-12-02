package ingest_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"koro/internal/ingest"
)

// Toplu dal (BE-BATCH-INGEST): the social road (BE-221/222) under the
// review queue (BE-233), the year rule (BE-218) and the name mask (BE-219).

// TestSocialPoll_ReviewQueueReasons: a social event waits for review with
// BE-233's reasons: a source whose club was matched by name (bulk import:
// unverified_club), a title that may name a person (person_in_title) and
// an event near a known one of its club without being surely the same
// (possible_duplicate). A date the caption writes without a year takes it
// from the post's own date (7 days before it to 9 months after): public at
// full confidence, a model's claimed year the caption does not write
// ignored; a weekday the date does not fall on rejects it (BE-218); a date
// outside that span is not stored.
func TestSocialPoll_ReviewQueueReasons(t *testing.T) {
	t.Parallel()
	byTitle := func(evs []ingest.ImportedEvent) map[string]ingest.ImportedEvent {
		out := map[string]ingest.ImportedEvent{}
		for _, e := range evs {
			out[e.Title] = e
		}
		return out
	}
	want := func(t *testing.T, e ingest.ImportedEvent, st ingest.Status, rs ...ingest.ReviewReason) {
		t.Helper()
		got := make([]string, 0, len(rs))
		for _, r := range rs {
			got = append(got, string(r))
		}
		if e.Status != st || !slices.Equal([]string(e.ReviewReasons), got) {
			t.Errorf("%q = %s %v, want %s %v", e.Title, e.Status, e.ReviewReasons, st, got)
		}
	}

	t.Run("year from the post", func(t *testing.T) {
		t.Parallel()
		s := newSocialEnv(t, ingest.Config{}, "robotik")
		yearless := strings.ReplaceAll(workshopCaption, "14 Kasım 2026", "14 Kasım")
		s.feed.SetAccount("robotik", ingest.AccountOK,
			igPost("NOYEAR", t0.Add(-time.Hour), yearless),
			igPost("CLAIMED", t0.Add(-2*time.Hour), "Satranç Turnuvası 15 Kasım 10:00'da kantinde"),
			igPost("WEEKDAY", t0.Add(-3*time.Hour), "Kod Gecesi 21 Kasım Pazartesi 20:00'de B-201'de"),
			igPost("LONGAGO", t0.Add(-4*time.Hour), "Bahar Şenliği 1 Kasım 12:00'de çimlerde"))
		s.setScript(func(req ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
			c := workshop(0.95)
			switch {
			case strings.Contains(req.Text, "Satranç"): // the model says the year is written
				c.Title, c.StartDate, c.StartTime, c.Location = "Satranç Turnuvası", "2027-11-15", "10:00", "kantin"
				c.Evidence = "Satranç Turnuvası 15 Kasım 10:00'da kantinde"
			case strings.Contains(req.Text, "Kod Gecesi"): // 21 November 2026 is a Saturday
				c.Title, c.StartDate, c.StartTime, c.YearStated = "Kod Gecesi", "2026-11-21", "20:00", false
				c.Evidence = "Kod Gecesi 21 Kasım Pazartesi 20:00'de B-201'de"
			case strings.Contains(req.Text, "Bahar"): // ten days before the post
				c.Title, c.StartDate, c.StartTime, c.Location, c.YearStated = "Bahar Şenliği", "2026-11-01", "12:00", "çimler", false
				c.Evidence = "Bahar Şenliği 1 Kasım 12:00'de çimlerde"
			default:
				c.YearStated, c.Evidence = false, "Yapay Zekâ Atölyesi 14 Kasım 18:00'de B-201'de"
			}
			return []ingest.DraftCandidate{c}, nil
		})
		s.poll(t)
		evs := byTitle(s.events(t))
		if len(evs) != 2 {
			t.Fatalf("events = %+v", evs)
		}
		istanbul, _ := time.LoadLocation("Europe/Istanbul")
		for title, start := range map[string]time.Time{
			"Yapay Zekâ Atölyesi": time.Date(2026, 11, 14, 18, 0, 0, 0, istanbul),
			"Satranç Turnuvası":   time.Date(2026, 11, 15, 10, 0, 0, 0, istanbul),
		} {
			e := evs[title]
			want(t, e, ingest.StatusImported)
			if e.Confidence != 0.81 || !e.StartsAt.Equal(start) {
				t.Errorf("%q confidence %v start %s, want 0.81 %s", title, e.Confidence, e.StartsAt, start)
			}
		}
		if runs := s.runs(t, s.source.ID); len(runs) != 1 || runs[0].Rejected != 2 {
			t.Fatalf("runs = %+v, want the weekday and the long-ago dates rejected", runs)
		}
	})

	t.Run("unverified club, person, possible copy", func(t *testing.T) {
		t.Parallel()
		s := newSocialEnv(t, ingest.Config{SourceDefaultEnabled: true}, "robotik") // the bulk source starts enabled
		ctx := t.Context()
		// The club's other account, matched by name (bulk import).
		res, err := s.svc.AdminBulkAddSocialSources(ctx, admin(t), []ingest.BulkSocialItem{
			{UniversityID: s.uni.ID, ClubName: "Robotik Topluluğu", Handle: "robotik_ikinci"}})
		if err != nil || res.Created != 1 || res.Rows[0].ClubVerified {
			t.Fatalf("bulk = %+v %v", res, err)
		}
		// A known event of the club the same evening, a near title.
		loc, _ := time.LoadLocation("Europe/Istanbul")
		start := time.Date(2026, 11, 14, 18, 30, 0, 0, loc)
		known := importedEvent(s.uni.ID, &s.club, start.UTC())
		known.Title, known.ExpiresAt = "Yapay Zeka Semineri", start.Add(8*24*time.Hour)
		if err := s.store.InsertEvent(ctx, known); err != nil {
			t.Fatal(err)
		}
		const concert = "Akio Reibun Konseri 20 Kasım 2026 19:00'da Mimarlık Amfisi'nde"
		s.feed.SetAccount("robotik", ingest.AccountOK, igPost("NEAR", t0.Add(-3*time.Hour), workshopCaption),
			igPost("CONCERT", t0.Add(-2*time.Hour), concert))
		s.feed.SetAccount("robotik_ikinci", ingest.AccountOK,
			igPost("SECOND", t0.Add(-time.Hour), "Satranç Turnuvası 21 Kasım 2026 10:00'da kantinde"))
		s.setScript(func(req ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
			c := workshop(0.95)
			switch {
			case strings.Contains(req.Text, "Konseri"):
				c.Title, c.StartDate, c.StartTime, c.Location, c.Category = "Akio Reibun Konseri", "2026-11-20", "19:00", "", "concert"
				c.Evidence = "Akio Reibun Konseri 20 Kasım 2026 19:00'da"
			case strings.Contains(req.Text, "Satranç"):
				c.Title, c.StartDate, c.StartTime, c.Location, c.Category = "Satranç Turnuvası", "2026-11-21", "10:00", "kantin", "competition"
				c.Evidence = "Satranç Turnuvası 21 Kasım 2026 10:00'da kantinde"
			}
			return []ingest.DraftCandidate{c}, nil
		})
		s.poll(t)
		evs := byTitle(s.events(t))
		if len(evs) != 4 {
			t.Fatalf("events = %+v", evs)
		}
		want(t, evs["Yapay Zekâ Atölyesi"], ingest.StatusPendingReview, ingest.ReviewPossibleDuplicate)
		want(t, evs["Akio Reibun Konseri"], ingest.StatusPendingReview, ingest.ReviewPersonInTitle)
		want(t, evs["Satranç Turnuvası"], ingest.StatusPendingReview, ingest.ReviewUnverifiedClub)
		want(t, evs["Yapay Zeka Semineri"], ingest.StatusImported)
	})
}

// TestSocialPoll_MasksHandlesInTheCaption (BE-219 on the social road,
// BE-221 "@ maskesi"): the caption leaves for the extractor through
// maskPersonalData: an @handle becomes [hesap], an e-mail address and a
// link's path go; "@18:00" stays. The sign-up form is still read from the
// caption as posted (BE-230 registration_url).
func TestSocialPoll_MasksHandlesInTheCaption(t *testing.T) {
	t.Parallel()
	s := newSocialEnv(t, ingest.Config{}, "robotik")
	caption := workshopCaption + "\nKonuğumuz @ornek.kisi_42, sorular için ornek.kisi@example.org. Kapılar @18:00" +
		"\nProfil: https://www.instagram.com/ornek.kisi_42/"
	s.feed.SetAccount("robotik", ingest.AccountOK, igPost("MASK1", t0.Add(-time.Hour), caption))
	s.setScript(func(ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
		return []ingest.DraftCandidate{workshop(0.95)}, nil
	})
	s.poll(t)
	if len(s.ext.drafts) != 1 {
		t.Fatalf("drafts = %d", len(s.ext.drafts))
	}
	sent := s.ext.drafts[0].Text
	for _, leak := range []string{"ornek.kisi", "@ornek", "example.org"} {
		if strings.Contains(sent, leak) {
			t.Errorf("%q reached the extractor: %s", leak, sent)
		}
	}
	if !strings.Contains(sent, "Konuğumuz [hesap]") || !strings.Contains(sent, "@18:00") ||
		!strings.Contains(sent, "Yapay Zekâ Atölyesi 14 Kasım 2026 18:00'de B-201'de") {
		t.Errorf("masked caption = %s", sent)
	}
	evs := s.events(t)
	if len(evs) != 1 || evs[0].Status != ingest.StatusImported || deref(evs[0].RegistrationURL) != "https://forms.gle/AbC123xyz" {
		t.Fatalf("events = %+v", evs)
	}
}
