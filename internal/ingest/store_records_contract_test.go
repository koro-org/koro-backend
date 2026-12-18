package ingest_test

import (
	"errors"
	"slices"
	"testing"
	"time"
	"uuid"

	"koro/internal/ingest"
	"koro/internal/platform/clock"
)

func TestStore_RecordsContract_Mem(t *testing.T) {
	t.Parallel()
	storeRecordsContract(t, func(t *testing.T) (ingest.Store, world) {
		return ingest.NewMemStore(clock.NewFake(t0).Now), memWorld()
	})
}

// storeRecordsContract (BE-250; 000203): a source's records by source, a later
// statement replacing the earlier; an event's former fingerprint leads to it
// and is no record; both go with the event and with what the source left;
// UpdateEvent writes what a source's change touches and nothing else, under
// the CHECKs and the fingerprint's uniqueness.
func storeRecordsContract(t *testing.T, mk func(t *testing.T) (ingest.Store, world)) {
	st, w := mk(t)
	ctx := t.Context()
	uni := w.uni(t)
	club := w.club(t, uni)
	a, b := src(uni, ingest.KindEvents, ingest.AdapterRSS), src(uni, ingest.KindEvents, ingest.AdapterRSS)
	for _, s := range []ingest.Source{a, b} {
		if _, _, err := st.InsertSource(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	now := t0.Truncate(time.Microsecond)
	ev, other := importedEvent(uni, &club, now.Add(48*time.Hour)), importedEvent(uni, &club, now.Add(72*time.Hour))
	ev.SourceID = &a.ID
	for _, e := range []ingest.ImportedEvent{ev, other} {
		if err := st.InsertEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
	}

	end := now.Add(50 * time.Hour)
	rec := ingest.EventRecord{Key: fp("rec" + next()), Kind: ingest.RecordCurrent, SourceID: a.ID, ImportedEventID: ev.ID,
		GroupKey: fp("series"), Title: "Atölye", StartsAt: now.Add(48 * time.Hour), EndsAt: &end, LocationText: new("A Salonu"), SeenAt: now}
	former := ingest.EventRecord{Key: fp("former" + next()), Kind: ingest.RecordFormer, SourceID: a.ID, ImportedEventID: ev.ID,
		Title: "Atölye", StartsAt: now, SeenAt: now}
	for _, r := range []ingest.EventRecord{rec, former} {
		if err := st.UpsertRecord(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	rec.Withdrawn, rec.EndsAt, rec.LocationText, rec.AllDay, rec.ImportedEventID = true, nil, nil, true, other.ID
	if err := st.UpsertRecord(ctx, rec); err != nil {
		t.Fatalf("a later statement: %v", err)
	}
	got, err := st.SourceRecords(ctx, a.ID)
	if err != nil || len(got) != 1 {
		t.Fatalf("records = %+v %v", got, err)
	}
	if r := got[0]; !slices.Equal(r.Key, rec.Key) || !slices.Equal(r.GroupKey, rec.GroupKey) || !r.Withdrawn || r.EndsAt != nil ||
		r.LocationText != nil || !r.AllDay || r.ImportedEventID != other.ID || !r.StartsAt.Equal(rec.StartsAt) || r.Title != "Atölye" {
		t.Fatalf("record = %+v", r)
	}
	if got, _ := st.SourceRecords(ctx, b.ID); len(got) != 0 {
		t.Fatalf("another source's records = %+v", got)
	}
	if e, by, err := st.EventByFormerFingerprint(ctx, former.Key); err != nil || e.ID != ev.ID || by != a.ID {
		t.Fatalf("former = %v %v %v", e.ID, by, err)
	}
	if _, _, err := st.EventByFormerFingerprint(ctx, rec.Key); !errors.Is(err, ingest.ErrNoRow) {
		t.Fatalf("a record as a former fingerprint = %v", err)
	}
	for name, bad := range map[string]func(r *ingest.EventRecord){
		"a short key":    func(r *ingest.EventRecord) { r.Key = r.Key[:16] },
		"a short title":  func(r *ingest.EventRecord) { r.Title = "A" },
		"an empty place": func(r *ingest.EventRecord) { r.LocationText = new("") },
		"no such event":  func(r *ingest.EventRecord) { r.ImportedEventID = uuid.NewV7() },
		"no such source": func(r *ingest.EventRecord) { r.SourceID = uuid.NewV7() },
	} {
		r := rec
		bad(&r)
		if err := st.UpsertRecord(ctx, r); err == nil {
			t.Errorf("%s was stored", name)
		}
	}

	next := ev
	next.SourceID, next.SourceURL, next.Title = &b.ID, "https://e.example.org/new", "Yeni Başlık"
	next.SourceKind, next.SourceHandle, next.SourcePublishedAt = ingest.SourceKindInstagram, new("robotik"), &now
	next.RegistrationURL, next.Category, next.Evidence, next.Confidence = new("https://forms.gle/x"), "workshop", "Yeni Başlık 14 Kasım", 0.8
	next.StartsAt, next.EndsAt, next.AllDay, next.LocationText = now.Add(72*time.Hour), &end, true, new("B Salonu")
	if err := st.UpdateEvent(ctx, next); err == nil {
		t.Fatal("an end before the start was stored")
	}
	later := now.Add(75 * time.Hour)
	next.EndsAt, next.ExpiresAt, next.LastSeenAt, next.Fingerprint = &later, later.Add(7*24*time.Hour), now.Add(time.Hour), other.Fingerprint
	if err := st.UpdateEvent(ctx, next); err == nil {
		t.Fatal("another event's fingerprint was stored")
	}
	next.Fingerprint = fp("new" + ev.ID.String())
	next.Status, next.ReviewReasons = ingest.StatusPendingReview, []string{"low_confidence", "source_changed"}
	uni2 := w.uni(t) // another club's from now on (BE-261)
	next.UniversityID, next.ClubOrgID = uni2, new(w.club(t, uni2))
	if err := st.UpdateEvent(ctx, next); err != nil {
		t.Fatal(err)
	}
	e, err := st.GetEvent(ctx, ev.ID)
	if err != nil || e.UniversityID != uni2 || deref(e.ClubOrgID) != *next.ClubOrgID || e.Title != next.Title || *e.SourceID != b.ID || e.SourceURL != next.SourceURL || e.SourceKind != next.SourceKind ||
		deref(e.SourceHandle) != "robotik" || !e.SourcePublishedAt.Equal(now) || deref(e.RegistrationURL) != "https://forms.gle/x" ||
		e.Category != "workshop" || e.Evidence != next.Evidence || e.Confidence != 0.8 || !e.StartsAt.Equal(next.StartsAt) ||
		!e.EndsAt.Equal(later) || !e.AllDay || deref(e.LocationText) != "B Salonu" || !e.ExpiresAt.Equal(next.ExpiresAt) ||
		!e.LastSeenAt.Equal(next.LastSeenAt) || !slices.Equal(e.Fingerprint, next.Fingerprint) ||
		e.Status != ingest.StatusPendingReview || !slices.Equal([]string(e.ReviewReasons), next.ReviewReasons) {
		t.Fatalf("updated = %+v %v", e, err)
	}
	reason := ingest.HiddenBySource
	next.Status, next.HiddenReason = ingest.StatusHidden, &reason
	if err := st.UpdateEvent(ctx, next); err != nil {
		t.Fatal(err)
	}
	if e, _ := st.GetEvent(ctx, ev.ID); e.Status != ingest.StatusHidden || deref(e.HiddenReason) != ingest.HiddenBySource {
		t.Fatalf("hidden = %+v", e)
	}
	next.ID = uuid.NewV7()
	if err := st.UpdateEvent(ctx, next); !errors.Is(err, ingest.ErrNoRow) {
		t.Fatalf("a missing event = %v", err)
	}

	if err := st.DeleteEvent(ctx, ev.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.EventByFormerFingerprint(ctx, former.Key); !errors.Is(err, ingest.ErrNoRow) {
		t.Fatalf("the event's former fingerprint outlived it: %v", err)
	}
	if n, err := st.ForgetSourcePosts(ctx, a.ID); err != nil || n != 1 {
		t.Fatalf("forgotten = %d %v", n, err)
	}
	if got, _ := st.SourceRecords(ctx, a.ID); len(got) != 0 {
		t.Fatalf("records after the opt-out = %+v", got)
	}
}
