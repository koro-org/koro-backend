package ingest_test

import (
	"testing"
	"time"

	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/ingest"
	"koro/internal/platform/problem/problemtest"
)

// The ingest reliability fixes of the field test (BE-216; research
// ingest-saha-testi-2026-11-20 B-03, B-07) and the publication threshold
// of Q-82.

// plainList is a JSON list of no known shape (BE-217: İTÜ's list is read
// field by field, without any extractor): its items go to the extractor.
const (
	plainList     = "https://liste.example.org/etkinlikler.json"
	plainListBody = `{"Liste":[{"baslik":"Kış Konseri","aciklama":"15.12.2026 19:30 Kültür Merkezi Büyük Salon"},` +
		`{"baslik":"Bahar Şenliği","aciklama":"12.05.2027 tüm gün kampüste"}]}`
)

// TestPipeline_FakeExtractorNeverPublishes (B-03): the development
// extractor reads a JSON list into garbage candidates (a field name as
// the title); the run counts them as withheld and stores none, so neither
// the public list nor the admin list has one, and the page's conditional
// GET state and hash are not kept (a real extractor reads it again).
func TestPipeline_FakeExtractorNeverPublishes(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{}, func(d *ingest.Deps) { d.Extractor = ingest.FakeExtractor{} })
	ctx := t.Context()
	uni := e.university(t, "ITUF", "İstanbul Teknik Üniversitesi", "ituf.example.org")
	src := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterJSONAPI, URL: plainList,
		UniversityID: uni.ID})
	e.fetch.Set(plainList, ingest.Page{ContentType: "application/json", Body: []byte(plainListBody)})
	e.run(t)
	runs := e.runs(t, src.ID)
	if len(runs) != 1 || runs[0].Outcome != ingest.OutcomeOK || runs[0].Found == 0 || runs[0].Created != 0 || runs[0].Updated != 0 {
		t.Fatalf("run = %+v", runs)
	}
	if p, err := e.svc.ListImportedEvents(ctx, authz.Anonymous(), ingest.EventQuery{}); err != nil || len(p.Items) != 0 {
		t.Fatalf("public list after the fake extractor = %+v %v", p.Items, err)
	}
	if p, _ := e.svc.AdminListImportedEvents(ctx, admin(t), ingest.AdminEventQuery{}); len(p.Items) != 0 {
		t.Fatalf("stored events after the fake extractor = %d", len(p.Items))
	}
	if !hasCounter(e.mod.Counters(), "items", "event_withheld", 1) || hasCounter(e.mod.Counters(), "items", "event_created", 1) {
		t.Fatalf("counters = %+v", e.mod.Counters())
	}
	s, _ := e.svc.AdminGetSource(ctx, admin(t), src.ID)
	if s.Source.ContentHash != nil || s.Source.ETag != nil || s.Source.FailCount != 0 {
		t.Fatalf("source after a withheld run = %+v", s.Source)
	}
}

// TestPipeline_NoLanguageModelFailsClosed (B-03, BE-217): without a
// language model (claude without a key) a page that states no event field
// by field is fetched but not read: its run is extract_error/extractor_off,
// no failure is counted and the source never pauses; a structured page
// (ODTÜ KİM) is still read and published; a club list and a sitemap still
// run; the quick import answers 503 before any limit is spent.
func TestPipeline_NoLanguageModelFailsClosed(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{FailLimit: 2}, func(d *ingest.Deps) { d.Extractor = nil })
	ctx := t.Context()
	uni := e.university(t, "ODTUN", "Orta Doğu Teknik Üniversitesi", "odtun.example.org")
	page := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage, URL: metuEvents,
		UniversityID: uni.ID})
	e.fixture(t, metuEvents, "metu_announce.html", "text/html")
	kim := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage,
		URL: "https://kim2.example.org/tr/etkinlikler", UniversityID: uni.ID})
	e.fixture(t, kim.URL, "metu_events.html", "text/html")
	list := e.source(t, ingest.SourceInput{Kind: ingest.KindClubList, Adapter: ingest.AdapterClubListBOUN, URL: bounList,
		UniversityID: uni.ID})
	e.fixture(t, bounList, "boun_clubs.html", "text/html")
	for range 3 {
		e.clk.Advance(7 * time.Hour)
		e.run(t)
	}
	s, _ := e.svc.AdminGetSource(ctx, admin(t), page.ID)
	if !s.Source.Enabled || s.Source.FailCount != 0 || len(s.Runs) != 3 || s.Runs[0].Outcome != ingest.OutcomeExtractError ||
		s.Runs[0].ErrorCode == nil || *s.Runs[0].ErrorCode != "extractor_off" || s.Source.ContentHash != nil {
		t.Fatalf("events source without a model = %+v runs %+v", s.Source, s.Runs)
	}
	if r := e.runs(t, kim.ID); len(r) == 0 || r[len(r)-1].Outcome != ingest.OutcomeOK || r[len(r)-1].Created != 5 {
		t.Fatalf("structured source without a model = %+v", r)
	}
	if l := e.runs(t, list.ID); len(l) == 0 || l[0].Outcome != ingest.OutcomeOK || l[0].Created == 0 {
		t.Fatalf("club list without a model = %+v", l)
	}
	if p, _ := e.svc.AdminListImportedEvents(ctx, admin(t), ingest.AdminEventQuery{}); len(p.Items) != 5 {
		t.Fatalf("events stored without a model = %d, want the structured page's 5", len(p.Items))
	}
	club, ca := quickClub(t, e, "QIN", "Robotik Kulübü")
	_, err := e.svc.QuickImport(ctx, ca, club, ingest.QuickImportInput{Text: quickPost})
	problemtest.WantProblem(t, err, 503, "unavailable")
	if n := limiterCalls(e); n != 0 {
		t.Fatalf("limiter calls without a model = %d", n)
	}
}

// TestPipeline_UnsureEventsWaitForReview (Q-82): of three valid candidates
// the one at least INGEST_PUBLISH_CONFIDENCE sure is public at once, the
// one between the floor and the threshold waits as pending_review (not
// public) until a platform admin approves it, the one under the floor is
// dropped; a very sure candidate whose evidence is not in the page is
// still rejected (the evidence rule holds for the real extractor).
func TestPipeline_UnsureEventsWaitForReview(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{MinConfidence: 0.6})
	ctx := t.Context()
	uni := e.university(t, "ODTUQ", "Orta Doğu Teknik Üniversitesi", "odtuq.example.org")
	e.ext.script = func(ingest.ExtractRequest) (ingest.Extraction, error) {
		return ingest.Extraction{Candidates: []ingest.Candidate{
			{Doc: 0, Title: "Film Gösterimi", StartDate: "2026-11-11", StartTime: "18:00", YearStated: true,
				Evidence: `11 KASIM 2026 18:00-21:30 / ETKİNLİK: "FİLM GÖSTERİMİ"`, Confidence: 0.9},
			{Doc: 0, Title: "Bilişim ve İnovasyon Günleri", StartDate: "2026-11-15", StartTime: "09:00", YearStated: true,
				Evidence: `15 KASIM 2026 09:00-15:00 / ETKİNLİK: "BİLİŞİM VE İNOVASYON GÜNLERİ"`, Confidence: 0.7},
			{Doc: 0, Title: "Güz Tiyatro Şenliği", StartDate: "2026-11-28", YearStated: true,
				Evidence: `28 - 29 KASIM 2026 19:00-22:00 / ETKİNLİK: "GÜZ TİYATRO ŞENLİĞİ"`, Confidence: 0.5},
			{Doc: 0, Title: "Uydurma Konser", StartDate: "2026-11-20", YearStated: true,
				Evidence: "20 KASIM 2026 UYDURMA KONSER", Confidence: 0.99},
		}}, nil
	}
	src := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage, URL: metuEvents,
		UniversityID: uni.ID})
	e.fixture(t, metuEvents, "metu_announce.html", "text/html")
	e.run(t)
	if r := e.runs(t, src.ID); len(r) != 1 || r[0].Created != 2 || r[0].Rejected != 2 {
		t.Fatalf("run = %+v", r)
	}
	public, _ := e.svc.ListImportedEvents(ctx, authz.Anonymous(), ingest.EventQuery{})
	if len(public.Items) != 1 || public.Items[0].Event.Title != "Film Gösterimi" {
		t.Fatalf("public list = %+v", public.Items)
	}
	queue, _ := e.svc.AdminListImportedEvents(ctx, admin(t), ingest.AdminEventQuery{
		Filter: ingest.EventFilter{Statuses: []ingest.Status{ingest.StatusPendingReview}}})
	if len(queue.Items) != 1 || queue.Items[0].Event.Title != "Bilişim ve İnovasyon Günleri" {
		t.Fatalf("review queue = %+v", queue.Items)
	}
	waiting := queue.Items[0].Event.ID
	if _, err := e.svc.GetImportedEvent(ctx, authz.Anonymous(), waiting); err == nil {
		t.Fatal("an event pending review is public")
	}
	if !hasCounter(e.mod.Counters(), "items", "event_queued", 1) {
		t.Fatalf("counters = %+v", e.mod.Counters())
	}
	if _, err := e.svc.AdminSetEventStatus(ctx, admin(t), waiting, ingest.StatusImported); err != nil {
		t.Fatal(err)
	}
	if p, _ := e.svc.ListImportedEvents(ctx, authz.Anonymous(), ingest.EventQuery{}); len(p.Items) != 2 {
		t.Fatalf("public list after the approval = %d", len(p.Items))
	}
}

// TestPipeline_HijackedClubSitePausesUnread (B-07): the site an official
// list named for a (sensitive-named) club now serves Thai betting spam:
// it never reaches the extractor, the run is parse_error/content_mismatch,
// the source pauses (content_mismatch) and no event carries the club's
// name; another club's own site, its name only in the header, is read.
func TestPipeline_HijackedClubSitePausesUnread(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{})
	ctx := t.Context()
	uni := e.university(t, "ODTUH", "Orta Doğu Teknik Üniversitesi", "odtuh.example.org")
	adt, _, err := e.dir.ImportClub(ctx, directory.ImportedClub{UniversityID: uni.ID, Name: "Atatürkçü Düşünce Topluluğu (ADT)",
		Category: directory.CategoryOther, Job: "test"})
	if err != nil {
		t.Fatal(err)
	}
	cdt, _, err := e.dir.ImportClub(ctx, directory.ImportedClub{UniversityID: uni.ID, Name: "Çağdaş Dans Topluluğu (ÇDT)",
		Category: directory.CategoryArts, Job: "test"})
	if err != nil {
		t.Fatal(err)
	}
	const spamSite, ownSite = "https://adt.example.org/", "https://cdt.example.edu.tr/"
	spam := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage, URL: spamSite,
		Label: "Atatürkçü Düşünce Topluluğu (ADT)", UniversityID: uni.ID, ClubOrgID: &adt})
	own := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage, URL: ownSite,
		Label: "Çağdaş Dans Topluluğu (ÇDT)", UniversityID: uni.ID, ClubOrgID: &cdt})
	e.fixture(t, spamSite, "club_site_hijacked.html", "text/html")
	e.fixture(t, ownSite, "club_site_cdt.html", "text/html")
	e.run(t)
	if e.ext.count() != 1 {
		t.Fatalf("extractor calls = %d, want only the club's own site", e.ext.count())
	}
	s, _ := e.svc.AdminGetSource(ctx, admin(t), spam.ID)
	if s.Source.Enabled || s.Source.PausedReason == nil || *s.Source.PausedReason != ingest.PausedContentMismatch ||
		len(s.Runs) != 1 || s.Runs[0].Outcome != ingest.OutcomeParseError || s.Runs[0].ErrorCode == nil ||
		*s.Runs[0].ErrorCode != "content_mismatch" {
		t.Fatalf("hijacked site = %+v runs %+v", s.Source, s.Runs)
	}
	all, _ := e.svc.AdminListImportedEvents(ctx, admin(t), ingest.AdminEventQuery{})
	for _, v := range all.Items {
		if v.Event.ClubOrgID != nil && *v.Event.ClubOrgID == adt {
			t.Fatalf("an event under the hijacked club: %+v", v.Event)
		}
	}
	if r := e.runs(t, own.ID); len(r) != 1 || r[0].Outcome != ingest.OutcomeOK || r[0].Created == 0 {
		t.Fatalf("own site = %+v", r)
	}
	public, _ := e.svc.ListImportedEvents(ctx, authz.Anonymous(), ingest.EventQuery{ClubOrgID: &cdt})
	if len(public.Items) == 0 {
		t.Fatal("the club's own events are not public")
	}
}
