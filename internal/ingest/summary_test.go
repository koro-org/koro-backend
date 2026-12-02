package ingest_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/ingest"
	"koro/internal/platform/clock"
)

func TestCountEvents_Contract_Mem(t *testing.T) {
	t.Parallel()
	countContract(t, func(t *testing.T) (ingest.Store, world) {
		return ingest.NewMemStore(clock.NewFake(t0).Now), memWorld()
	})
}

// countContract (BE-232): CountEvents counts what ListEvents lists for the
// same filter over every page (status, university, end bound).
func countContract(t *testing.T, mk func(t *testing.T) (ingest.Store, world)) {
	t.Helper()
	t.Run("count events", func(t *testing.T) {
		t.Parallel()
		st, w := mk(t)
		ctx := t.Context()
		uni, other := w.uni(t), w.uni(t)
		club := w.club(t, uni)
		hidden := importedEvent(uni, nil, t0.Add(72*time.Hour))
		for _, e := range []ingest.ImportedEvent{
			importedEvent(uni, &club, t0.Add(24*time.Hour)), importedEvent(uni, nil, t0.Add(48*time.Hour)),
			importedEvent(uni, nil, t0.Add(-72*time.Hour)), hidden, importedEvent(other, nil, t0.Add(24*time.Hour)),
		} {
			if err := st.InsertEvent(ctx, e); err != nil {
				t.Fatal(err)
			}
		}
		reason := ingest.HiddenByRequest
		if err := st.SetEventStatus(ctx, hidden.ID, ingest.StatusHidden, &reason, nil); err != nil {
			t.Fatal(err)
		}
		now := t0
		imported := []ingest.Status{ingest.StatusImported}
		for _, tc := range []struct {
			name string
			f    ingest.EventFilter
			want int
		}{
			{"upcoming of uni", ingest.EventFilter{Statuses: imported, UniversityID: &uni, EndsAfter: &now}, 2},
			{"any time of uni", ingest.EventFilter{Statuses: imported, UniversityID: &uni}, 3},
			{"any status of uni", ingest.EventFilter{UniversityID: &uni}, 4},
			{"club", ingest.EventFilter{ClubOrgID: &club}, 1},
		} {
			n, err := st.CountEvents(ctx, tc.f)
			rows, lerr := st.ListEvents(ctx, tc.f, nil, 100)
			if err != nil || lerr != nil || n != tc.want || len(rows) != n {
				t.Fatalf("%s: CountEvents = %d, %v; ListEvents = %d, %v; want %d", tc.name, n, err, len(rows), lerr, tc.want)
			}
		}
	})
}

// TestCountUpcomingEvents_WhatThePublicListShows (BE-232): the public
// summary's count of collected events is listImportedEvents' size for an
// anonymous caller, of one university or of all: a hidden, a
// pending_review and an ended event count nowhere.
func TestCountUpcomingEvents_WhatThePublicListShows(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{})
	ctx := t.Context()
	uni := e.university(t, "SAYI1", "Sayı Üniversitesi", "sayi.example.org")
	other := e.university(t, "SAYI2", "Öteki Sayı Üniversitesi", "oteki.example.org")
	now := e.clk.Now()
	hidden := importedEvent(uni.ID, nil, now.Add(72*time.Hour))
	pending := importedEvent(uni.ID, nil, now.Add(96*time.Hour)) // BE-233: not public until approved
	pending.Status, pending.ReviewReasons = ingest.StatusPendingReview, []string{string(ingest.ReviewLowConfidence)}
	for _, ev := range []ingest.ImportedEvent{
		importedEvent(uni.ID, nil, now.Add(24*time.Hour)), importedEvent(uni.ID, nil, now.Add(48*time.Hour)),
		importedEvent(uni.ID, nil, now.Add(-72*time.Hour)), hidden, pending, importedEvent(other.ID, nil, now.Add(24*time.Hour)),
	} {
		if err := e.store.InsertEvent(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	reason := ingest.HiddenByRequest
	if err := e.store.SetEventStatus(ctx, hidden.ID, ingest.StatusHidden, &reason, nil); err != nil {
		t.Fatal(err)
	}
	counter, ok := e.svc.(interface {
		CountUpcomingEvents(ctx context.Context, universityID *uuid.UUID) (int, error)
	})
	if !ok {
		t.Fatal("the ingest service does not offer CountUpcomingEvents")
	}
	for _, tc := range []struct {
		uni  *uuid.UUID
		want int
	}{{nil, 3}, {&uni.ID, 2}, {&other.ID, 1}} {
		n, err := counter.CountUpcomingEvents(ctx, tc.uni)
		page, lerr := e.svc.ListImportedEvents(ctx, authz.Anonymous(), ingest.EventQuery{UniversityID: tc.uni, Limit: 100})
		if err != nil || lerr != nil || n != tc.want || len(page.Items) != n {
			t.Fatalf("university %v: count = %d, %v; public list = %d, %v; want %d", tc.uni, n, err, len(page.Items), lerr, tc.want)
		}
	}
}
