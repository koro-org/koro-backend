package ingest_test

import (
	"errors"
	"testing"
	"time"

	"koro/internal/ingest"
)

// TestSocialPoll_AsksOnlySinceTheLastCompletePoll (BE-222): a paid provider
// bills every post it returns, so an account is asked for its posts after
// its cursor only back to its last complete poll minus three hours: a
// cursor days old (a quiet account) does not make every poll pay for those
// days again. The first poll of an account reads back 45 days.
func TestSocialPoll_AsksOnlySinceTheLastCompletePoll(t *testing.T) {
	t.Parallel()
	s := newSocialEnv(t, ingest.Config{}, "ornek_kulup")
	s.feed.SetAccount("ornek_kulup", ingest.AccountOK, igPost("OLD5", t0.Add(-5*24*time.Hour), "Kulübümüzden kareler"))
	if res := s.poll(t); res.Accounts != 1 {
		t.Fatalf("first poll = %+v", res)
	}
	s.clk.Advance(7 * time.Hour)
	if res := s.poll(t); res.Accounts != 1 {
		t.Fatalf("second poll = %+v", res)
	}
	reqs := s.feed.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d", len(reqs))
	}
	if got, want := reqs[0].Accounts[0].Since, t0.Add(-45*24*time.Hour); !got.Equal(want) {
		t.Errorf("first since = %v, want %v", got, want)
	}
	if got, want := reqs[1].Accounts[0].Since, t0.Add(-3*time.Hour); !got.Equal(want) {
		t.Errorf("second since = %v, want the first poll minus 3h (%v), not the 5-day-old cursor", got, want)
	}
}

// TestSocialPoll_KeepsTheHintOnlyForAnAccountTheFirstLinkCannotRead
// (BE-222): an account Business Discovery cannot read (personal) is read
// by Apify and keeps apify as its provider_hint, so the next poll does not
// ask Business Discovery again; an account Apify read only because
// Business Discovery was down keeps no hint and is tried from the top
// next time (a chain that runs on Apify alone until Meta is set does not
// pin every account to Apify).
func TestSocialPoll_KeepsTheHintOnlyForAnAccountTheFirstLinkCannotRead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		down     bool
		wantHint string
	}{{"personal", false, "apify"}, {"discovery down", true, ""}} {
		graph, apify := ingest.NewFakeFeed("graph_discovery"), ingest.NewFakeFeed("apify")
		graph.SetAccount("ornek_kulup", ingest.AccountNotProfessional)
		if tc.down {
			graph.Fail(errors.New("graph down"))
		}
		apify.SetAccount("ornek_kulup", ingest.AccountOK, igPost("P1", t0.Add(-time.Hour), "Kulübümüzden kareler"))
		chain, err := ingest.NewChainFeed(graph, apify)
		if err != nil {
			t.Fatal(err)
		}
		s := newSocialEnvFeed(t, ingest.Config{}, "ornek_kulup", chain)
		s.poll(t)
		src, err := s.store.GetSource(t.Context(), s.source.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got := deref(src.ProviderHint); got != tc.wantHint {
			t.Errorf("%s: hint = %q, want %q", tc.name, got, tc.wantHint)
		}
		s.clk.Advance(7 * time.Hour)
		s.poll(t)
		if n := len(graph.Requests()); (n == 1) != (tc.wantHint == "apify") {
			t.Errorf("%s: Business Discovery asked %d times", tc.name, n)
		}
	}
}
