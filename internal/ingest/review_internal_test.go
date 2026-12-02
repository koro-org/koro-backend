package ingest

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// TestEvidence_GapsAndCheck (BE-233): the fields an evidence quote shows
// (a Turkish suffix, a numeric or English date, "saat 18", "6 pm", a range
// of days, "online") and the ones it does not; the queue's evidence check
// takes the title and the date from the quote and every other fact from
// the page.
func TestEvidence_GapsAndCheck(t *testing.T) {
	t.Parallel()
	loc, err := time.LoadLocation("Europe/Istanbul")
	if err != nil {
		t.Fatal(err)
	}
	at := func(d, h, m int) time.Time { return time.Date(2026, 11, d, h, m, 0, 0, loc) }
	ev := func(title string, start time.Time, allDay bool, end *time.Time, place, quote string) ImportedEvent {
		e := ImportedEvent{Title: title, StartsAt: start.UTC(), AllDay: allDay, EndsAt: end, Evidence: quote}
		if place != "" {
			e.LocationText = &place
		}
		return e
	}
	end := func(d, h, m int) *time.Time { u := at(d, h, m).UTC(); return &u }
	for _, tc := range []struct {
		name string
		e    ImportedEvent
		want []string
	}{
		{"everything quoted", ev("Film Gösterimi", at(11, 18, 0), false, end(11, 21, 30), "Fizik U-2",
			`11 KASIM 2026 18:00-21:30 / ETKİNLİK: "FİLM GÖSTERİMİ" / YER: FİZİK U-2`), []string{}},
		{"a suffix and a numeric date", ev("Resim Sergisi", at(7, 0, 0), true, nil, "",
			"07.11.2026 tarihinde Resim Sergisinde buluşalım"), []string{}},
		{"an English date and pm", ev("Career Talk", at(19, 18, 30), false, nil, "", "Nov 19, 6:30 pm — Career Talk"),
			[]string{}},
		{"saat 18 and online", ev("Söyleşi", at(20, 18, 0), false, nil, "online", "20 Kasım saat 18'de Zoom'da söyleşi"),
			[]string{}},
		{"two days", ev("Tiyatro Şenliği", at(28, 0, 0), true, end(29, 23, 59), "",
			"Tiyatro Şenliği 28 - 29 Kasım"), []string{}},
		{"a structured reader's ISO fields", ev("Kariyer Günü", at(12, 14, 0), false, end(12, 17, 30), "Mavi Salon",
			"name: Kariyer Günü\nstartDate: 2026-11-12T14:00:00+03:00\nendDate: 2026-11-12T17:30:00+03:00\nlocation: Mavi Salon"),
			[]string{}},
		{"compact iCal times", ev("Kariyer Günü", at(12, 14, 0), false, nil, "", "SUMMARY: Kariyer Günü\nDTSTART: 20261112T140000"),
			[]string{}},
		{"the title elsewhere", ev("Güz Tiyatro Şenliği", at(28, 19, 0), false, nil, "", "28 KASIM 2026 19:00 / ETKİNLİK:"),
			[]string{fieldTitle}},
		{"a day without its month", ev("Kariyer Günü", at(12, 0, 0), true, nil, "", "Kariyer Günü: 12'sinde, kampüste"),
			[]string{fieldStartsAt}},
		{"a time not quoted", ev("Kariyer Günü", at(12, 14, 0), false, nil, "", "Kariyer Günü 12 Kasım"),
			[]string{fieldStartsAt}},
		{"an end and a place not quoted", ev("Kariyer Günü", at(12, 14, 0), false, end(13, 17, 0), "Mavi Salon",
			"Kariyer Günü 12 Kasım 14:00"), []string{fieldEndsAt, fieldLocation}},
	} {
		if got := evidenceGaps(tc.e, loc); !slices.Equal(got, tc.want) {
			t.Errorf("%s: gaps %v, want %v", tc.name, got, tc.want)
		}
	}
	// The check: the place quoted nowhere but written on the page passes;
	// made up (nowhere on the page) it fails; a title missing from the
	// quote fails even when the page has it.
	e := ev("Kariyer Günü", at(12, 14, 0), false, nil, "Mavi Salon", "Kariyer Günü 12 Kasım 14:00")
	page := "Etkinlikler\nKariyer Günü 12 Kasım 14:00\nYer: Mavi Salon\n"
	if !evidenceHolds(e, page, loc) {
		t.Error("a place on the page fails the check")
	}
	if evidenceHolds(e, strings.ReplaceAll(page, "Mavi Salon", "Kırmızı Salon"), loc) {
		t.Error("a made-up place passes the check")
	}
	e.Evidence = "12 Kasım 14:00"
	if evidenceHolds(e, page, loc) {
		t.Error("a quote without the title passes the check")
	}
}

// TestSiteSuspicion_SpamWordsAndMixedScript (BE-233): two kinds of spam
// words make any page suspect, one does not (a "Casino Night"); a club's
// own site partly in another script is suspect, a university page or a
// short text is not judged by its script.
func TestSiteSuspicion_SpamWordsAndMixedScript(t *testing.T) {
	t.Parallel()
	html := func(body string) Page {
		return Page{URL: "https://kulup.example.org/", ContentType: "text/html", Body: []byte("<html><body>" + body + "</body></html>")}
	}
	latin := "Satranç Topluluğu bu dönem her hafta turnuva ve eğitim düzenliyor, herkesi bekliyoruz. "
	thai := "สล็อตเว็บตรงแตกง่ายสมัครสมาชิกใหม่รับโบนัสทันที"
	for _, tc := range []struct {
		name string
		club bool
		page Page
		want siteCheck
	}{
		{"the club's own page", true, html("<p>" + latin + "Satranç Turnuvası 24.11.2026</p>"), ""},
		{"a casino night", true, html("<p>" + latin + "Casino Night 24.11.2026</p>"), ""},
		{"injected betting spam", true, html("<p>" + latin + "</p><div>deneme bonusu veren siteler, canlı bahis</div>"), checkSpam},
		{"spam on a university page", false, html("<p>Etkinlikler</p><a>casino siteleri</a><a>slot oyunları</a>"), checkSpam},
		{"a club page partly in Thai", true, html("<p>" + latin + "</p><p>" + thai + "</p>"), checkMixed},
		{"a university page partly in Thai", false, html("<p>" + latin + "</p><p>" + thai + "</p>"), ""},
		{"a short mixed text", true, html("<p>Gösteri สล็อต</p>"), ""},
	} {
		if got := siteSuspicion(tc.club, tc.page, nil); got != tc.want {
			t.Errorf("%s: siteSuspicion = %q, want %q", tc.name, got, tc.want)
		}
	}
}
