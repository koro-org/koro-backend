package stats_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/events"
	"koro/internal/platform/civil"
	"koro/internal/stats"
)

// TestClubTrend_WhoReadsWhat (BE-293): the trend is the club panel's
// (stats.club.read): the club_admin's, events of a sensitive category
// included, and platform_admin's without them; a sensitive club's trend is
// its own members' only (Y2); another kind of org has none.
func TestClubTrend_WhoReadsWhat(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		persona, org string
		status       int  // 0: answered
		sensitive    bool // asked with the events of a sensitive category
	}{
		{persona: "club_admin", org: "club_a", sensitive: true},
		{persona: "platform_admin", org: "club_a"},
		{persona: "club_admin_sensitive", org: "club_sensitive", sensitive: true},
		{persona: "platform_admin", org: "club_sensitive", status: http.StatusNotFound},
		{persona: "platform_admin", org: "company_a", status: http.StatusNotFound},
		{persona: "club_member", org: "club_a", status: http.StatusForbidden},
		{persona: "support", org: "club_a", status: http.StatusForbidden},
		{persona: "other_club_admin", org: "club_a", status: http.StatusNotFound},
		{persona: "company_admin", org: "club_a", status: http.StatusNotFound},
	} {
		f, svc := world(t)
		_, err := svc.ClubTrend(t.Context(), persona(t, tc.persona), authztest.ID(tc.org))
		if tc.status != 0 {
			wantStatus(t, err, tc.status)
			if f.trendAsk != uuid.Nil() {
				t.Errorf("%s on %s: the trend was read before the refusal", tc.persona, tc.org)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s on %s: %v", tc.persona, tc.org, err)
		}
		if f.trendAsk != authztest.ID(tc.org) || f.trendSens != tc.sensitive {
			t.Errorf("%s on %s: asked %v, sensitive %v", tc.persona, tc.org, f.trendAsk, f.trendSens)
		}
	}
}

// TestClubTrend_AnswersCountsOnly (BE-293): days, days left and places of
// the two events, null for a missing one, and nothing else.
func TestClubTrend_AnswersCountsOnly(t *testing.T) {
	t.Parallel()
	f, svc := world(t)
	admin, club := persona(t, "club_admin"), authztest.ID("club_a")
	read := func() string {
		t.Helper()
		st, err := svc.ClubTrend(t.Context(), admin, club)
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if got, want := read(), `{"next":null,"previous":null}`; got != want {
		t.Fatalf("without an event = %s, want %s", got, want)
	}
	id := uuid.NewV7()
	f.trend.Next = &events.EventTrend{TrendEvent: events.TrendEvent{EventID: id, Title: "Söyleşi", StartsAt: now.Add(48 * time.Hour)},
		Points: []events.TrendPoint{{Day: civil.Date{Year: 2026, Month: 10, Day: 30}, DaysLeft: 3, Registered: 4},
			{Day: civil.Date{Year: 2026, Month: 10, Day: 31}, DaysLeft: 2, Registered: 7}}}
	want := `{"next":{"event_id":"` + id.String() + `","title":"Söyleşi","starts_at":"2026-11-02T09:00:00Z","days":[` +
		`{"date":"2026-10-30","days_left":3,"registered":4},{"date":"2026-10-31","days_left":2,"registered":7}]},"previous":null}`
	if got := read(); got != want {
		t.Fatalf("trend = %s, want %s", got, want)
	}
}

// TestPlatform_ActiveClubsLeaveSensitiveOnesOut (BE-293): of the orgs with an
// event in the range only the non-sensitive clubs are counted.
func TestPlatform_ActiveClubsLeaveSensitiveOnesOut(t *testing.T) {
	t.Parallel()
	f, svc := world(t)
	f.activeOrgs = []uuid.UUID{authztest.ID("club_a"), authztest.ID("club_sensitive"), authztest.ID("uni_a")}
	st, err := svc.Platform(t.Context(), persona(t, "platform_admin"), stats.RangeQuery{})
	if err != nil || st.Clubs.ActiveInRange != 1 {
		t.Fatalf("active clubs = %d, %v; want 1", st.Clubs.ActiveInRange, err)
	}
	if f.from != time.Date(2026, 10, 1, 21, 0, 0, 0, time.UTC) || f.to != time.Date(2026, 10, 31, 21, 0, 0, 0, time.UTC) {
		t.Fatalf("range asked = %v – %v", f.from, f.to)
	}
}

// oldest reads the set times of a QueueStats as "name=day", by name.
func oldest(q stats.QueueStats) string {
	o := q.OldestWaitingAt
	var out []string
	for name, at := range map[string]*time.Time{"org_reviews": o.OrgReviews, "tax_id_reviews": o.TaxIDReviews, "club_claims": o.ClubClaims,
		"content_reports": o.ContentReports, "kvkk_requests": o.KvkkRequests, "student_documents": o.StudentDocuments} {
		if at != nil {
			out = append(out, name+"="+at.Format("02"))
		}
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// TestQueues_OldestOnlyWithTheSize (BE-293): the oldest item's time comes
// with the size of a queue the caller works, never for one that is null or
// empty; a content report queue holding only reports the caller has a stake
// in has a size and no time.
func TestQueues_OldestOnlyWithTheSize(t *testing.T) {
	t.Parallel()
	fill := func(f *fake) {
		queueFigures(f)
		at := func(day int) *time.Time { return ptr(time.Date(2026, 10, day, 8, 0, 0, 0, time.UTC)) }
		f.orgStats.OldestReview, f.orgStats.OldestTaxIDReview, f.oldestClaim = at(1), at(2), at(3)
		f.oldestReport, f.oldestDSR, f.oldestDoc = at(4), at(5), at(6)
	}
	read := func(f *fake, svc stats.Service, a authz.Actor) stats.QueueStats {
		t.Helper()
		q, err := svc.Queues(t.Context(), a)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	for name, want := range map[string]string{
		"moderator":      "content_reports=04 org_reviews=01 tax_id_reviews=02",
		"support":        "club_claims=03 org_reviews=01 student_documents=06 tax_id_reviews=02",
		"dpo":            "kvkk_requests=05",
		"platform_admin": "club_claims=03 content_reports=04 kvkk_requests=05 org_reviews=01 student_documents=06 tax_id_reviews=02",
		"finance_admin":  "",
	} {
		f, svc := world(t)
		fill(f)
		if got := oldest(read(f, svc, persona(t, name))); got != want {
			t.Errorf("%s: oldest = %q, want %q", name, got, want)
		}
		if read := f.reads["OldestReport"] > 0; read != strings.Contains(want, "content_reports") {
			t.Errorf("%s: the report queue was read = %v", name, read)
		}
	}

	f, svc := world(t)
	fill(f)
	f.claims, f.dsrs, f.docs, f.oldestReport = 0, 0, 0, nil
	q := read(f, svc, persona(t, "platform_admin"))
	if got, want := oldest(q), "org_reviews=01 tax_id_reviews=02"; got != want {
		t.Errorf("empty queues: oldest = %q, want %q", got, want)
	}
	if q.ClubClaims == nil || *q.ClubClaims != 0 || q.ContentReports == nil || *q.ContentReports != 5 {
		t.Errorf("sizes = %+v", counts(q))
	}
}
