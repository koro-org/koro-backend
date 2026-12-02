package ingest_test

import (
	"errors"
	"slices"
	"testing"
	"time"
	"uuid"

	"koro/internal/ingest"
)

// reviewQueueContract is the review queue part of the store contract
// (BE-233; 000194): the reasons and the reject reason round-trip, the
// queue lists by ID (oldest first) under the filter and counts the events
// waiting that have not ended, a decision clears the other reasons, the
// CHECKs refuse a waiting event without a reason, an unknown reason and a
// reject reason on another status, and a club source's match is kept.
func reviewQueueContract(t *testing.T, mk func(t *testing.T) (ingest.Store, world)) {
	t.Run("review queue", func(t *testing.T) {
		t.Parallel()
		st, w := mk(t)
		ctx := t.Context()
		uni := w.uni(t)
		club := w.club(t, uni)
		waiting := func(start time.Time, rs ...string) ingest.ImportedEvent {
			t.Helper()
			e := importedEvent(uni, &club, start)
			e.Status, e.ReviewReasons = ingest.StatusPendingReview, rs
			if err := st.InsertEvent(ctx, e); err != nil {
				t.Fatal(err)
			}
			return e
		}
		a := waiting(t0.Add(72*time.Hour), "low_confidence", "unverified_club")
		gone := waiting(t0.Add(-72*time.Hour), "site_suspect")
		b := waiting(t0.Add(24*time.Hour), "sensitive_club")
		pub := importedEvent(uni, &club, t0.Add(24*time.Hour))
		if err := st.InsertEvent(ctx, pub); err != nil {
			t.Fatal(err)
		}
		if got, _ := st.GetEvent(ctx, a.ID); !slices.Equal([]string(got.ReviewReasons), []string{"low_confidence", "unverified_club"}) ||
			got.RejectReason != nil {
			t.Fatalf("reasons = %+v", got)
		}
		if got, _ := st.GetEvent(ctx, pub.ID); len(got.ReviewReasons) != 0 {
			t.Fatalf("a public event's reasons = %v", got.ReviewReasons)
		}
		now := t0
		f := ingest.EventFilter{Statuses: []ingest.Status{ingest.StatusPendingReview}, UniversityID: &uni, EndsAfter: &now}
		p1, err := st.ListEventsByID(ctx, f, nil, 1)
		if err != nil || len(p1) != 1 || p1[0].ID != a.ID {
			t.Fatalf("queue page 1 = %+v %v", p1, err)
		}
		if p2, _ := st.ListEventsByID(ctx, f, &p1[0].ID, 10); len(p2) != 1 || p2[0].ID != b.ID {
			t.Fatalf("queue page 2 = %+v (gone %s)", p2, gone.ID)
		}
		if l, _ := st.ListEventsByID(ctx, ingest.EventFilter{ClubOrgID: &club}, nil, 10); len(l) != 4 || l[0].ID != a.ID || l[3].ID != pub.ID {
			t.Fatalf("by ID = %d rows", len(l))
		}
		if n, err := st.CountReviewQueue(ctx, now); err != nil || n != 2 {
			t.Fatalf("queue size = %d %v", n, err)
		}

		dup := ingest.RejectDuplicate
		if err := st.SetReviewDecision(ctx, b.ID, ingest.StatusRejected, &dup); err != nil {
			t.Fatal(err)
		}
		if got, _ := st.GetEvent(ctx, b.ID); got.Status != ingest.StatusRejected || got.RejectReason == nil ||
			*got.RejectReason != dup || len(got.ReviewReasons) != 1 {
			t.Fatalf("rejected = %+v", got)
		}
		if err := st.SetReviewDecision(ctx, b.ID, ingest.StatusImported, nil); err != nil {
			t.Fatal(err)
		}
		if got, _ := st.GetEvent(ctx, b.ID); got.Status != ingest.StatusImported || got.RejectReason != nil {
			t.Fatalf("approved = %+v", got)
		}
		if n, _ := st.CountReviewQueue(ctx, now); n != 1 {
			t.Fatalf("queue size after a decision = %d", n)
		}
		wantStatus(t, st.SetReviewDecision(ctx, a.ID, ingest.StatusImported, &dup), 422) // a reject reason without rejected
		if err := st.SetReviewDecision(ctx, uuid.NewV7(), ingest.StatusImported, nil); !errors.Is(err, ingest.ErrNoRow) {
			t.Fatalf("decision on a missing event = %v", err)
		}
		bare := importedEvent(uni, nil, t0.Add(time.Hour))
		bare.Status = ingest.StatusPendingReview
		wantStatus(t, st.InsertEvent(ctx, bare), 422) // waiting without a reason
		bare.ReviewReasons = []string{"bored"}
		wantStatus(t, st.InsertEvent(ctx, bare), 422) // an unknown reason

		s := src(uni, ingest.KindEvents, ingest.AdapterHTMLPage)
		s.ClubOrgID, s.ClubVerified = &club, true
		if _, _, err := st.InsertSource(ctx, s); err != nil {
			t.Fatal(err)
		}
		if got, _ := st.GetSource(ctx, s.ID); !got.ClubVerified {
			t.Fatalf("club match = %+v", got)
		}
	})
}
