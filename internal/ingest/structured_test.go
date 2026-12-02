package ingest_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"koro/internal/directory"
	"koro/internal/ingest"
)

// importedEvents returns every imported event by title (admin view).
func (e *env) importedEvents(t *testing.T) map[string]ingest.EventView {
	t.Helper()
	page, err := e.svc.AdminListImportedEvents(t.Context(), admin(t), ingest.AdminEventQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]ingest.EventView{}
	for _, v := range page.Items {
		out[v.Event.Title] = v
	}
	return out
}

// TestPipeline_StructuredSources_NoExtractor (BE-217, B-04/B-05): İTÜ's
// JSON and ODTÜ KİM's page are stored without the language model (no
// call, no token): every event with the structured confidence, its fields
// as the evidence, masked (a person in a title is cleaned out), the KİM
// event with the club its line names; İTÜ's two lists give each event
// once.
func TestPipeline_StructuredSources_NoExtractor(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{})
	ctx := t.Context()
	uni := e.university(t, "ODTU3", "Orta Doğu Teknik Üniversitesi", "metu3.example.org")
	clubID, _, err := e.dir.ImportClub(ctx, directory.ImportedClub{UniversityID: uni.ID, Name: "Sinema Topluluğu",
		Category: directory.CategoryArts, Job: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.UpsertImportedClub(ctx, ingest.ImportedClub{ClubOrgID: clubID, UniversityID: uni.ID,
		NameKey: directory.ClubNameKey("Sinema Topluluğu"), FirstSeenAt: t0, LastSeenAt: t0}); err != nil {
		t.Fatal(err)
	}
	kim := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage, URL: metuEvents, UniversityID: uni.ID})
	e.fixture(t, metuEvents, "metu_events.html", "text/html")
	itu := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterJSONAPI, URL: ituEvents, UniversityID: uni.ID})
	e.fixture(t, ituEvents, "itu_events.json", "application/json")
	e.run(t)

	if n := e.ext.count(); n != 0 {
		t.Fatalf("the extractor was called %d times for structured sources", n)
	}
	for id, want := range map[string]int{kim.ID.String(): 5, itu.ID.String(): 6} {
		src := kim
		if id == itu.ID.String() {
			src = itu
		}
		runs := e.runs(t, src.ID)
		if len(runs) != 1 || runs[0].Outcome != ingest.OutcomeOK || runs[0].Created != want || runs[0].Rejected != 0 ||
			runs[0].InputTokens != 0 || runs[0].OutputTokens != 0 {
			t.Fatalf("run of %s = %+v", src.URL, runs)
		}
	}
	events := e.importedEvents(t)
	if len(events) != 11 {
		t.Fatalf("events = %d", len(events))
	}
	film, ok := events["FİLM GÖSTERİMİ"]
	if !ok || film.Club == nil || film.Club.ID != clubID || film.Event.Confidence != 0.95 ||
		film.Event.Status != ingest.StatusImported || *film.Event.LocationText != "FİZİK U-2" || film.Event.Category != "culture" {
		t.Fatalf("film = %+v club %+v", film.Event, film.Club)
	}
	istanbul, _ := time.LoadLocation("Europe/Istanbul")
	if want := time.Date(2026, 11, 11, 18, 0, 0, 0, istanbul); !film.Event.StartsAt.Equal(want) {
		t.Fatalf("start = %s, want %s", film.Event.StartsAt, want)
	}
	if fuar := events["KİTAP FUARI"]; !fuar.Event.AllDay || fuar.Event.EndsAt == nil {
		t.Fatalf("fuar = %+v", fuar.Event)
	}
	ieee, ok := events["IEEE Semineri"]
	if !ok || !strings.Contains(ieee.Event.Evidence, "EtkinlikBaslangicTarihi: 2026-11-30T13:00:00") ||
		!strings.Contains(ieee.Event.Evidence, "[kişi]") || ieee.SourceHost != "etkinlik.itu.edu.tr" {
		t.Fatalf("ieee = %+v", ieee.Event)
	}
	// The speaker's name left the title, but it was there: the event waits
	// for review (BE-219 person_in_title, BE-233).
	if ieee.Event.Status != ingest.StatusPendingReview ||
		!slices.Equal([]string(ieee.Event.ReviewReasons), []string{string(ingest.ReviewPersonInTitle)}) {
		t.Fatalf("ieee status %s reasons %v", ieee.Event.Status, ieee.Event.ReviewReasons)
	}
	for title, v := range events {
		if strings.Contains(title, "Deneme") || strings.Contains(v.Event.Evidence, "Deneme") {
			t.Fatalf("a person was stored: %q %q", title, v.Event.Evidence)
		}
	}
	if !hasCounter(e.mod.Counters(), "items", "event_structured", 11) {
		t.Fatalf("counters = %+v", e.mod.Counters())
	}
}

// TestPipeline_ClubPageFeedBecomesRecurringSource (BE-217, B-09): a club's
// page that names its feed adds it as a recurring source of the club; the
// feed (an iCalendar here) gives the club's events without the model.
func TestPipeline_ClubPageFeedBecomesRecurringSource(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{})
	ctx := t.Context()
	uni := e.university(t, "ODTU4", "Orta Doğu Teknik Üniversitesi", "metu4.example.org")
	clubID, _, err := e.dir.ImportClub(ctx, directory.ImportedClub{UniversityID: uni.ID, Name: "ODTÜ Gastronomi Topluluğu",
		Category: directory.CategoryHobby, Job: "test"})
	if err != nil {
		t.Fatal(err)
	}
	e.ext.script = func(ingest.ExtractRequest) (ingest.Extraction, error) { return ingest.Extraction{}, nil }
	site := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage,
		URL: "https://gastro.example.org/", UniversityID: uni.ID, ClubOrgID: &clubID, Label: "ODTÜ Gastronomi Topluluğu"})
	e.fixture(t, site.URL, "club_wordpress_list.html", "text/html")
	e.run(t)
	all, err := e.svc.AdminListSources(ctx, admin(t), ingest.SourceQuery{Filter: ingest.SourceFilter{Kind: ingest.KindEvents}, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var feed *ingest.Source
	for i, s := range all.Items {
		if s.ParentID != nil {
			feed = &all.Items[i]
		}
	}
	if feed == nil || feed.URL != "https://gastro.example.org/feed/" || feed.Adapter != ingest.AdapterRSS ||
		feed.IntervalSeconds != int((6*time.Hour)/time.Second) || feed.ClubOrgID == nil || *feed.ClubOrgID != clubID || !feed.Enabled {
		t.Fatalf("feed source = %+v (of %d)", feed, len(all.Items))
	}
	if r := e.runs(t, site.ID); len(r) != 1 || r[0].Created != 1 {
		t.Fatalf("site run = %+v", r)
	}

	calls := e.ext.count()
	e.fixture(t, feed.URL, "club_calendar.ics", "text/calendar")
	e.run(t)
	if e.ext.count() != calls {
		t.Fatal("an iCalendar feed went to the extractor")
	}
	events := e.importedEvents(t)
	walk, ok := events["Elmadağ Yürüyüşü"]
	if !ok || walk.Club == nil || walk.Club.ID != clubID || walk.Event.Category != "trip" ||
		walk.Event.SourceURL != "https://gastro.example.org/feed/" {
		t.Fatalf("events = %+v", events)
	}
	if _, ok := events["İptal: Tırmanış Eğitimi"]; ok {
		t.Fatal("a cancelled event was stored")
	}

	// The page names the same feed on its next run: no second source.
	if _, err := e.svc.AdminRunSource(ctx, admin(t), site.ID); err != nil {
		t.Fatal(err)
	}
	e.fetch.Set(site.URL, ingest.Page{ContentType: "text/html", Body: []byte(mustRead(t, "club_wordpress_list.html") + " ")})
	e.clk.Advance(time.Minute)
	e.run(t)
	again, _ := e.svc.AdminListSources(ctx, admin(t), ingest.SourceQuery{Filter: ingest.SourceFilter{Kind: ingest.KindEvents}, Limit: 50})
	if len(again.Items) != len(all.Items) {
		t.Fatalf("sources after the second run = %d, want %d", len(again.Items), len(all.Items))
	}
}

// TestPipeline_PilotEventPagesReadWithoutModel (BE-217, B-10): Boğaziçi's
// takvim sitemap and YTÜ's list (no year) lead to their detail pages, each
// stored from its labels without the model.
func TestPipeline_PilotEventPagesReadWithoutModel(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{})
	uni := e.university(t, "YTU5", "Yıldız Teknik Üniversitesi", "ytu5.example.org")
	list := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage,
		URL: "https://www.yildiz.edu.tr/universite/haberler/ytu-etkinlik-takvimi", UniversityID: uni.ID})
	e.fixture(t, list.URL, "ytu_events_list.html", "text/html")
	sm := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterSitemap,
		URL: "https://takvim.bogazici.edu.tr/tr/site/events", UniversityID: uni.ID})
	e.fetch.Set(sm.URL, ingest.Page{ContentType: "text/xml", Body: []byte(`<?xml version="1.0" encoding="utf-8"?>` +
		`<urlset xmlns="https://www.sitemaps.org/schemas/sitemap/0.9"><url>` +
		`<loc>https://takvim.bogazici.edu.tr/tr/events/bu/romantik-izler/16873</loc><changefreq>daily</changefreq></url></urlset>`)})
	e.fixture(t, "https://takvim.bogazici.edu.tr/tr/events/bu/romantik-izler/16873", "boun_takvim_event.html", "text/html")
	e.fixture(t, "https://www.yildiz.edu.tr/universite/ytu-etkinlik-takvimi/22-iltek-gunleri", "ytu_event.html", "text/html")
	for range 5 { // one page per host per tick
		e.clk.Advance(time.Minute)
		e.run(t)
	}
	if n := e.ext.count(); n != 0 {
		t.Fatalf("the extractor was called %d times", n)
	}
	if r := e.runs(t, list.ID); len(r) == 0 || r[len(r)-1].Created != 3 {
		t.Fatalf("list run = %+v", r)
	}
	events := e.importedEvents(t)
	boun, ok1 := events["Romantik İzler"]
	iltek, ok2 := events["22. İLTEK Günleri"]
	if !ok1 || !ok2 || boun.Event.AllDay || *boun.Event.LocationText != "Albert Long Hall" || iltek.Event.EndsAt == nil ||
		iltek.SourceHost != "www.yildiz.edu.tr" || iltek.Event.Confidence != 0.95 {
		t.Fatalf("events = %+v", events)
	}
}
