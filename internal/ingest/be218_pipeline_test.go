package ingest_test

import (
	"fmt"
	"strings"
	"testing"

	"koro/internal/directory"
	"koro/internal/ingest"
)

// TestPipeline_ZeroYieldAlarmOnlyAfterAYield (B-14): the "getiri
// sıfırlandı" alarm fires for a source that yielded and then comes back
// empty ZeroYieldAlarm times in a row, never for one that never yielded
// (14 of 18 club sites of the field test would have raised it).
func TestPipeline_ZeroYieldAlarmOnlyAfterAYield(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{ZeroYieldAlarm: 2})
	ctx := t.Context()
	uni := e.university(t, "ODTU", "Orta Doğu Teknik Üniversitesi", "metu.example.org")
	never := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage,
		URL: "https://bos.example.org/", UniversityID: uni.ID})
	yielder := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage,
		URL: "https://dolu.example.org/", UniversityID: uni.ID})
	// A page shorter than a few lines is not read at all (BE-217): the
	// filler keeps every body above that.
	const filler = "<p>Topluluğumuz kampüste her hafta buluşmalar, eğitimler, söyleşiler ve gezi programları " +
		"düzenliyor. Etkinliklerimize bütün öğrenciler katılabilir; duyurular bu sayfada ve topluluk panosunda " +
		"yayımlanır.</p>"
	page := func(url, body string) {
		e.fetch.Set(url, ingest.Page{ContentType: "text/html",
			Body: []byte("<html><body><main>" + body + filler + "</main></body></html>")})
	}
	for i := range 4 {
		page(never.URL, fmt.Sprintf("<p>Hakkımızda, sürüm %d</p>", i))
		body := fmt.Sprintf("<p>Duyuru %d</p>", i)
		if i == 0 {
			body = "<p>Satranç Turnuvası 21.11.2026</p>"
		}
		page(yielder.URL, body)
		for _, s := range []ingest.Source{never, yielder} {
			if _, err := e.svc.AdminRunSource(ctx, admin(t), s.ID); err != nil {
				t.Fatal(err)
			}
		}
		e.run(t)
	}
	for _, s := range []ingest.Source{never, yielder} {
		for _, r := range e.runs(t, s.ID) {
			if r.Outcome != ingest.OutcomeOK {
				t.Fatalf("run of %s = %+v", s.URL, r)
			}
		}
	}
	var alarms []string
	for _, l := range strings.Split(e.logs.String(), "\n") {
		if strings.Contains(l, "yields nothing anymore") {
			alarms = append(alarms, l)
		}
	}
	if len(alarms) != 1 || !strings.Contains(alarms[0], yielder.ID.String()) {
		t.Fatalf("alarms = %q, want one for %s", alarms, yielder.ID)
	}
}

// TestPipeline_ClubSpelledCloseToAnotherWaitsForReview (B-11): a list entry
// whose name key is one typo from a club the university's lists already
// opened is opened (never merged by guess) but waits for a platform admin.
func TestPipeline_ClubSpelledCloseToAnotherWaitsForReview(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{})
	ctx := t.Context()
	uni := e.university(t, "ODTU", "Orta Doğu Teknik Üniversitesi", "metu.example.org")
	typo, _, err := e.dir.ImportClub(ctx, directory.ImportedClub{UniversityID: uni.ID, Name: "Blockhain Topluluğu",
		Category: directory.CategoryOther, Job: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.UpsertImportedClub(ctx, ingest.ImportedClub{ClubOrgID: typo, UniversityID: uni.ID,
		NameKey: directory.ClubNameKey("Blockhain Topluluğu"), FirstSeenAt: t0, LastSeenAt: t0}); err != nil {
		t.Fatal(err)
	}
	const list = "https://www.yildiz.example.org/kampus/ogrenci-kulupleri"
	e.source(t, ingest.SourceInput{Kind: ingest.KindClubList, Adapter: ingest.AdapterClubListYTU, URL: list, UniversityID: uni.ID})
	e.fetch.Set(list, ingest.Page{ContentType: "text/html", Body: []byte(`<html><body><div class="accordion-item">` +
		`<button class="accordion-button">Bilim ve Teknoloji Kulüpleri — 2 Kulüp</button>` +
		`<div class="accordion-body"><ol><li>Blockchain Kulübü</li><li>Robotik Kulübü</li></ol></div></div></body></html>`)})
	e.run(t)
	rows, err := e.store.ListImportedClubs(ctx, ingest.ImportedClubFilter{UniversityID: &uni.ID}, nil, 100)
	if err != nil || len(rows) != 3 {
		t.Fatalf("imported clubs = %+v %v", rows, err)
	}
	for _, r := range rows {
		// The close spelling waits; the other new club of a mapped label and
		// the earlier club do not.
		if want := r.NameKey == "blockchain"; r.NeedsReview != want {
			t.Errorf("club %q review = %v, want %v", r.NameKey, r.NeedsReview, want)
		}
	}
}
