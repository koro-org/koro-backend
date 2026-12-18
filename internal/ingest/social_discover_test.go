package ingest_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/ingest"
	"koro/internal/platform/problem/problemtest"
)

// robotikSite is a synthetic club's home page that links its accounts.
const robotikSite = `<!doctype html><html><head><title>Robotik</title>
<link rel="me" href="https://x.com/robotik_ornek"></head><body><main><h1>Robotik Kulübü</h1>
<a href="https://www.instagram.com/ornek_robotik/?igsh=abc">Instagram</a>
<a href="https://www.instagram.com/ayse.ornek/">Başkanımız</a>
<a href="https://www.facebook.com/robotikoptout">Facebook</a>
<a href="https://linktr.ee/ornekrobotik">Tüm bağlantılar</a>
<a href="https://www.youtube.com/@ornekrobotik">YouTube</a>
</main></body></html>`

// linktreePageHTML is the club's synthetic Linktree page: one link drawn as
// an anchor, the others only in the page data.
const linktreePageHTML = `<!doctype html><html><body>
<a href="https://www.instagram.com/ornek_robotik_kulubu/">Instagram</a>
<a href="https://linktr.ee/baskaornek">Another tree</a>
<script id="__NEXT_DATA__" type="application/json">{"props":{"pageProps":{"links":[
{"title":"TikTok","url":"https://www.tiktok.com/@robotik.ornek"},
{"title":"Kişisel","url":"https://www.instagram.com/mehmet.ornek/"}]}}}</script>
</body></html>`

// TestDiscovery_ClubSiteAndLinktreeAccountsWaitForMatch (BE-223, R-006 §4.4
// paths 2 and 3): the accounts a club's own site links (<a href>, <link
// rel=me>) and its Linktree page (read once, its robots.txt not asked: K-8)
// become the club's social sources that wait for their match (match_review,
// unverified, found_via, a score): never read before a platform admin
// confirms. An account whose name gives no hint of the club (a person's), an
// account that opted out and a Linktree's own Linktree are not added. The
// admin's match queue lists them (club_verified=false); confirming one starts
// it and marks it verified; a source of no club has no match (422).
func TestDiscovery_ClubSiteAndLinktreeAccountsWaitForMatch(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{SourceDefaultEnabled: true, LinktreeEnabled: true})
	ctx, a := t.Context(), admin(t)
	uni := e.university(t, "DSC"+next(), "Keşif Üniversitesi", "dsc"+next()+".example.org")
	club, _, err := e.dir.ImportClub(ctx, directory.ImportedClub{UniversityID: uni.ID, Name: "Robotik Kulübü",
		Category: directory.CategoryTechnology, Job: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AdminOptOutSocialAccount(ctx, a, ingest.OptOutInput{Platform: ingest.PlatformFacebook,
		Handle: "robotikoptout"}); err != nil {
		t.Fatal(err)
	}
	const site, tree = "https://robotik.example.org/", "https://linktr.ee/ornekrobotik"
	siteSrc := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage, URL: site,
		UniversityID: uni.ID, ClubOrgID: &club})
	e.fetch.Set(site, ingest.Page{ContentType: "text/html", Body: []byte(robotikSite)})
	e.fetch.Set(tree, ingest.Page{ContentType: "text/html", Body: []byte(linktreePageHTML)})
	e.fetch.Disallow(tree) // Linktree refuses every robot: not asked
	e.run(t)

	byURL := func() map[string]ingest.Source {
		t.Helper()
		all, err := e.store.ListSources(ctx, ingest.SourceFilter{ClubOrgID: &club}, nil, 100)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]ingest.Source{}
		for _, s := range all {
			out[s.URL] = s
		}
		return out
	}
	got := byURL()
	waiting := func(u string, via ingest.FoundVia) ingest.Source {
		t.Helper()
		s, ok := got[u]
		switch {
		case !ok:
			t.Fatalf("%s not discovered (have %v)", u, sourceURLs(got))
		case s.Kind != ingest.KindSocial || s.Enabled || s.PausedReason == nil ||
			*s.PausedReason != ingest.PausedMatchReview || s.ClubVerified || s.FoundVia == nil || *s.FoundVia != via ||
			s.ClubMatchScore == nil || *s.ClubMatchScore == 0:
			t.Fatalf("%s = %+v", u, s)
		}
		return s
	}
	ig := waiting("https://www.instagram.com/ornek_robotik/", ingest.FoundClubSite)
	waiting("https://x.com/robotik_ornek", ingest.FoundClubSite)
	lt, ok := got[tree]
	if !ok || lt.Adapter != ingest.AdapterLinktree || lt.Kind != ingest.KindEvents || lt.IntervalSeconds != 0 ||
		lt.ClubVerified || lt.FoundVia == nil || *lt.FoundVia != ingest.FoundClubSite {
		t.Fatalf("linktree source = %+v", lt)
	}
	for _, u := range []string{"https://www.instagram.com/ayse.ornek/", "https://www.facebook.com/robotikoptout"} {
		if _, ok := got[u]; ok {
			t.Errorf("%s was added", u)
		}
	}
	if len(got) != 4 { // the site, two accounts, the Linktree page
		t.Fatalf("sources = %v", sourceURLs(got))
	}

	// The Linktree page is read once (robots.txt not asked) and adds what it
	// links, one page deep.
	e.run(t)
	if !slices.Contains(e.fetch.Fetched(), tree) {
		t.Fatalf("linktree not fetched: %v", e.fetch.Fetched())
	}
	got = byURL()
	waiting("https://www.instagram.com/ornek_robotik_kulubu/", ingest.FoundLinktree)
	waiting("https://www.tiktok.com/@robotik.ornek", ingest.FoundLinktree)
	for _, u := range []string{"https://www.instagram.com/mehmet.ornek/", "https://linktr.ee/baskaornek"} {
		if _, ok := got[u]; ok {
			t.Errorf("%s was added from the Linktree", u)
		}
	}
	if lt := got[tree]; lt.NextRunAt != nil || lt.LastOKAt == nil {
		t.Fatalf("linktree after its run = %+v", lt)
	}
	runs := e.runs(t, lt.ID)
	if len(runs) != 1 || runs[0].Outcome != ingest.OutcomeOK || runs[0].Created != 2 {
		t.Fatalf("linktree runs = %+v", runs)
	}

	// The match queue and the confirmation.
	f := false
	queue, err := e.svc.AdminListSources(ctx, a, ingest.SourceQuery{Filter: ingest.SourceFilter{ClubOrgID: &club,
		ClubVerified: &f}, Limit: 100})
	if err != nil || len(queue.Items) != 5 { // four accounts and the Linktree page
		t.Fatalf("match queue = %d %v", len(queue.Items), err)
	}
	yes := true
	v, err := e.svc.AdminUpdateSource(ctx, a, ig.ID, ingest.SourcePatch{ClubVerified: &yes})
	if err != nil {
		t.Fatal(err)
	}
	if s := v.Source; !s.ClubVerified || !s.Enabled || s.PausedReason != nil || s.NextRunAt == nil {
		t.Fatalf("confirmed = %+v", s)
	}
	if !siteSrc.ClubVerified {
		t.Fatal("an admin's club source is verified")
	}
	pilot, err := e.svc.AdminCreateSource(ctx, a, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage,
		URL: "https://dsc.example.org/etkinlik", Label: "Etkinlikler", UniversityID: uni.ID})
	if err != nil {
		t.Fatal(err)
	}
	problemtest.WantProblem(t, func() error {
		_, err := e.svc.AdminUpdateSource(ctx, a, pilot.Source.ID, ingest.SourcePatch{ClubVerified: &yes})
		return err
	}(), 422, "validation_failed")
	problemtest.WantErr(t, func() error {
		_, err := e.svc.AdminUpdateSource(ctx, member(club), ig.ID, ingest.SourcePatch{ClubVerified: &yes})
		return err
	}(), authz.ErrForbidden)
	// A Linktree page is its adapter's alone, and a club's.
	problemtest.WantErr(t, func() error {
		_, err := e.svc.AdminCreateSource(ctx, a, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage,
			URL: "https://linktr.ee/ornekbaska", Label: "x", UniversityID: uni.ID, ClubOrgID: &club})
		return err
	}(), ingest.ErrAdapterMismatch)
}

// TestDiscovery_LinktreeOffRequestsNothing (BE-273, Q-122): unless it is turned
// on, nothing is requested of Linktree, not even its robots.txt: a page the
// club's site links, or an admin adds, is kept paused (robots); one that is
// enabled all the same (by an admin, or from when it was on) pauses again at
// its run, which says why (linktree_off).
func TestDiscovery_LinktreeOffRequestsNothing(t *testing.T) {
	t.Parallel()
	fetch := &askedFetcher{MemFetcher: ingest.NewMemFetcher()}
	e := newEnv(t, ingest.Config{SourceDefaultEnabled: true}, func(d *ingest.Deps) { d.Fetcher = fetch })
	ctx, a := t.Context(), admin(t)
	uni := e.university(t, "DSC"+next(), "Keşif Üniversitesi", "dsc"+next()+".example.org")
	club, _, err := e.dir.ImportClub(ctx, directory.ImportedClub{UniversityID: uni.ID, Name: "Robotik Kulübü",
		Category: directory.CategoryTechnology, Job: "test"})
	if err != nil {
		t.Fatal(err)
	}
	const site, tree = "https://robotik.example.org/", "https://linktr.ee/ornekrobotik"
	e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage, URL: site,
		UniversityID: uni.ID, ClubOrgID: &club})
	fetch.Set(site, ingest.Page{ContentType: "text/html", Body: []byte(robotikSite)})
	fetch.Set(tree, ingest.Page{ContentType: "text/html", Body: []byte(linktreePageHTML)})
	paused := func(when, url string) ingest.Source {
		t.Helper()
		srcs, err := e.store.ListSources(ctx, ingest.SourceFilter{ClubOrgID: &club}, nil, 100)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(srcs, func(s ingest.Source) bool { return s.URL == url })
		if i < 0 || srcs[i].Enabled || deref(srcs[i].PausedReason) != ingest.PausedRobots {
			t.Fatalf("%s: %s = %d of %+v", when, url, i, srcs)
		}
		return srcs[i]
	}
	e.run(t)
	found := paused("linked by the site", tree)
	e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterLinktree, URL: "https://linktr.ee/ornekbaska",
		UniversityID: uni.ID, ClubOrgID: &club})
	paused("added by an admin", "https://linktr.ee/ornekbaska")

	yes := true
	if _, err := e.svc.AdminUpdateSource(ctx, a, found.ID, ingest.SourcePatch{Enabled: &yes}); err != nil {
		t.Fatal(err)
	}
	e.run(t)
	paused("enabled while off", tree)
	if r := e.runs(t, found.ID); len(r) != 1 || r[0].Outcome != ingest.OutcomeRobotsDenied || deref(r[0].ErrorCode) != "linktree_off" {
		t.Fatalf("runs = %+v", r)
	}
	if !slices.Contains(fetch.asked(), site) {
		t.Fatalf("the club's site was not read: %v", fetch.asked())
	}
	for _, u := range fetch.asked() {
		if strings.Contains(u, "linktr.ee") {
			t.Errorf("%s was requested", u)
		}
	}
}

// askedFetcher records every URL asked for, its robots.txt's too.
type askedFetcher struct {
	*ingest.MemFetcher
	mu   sync.Mutex
	urls []string
}

func (f *askedFetcher) Robots(ctx context.Context, url string) (ingest.RobotsVerdict, error) {
	f.mu.Lock()
	f.urls = append(f.urls, url)
	f.mu.Unlock()
	return f.MemFetcher.Robots(ctx, url)
}

func (f *askedFetcher) asked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append(slices.Clone(f.urls), f.Fetched()...)
}

// TestDiscovery_OfficialListVerifiesWaitingMatch (BE-223 path 1): an account
// imported by club name (unverified) that the official list then names
// becomes verified, and one waiting for its match starts.
func TestDiscovery_OfficialListVerifiesWaitingMatch(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{SourceDefaultEnabled: true})
	ctx, a := t.Context(), admin(t)
	uni := e.university(t, "SU", "Sabancı Üniversitesi", "example.org")
	club, _, err := e.dir.ImportClub(ctx, directory.ImportedClub{UniversityID: uni.ID, Name: "Bilgisayar Kulübü",
		Category: directory.CategoryTechnology, Job: "test"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.svc.AdminBulkAddSocialSources(ctx, a, []ingest.BulkSocialItem{
		{UniversityID: uni.ID, ClubName: "Bilgisayar Kulübü", Handle: "cssexample"}})
	if err != nil || res.Created != 1 || res.Rows[0].ClubVerified {
		t.Fatalf("bulk = %+v %v", res, err)
	}
	id := *res.Rows[0].SourceID
	if s, _ := e.store.GetSource(ctx, id); s.FoundVia == nil || *s.FoundVia != ingest.FoundImport || s.ClubMatchScore == nil {
		t.Fatalf("imported = %+v", s)
	}
	e.source(t, ingest.SourceInput{Kind: ingest.KindClubList, Adapter: ingest.AdapterClubListSU, URL: suList,
		UniversityID: uni.ID})
	e.fixture(t, suList, "sabanci_clubs.html", "text/html")
	e.run(t)
	s, err := e.store.GetSource(ctx, id)
	if err != nil || !s.ClubVerified || s.ClubOrgID == nil || *s.ClubOrgID != club {
		t.Fatalf("after the list = %+v %v", s, err)
	}
}

// TestAdmin_ImportSocialSources_ReadsResearchCSV (BE-223 path 4): the
// research's club CSV read as it is: each platform cell an account of its
// line's club (several per cell, a note after a link dropped, a note cell
// reported as bad_handle), a Linktree page as a one-off source, unknown clubs
// reported, every other column ignored; the rows carry line and column and
// the sources found_via import with a score. A file without a club or a
// platform column is 422; platform_admin only.
func TestAdmin_ImportSocialSources_ReadsResearchCSV(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{})
	ctx, a := t.Context(), admin(t)
	uni := e.university(t, "IMP"+next(), "İçe Aktarım Üniversitesi", "imp"+next()+".example.org")
	club, _, err := e.dir.ImportClub(ctx, directory.ImportedClub{UniversityID: uni.ID, Name: "Satranç Kulübü",
		Category: directory.CategoryTechnology, Job: "test"})
	if err != nil {
		t.Fatal(err)
	}
	csv := "\ufeffuniversite,kulup_adi,kisaltma,instagram,x_twitter,facebook,linktree,notlar\n" +
		"Örnek,Satranç Kulübü,SK,https://www.instagram.com/ornek_satranc/ (0 gönderi),@satranc_ornek (bio'da),\"https://www.facebook.com/satrancornek; https://www.facebook.com/groups/123\",https://linktr.ee/ornek_satranc,not\n" +
		"Örnek,Olmayan Kulüp,,https://www.instagram.com/ornek_yok/,,,,\n" +
		"Örnek,Satranç Kulübü,,(@ornek_bos var ama boş),,,,\n"
	res, err := e.svc.AdminImportSocialSources(ctx, a, ingest.SocialImportInput{UniversityID: uni.ID, CSV: csv})
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		line   int
		column string
		status ingest.BulkStatus
		reason string
	}
	want := []row{
		{2, "instagram", ingest.BulkCreated, ""}, {2, "x_twitter", ingest.BulkCreated, ""},
		{2, "facebook", ingest.BulkCreated, ""}, {2, "facebook", ingest.BulkSkipped, ingest.BulkBadHandle},
		{2, "linktree", ingest.BulkCreated, ""},
		{3, "instagram", ingest.BulkSkipped, ingest.BulkClubNotFound},
		{4, "instagram", ingest.BulkSkipped, ingest.BulkBadHandle},
	}
	if len(res.Rows) != len(want) || res.Created != 4 || res.Skipped != 3 {
		t.Fatalf("result = %+v", res)
	}
	for i, w := range want {
		r := res.Rows[i]
		if r.Line != w.line || r.Column != w.column || r.Status != w.status || r.Reason != w.reason {
			t.Errorf("row %d = %+v, want %+v", i, r, w)
		}
	}
	srcs, err := e.store.ListSources(ctx, ingest.SourceFilter{ClubOrgID: &club}, nil, 10)
	if err != nil || len(srcs) != 4 {
		t.Fatalf("sources = %+v %v", srcs, err)
	}
	for _, s := range srcs {
		if s.ClubVerified || s.FoundVia == nil || *s.FoundVia != ingest.FoundImport || s.ClubMatchScore == nil {
			t.Errorf("imported source = %+v", s)
		}
		if s.Adapter == ingest.AdapterLinktree && (s.URL != "https://linktr.ee/ornek_satranc" || s.IntervalSeconds != 0) {
			t.Errorf("linktree = %+v", s)
		}
		if s.URL == "https://www.instagram.com/ornek_satranc/" && *s.ClubMatchScore < 50 {
			t.Errorf("the club's name in the account scores %d", *s.ClubMatchScore)
		}
	}

	for _, bad := range []string{"universite,notlar\nÖrnek,x\n", "kulup_adi,web_sitesi\nSatranç,https://example.org\n",
		"kulup_adi,instagram\nSatranç Kulübü,\n"} {
		problemtest.WantProblem(t, func() error {
			_, err := e.svc.AdminImportSocialSources(ctx, a, ingest.SocialImportInput{UniversityID: uni.ID, CSV: bad})
			return err
		}(), 422, "validation_failed")
	}
	problemtest.WantErr(t, func() error {
		_, err := e.svc.AdminImportSocialSources(ctx, member(club), ingest.SocialImportInput{UniversityID: uni.ID, CSV: csv})
		return err
	}(), authz.ErrForbidden)
}

func sourceURLs(m map[string]ingest.Source) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
