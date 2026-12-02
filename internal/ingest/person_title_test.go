package ingest_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"uuid"

	"koro/internal/authz"
	"koro/internal/ingest"
)

// TestPipeline_TitleNamingAPersonIsNeverPublic (BE-219, saha testi B-15):
// an event whose title may name a person (a name the mask could not see,
// or the mask the extractor copied) is never public: it waits for review
// with person_in_title (BE-233) and the log does not carry its title; the
// same page's other events are public. Both roads: ODTÜ KİM's page is read
// without the model (BE-217's structured reader, its titles masked); the
// same text in another shape goes to the extractor with the memorial's
// name masked.
func TestPipeline_TitleNamingAPersonIsNeverPublic(t *testing.T) {
	t.Parallel()
	t.Run("structured reader", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, ingest.Config{})
		uni := e.university(t, "ODTU", "Orta Doğu Teknik Üniversitesi", "metu.example.org")
		src := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage, URL: metuEvents,
			UniversityID: uni.ID})
		e.fixture(t, metuEvents, "b15_metu_memorial.html", "text/html")
		e.run(t)
		if n := e.ext.count(); n != 0 {
			t.Fatalf("extractor calls = %d", n)
		}
		heldForPerson(t, e, src.ID, 3, []string{"ATATÜRK'Ü ANMA TÖRENİ"}) // KİM's capitals kept (BE-217)
	})
	t.Run("extractor", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, ingest.Config{})
		uni := e.university(t, "ODTU", "Orta Doğu Teknik Üniversitesi", "metu.example.org")
		const pageURL = "https://etkinlik.metu.example.org/etkinlikler"
		e.ext.script = func(req ingest.ExtractRequest) (ingest.Extraction, error) {
			const memorial = `12 ARALIK 2026 13:00-18:00 – ETKİNLİK: "[kişi] ANISINA SATRANÇ TURNUVASI"`
			return ingest.Extraction{Candidates: []ingest.Candidate{
				{Doc: 0, Title: "Satranç Turnuvası", StartDate: "2026-12-12", StartTime: "13:00", YearStated: true,
					Evidence: memorial, Confidence: 0.9},
				{Doc: 0, Title: "[kişi] Anısına Satranç Turnuvası", StartDate: "2026-12-12", StartTime: "13:00", YearStated: true,
					Evidence: memorial, Confidence: 0.9},
				{Doc: 0, Title: "Akio Reibun Konseri", StartDate: "2026-12-20", StartTime: "19:00", YearStated: true,
					Evidence: `20 ARALIK 2026 19:00 – ETKİNLİK: "AKIO REIBUN KONSERİ"`, Confidence: 0.9},
				{Doc: 0, Title: "Atatürk'ü Anma Töreni", StartDate: "2026-12-10", StartTime: "12:00", YearStated: true,
					Evidence: `10 ARALIK 2026 12:00 – ETKİNLİK: "ATATÜRK'Ü ANMA TÖRENİ"`, Confidence: 0.9},
			}}, nil
		}
		src := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage, URL: pageURL,
			UniversityID: uni.ID})
		// The same lines in a shape no structured reader knows.
		b, err := os.ReadFile(filepath.Join("testdata", "b15_metu_memorial.html"))
		if err != nil {
			t.Fatal(err)
		}
		e.fetch.Set(pageURL, ingest.Page{ContentType: "text/html",
			Body: []byte(strings.ReplaceAll(string(b), " / ETKİNLİK:", " – ETKİNLİK:"))})
		e.run(t)
		e.ext.mu.Lock()
		docs := e.ext.docs
		e.ext.mu.Unlock()
		if len(docs) != 1 || len(docs[0]) != 1 {
			t.Fatalf("extractor docs = %d", len(docs))
		}
		if sent := docs[0][0].Text; strings.Contains(sent, "DENEME") || strings.Contains(sent, "ÖRNEKOĞLU") {
			t.Fatalf("the memorial's name reached the extractor: %q", sent)
		}
		heldForPerson(t, e, src.ID, 4, []string{"Atatürk'ü Anma Töreni", "Satranç Turnuvası"})
	})
}

// heldForPerson checks a run of src that stored found events: the public
// ones are public, the others wait for review for person_in_title alone,
// each logged without its title.
func heldForPerson(t *testing.T, e *env, src uuid.UUID, found int, public []string) {
	t.Helper()
	ctx := t.Context()
	runs := e.runs(t, src)
	if len(runs) != 1 || runs[0].Outcome != ingest.OutcomeOK || runs[0].Found != found || runs[0].Created != found ||
		runs[0].Rejected != 0 {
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
	if !slices.Equal(titles, public) {
		t.Fatalf("public titles = %q", titles)
	}
	all, err := e.svc.AdminListImportedEvents(ctx, admin(t), ingest.AdminEventQuery{})
	if err != nil || len(all.Items) != found {
		t.Fatalf("stored events = %d %v", len(all.Items), err)
	}
	held := 0
	for _, v := range all.Items {
		if strings.Contains(v.Event.Title+v.Event.Evidence, "DENEME") || strings.Contains(v.Event.Title+v.Event.Evidence, "ÖRNEKOĞLU") {
			t.Errorf("a name was stored: %q %q", v.Event.Title, v.Event.Evidence)
		}
		if v.Event.Status != ingest.StatusPendingReview {
			continue
		}
		held++
		if !slices.Equal([]string(v.Event.ReviewReasons), []string{string(ingest.ReviewPersonInTitle)}) {
			t.Errorf("%q reasons = %v", v.Event.Title, v.Event.ReviewReasons)
		}
	}
	if held != found-len(public) {
		t.Fatalf("held = %d, want %d", held, found-len(public))
	}
	logs := e.logs.String()
	if strings.Count(logs, "ingest event held for review: its title may name a person") != held ||
		strings.Contains(logs, "Reibun") || strings.Contains(logs, "Anısına") || strings.Contains(logs, "ANISINA") {
		t.Fatalf("held log = %s", logs)
	}
}
