package ingest

import (
	"slices"
	"testing"

	"koro/internal/directory"
)

// TestClubList_ODTUIndexSpellingsAreNotClubs (B-11, B-12): the ODTÜ page's
// index spells clubs otherwise than its body; only the body's entries are
// clubs, and their names keep acronyms and Latin words ("Blockchain", not
// "Blockchaın"; "SIAM", "EESTEC LC").
func TestClubList_ODTUIndexSpellingsAreNotClubs(t *testing.T) {
	t.Parallel()
	p, err := defaultAdapters()[AdapterClubListMETU].Parse(t.Context(), Source{}, fixture(t, "metu_clubs_spellings.html",
		"https://kim.metu.edu.tr/tr/ogrenci-topluluklari", "text/html"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Araştırma Geliştirme Topluluğu", "Sosyal Bilim Topluluğu", "Blockchain Topluluğu",
		"SIAM Öğrenci Topluluğu", "EESTEC LC Ankara Topluluğu"}
	if got := clubNames(p.Clubs); !slices.Equal(got, want) {
		t.Fatalf("names = %q, want %q", got, want)
	}
	if c := p.Clubs[0]; c.Abbr != "AR-GE" || c.Website != "https://arge.example.org/" {
		t.Fatalf("ar-ge = %+v", c)
	}
}

// TestClubList_SameClubTwiceIsMerged (B-11): one page listing a club under
// two spellings (the conjunction, the university's name, a typo, the same
// abbreviation) gives one entry with what each copy adds.
func TestClubList_SameClubTwiceIsMerged(t *testing.T) {
	t.Parallel()
	var out []ClubCandidate
	for _, c := range []ClubCandidate{
		{Name: "Araştırma ve Geliştirme Topluluğu", Abbr: "AR-GE"},
		{Name: "Araştırma Geliştirme Topluluğu", Website: "https://arge.example.org/"},
		{Name: "ODTÜ Sosyal Bilim Topluluğu"},
		{Name: "Sosyal Bilim Topluluğu", Email: "sosyal@example.org"},
		{Name: "Blockhain Topluluğu"},
		{Name: "Blockchain Topluluğu"},
		{Name: "Avrupa Teknoloji Öğrencileri Topluluğu", Abbr: "BEST Ankara"},
		{Name: "BEST Ankara Topluluğu", Abbr: "best ankara"},
		{Name: "Satranç Topluluğu"},
		{Name: "Sanat Topluluğu"},
	} {
		if i := sameClubIndex(out, c); i >= 0 {
			out[i] = mergeClub(out[i], c)
			continue
		}
		out = append(out, c)
	}
	if len(out) != 6 || out[0].Website == "" || out[1].Email == "" {
		t.Fatalf("merged = %+v", out)
	}
	if similarClubKeys("dans", "fans") || similarClubKeys("ieee cs", "ieee pes") || !similarClubKeys("blockchain", "blockhain") {
		t.Error("similarClubKeys misjudges")
	}
}

// TestClubList_BounAdayIsAStatus (B-13): Boğaziçi's "ADAY" in the
// abbreviation field is the club's status, not part of its name.
func TestClubList_BounAdayIsAStatus(t *testing.T) {
	t.Parallel()
	p, err := defaultAdapters()[AdapterClubListBOUN].Parse(t.Context(), Source{}, fixture(t, "boun_clubs_aday.html",
		"https://kultursanat.bogazici.edu.tr/tr/pages/kulupler-ve-topluluklar/2482", "text/html"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range p.Clubs {
		names = append(names, clubDisplayName(c))
	}
	if want := []string{"Davranış Bilimleri Kulübü", "Eğitim Araştırma Kulübü", "Müzik Kulübü (BÜMK)"}; !slices.Equal(names, want) {
		t.Fatalf("names = %q, want %q", names, want)
	}
	if n, a := dropStatusAbbr("Bilim Kulübü (ADAY)", ""); n != "Bilim Kulübü" || a != "" {
		t.Errorf("dropStatusAbbr = %q %q", n, a)
	}
}

// TestTitleCaseTR_AcronymsAndLatinWords (B-12).
func TestTitleCaseTR_AcronymsAndLatinWords(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"BLOCKCHAIN TOPLULUĞU":        "Blockchain Topluluğu",
		"SIAM ÖĞRENCİ TOPLULUĞU":      "SIAM Öğrenci Topluluğu",
		"EESTEC LC ANKARA TOPLULUĞU":  "EESTEC LC Ankara Topluluğu",
		"IEEE COMPUTER SOCIETY":       "IEEE Computer Society",
		"BİLİM VE TEKNİK TOPLULUĞU":   "Bilim ve Teknik Topluluğu",
		"HALK DANSLARI TOPLULUĞU":     "Halk Dansları Topluluğu",
		"SANAT VE TASARIM":            "Sanat ve Tasarım",
		"ÇAĞDAŞ DANS TOPLULUĞU (ÇDT)": "Çağdaş Dans Topluluğu (ÇDT)",
		"KARİKATÜR VE MİZAH KULÜBÜ":   "Karikatür ve Mizah Kulübü",
		"MEDIA AND INNOVATION CLUB":   "Media and Innovation Club",
	} {
		if got := titleCaseTR(in); got != want {
			t.Errorf("titleCaseTR(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestNormalize_ImplicitSensitiveNamesAndLabelConflicts (B-18): clubs
// whose names hint at a special category without its word wait for a
// platform admin as "other" whatever the university's label; a label
// whose subject the name contradicts gives its category, reviewed.
func TestNormalize_ImplicitSensitiveNamesAndLabelConflicts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		label, name string
		cat         directory.Category
		review      bool
	}{
		{"Kültür", "Değerleri Koruma ve Yaşatma Kulübü", directory.CategoryOther, true},
		{"Akademik", "Fikrî Araştırmalar Kulübü", directory.CategoryOther, true},
		{"Kültür", "Türk Dünyası Kulübü", directory.CategoryOther, true},
		{"Kültür", "Tarih ve Medeniyet Kulübü", directory.CategoryOther, true},
		{"Sportif", "Yapay Zekâ Kulübü", directory.CategorySports, true},
		{"Sportif", "Kuantum Kulübü", directory.CategorySports, true},
		{"Sportif", "Kalite Kulübü", directory.CategorySports, true},
		{"Sportif", "Dağcılık Kulübü", directory.CategorySports, false},
		{"Bilim ve Teknoloji", "Robotik Kulübü", directory.CategoryTechnology, false},
		{"Kültür", "Fotoğrafçılık Kulübü", directory.CategoryCulture, false},
		{"Kariyer", "Finans Kulübü", directory.CategoryCareer, false},
	} {
		cat, review := clubCategory(tc.label, tc.name)
		if cat != tc.cat || review != tc.review || cat.Sensitive() {
			t.Errorf("clubCategory(%q, %q) = %s %v, want %s %v", tc.label, tc.name, cat, review, tc.cat, tc.review)
		}
	}
}
