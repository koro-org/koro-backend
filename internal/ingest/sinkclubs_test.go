package ingest_test

import (
	"strings"
	"testing"

	"koro/internal/ingest"
)

const suList = "https://studentlife.sabanciuniv.edu/kulupler?c=5"

// TestPipeline_ClubList_SabanciXLinksAndLoginWalls (BE-215, saha testi
// B-01/B-17): the Sabancı list through the pipeline and directory: a club
// with an X link opens (stored under "twitter"), the Instagram account
// behind a login wall is kept, tracking queries are gone; nothing is
// refused and the run carries no error code.
func TestPipeline_ClubList_SabanciXLinksAndLoginWalls(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{})
	ctx := t.Context()
	uni := e.university(t, "SU", "Sabancı Üniversitesi", "example.org")
	src := e.source(t, ingest.SourceInput{Kind: ingest.KindClubList, Adapter: ingest.AdapterClubListSU, URL: suList,
		UniversityID: uni.ID})
	e.fixture(t, suList, "sabanci_clubs.html", "text/html")
	e.run(t)

	runs := e.runs(t, src.ID)
	if len(runs) != 1 || runs[0].Outcome != ingest.OutcomeOK || runs[0].Found != 6 || runs[0].Created != 6 ||
		runs[0].Rejected != 0 || runs[0].ErrorCode != nil {
		t.Fatalf("run = %+v", runs)
	}
	clubs, err := e.svc.AdminListImportedClubs(ctx, admin(t), ingest.ClubQuery{Filter: ingest.ImportedClubFilter{UniversityID: &uni.ID}})
	if err != nil || len(clubs.Items) != 6 {
		t.Fatalf("imported clubs = %+v %v", clubs, err)
	}
	links := map[string]map[string]string{}
	for _, c := range clubs.Items {
		dc, err := e.dir.GetClub(ctx, c.Club.ClubOrgID)
		if err != nil {
			t.Fatal(err)
		}
		links[c.Name] = dc.SocialLinks
	}
	for name, want := range map[string]map[string]string{
		"Astronomi Kulübü (ASTROSU)": {"twitter": "https://twitter.com/AstroExample", "youtube": "https://youtube.com/@astroexample"},
		"Bilgisayar Kulübü (SU CSS)": {"instagram": "https://www.instagram.com/cssexample/", "twitter": "https://twitter.com/CssExample"},
		"Enerji Kulübü":              {"instagram": "https://www.instagram.com/energy_club.example/", "twitter": "https://x.com/EnergyExample"},
		"Aile Şirketleri Kulübü":     {"instagram": "https://www.instagram.com/familyexample/"},
		"Dans Kulübü":                {"facebook": "https://www.facebook.com/groups/dansexample/"},
	} {
		for k, v := range want {
			if links[name][k] != v {
				t.Errorf("%s %s = %q, want %q (all: %v)", name, k, links[name][k], v, links[name])
			}
		}
	}
	if _, ok := links["Dans Kulübü"]["instagram"]; ok {
		t.Error("a login wall without an account was kept")
	}
	// BE-223: the accounts the official list names are the club's social
	// sources (verified, found_via official_list); a Facebook group and a
	// YouTube channel are not accounts a feed reads.
	all, _ := e.svc.AdminListSources(ctx, admin(t), ingest.SourceQuery{Limit: 100})
	social := 0
	for _, s := range all.Items {
		if s.Kind == ingest.KindClubList {
			continue
		}
		if s.Kind != ingest.KindSocial || !s.ClubVerified || s.FoundVia == nil ||
			*s.FoundVia != ingest.FoundOfficialList || strings.Contains(s.URL, "groups") {
			t.Errorf("source from the list = %+v", s)
		}
		social++
	}
	if social != 9 {
		t.Fatalf("social sources from the list = %d, want 9", social)
	}
}

// TestPipeline_ClubList_RefusedEntryNamesItsField (BE-215, B-02): an entry
// directory refuses is counted, logged with the field that refused it (not
// "Validation failed" alone, never its value), named in the run's
// error_code while the outcome stays ok, and more than a tenth of a list
// refused raises an alarm (log and counter).
func TestPipeline_ClubList_RefusedEntryNamesItsField(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{})
	uni := e.university(t, "SU", "Sabancı Üniversitesi", "example.org")
	src := e.source(t, ingest.SourceInput{Kind: ingest.KindClubList, Adapter: ingest.AdapterClubListSU, URL: suList,
		UniversityID: uni.ID})
	body := strings.Replace(mustRead(t, "sabanci_clubs.html"), ">Robotik Kulübü<", ">Robotik &#x202E;Kulübü<", 1) // a bidi override
	e.fetch.Set(suList, ingest.Page{ContentType: "text/html", Body: []byte(body)})
	e.run(t)

	runs := e.runs(t, src.ID)
	if len(runs) != 1 || runs[0].Outcome != ingest.OutcomeOK || runs[0].Found != 6 || runs[0].Created != 5 ||
		runs[0].Rejected != 1 || runs[0].ErrorCode == nil || *runs[0].ErrorCode != "rejected:name" {
		t.Fatalf("run = %+v (error_code %v)", runs, runs[0].ErrorCode)
	}
	logs := e.logs.String()
	for _, want := range []string{
		`"msg":"ingest club entry refused"`, `"entry":2`, `"field":"name"`, `"reason":"contains control or bidi characters"`,
		`"msg":"ingest list entries refused"`, `"alarm":true`, `"rejected":1`,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("log lacks %s:\n%s", want, logs)
		}
	}
	if !hasCounter(e.mod.Counters(), "alarms", "rejected_entries", 1) || !hasCounter(e.mod.Counters(), "items", "club_rejected", 1) {
		t.Fatalf("counters = %+v", e.mod.Counters())
	}
}
