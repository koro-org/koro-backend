package ingest

import (
	"strings"
	"testing"
	"time"
)

// TestSocial_CleanPostsKeepsOnlyWhatWasAsked (BE-221): a provider's answer
// is untrusted: posts of other accounts, without a key, with a link off the
// platform, from the future or twice are dropped; captions are cut; images
// stay only on the platform CDNs, at most three; a post names its owner only
// when that is another account (BE-260); each account's posts come oldest first.
func TestSocial_CleanPostsKeepsOnlyWhatWasAsked(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	ok := func(code string, at time.Time) SocialPost {
		return SocialPost{Handle: "Kulup", ExternalID: code, Permalink: "https://www.instagram.com/p/" + code + "/", PostedAt: at}
	}
	b := ok("B", now.Add(-time.Hour))
	b.Caption = strings.Repeat("ç", maxCaptionRunes+10)
	b.ImageURLs = []string{"https://scontent-ist1-1.cdninstagram.com/v/a.jpg", "https://evil.example.org/a.jpg",
		"http://scontent.cdninstagram.com/b.jpg", "https://x.fbcdn.net/c.jpg", "https://cdninstagram.com.evil.example/d.jpg",
		"https://y.fbcdn.net/e.jpg", "https://z.fbcdn.net/f.jpg"}
	a := ok("A", now.Add(-2*time.Hour))
	b.Owner, a.Owner = "@Ortak.Klb", " KULUP"
	other := ok("C", now)
	other.Handle = "baska"
	offsite := ok("D", now)
	offsite.Permalink = "https://evil.example.org/p/D/"
	future := ok("E", now.Add(time.Hour))
	noKey := ok("", now)
	badKey := ok("../etc", now)
	got := cleanPosts(PlatformInstagram, []SocialPost{b, a, ok("B", now), other, offsite, future,
		noKey, badKey}, map[string]bool{"kulup": true}, now)
	posts := got["kulup"]
	if len(got) != 1 || len(posts) != 2 || posts[0].ExternalID != "A" || posts[1].ExternalID != "B" {
		t.Fatalf("clean = %+v", got)
	}
	if posts[0].Owner != "" || posts[1].Owner != "ortak.klb" {
		t.Errorf("owners = %q, %q, want none (its own) and the other account's name", posts[0].Owner, posts[1].Owner)
	}
	if n := len([]rune(posts[1].Caption)); n != maxCaptionRunes {
		t.Fatalf("caption runes = %d", n)
	}
	want := []string{"https://scontent-ist1-1.cdninstagram.com/v/a.jpg", "https://x.fbcdn.net/c.jpg", "https://y.fbcdn.net/e.jpg"}
	if strings.Join(posts[1].ImageURLs, " ") != strings.Join(want, " ") {
		t.Fatalf("images = %v", posts[1].ImageURLs)
	}
}

// TestSocial_PlanPostFiltersBeforeTheModel (BE-221, R-006 §4.5): a caption
// with a day and its month goes as text only; without a date, the poster
// is read only when images may be read and the caption names an event or is
// nearly empty; everything else never reaches the model. A time or a
// weekday alone is no date.
func TestSocial_PlanPostFiltersBeforeTheModel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		caption string
		images  bool
		want    postPlan
	}{
		{"Yapay zekâ atölyemiz 12 Aralık Cuma 18.00'de B-201'de!", false, planText},
		{"WORKSHOP 3 OCAK", true, planText},
		{"Kayıtlar 12.12'de kapanıyor", false, planText},
		{"Etkinlik tarihi: 2026-12-14", false, planText},
		{"İSTANBUL ŞUBAT 5 değil, 5 ŞUBAT", false, planText},
		{"Bu akşam 19.00'da görüşmek üzere", false, planSkip},
		{"Cuma günü atölye var, kayıt linki bioda", false, planSkip},
		{"Cuma günü atölye var, kayıt linki bioda", true, planPoster},
		{"🎨 #sanat #kulup", true, planPoster},
		{"Dün harika bir gün geçirdik, katılan herkese teşekkürler! Gelecek dönem görüşmek üzere.", true, planSkip},
		{"", false, planSkip},
	} {
		if got := planPost(tc.caption, tc.images); got != tc.want {
			t.Errorf("planPost(%q, %v) = %d, want %d", tc.caption, tc.images, got, tc.want)
		}
	}
}

// TestSocial_RegistrationURLFromTheRawCaption (BE-221, BE-230): a form or
// ticket host, or a public link on a line that asks to register, is the
// sign-up link; a messaging or social profile never is; a bare forms.gle
// link counts.
func TestSocial_RegistrationURLFromTheRawCaption(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ caption, want string }{
		{"Başvuru: https://forms.gle/AbC123xyz.", "https://forms.gle/AbC123xyz"},
		{"Detaylar için wa.me/905000000000\nKayıt formu: https://kulup.example.org/kayit", "https://kulup.example.org/kayit"},
		{"Kayıt için https://wa.me/905000000000 yazın", ""},
		{"Kayıt: https://www.instagram.com/kulup_hesabi/", ""},
		{"Sponsorumuz https://sponsor.example.org", ""},
		{"Biletler forms.gle/Xyz789 adresinde", "https://forms.gle/Xyz789"},
		{"Takvim: https://lu.ma/abc-def", "https://lu.ma/abc-def"},
	} {
		if got := registrationURL(tc.caption); got != tc.want {
			t.Errorf("registrationURL(%q) = %q, want %q", tc.caption, got, tc.want)
		}
	}
}

// TestSocial_TitleSimilarity (R-006 §4.6): the same event's titles on two
// channels are similar; two events of a club are not.
func TestSocial_TitleSimilarity(t *testing.T) {
	t.Parallel()
	same := titleSimilarity("Yapay Zekâ Atölyesi", "YAPAY ZEKA ATÖLYESİ 🤖")
	near := titleSimilarity("Kariyer Günleri 2026", "Kariyer Günleri")
	other := titleSimilarity("Yapay Zekâ Atölyesi", "Satranç Turnuvası")
	if same < 0.99 || near < dupMerge || other >= dupMaybe {
		t.Fatalf("similarity same %.2f near %.2f other %.2f", same, near, other)
	}
}

// TestSocial_ProfileURLNamesTheAccount (BE-221): a profile URL on the
// adapter's platform gives the canonical URL and the handle; a post, a login
// wall without an account, another platform or host gives none.
func TestSocial_ProfileURLNamesTheAccount(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		adapter      AdapterName
		raw          string
		link, handle string
	}{
		{AdapterInstagramPublic, "https://instagram.com/Kulup.Hesabi/?igsh=abc", "https://www.instagram.com/kulup.hesabi/", "kulup.hesabi"},
		{AdapterInstagramPublic, "https://www.instagram.com/accounts/login/?next=/kulup_x/", "https://www.instagram.com/kulup_x/", "kulup_x"},
		{AdapterInstagramPublic, "https://www.instagram.com/p/Cx123/", "", ""},
		{AdapterInstagramPublic, "https://x.com/kulup", "", ""},
		{AdapterXPublic, "https://twitter.com/Kulup_X?s=21", "https://x.com/kulup_x", "kulup_x"},
		{AdapterFacebookPublic, "https://www.facebook.com/kulup.sayfasi/", "https://www.facebook.com/kulup.sayfasi", "kulup.sayfasi"},
		{AdapterFacebookPublic, "https://www.facebook.com/events/123456/", "", ""},
		{AdapterTikTokPublic, "https://www.tiktok.com/@kulup.tt", "https://www.tiktok.com/@kulup.tt", "kulup.tt"},
		{AdapterLinkedInPublic, "https://www.linkedin.com/company/kulup-dernegi/about/", "https://www.linkedin.com/company/kulup-dernegi/", "kulup-dernegi"},
		{AdapterHTMLPage, "https://www.instagram.com/kulup/", "", ""},
	} {
		link, handle, ok := socialProfile(tc.adapter, tc.raw)
		if link != tc.link || handle != tc.handle || ok != (tc.link != "") {
			t.Errorf("socialProfile(%s, %q) = %q %q %v", tc.adapter, tc.raw, link, handle, ok)
		}
	}
}
