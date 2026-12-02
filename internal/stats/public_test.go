package stats_test

import (
	"context"
	"slices"
	"testing"
	"uuid"

	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/directory"
	"koro/internal/platform/problem"
	"koro/internal/stats"
)

// publicData answers the public summary's ports and records what they
// were asked (BE-232).
type publicData struct {
	catalog   directory.PublicCatalog
	catErr    error
	uniOrgs   []uuid.UUID
	koro      int
	imported  int
	askedUni  *uuid.UUID  // the university the catalog and ingest counts got
	askedOrgs []uuid.UUID // the organisers the Koro count got
	orgsNil   bool        // the Koro count got nil (every organiser)
}

func (f *fake) PublicCatalogCounts(_ context.Context, universityID *uuid.UUID) (directory.PublicCatalog, error) {
	f.pub.askedUni = universityID
	return f.pub.catalog, f.pub.catErr
}

func (f *fake) UniversityOrgs(_ context.Context, _ uuid.UUID) ([]uuid.UUID, error) {
	return f.pub.uniOrgs, nil
}

func (f *fake) PublicUpcoming(_ context.Context, orgIDs []uuid.UUID) (int, error) {
	f.pub.askedOrgs, f.pub.orgsNil = orgIDs, orgIDs == nil
	return f.pub.koro, nil
}

func (f *fake) CountUpcomingEvents(_ context.Context, universityID *uuid.UUID) (int, error) {
	if universityID != f.pub.askedUni {
		return 0, problem.ErrNotFound // the catalog and ingest must be asked about the same university
	}
	return f.pub.imported, nil
}

// TestPublic_SumsThePublicLists (BE-232): every persona, anonymous
// included, reads the same counts; upcoming_events is the Koro and the
// collected events together; the whole platform asks every organiser
// (nil), a university only its own org and clubs.
func TestPublic_SumsThePublicLists(t *testing.T) {
	t.Parallel()
	f, svc := world(t)
	f.pub.catalog, f.pub.koro, f.pub.imported = directory.PublicCatalog{Universities: 3, Clubs: 24}, 7, 5
	want := stats.PublicSummary{UpcomingEvents: 12, KoroEvents: 7, ImportedEvents: 5, Clubs: 24, Universities: 3}
	for _, p := range authztest.Personas() {
		got, err := svc.Public(t.Context(), p.Actor, nil)
		if err != nil || got != want {
			t.Fatalf("%s: %+v, %v", p.Name, got, err)
		}
	}
	if !f.pub.orgsNil || f.pub.askedUni != nil {
		t.Fatalf("whole platform asked orgs %v (nil %v), university %v", f.pub.askedOrgs, f.pub.orgsNil, f.pub.askedUni)
	}

	uni, club := uuid.NewV7(), uuid.NewV7()
	f.pub.uniOrgs = []uuid.UUID{uni, club}
	if _, err := svc.Public(t.Context(), authz.Anonymous(), &uni); err != nil {
		t.Fatal(err)
	}
	if f.pub.askedUni == nil || *f.pub.askedUni != uni || !slices.Equal(f.pub.askedOrgs, f.pub.uniOrgs) {
		t.Fatalf("university asked %v, orgs %v", f.pub.askedUni, f.pub.askedOrgs)
	}
	// A university without orgs counts no Koro event (non-nil, empty), not every one.
	f.pub.uniOrgs = nil
	if _, err := svc.Public(t.Context(), authz.Anonymous(), &uni); err != nil || f.pub.orgsNil || len(f.pub.askedOrgs) != 0 {
		t.Fatalf("no orgs: asked %v (nil %v), %v", f.pub.askedOrgs, f.pub.orgsNil, err)
	}
}

// TestPublic_UnknownUniversityIs404 (BE-232): directory's 404 for an
// unknown or inactive university passes through.
func TestPublic_UnknownUniversityIs404(t *testing.T) {
	t.Parallel()
	f, svc := world(t)
	f.pub.catErr = problem.ErrNotFound
	uni := uuid.NewV7()
	_, err := svc.Public(t.Context(), authz.Anonymous(), &uni)
	wantStatus(t, err, 404)
}
