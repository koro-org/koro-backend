package ingest_test

import (
	"slices"
	"strings"
	"testing"

	"koro/internal/authz"
	"koro/internal/ingest"
)

// TestPipeline_TitleNamingAPersonIsNeverPublic (BE-219, saha testi B-15):
// the page leaves for the extractor with the memorial's name masked; an
// event whose title may name a person (a name the mask could not see, or
// the mask the extractor copied) is never public and the log does not
// carry its title; the same page's other events are public.
func TestPipeline_TitleNamingAPersonIsNeverPublic(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{})
	ctx := t.Context()
	uni := e.university(t, "ODTU", "Orta Doğu Teknik Üniversitesi", "metu.example.org")
	e.ext.script = func(req ingest.ExtractRequest) (ingest.Extraction, error) {
		const memorial = `12 ARALIK 2026 13:00-18:00 / ETKİNLİK: "[kişi] ANISINA SATRANÇ TURNUVASI"`
		return ingest.Extraction{Candidates: []ingest.Candidate{
			{Doc: 0, Title: "Satranç Turnuvası", StartDate: "2026-12-12", StartTime: "13:00", YearStated: true,
				Evidence: memorial, Confidence: 0.9},
			{Doc: 0, Title: "[kişi] Anısına Satranç Turnuvası", StartDate: "2026-12-12", StartTime: "13:00", YearStated: true,
				Evidence: memorial, Confidence: 0.9},
			{Doc: 0, Title: "Akio Reibun Konseri", StartDate: "2026-12-20", StartTime: "19:00", YearStated: true,
				Evidence: `20 ARALIK 2026 19:00 / ETKİNLİK: "AKIO REIBUN KONSERİ"`, Confidence: 0.9},
			{Doc: 0, Title: "Atatürk'ü Anma Töreni", StartDate: "2026-12-10", StartTime: "12:00", YearStated: true,
				Evidence: `10 ARALIK 2026 12:00 / ETKİNLİK: "ATATÜRK'Ü ANMA TÖRENİ"`, Confidence: 0.9},
		}}, nil
	}
	src := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage, URL: metuEvents,
		UniversityID: uni.ID})
	e.fixture(t, metuEvents, "b15_metu_memorial.html", "text/html")
	e.run(t)

	e.ext.mu.Lock()
	sent := e.ext.docs[0][0].Text
	e.ext.mu.Unlock()
	if strings.Contains(sent, "DENEME") || strings.Contains(sent, "ÖRNEKOĞLU") {
		t.Fatalf("the memorial's name reached the extractor: %q", sent)
	}
	runs := e.runs(t, src.ID)
	if len(runs) != 1 || runs[0].Outcome != ingest.OutcomeOK || runs[0].Found != 4 || runs[0].Created != 2 ||
		runs[0].Rejected != 2 {
		t.Fatalf("run = %+v", runs)
	}
	page, err := e.svc.ListImportedEvents(ctx, authz.Anonymous(), ingest.EventQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var titles []string
	for _, v := range page.Items {
		titles = append(titles, v.Event.Title)
	}
	slices.Sort(titles)
	if !slices.Equal(titles, []string{"Atatürk'ü Anma Töreni", "Satranç Turnuvası"}) {
		t.Fatalf("public titles = %q", titles)
	}
	all, err := e.svc.AdminListImportedEvents(ctx, admin(t), ingest.AdminEventQuery{})
	if err != nil || len(all.Items) != 2 {
		t.Fatalf("stored events = %d %v", len(all.Items), err)
	}
	logs := e.logs.String()
	if !strings.Contains(logs, "its title may name a person") || strings.Contains(logs, "Reibun") ||
		strings.Contains(logs, "Anısına") {
		t.Fatalf("held log = %s", logs)
	}
}
