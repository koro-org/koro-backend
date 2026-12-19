package ingest_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/ingest"
	"koro/internal/platform/clock"
)

// socialSource is a club's Instagram account as a source (000196).
func socialSource(uni, club uuid.UUID, handle string) ingest.Source {
	s := src(uni, ingest.KindSocial, ingest.AdapterInstagramPublic)
	s.URL, s.Host, s.ClubOrgID, s.Handle = "https://www.instagram.com/"+handle+"/", "www.instagram.com", &club, &handle
	return s
}

func TestStore_SocialContract_Mem(t *testing.T) {
	t.Parallel()
	storeSocialContract(t, func(t *testing.T) (ingest.Store, world) {
		return ingest.NewMemStore(clock.NewFake(t0).Now), memWorld()
	})
}

// storeSocialContract (BE-221): the social sources are never due for
// fetch_due and only for their adapters' poll; one source per adapter and
// handle; the hint and the cursor are kept; a social row needs a handle and
// another kind none; the processed posts by key with their caption hash
// (replaced on a later read, purged by age, gone with their source); an
// event's other sources (replaced on a later sighting, gone with the
// event); the opt-outs once each.
func storeSocialContract(t *testing.T, mk func(t *testing.T) (ingest.Store, world)) {
	t.Run("discovered sources", func(t *testing.T) {
		// BE-223: a discovered source keeps its path and score, may wait for
		// its match (match_review), the match queue lists the club sources
		// not verified, and confirming the match is written; a Linktree page
		// is a club's one-off events source; a score needs a club.
		t.Parallel()
		st, w := mk(t)
		ctx := t.Context()
		uni := w.uni(t)
		club := w.club(t, uni)
		via, score, reason := ingest.FoundClubSite, 60, ingest.PausedMatchReview
		a := socialSource(uni, club, "kesif_"+next())
		a.FoundVia, a.ClubMatchScore, a.PausedReason = &via, &score, &reason
		if _, created, err := st.InsertSource(ctx, a); err != nil || !created {
			t.Fatalf("insert discovered = %v %v", created, err)
		}
		got, err := st.GetSource(ctx, a.ID)
		if err != nil || got.FoundVia == nil || *got.FoundVia != via || got.ClubMatchScore == nil || *got.ClubMatchScore != 60 ||
			got.PausedReason == nil || *got.PausedReason != reason || got.ClubVerified {
			t.Fatalf("discovered = %+v %v", got, err)
		}
		f, tr := false, true
		q, err := st.ListSources(ctx, ingest.SourceFilter{ClubOrgID: &club, ClubVerified: &f}, nil, 10)
		if err != nil || len(q) != 1 || q[0].ID != a.ID {
			t.Fatalf("match queue = %+v %v", q, err)
		}
		got.ClubVerified, got.Enabled, got.PausedReason = true, true, nil
		if err := st.UpdateSource(ctx, got); err != nil {
			t.Fatal(err)
		}
		if q, _ := st.ListSources(ctx, ingest.SourceFilter{ClubOrgID: &club, ClubVerified: &tr}, nil, 10); len(q) != 1 ||
			!q[0].ClubVerified {
			t.Fatalf("verified = %+v", q)
		}
		// BE-270: an admin's withdrawn match is kept; a verified one is none.
		got.ClubVerified, got.ClubMatchRefused = false, true
		if err := st.UpdateSource(ctx, got); err != nil {
			t.Fatal(err)
		}
		if s, err := st.LockSource(ctx, a.ID); err != nil || s.ClubVerified || !s.ClubMatchRefused {
			t.Fatalf("withdrawn match = %+v %v", s, err)
		}
		// BE-273: the withdrawn match is listed apart from the waiting ones.
		for _, refused := range []*bool{&tr, &f} {
			q, err := st.ListSources(ctx, ingest.SourceFilter{ClubOrgID: &club, ClubVerified: &f, ClubMatchRefused: refused}, nil, 10)
			if err != nil || (len(q) == 1) != *refused {
				t.Fatalf("refused=%v: %+v %v", *refused, q, err)
			}
		}
		got.ClubVerified = true
		if err := st.UpdateSource(ctx, got); err == nil {
			t.Fatal("a match both verified and refused was stored")
		}
		lt := src(uni, ingest.KindEvents, ingest.AdapterLinktree)
		lt.URL, lt.Host, lt.ClubOrgID, lt.IntervalSeconds = "https://linktr.ee/kesif"+next(), "linktr.ee", &club, 0
		if _, _, err := st.InsertSource(ctx, lt); err != nil {
			t.Fatalf("linktree = %v", err)
		}
		bad := []func(s *ingest.Source){
			func(s *ingest.Source) { s.ClubOrgID = nil },
			func(s *ingest.Source) { s.IntervalSeconds = 86400 },
		}
		for i, mut := range bad {
			x := lt
			x.ID, x.URL = uuid.NewV7(), "https://linktr.ee/kesifbad"+next()
			mut(&x)
			if _, _, err := st.InsertSource(ctx, x); err == nil {
				t.Errorf("bad linktree %d was stored", i)
			}
		}
		noClub := src(uni, ingest.KindEvents, ingest.AdapterHTMLPage)
		noClub.ClubMatchScore = &score
		if _, _, err := st.InsertSource(ctx, noClub); err == nil {
			t.Error("a score without a club was stored")
		}
		over := socialSource(uni, club, "kesif_"+next())
		over.ClubMatchScore = new(101)
		if _, _, err := st.InsertSource(ctx, over); err == nil {
			t.Error("a score over 100 was stored")
		}
	})
	t.Run("social sources", func(t *testing.T) {
		t.Parallel()
		st, w := mk(t)
		ctx := t.Context()
		uni := w.uni(t)
		club := w.club(t, uni)
		now := t0.Truncate(time.Microsecond)
		handle := "kulup_" + next()
		a := socialSource(uni, club, handle)
		a.Enabled, a.NextRunAt = true, &now
		if _, created, err := st.InsertSource(ctx, a); err != nil || !created {
			t.Fatalf("insert social = %v %v", created, err)
		}
		dup := socialSource(uni, club, handle)
		dup.URL = "https://instagram.com/" + handle + "/"
		if _, _, err := st.InsertSource(ctx, dup); !errors.Is(err, ingest.ErrSourceExists) {
			t.Fatalf("same account = %v, want source_exists", err)
		}
		noHandle := src(uni, ingest.KindSocial, ingest.AdapterInstagramPublic)
		noHandle.ClubOrgID = &club
		if _, _, err := st.InsertSource(ctx, noHandle); err == nil {
			t.Fatal("a social source without a handle was stored")
		}
		web := src(uni, ingest.KindEvents, ingest.AdapterHTMLPage)
		web.Handle = new("kulup")
		if _, _, err := st.InsertSource(ctx, web); err == nil {
			t.Fatal("a page source with a handle was stored")
		}
		if due, err := st.DueSources(ctx, now, 10); err != nil || len(due) != 0 {
			t.Fatalf("fetch_due sees social = %d %v", len(due), err)
		}
		due, err := st.DueSocialSources(ctx, []ingest.AdapterName{ingest.AdapterInstagramPublic}, now, 10)
		if err != nil || len(due) != 1 || due[0].ID != a.ID || deref(due[0].Handle) != handle {
			t.Fatalf("due social = %+v %v", due, err)
		}
		if due, _ := st.DueSocialSources(ctx, []ingest.AdapterName{ingest.AdapterXPublic}, now, 10); len(due) != 0 {
			t.Fatalf("due for x = %d, want 0", len(due))
		}
		cur := now.Add(-time.Hour)
		due[0].ProviderHint, due[0].CursorAt, due[0].PlatformAccountID = new("apify"), &cur, new("1234567890123456789")
		if err := st.UpdateSource(ctx, due[0]); err != nil {
			t.Fatal(err)
		}
		got, _ := st.GetSource(ctx, a.ID)
		if deref(got.PlatformAccountID) != "1234567890123456789" {
			t.Fatalf("platform account = %v", got.PlatformAccountID)
		}
		if deref(got.ProviderHint) != "apify" || got.CursorAt == nil || !got.CursorAt.Equal(cur) {
			t.Fatalf("hint/cursor = %v %v", got.ProviderHint, got.CursorAt)
		}
		if rows, err := st.ListSources(ctx, ingest.SourceFilter{Kind: ingest.KindSocial, Handle: handle}, nil, 10); err != nil ||
			len(rows) != 1 {
			t.Fatalf("by handle = %d %v", len(rows), err)
		}
	})

	t.Run("processed posts", func(t *testing.T) {
		t.Parallel()
		st, w := mk(t)
		ctx := t.Context()
		uni := w.uni(t)
		s := socialSource(uni, w.club(t, uni), "posts_"+next())
		if _, _, err := st.InsertSource(ctx, s); err != nil {
			t.Fatal(err)
		}
		now := t0.Truncate(time.Microsecond)
		id := "Cx" + next()
		row := ingest.SocialPostRow{Platform: ingest.PlatformInstagram, ExternalID: id, SourceID: s.ID,
			PostedAt: now.Add(-time.Hour), CaptionSHA256: fp("v1"), ProcessedAt: now, Outcome: ingest.PostFiltered}
		if err := st.UpsertSocialPost(ctx, row); err != nil {
			t.Fatal(err)
		}
		row.CaptionSHA256, row.Outcome = fp("v2"), ingest.PostImported
		if err := st.UpsertSocialPost(ctx, row); err != nil {
			t.Fatalf("a later read: %v", err)
		}
		seen, err := st.SeenSocialPosts(ctx, ingest.PlatformInstagram, []string{id, "unknown"})
		if err != nil || len(seen) != 1 || !bytes.Equal(seen[id].CaptionSHA256, fp("v2")) ||
			seen[id].SourceID != s.ID || seen[id].Outcome != ingest.PostImported || !seen[id].PostedAt.Equal(row.PostedAt) ||
			!seen[id].ProcessedAt.Equal(row.ProcessedAt) || seen[id].Platform != row.Platform || seen[id].ExternalID != id {
			t.Fatalf("seen = %+v %v", seen, err)
		}
		if seen, _ := st.SeenSocialPosts(ctx, ingest.PlatformX, []string{id}); len(seen) != 0 {
			t.Fatal("a post of another platform was seen")
		}
		bad := row
		bad.Outcome = "maybe"
		if err := st.UpsertSocialPost(ctx, bad); err == nil {
			t.Fatal("an unknown outcome was stored")
		}
		if n, err := st.DeleteSocialPostsBefore(ctx, now, 10); err != nil || n != 0 {
			t.Fatalf("purge before = %d %v", n, err)
		}
		if n, err := st.DeleteSocialPostsBefore(ctx, now.Add(time.Second), 10); err != nil || n != 1 {
			t.Fatalf("purge = %d %v", n, err)
		}
	})

	t.Run("event sources and opt-outs", func(t *testing.T) {
		t.Parallel()
		st, w := mk(t)
		ctx := t.Context()
		uni := w.uni(t)
		club := w.club(t, uni)
		web := src(uni, ingest.KindEvents, ingest.AdapterHTMLPage)
		ig := socialSource(uni, club, "both_"+next())
		for _, s := range []ingest.Source{web, ig} {
			if _, _, err := st.InsertSource(ctx, s); err != nil {
				t.Fatal(err)
			}
		}
		e := importedEvent(uni, &club, t0.Add(48*time.Hour))
		e.SourceID = &web.ID
		if err := st.InsertEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
		seen := t0.Truncate(time.Microsecond)
		r := ingest.ImportedEventSource{ImportedEventID: e.ID, SourceID: ig.ID, URL: "https://www.instagram.com/p/A1/", SeenAt: seen}
		if err := st.AddEventSource(ctx, r); err != nil {
			t.Fatal(err)
		}
		r.URL, r.SeenAt = "https://www.instagram.com/p/B2/", seen.Add(time.Hour)
		if err := st.AddEventSource(ctx, r); err != nil {
			t.Fatalf("a later sighting: %v", err)
		}
		got, err := st.ListEventSources(ctx, e.ID)
		if err != nil || len(got) != 1 || got[0].URL != r.URL || !got[0].SeenAt.Equal(r.SeenAt) {
			t.Fatalf("event sources = %+v %v", got, err)
		}
		if err := st.DeleteEvent(ctx, e.ID); err != nil {
			t.Fatal(err)
		}
		if got, _ := st.ListEventSources(ctx, e.ID); len(got) != 0 {
			t.Fatalf("event sources after the event = %d", len(got))
		}
		e2 := importedEvent(uni, &club, t0.Add(72*time.Hour))
		if err := st.InsertEvent(ctx, e2); err != nil {
			t.Fatal(err)
		}
		r.ImportedEventID = e2.ID
		if err := st.AddEventSource(ctx, r); err != nil {
			t.Fatal(err)
		}
		if err := st.UpsertSocialPost(ctx, ingest.SocialPostRow{Platform: ingest.PlatformInstagram, ExternalID: "F" + next(),
			SourceID: ig.ID, PostedAt: seen, CaptionSHA256: fp("c"), ProcessedAt: seen, Outcome: ingest.PostMerged}); err != nil {
			t.Fatal(err)
		}
		if n, err := st.ForgetSourcePosts(ctx, ig.ID); err != nil || n != 2 {
			t.Fatalf("forget = %d %v", n, err)
		}
		if got, _ := st.ListEventSources(ctx, e2.ID); len(got) != 0 {
			t.Fatalf("sightings after forget = %d", len(got))
		}

		h := "gone_" + next()
		o := ingest.SocialOptOut{Platform: ingest.PlatformInstagram, Handle: h}
		if created, err := st.InsertOptOut(ctx, o); err != nil || !created {
			t.Fatalf("opt-out = %v %v", created, err)
		}
		if created, err := st.InsertOptOut(ctx, o); err != nil || created {
			t.Fatalf("opt-out again = %v %v", created, err)
		}
		out, err := st.OptedOut(ctx, ingest.PlatformInstagram, []string{h, "other"})
		if err != nil || !out[h] || out["other"] {
			t.Fatalf("opted out = %v %v", out, err)
		}
		if out, _ := st.OptedOut(ctx, ingest.PlatformX, []string{h}); out[h] {
			t.Fatal("an opt-out of another platform counted")
		}
		for _, p := range ingest.OptOutPlatforms() { // 000200: the feed platforms too
			if created, err := st.InsertOptOut(ctx, ingest.SocialOptOut{Platform: p, Handle: "all_" + h}); err != nil || !created {
				t.Errorf("opt-out of %s = %v %v", p, created, err)
			}
		}

		// BE-253: the list, newest first; rows of one moment by platform and
		// name in byte order ('-' before '_'), each page after the last row's key.
		at := t0.Add(240 * time.Hour)
		want := []ingest.SocialOptOut{
			{Platform: ingest.PlatformX, Handle: "a_" + h, CreatedAt: at.Add(time.Hour)},
			{Platform: ingest.PlatformYouTube, Handle: "l_" + h, CreatedAt: at},
			{Platform: ingest.PlatformYouTube, Handle: "l-" + h, CreatedAt: at},
			{Platform: ingest.PlatformMeetup, Handle: "z_" + h, CreatedAt: at},
		}
		for _, i := range []int{2, 0, 3, 1} {
			if _, err := st.InsertOptOut(ctx, want[i]); err != nil {
				t.Fatal(err)
			}
		}
		// From just before the first: the other rows are stamped by the store.
		after := &ingest.OptOutAfter{Platform: ingest.PlatformX, Handle: "a_" + h, CreatedAt: at.Add(2 * time.Hour)}
		for i, w := range want {
			got, err := st.ListOptOuts(ctx, ingest.OptOutFilter{}, after, 1)
			if err != nil || len(got) != 1 || got[0].Platform != w.Platform || got[0].Handle != w.Handle || !got[0].CreatedAt.Equal(w.CreatedAt) {
				t.Fatalf("opt-out %d = %+v %v, want %+v", i, got, err, w)
			}
			after = new(ingest.OptOutAfter(got[0]))
		}
		if got, err := st.ListOptOuts(ctx, ingest.OptOutFilter{Platform: ingest.PlatformMeetup}, nil, 100); err != nil || len(got) != 2 {
			t.Fatalf("of a platform = %+v %v", got, err)
		}
		if gone, err := st.DeleteOptOut(ctx, ingest.PlatformX, want[1].Handle); err != nil || gone {
			t.Fatalf("delete of another platform's = %v %v", gone, err)
		}
		if gone, err := st.DeleteOptOut(ctx, ingest.PlatformYouTube, want[1].Handle); err != nil || !gone {
			t.Fatalf("delete = %v %v", gone, err)
		}
		if out, _ := st.OptedOut(ctx, ingest.PlatformYouTube, []string{want[1].Handle, want[2].Handle}); len(out) != 1 || !out[want[2].Handle] {
			t.Fatalf("after the delete = %v", out)
		}

		// BE-225: the sources on a domain, its subdomains included.
		domain := "d" + strings.ReplaceAll(next(), "_", "-") + ".example.org"
		hosts := []string{domain, "api." + domain, "not" + domain}
		for _, host := range hosts {
			row := src(uni, ingest.KindEvents, ingest.AdapterRSS)
			row.Host, row.URL = host, "https://"+host+"/t.ics"
			if _, _, err := st.InsertSource(ctx, row); err != nil {
				t.Fatal(err)
			}
		}
		on, err := st.ListSources(ctx, ingest.SourceFilter{Domains: []string{"other.example.net", domain}}, nil, 10)
		if err != nil || len(on) != 2 || on[0].Host != hosts[0] || on[1].Host != hosts[1] {
			t.Fatalf("sources on %s = %+v %v", domain, on, err)
		}
	})
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
