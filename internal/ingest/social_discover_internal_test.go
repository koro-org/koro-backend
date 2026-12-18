package ingest

import (
	"net/url"
	"testing"
	"uuid"

	"koro/internal/directory"
)

// TestDiscovery_MatchHints (BE-223, R-006 §4.4): an account's name scores
// against its club's name, abbreviation (given, parenthesised, initials)
// and university; the university alone, or nothing, names no club (a
// person's account, the university's own) and is never added from a page.
func TestDiscovery_MatchHints(t *testing.T) {
	t.Parallel()
	site := "https://www.ornekuni.edu.tr"
	short := "OUNI"
	h := clubHints("Amatör Fotoğrafçılık Topluluğu (AFT)", "")
	h.unis = universityHints(directory.University{ShortName: &short, WebsiteURL: &site})
	for _, c := range []struct {
		handle string
		score  int
		club   bool
	}{
		{"ouniaft", matchAbbr + matchUni, true},
		{"amator_fotograf", matchName, true},
		{"fotografcilik.ouni", matchName + matchUni, true},
		{"ornekuni", matchUni, false},
		{"ayse.ornek", 0, false},
		{"photoclub", matchClubW, true},
	} {
		if score, club := h.match(c.handle); score != c.score || club != c.club {
			t.Errorf("match(%q) = %d %v, want %d %v", c.handle, score, club, c.score, c.club)
		}
	}
	if adk := clubHints("Atatürkçü Düşünce Kulübü", "ADK"); len(adk.abbrs) != 1 || adk.abbrs[0] != "adk" {
		t.Errorf("abbrs = %v", adk.abbrs)
	}
}

// TestDiscovery_LinktreePage (BE-223): a Linktree page is its host and one
// path segment, canonical https, the name's case kept.
func TestDiscovery_LinktreePage(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"https://linktr.ee/ERECBOUN": "https://linktr.ee/ERECBOUN", "http://www.linktr.ee/kulup/?utm=x": "https://linktr.ee/kulup",
		"https://linktr.ee/": "", "https://linktr.ee/a/b": "", "https://linktr.ee:8443/a": "", "https://example.org/a": "",
	} {
		u, _ := url.Parse(raw)
		page, _, ok := linktreePage(u)
		if page != want || ok != (want != "") {
			t.Errorf("linktreePage(%q) = %q %v, want %q", raw, page, ok, want)
		}
	}
}

// TestImport_CSVCells (BE-223): a platform cell's accounts: ';' separated,
// each its first word, a '(' note kept as an empty account (reported).
func TestImport_CSVCells(t *testing.T) {
	t.Parallel()
	items, err := importItems(uuid.Nil(), "kulup_adi,instagram,tiktok\nA,\"x (not); @y\",\nB,(not),@z\n")
	if err != nil {
		t.Fatal(err)
	}
	want := []struct{ club, handle, col string }{{"A", "x", "instagram"}, {"A", "@y", "instagram"}, {"B", "", "instagram"},
		{"B", "@z", "tiktok"}}
	if len(items) != len(want) {
		t.Fatalf("items = %+v", items)
	}
	for i, w := range want {
		if it := items[i]; it.ClubName != w.club || it.Handle != w.handle || it.Column != w.col {
			t.Errorf("item %d = %+v, want %+v", i, it, w)
		}
	}
}
