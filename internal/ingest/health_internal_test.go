package ingest

import (
	"testing"
)

// TestSiteHealth_HijackedClubSiteFails (BE-216, saha testi B-07): a club's
// site whose domain changed hands (Thai betting spam, the club named
// nowhere) fails; so does an English spam page without the club's name
// and a fetch that ended on another domain; the club's own page passes
// with its name only in the title and the header, a Turkish suffix on a
// name word or the abbreviation alone, and a www. redirect is the same site.
func TestSiteHealth_HijackedClubSiteFails(t *testing.T) {
	t.Parallel()
	const host = "cdt.example.edu.tr"
	names := []string{"ÇAĞDAŞ DANS TOPLULUĞU (ÇDT)", "Çağdaş Dans Topluluğu"}
	own := fixture(t, "club_site_cdt.html", "https://cdt.example.edu.tr/", "text/html")
	hijacked := fixture(t, "club_site_hijacked.html", "https://adt.example.org/", "text/html")
	adt := []string{"Atatürkçü Düşünce Topluluğu (ADT)"}
	html := func(body string) Page {
		return Page{URL: "https://kulup.example.org/", ContentType: "text/html", Body: []byte(body)}
	}
	moved := own
	moved.URL = "https://parked-domains.example.net/lander"
	www := own
	www.URL = "https://www.example.edu.tr/"
	for _, tc := range []struct {
		name  string
		host  string
		page  Page
		names []string
		want  siteCheck
	}{
		{"the hijacked site", "adt.example.org", hijacked, adt, checkScript},
		{"latin spam without the name", "kulup.example.org", html(`<main><p>Best online casino bonus 20.11.2026
			spin now and win, free bets every day for new players, register today</p></main>`), adt, checkName},
		{"moved to another domain", host, moved, names, checkDomain},
		{"the club's own page", host, own, names, ""},
		{"www of the same site", "example.edu.tr", www, names, ""},
		{"a suffixed name word", "kulup.example.org", html(`<main><p>Atatürkçülüğün ve düşüncenin yolunda
			bu dönem 3 Aralık 2026 tarihinde söyleşi var</p></main>`), adt, ""},
		{"the abbreviation alone", "kulup.example.org", html(`<header>ODTÜ ADT</header><main><p>Söyleşi 3 Aralık 2026</p></main>`),
			adt, ""},
		{"a name without distinctive words", "kulup.example.org", html(`<main><p>Gösteri 3 Aralık 2026</p></main>`),
			[]string{"Kulüp"}, ""},
	} {
		if got := siteMismatch(tc.host, tc.page, nil, tc.names); got != tc.want {
			t.Errorf("%s: siteMismatch = %q, want %q", tc.name, got, tc.want)
		}
	}
	// A feed or JSON club source is judged by its documents.
	if got := siteMismatch("kulup.example.org", Page{URL: "https://kulup.example.org/feed", ContentType: "application/rss+xml"},
		[]Document{{Text: "Kış Gösterisi\n5 Aralık 2026"}}, names); got != checkName {
		t.Errorf("feed without the name = %q", got)
	}
	abbrs, words := nameTokens("Atatürkçü Düşünce Topluluğu (ADT)")
	if len(abbrs) != 1 || abbrs[0] != "adt" || len(words) != 2 || words[0] != "ataturkcu" || words[1] != "dusunce" {
		t.Errorf("nameTokens = %v %v", abbrs, words)
	}
}
