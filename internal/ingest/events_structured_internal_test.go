package ingest

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"golang.org/x/net/html"
)

// eventByTitle returns the candidate titled title (as read, before masking).
func eventByTitle(t *testing.T, p Parsed, title string) Candidate {
	t.Helper()
	for _, c := range p.Events {
		if c.Title == title {
			return c
		}
	}
	t.Fatalf("no event %q in %+v", title, p.Events)
	return Candidate{}
}

func titles(p Parsed) []string {
	out := make([]string, len(p.Events))
	for i, c := range p.Events {
		out[i] = c.Title
	}
	return out
}

// checkStructured: every event points at its own evidence document, is
// sure of its fields and passes validation once masked (the pipeline's
// sinkStructured), relative to today.
func checkStructured(t *testing.T, p Parsed, today time.Time) {
	t.Helper()
	if len(p.Docs) != len(p.Events) {
		t.Fatalf("docs %d, events %d", len(p.Docs), len(p.Events))
	}
	loc := time.FixedZone("TRT", 3*3600)
	for i, c := range p.Events {
		if c.Doc != i || c.Evidence != p.Docs[i].Text || c.Confidence != structuredConfidence || !c.YearStated {
			t.Fatalf("event %d = %+v", i, c)
		}
		docs := []Document{{URL: p.Docs[i].URL, Text: maskPersonalData(p.Docs[i].Text)}}
		c.Doc, c.Evidence, c.Title = 0, docs[0].Text, maskPersonalData(c.Title)
		if _, reason := validateCandidate(c, docs, today, loc, 0.6); reason != "" {
			t.Fatalf("event %q rejected: %s (evidence %q)", c.Title, reason, c.Evidence)
		}
	}
}

// TestStructured_ITUJSON (B-04): İTÜ's etkinlik JSON is read field by
// field: both lists, one event per item (the item both lists carry once),
// the category label mapped, the summary (people, addresses) and the image
// never read.
func TestStructured_ITUJSON(t *testing.T) {
	t.Parallel()
	p, err := jsonAPIAdapter{}.Parse(context.Background(), Source{}, fixture(t, "itu_events.json",
		"https://etkinlik.itu.edu.tr/public/embed/etkinlikler.aspx", "application/json"))
	if err != nil {
		t.Fatal(err)
	}
	if got := titles(p); len(got) != 6 || !slices.Contains(got, "Prof. Dr. Deneme Kişi – IEEE Semineri") {
		t.Fatalf("titles = %q", got)
	}
	checkStructured(t, p, time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC))
	sem := eventByTitle(t, p, "Matematik Mühendisliği Bölüm Semineri")
	if sem.StartDate != "2026-12-02" || sem.StartTime != "14:30" || sem.EndTime != "15:30" || sem.Category != "talk" {
		t.Fatalf("seminer = %+v", sem)
	}
	if !strings.Contains(sem.Evidence, "EtkinlikBaslangicTarihi: 2026-12-02T14:30:00") {
		t.Fatalf("evidence = %q", sem.Evidence)
	}
	if c := eventByTitle(t, p, "Aikido Gösterisi/Semineri"); c.Category != "sports" {
		t.Fatalf("aikido = %+v", c)
	}
	if c := eventByTitle(t, p, "Future Engineers Summit"); c.Category != "career" || c.EndDate != "2026-12-06" {
		t.Fatalf("summit = %+v", c)
	}
	for _, d := range p.Docs {
		if strings.Contains(d.Text, "uploads") || strings.Contains(d.Text, "@") || strings.Contains(d.Text, "Ozet") {
			t.Fatalf("a field beyond the event's was read: %q", d.Text)
		}
	}
	// A list of another shape still goes to the extractor as text.
	other, err := jsonAPIAdapter{}.Parse(context.Background(), Source{}, Page{URL: "https://x.example.org/a.json",
		Body: []byte(`[{"baslik":"Bahar Şenliği","tarih":"<p>12 Mayıs</p>","gorsel":"https://x.example.org/a.jpg"}]`)})
	if err != nil || len(other.Events) != 0 || len(other.Docs) != 1 || other.Docs[0].Text != "baslik: Bahar Şenliği\ntarih: 12 Mayıs" {
		t.Fatalf("other shape = %+v %v", other, err)
	}
}

// TestStructured_KIMLayout (B-05): ODTÜ KİM's lines: the club on the line
// before, a day range, a range across the line's time, the place; a
// mistyped time leaves the event all-day instead of a guess.
func TestStructured_KIMLayout(t *testing.T) {
	t.Parallel()
	p, err := htmlPageAdapter{}.Parse(context.Background(), Source{}, fixture(t, "metu_events.html",
		"https://kim.metu.edu.tr/tr/etkinlikler", "text/html"))
	if err != nil {
		t.Fatal(err)
	}
	if got := titles(p); !slices.Equal(got, []string{"FİLM GÖSTERİMİ", "GÜZ TİYATRO ŞENLİĞİ", "KİTAP FUARI",
		"FİNANS KONGRESİ", "III. BİYOTEKNOLOJİ KONFERANSI"}) {
		t.Fatalf("titles = %q", got)
	}
	checkStructured(t, p, time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC))
	film := p.Events[0]
	if film.Organizer != "SİNEMA TOPLULUĞU" || film.StartDate != "2026-11-11" || film.StartTime != "18:00" ||
		film.EndDate != "2026-11-11" || film.EndTime != "21:30" || film.Location != "FİZİK U-2" || film.Category != "culture" {
		t.Fatalf("film = %+v", film)
	}
	if !strings.Contains(film.Evidence, `11 KASIM 2026 18:00-21:30 / ETKİNLİK: "FİLM GÖSTERİMİ" / YER: FİZİK U-2`) {
		t.Fatalf("evidence = %q", film.Evidence)
	}
	fuar := p.Events[2]
	if fuar.Organizer != "ULUSLARARASI GENÇLİK TOPLULUĞU" || fuar.StartDate != "2026-12-07" || fuar.StartTime != "" ||
		fuar.EndDate != "2026-12-11" || fuar.EndTime != "" {
		t.Fatalf("a mistyped time must leave the event all-day: %+v", fuar)
	}
	bio := p.Events[4]
	if bio.StartDate != "2026-12-19" || bio.StartTime != "09:00" || bio.EndDate != "2026-12-20" || bio.EndTime != "17:00" ||
		bio.Category != "talk" {
		t.Fatalf("biyoteknoloji = %+v", bio)
	}
	for _, d := range p.Docs {
		if strings.Contains(d.Text, "kim@") || strings.Contains(d.Text, "Anasayfa") {
			t.Fatalf("page frame in the evidence: %q", d.Text)
		}
	}
	if s, e, rest, ok := trDateRange("28 Aralık - 2 Ocak 2027 10:00"); !ok || s.Date != "2026-12-28" || e.Date != "2027-01-02" || rest != "10:00" {
		t.Fatalf("range across the year = %v %v %q %v", s, e, rest, ok)
	}
	if _, _, _, ok := trDateRange("31 Şubat 2027"); ok {
		t.Fatal("a day that does not exist was read")
	}
}

// TestStructured_JSONLD: schema.org Events in JSON-LD (an array, @graph,
// a type list), their place and organiser; a cancelled event, a broken
// block, a person and a link to another host are not read.
func TestStructured_JSONLD(t *testing.T) {
	t.Parallel()
	p, err := htmlPageAdapter{}.Parse(context.Background(), Source{}, fixture(t, "club_jsonld_events.html",
		"https://foto.example.org/etkinlikler/", "text/html"))
	if err != nil {
		t.Fatal(err)
	}
	if got := titles(p); !slices.Equal(got, []string{"Fotoğraf Yürüyüşü: Ulus", "Karanlık Oda Atölyesi", "Yıl Sonu Sergisi"}) {
		t.Fatalf("titles = %q", got)
	}
	checkStructured(t, p, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	walk := p.Events[0]
	if walk.StartTime != "10:00" || walk.EndTime != "14:00" || walk.Location != "Ulus Meydanı, Ulus, Ankara" ||
		walk.Organizer != "Fotoğrafçılık Topluluğu" || p.Docs[0].URL != "https://foto.example.org/etkinlik/fotograf-yur%C3%BCyusu-ulus/" {
		t.Fatalf("walk = %+v doc %+v", walk, p.Docs[0])
	}
	if c := p.Events[1]; c.StartTime != "" || c.EndDate != "2026-12-20" || c.Category != "workshop" ||
		p.Docs[1].URL != "https://foto.example.org/etkinlikler/" {
		t.Fatalf("atölye = %+v doc %+v (a link to another host is not a source_url)", c, p.Docs[1])
	}
	if c := p.Events[2]; c.StartDate != "2027-01-08" || c.StartTime != "20:00" || c.Category != "culture" {
		t.Fatalf("a UTC start must be Istanbul's: %+v", c)
	}
	for _, d := range p.Docs {
		if strings.Contains(d.Text, "Deneme") || strings.Contains(d.Text, "İptal") {
			t.Fatalf("doc = %q", d.Text)
		}
	}
}

// TestStructured_ICal: an iCalendar feed (the rss adapter): TZID, UTC and
// all-day times, a folded line, the exclusive all-day end; a cancelled
// event, the organiser and the description (people) are not read.
func TestStructured_ICal(t *testing.T) {
	t.Parallel()
	a := rssAdapter{}
	if !slices.Contains(a.Accept(), "text/calendar") {
		t.Fatal("the feed adapter must accept text/calendar")
	}
	p, err := a.Parse(context.Background(), Source{}, fixture(t, "club_calendar.ics", "https://dag.example.org/takvim.ics", "text/calendar"))
	if err != nil {
		t.Fatal(err)
	}
	if got := titles(p); !slices.Equal(got, []string{"Elmadağ Yürüyüşü", "Kış Kampı Bilgilendirme Toplantısı", "Kış Kampı"}) {
		t.Fatalf("titles = %q", got)
	}
	checkStructured(t, p, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	walk := p.Events[0]
	if walk.StartTime != "09:00" || walk.EndTime != "18:00" || walk.Location != "Elmadağ, Ankara" || walk.Category != "trip" ||
		p.Docs[0].URL != "https://dag.example.org/etkinlik/elmadag" {
		t.Fatalf("walk = %+v doc %+v", walk, p.Docs[0])
	}
	if c := p.Events[1]; c.StartDate != "2026-12-18" || c.StartTime != "19:30" || c.EndTime != "21:30" {
		t.Fatalf("a UTC time must be Istanbul's: %+v", c)
	}
	if c := p.Events[2]; c.StartDate != "2027-01-15" || c.StartTime != "" || c.EndDate != "2027-01-17" {
		t.Fatalf("an all-day end is exclusive: %+v", c)
	}
	for _, d := range p.Docs {
		if strings.Contains(d.Text, "Deneme") || strings.Contains(d.Text, "deneme@") {
			t.Fatalf("a person was read: %q", d.Text)
		}
	}
}

// TestHTMLPage_ArticleListAndFeedLink (B-08, B-09): a blog list is read
// whole (every post of role="main", each with its own header), not by its
// first <article>; the frame (carousel header, slider, sidebar, footer) is
// left out; a club page's feed on its own host is a child source, its
// comments feed is not.
func TestHTMLPage_ArticleListAndFeedLink(t *testing.T) {
	t.Parallel()
	club := uuid.NewV7()
	page := fixture(t, "club_wordpress_list.html", "https://gastro.example.org/", "text/html")
	p, err := htmlPageAdapter{}.Parse(context.Background(), Source{ClubOrgID: &club}, page)
	if err != nil || len(p.Docs) != 1 || len(p.Events) != 0 {
		t.Fatalf("page = %+v %v", p, err)
	}
	text := p.Docs[0].Text
	for _, want := range []string{"Hamburger Atölyesi 29.11.2016", "Antep Gezisi", "Cupcake Atölyesi", "14 Aralık"} {
		if !strings.Contains(text, want) {
			t.Fatalf("%q missing from %q", want, text)
		}
	}
	for _, frame := range []string{"Naked Cake", "Pizza Atölyesi", "Etiketler", "gastro@", "Hakkımızda"} {
		if strings.Contains(text, frame) {
			t.Fatalf("frame %q read: %q", frame, text)
		}
	}
	if !slices.Equal(p.Links, []Link{{URL: "https://gastro.example.org/feed/", Adapter: AdapterRSS}}) {
		t.Fatalf("links = %+v", p.Links)
	}
	if u, _ := (htmlPageAdapter{}).Parse(context.Background(), Source{}, page); len(u.Links) != 0 {
		t.Fatalf("a university page's feed is not followed: %+v", u.Links)
	}

	root, _ := parseHTML([]byte(`<body><nav>menü</nav><article><p>tek yazı</p></article><p>yan</p></body>`))
	if got := nodeText(mainNode(root), false); got != "tek yazı" {
		t.Fatalf("an only article is the main text: %q", got)
	}
	root, _ = parseHTML([]byte(`<body><article><p>bir</p></article><article><p>iki</p></article></body>`))
	if got := nodeText(mainNode(root), false); got != "bir\niki" {
		t.Fatalf("many articles are read whole: %q", got)
	}

	thin, err := htmlPageAdapter{}.Parse(context.Background(), Source{}, Page{URL: "https://park.example.org/",
		Body: []byte(`<html><body><div id="app"></div><p>Yükleniyor…</p></body></html>`)})
	if err != nil || len(thin.Docs) != 0 {
		t.Fatalf("a thin page went to the extractor: %+v %v", thin, err)
	}
	short, err := htmlPageAdapter{}.Parse(context.Background(), Source{}, Page{URL: "https://kulup.example.org/",
		Body: []byte(`<main><p>Kış Gösterisi</p><p>5 Aralık 2026 19:00</p></main>`)})
	if err != nil || len(short.Docs) != 1 {
		t.Fatalf("a short page with a date must be read: %+v %v", short, err)
	}
}

// TestStructured_DetailPagesAndYTUList (B-10): Boğaziçi takvim's and
// YTÜ's event pages read by their labels; YTÜ's list (no year) names its
// detail pages on its own host; a page of many dates or a lone "Tarih:"
// is not a detail page.
func TestStructured_DetailPagesAndYTUList(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	today := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	parent := uuid.NewV7()
	page := Source{ParentID: &parent} // a page a sitemap or a list named
	boun, err := htmlPageAdapter{}.Parse(ctx, page, fixture(t, "boun_takvim_event.html",
		"https://takvim.bogazici.edu.tr/tr/events/bu/romantik-izler/16873", "text/html"))
	if err != nil || len(boun.Events) != 1 {
		t.Fatalf("boun = %+v %v", boun, err)
	}
	checkStructured(t, boun, today)
	if c := boun.Events[0]; c.Title != "Romantik İzler" || c.StartDate != "2026-12-02" || c.StartTime != "19:30" ||
		c.EndTime != "21:00" || c.Location != "Albert Long Hall" || c.Category != "culture" {
		t.Fatalf("boun event = %+v", c)
	}
	ytu, err := htmlPageAdapter{}.Parse(ctx, page, fixture(t, "ytu_event.html",
		"https://www.yildiz.edu.tr/universite/ytu-etkinlik-takvimi/22-iltek-gunleri", "text/html"))
	if err != nil || len(ytu.Events) != 1 {
		t.Fatalf("ytu = %+v %v", ytu, err)
	}
	checkStructured(t, ytu, today)
	if c := ytu.Events[0]; c.Title != "22. İLTEK Günleri" || c.StartDate != "2026-12-01" || c.StartTime != "10:00" ||
		c.EndDate != "2026-12-02" || c.EndTime != "17:00" || c.Location != "YTÜ Davutpaşa Kampüsü, Tarihi Hamam Kültür Merkezi" {
		t.Fatalf("ytu event = %+v", c)
	}
	if home, _ := (htmlPageAdapter{}).Parse(ctx, Source{}, fixture(t, "ytu_event.html", "https://www.yildiz.edu.tr/", "text/html")); len(home.Events) != 0 {
		t.Fatalf("a page no list named is not read as a detail page: %+v", home.Events)
	}
	list, err := htmlPageAdapter{}.Parse(ctx, Source{}, fixture(t, "ytu_events_list.html",
		"https://www.yildiz.edu.tr/universite/haberler/ytu-etkinlik-takvimi", "text/html"))
	if err != nil || len(list.Events) != 0 || len(list.Docs) != 0 || len(list.Links) != 3 {
		t.Fatalf("ytu list = %+v %v", list, err)
	}
	if l := list.Links[1]; l.URL != "https://www.yildiz.edu.tr/universite/ytu-etkinlik-takvimi/22-iltek-gunleri" || l.Adapter != "" {
		t.Fatalf("link = %+v", l)
	}
	for _, body := range []string{
		`<h1>Haber</h1><main><p>Tarih: 3 Aralık 2026</p><p>Duyuru metni.</p></main>`,
		`<h1>Takvim</h1><main><p>Tarih: 3 Aralık 2026</p><p>Yer: A</p><p>Tarih: 4 Aralık 2026</p><p>Yer: B</p></main>`,
	} {
		if p := detailEvents(Page{URL: "https://x.example.org/"}, mustHTML(t, body)); len(p.Events) != 0 {
			t.Fatalf("not a detail page: %q → %+v", body, p.Events)
		}
	}
}

func mustHTML(t *testing.T, s string) *html.Node {
	t.Helper()
	n, err := parseHTML([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestEventCategory: labels map to categories by their words.
func TestEventCategory(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		labels []string
		want   Category
	}{
		{[]string{"Akademik"}, "talk"},
		{[]string{"Spor"}, "sports"},
		{[]string{"Profesyonel Yaşam"}, "career"},
		{[]string{"MusicEvent"}, "culture"},
		{[]string{"Event", "Robotik Yarışması"}, "competition"},
		{[]string{"Sosyal Sorumluluk Projesi"}, "volunteering"},
		{[]string{"", "Tanışma Toplantısı"}, CategoryOther},
	} {
		if got := eventCategory(tc.labels...); got != tc.want {
			t.Errorf("eventCategory(%q) = %s, want %s", tc.labels, got, tc.want)
		}
	}
}
