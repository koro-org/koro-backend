package ingest

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestMask_B15_FixturesLeaveNoName (BE-219, saha testi B-15, T-434): the
// shapes of the field test's pages, their people invented, leave for the
// extractor without a name written without a title (a foreign trainer
// before "Sensei" and after "eğitmen", the second of "X ve Y'nin
// öncülüğünde", a given name alone, a memorial in an event's name in
// capitals), without a link's path or an @handle; the events' wording,
// dates, places and a named hall stay.
func TestMask_B15_FixturesLeaveNoName(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ad := defaultAdapters()
	cases := []struct {
		file, url, contentType string
		adapter                AdapterName
		leaked, kept           []string
	}{
		{
			file: "b15_itu_trainer.json", url: "https://etkinlik.itu.edu.tr/public/embed/etkinlikler.aspx",
			contentType: "application/json", adapter: AdapterJSONAPI,
			leaked: []string{"Akio", "Reibun", "Hana", "Örnekawa", "ornek.kullanici", "aikido?ref"},
			kept: []string{"EtkinlikAdı: Aikido Semineri", "[kişi] Sensei", "eğitmen [kişi] yönetiminde",
				"Merkez Spor Salonu'nda", "Kayıt: https://forms.example.org", "2026-12-12T14:00:00"},
		},
		{
			file: "b15_club_history.html", url: "https://yelken.example.org/hakkimizda", contentType: "text/html",
			adapter: AdapterHTMLPage,
			leaked: []string{"Deneme", "Denizci'nin", "Ayşe", "Örnekoğlu'nun", "Zeynep", "Rüzgaroğlu", "ornek.kisi",
				"yelken@"},
			kept: []string{"[kişi] ve [kişi] öncülüğünde kuruldu", "Antrenörümüz [kişi] her cumartesi Kilyos'ta",
				"[kişi] ve [kişi] hazırladığı", "12 Aralık 2026 10:00 — Kış Regatası brifingi, Mehmet Örnekoğlu Konferans Salonu",
				"19 Aralık 2026 18:00 — Denizcilik Söyleşisi: Kaptan [kişi] ile açık denizler", "[hesap] hesabına"},
		},
		{
			file: "b15_metu_memorial.html", url: "https://kim.metu.edu.tr/tr/etkinlikler", contentType: "text/html",
			adapter: AdapterHTMLPage,
			leaked:  []string{"DENEME", "ÖRNEKOĞLU"},
			kept: []string{`12 ARALIK 2026 13:00-18:00 / ETKİNLİK: "[kişi] ANISINA SATRANÇ TURNUVASI" / YER: KÜLTÜR KONGRE MERKEZİ`,
				`10 ARALIK 2026 12:00 / ETKİNLİK: "ATATÜRK'Ü ANMA TÖRENİ" / YER: DEVRİM STADYUMU`, "SATRANÇ TOPLULUĞU"},
		},
		{
			file: "b15_form_link.html", url: "https://veti.example.org/etkinlikler", contentType: "text/html",
			adapter: AdapterHTMLPage,
			leaked:  []string{"ornek.kullanici", "ornek_kullanici", "ornek.kisi", "viewform", "usp="},
			kept: []string{"Hayvan Hakları Paneli", "5 Aralık 2026 15:00, Kültür Merkezi. Kayıt formu: https://docs.example.org",
				"linktr.example.org (www.example.org)"},
		},
	}
	for _, c := range cases {
		p, err := ad[c.adapter].Parse(ctx, Source{}, fixture(t, c.file, c.url, c.contentType))
		if err != nil || len(p.Docs) != 1 {
			t.Fatalf("%s: %d docs, %v", c.file, len(p.Docs), err)
		}
		masked := maskPersonalData(p.Docs[0].Text)
		for _, s := range c.leaked {
			if strings.Contains(masked, s) {
				t.Errorf("%s: mask kept %q:\n%s", c.file, s, masked)
			}
		}
		for _, s := range c.kept {
			if !strings.Contains(masked, s) {
				t.Errorf("%s: mask lost %q:\n%s", c.file, s, masked)
			}
		}
	}
}

// TestMask_KeepsEventWordingPlacesAndPublicFigures (BE-219): what the name
// mask must not take: event names and topics in title case, an ambiguous
// given name without a known surname ("Deniz Feneri", "Bahar Şenliği"), a
// place or an institution named after a person, Atatürk's names, acronyms
// before a cue, a company after "with", a time after "@".
func TestMask_KeepsEventWordingPlacesAndPublicFigures(t *testing.T) {
	t.Parallel()
	for _, s := range []string{
		"Deniz Feneri Gezisi ve Bahar Şenliği, Umut Yürüyüşü",
		"Türk Halk Müziği Konseri — Yapay Zeka Semineri — Future Engineers Summit",
		"Mehmet Akif Ersoy Üniversitesi, Fatih Kampüsü, Yaşar Üniversitesi Konferans Salonu",
		"10 Kasım Atatürk'ü Anma Töreni; Mustafa Kemal'in Gençliğe Hitabesi",
		"Çanakkale Şehitlerini Anma Programı",
		"ODTÜ KİM tarafından düzenlenen etkinlik; Bilgisayar Topluluğu tarafından",
		"Meet with Google — saat @18:00",
		"SİNEMA TOPLULUĞU 11 KASIM 2026 18:00-21:30 FİLM GÖSTERİMİ",
		"Kariyer Merkezi eşliğinde CV Atölyesi",
	} {
		if got := maskPersonalData(s); got != s {
			t.Errorf("mask changed %q:\n%q", s, got)
		}
	}
}

// TestTitleNamesPerson (BE-219, B-15): a title that carries a mask, that
// the mask finds a person in, with two name-like words before a
// performance word or a possessive after a name-like word may name a
// person; topics, genres, places and Atatürk do not.
func TestTitleNamesPerson(t *testing.T) {
	t.Parallel()
	for _, s := range []string{
		"[kişi] ile Söyleşi", "Ayşe Örnekoğlu ile Söyleşi", "Akio Reibun Konseri", "AKIO REIBUN KONSERİ",
		"Akio Reibun'un Aikido Semineri", "Deneme Örnekoğlu Anısına Satranç Turnuvası", "DJ Örnek Gecesi",
		"In Memory of Jane Sample", "Hana Örnekawa Söyleşisi", "Zeynep'in Doğum Günü Partisi",
	} {
		if !titleNamesPerson(s) {
			t.Errorf("titleNamesPerson(%q) = false", s)
		}
	}
	for _, s := range []string{
		"Film Gösterimi", "Future Engineers Summit", "Kış Konseri", "Aikido Gösterisi/Semineri",
		"Türk Halk Müziği Konseri", "Boğaziçi Caz Korosu Konseri", "Akustik Gitar Dinletisi", "Modern Dans Gösterisi",
		"Bahar Şenliği", "Deniz Feneri Gezisi", "Yapay Zeka'nın Geleceği", "İstanbul'da Kariyer Günü",
		"10 Kasım Atatürk'ü Anma Töreni", "Çanakkale Şehitlerini Anma", "Kampüs Rock Konseri", "Satranç Turnuvası",
	} {
		if titleNamesPerson(s) {
			t.Errorf("titleNamesPerson(%q) = true", s)
		}
	}
}

// TestValidate_TitleNamingAPersonIsFlagged (BE-219): a valid candidate
// whose title may name a person is flagged (never public before review);
// a title the extractor wrote with a mask is cleaned and flagged too.
func TestValidate_TitleNamingAPersonIsFlagged(t *testing.T) {
	t.Parallel()
	loc := istanbul(t)
	today := time.Date(2026, 11, 11, 10, 0, 0, 0, loc)
	text := maskPersonalData(`20 ARALIK 2026 19:00 / ETKİNLİK: "AKIO REIBUN KONSERİ"` + "\n" +
		`12 ARALIK 2026 13:00 / ETKİNLİK: "DENEME ÖRNEKOĞLU ANISINA SATRANÇ TURNUVASI"`)
	docs := []Document{{Text: text}}
	cand := func(title, date, evidence string) Candidate {
		return Candidate{Title: title, StartDate: date, YearStated: true, Evidence: evidence, Confidence: 0.9}
	}
	for _, c := range []struct {
		cand   Candidate
		title  string
		person bool
	}{
		{cand("Akio Reibun Konseri", "2026-12-20", `20 ARALIK 2026 19:00 / ETKİNLİK: "AKIO REIBUN KONSERİ"`), "Akio Reibun Konseri", true},
		{cand("[kişi] Anısına Satranç Turnuvası", "2026-12-12", `12 ARALIK 2026 13:00 / ETKİNLİK: "[kişi] ANISINA SATRANÇ TURNUVASI"`),
			"Anısına Satranç Turnuvası", true},
		{cand("Satranç Turnuvası", "2026-12-12", `12 ARALIK 2026 13:00 / ETKİNLİK: "[kişi] ANISINA SATRANÇ TURNUVASI"`),
			"Satranç Turnuvası", false},
	} {
		ev, reason := validateCandidate(c.cand, docs, today, loc, 0.5)
		if reason != "" || ev.Title != c.title || ev.PersonInTitle != c.person {
			t.Errorf("%q: event %+v, reason %q", c.cand.Title, ev, reason)
		}
	}
}
