package ingest

import (
	"errors"
	"maps"
	"slices"
	"testing"

	"koro/internal/directory"
	"koro/internal/platform/problem"
)

// TestSocialKey (BE-215, saha testi B-01/B-17): X is "twitter"; an
// Instagram login wall gives the account it sends to; tracking and display
// queries are dropped, the parameters that name a profile are kept; a link
// that names no account is not a profile.
func TestSocialKey(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, key, link string }{
		{"https://twitter.com/ClubExample", "twitter", "https://twitter.com/ClubExample"},
		{"https://x.com/ClubExample?s=21&t=AbC", "twitter", "https://x.com/ClubExample"},
		{"https://mobile.twitter.com/ClubExample", "twitter", "https://mobile.twitter.com/ClubExample"},
		{"https://www.instagram.com/accounts/login/?next=/club.example/", "instagram", "https://www.instagram.com/club.example/"},
		{"https://www.instagram.com/accounts/login/?next=%2Fclub_example%2F%3Fhl%3Den", "instagram",
			"https://www.instagram.com/club_example/"},
		{"https://www.instagram.com/accounts/login/", "", ""},
		{"https://www.instagram.com/accounts/login/?next=https://evil.example.org/x/", "", ""},
		{"https://instagram.com/Club.Example?igsh=ZXhhbXBsZQ%3D%3D&utm_source=qr", "instagram", "https://www.instagram.com/club.example/"},
		{"http://m.instagram.com/club.example/profilecard/?igsh=ZXhhbXBsZQ", "instagram", "https://www.instagram.com/club.example/"},
		{"https://www.instagram.com/p/AbCdEf/", "", ""},
		{"https://www.instagram.com/explore/tags/kulup/", "", ""},
		{"https://www.facebook.com/groups/clubexample/?fref=ts", "facebook", "https://www.facebook.com/groups/clubexample/"},
		{"https://www.facebook.com/profile.php?id=100000000000001&ref=bookmarks", "facebook",
			"https://www.facebook.com/profile.php?id=100000000000001"},
		{"https://www.facebook.com/login.php?next=x", "", ""},
		{"https://youtube.com/@clubexample?feature=shared", "youtube", "https://youtube.com/@clubexample"},
		{"https://www.youtube.com/playlist?list=PLexample&si=AbC", "youtube", "https://www.youtube.com/playlist?list=PLexample"},
		{"https://WWW.LinkedIn.com:443/company/club-example/#about", "linkedin", "https://www.linkedin.com/company/club-example/"},
		{"https://user:pw@twitter.com/ClubExample", "", ""},
		{"https://club.example.org/", "", ""},
		{"ftp://twitter.com/ClubExample", "", ""},
	} {
		key, link, ok := socialKey(tc.in)
		if key != tc.key || link != tc.link || ok != (tc.key != "") {
			t.Errorf("socialKey(%q) = %q %q %v, want %q %q", tc.in, key, link, ok, tc.key, tc.link)
		}
	}
	// Every network name passes directory's rule (02 §8.5): no club sinks on its key.
	for host, key := range socialHosts {
		if _, err := directory.CleanSocialLink("social_links", key, "https://"+host+"/example"); err != nil {
			t.Errorf("%s → %q: %v", host, key, err)
		}
	}
	// A login wall or a post on a social host is neither a profile nor a site.
	if !isSocial("https://www.instagram.com/accounts/login/") || isSocial("https://club.example.org/") {
		t.Fatal("isSocial must be the host's network")
	}
	if site, social := siteOrSocial(nil, "https://www.instagram.com/accounts/login/", nil); site != "" || len(social) != 0 {
		t.Fatalf("a login wall became %q %v", site, social)
	}
}

// TestClubSocial_DropsOnlyTheBadLink (BE-215, B-01): a link that fails
// directory's rule is dropped with its field; the club keeps the others.
func TestClubSocial_DropsOnlyTheBadLink(t *testing.T) {
	t.Parallel()
	got, dropped := clubSocial(map[string]string{
		"instagram": "https://www.instagram.com/club.example/", "x": "https://x.com/ClubExample",
		"youtube": "http://www.youtube.com/@clubexample",
	})
	if !maps.Equal(got, map[string]string{"instagram": "https://www.instagram.com/club.example/"}) ||
		!slices.Equal(dropped, []string{"social_links.x", "social_links.youtube"}) {
		t.Fatalf("clubSocial = %v %v", got, dropped)
	}
	many := map[string]string{}
	for _, k := range []string{"aa", "bb", "cc", "dd", "ee", "ff", "gg", "hh", "ii", "jj", "kk"} {
		many[k] = "https://example.org/" + k
	}
	if got, dropped := clubSocial(many); len(got) != directory.MaxSocialLinks || !slices.Equal(dropped, []string{"social_links.kk"}) {
		t.Fatalf("eleven links = %d kept, dropped %v", len(got), dropped)
	}
}

// TestRefusal (BE-215, B-02): a refused entry names its field, never its value.
func TestRefusal(t *testing.T) {
	t.Parallel()
	if f, r := refusal(problem.Field("name", "must be 2-200 characters")); f != "name" || r != "must be 2-200 characters" {
		t.Fatalf("field refusal = %q %q", f, r)
	}
	if f, _ := refusal(directory.ErrSensitivityRequired); f != "directory.sensitivity_required" {
		t.Fatalf("coded refusal = %q", f)
	}
	if f, _ := refusal(errors.New("db down")); f != "internal" {
		t.Fatalf("store error = %q", f)
	}
	if got := mostRefused(map[string]int{"social_links.x": 2, "name": 2, "category": 1}); got != "name" {
		t.Fatalf("mostRefused = %q", got)
	}
}
