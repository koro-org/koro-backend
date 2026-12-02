package ingest_test

import (
	"testing"
	"uuid"

	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/ingest"
	"koro/internal/platform/problem/problemtest"
)

// TestAdmin_BulkSocialSources_MatchesClubsAndReportsSkips (BE-222): many
// clubs' accounts at once. A club named by its ID is verified; one named
// by its name (kulübü/topluluğu and case ignored) within the university is
// not; an account given as a name, @name or profile URL becomes the
// canonical source of the club; a re-added account is existing. Never
// guessed: an unknown or ambiguous name, a club of another university, an
// unknown university, a row without a club, a link that names no account
// and an opted-out account are skipped with their reason. The source keeps
// the match's verification (BE-233 club_verified). platform_admin only.
func TestAdmin_BulkSocialSources_MatchesClubsAndReportsSkips(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{})
	ctx, a := t.Context(), admin(t)
	uni := e.university(t, "BLK"+next(), "Toplu Üniversitesi", "blk"+next()+".example.org")
	other := e.university(t, "BLK"+next(), "Öteki Üniversite", "blk"+next()+".example.org")
	club := func(u uuid.UUID, name string) uuid.UUID {
		t.Helper()
		id, _, err := e.dir.ImportClub(ctx, directory.ImportedClub{UniversityID: u, Name: name,
			Category: directory.CategoryTechnology, Job: "test"})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	robotik, dans2 := club(uni.ID, "Robotik Kulübü"), club(uni.ID, "Halk Dansları Kulübü")
	club(uni.ID, "Dans Kulübü")
	satranc := club(other.ID, "Satranç Kulübü")
	// An official list once named another club "dans": the name is
	// ambiguous.
	if err := e.store.UpsertImportedClub(ctx, ingest.ImportedClub{ClubOrgID: dans2, UniversityID: uni.ID,
		NameKey: directory.ClubNameKey("Dans Topluluğu"), FirstSeenAt: t0, LastSeenAt: t0}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AdminOptOutSocialAccount(ctx, a, ingest.OptOutInput{Platform: ingest.PlatformInstagram,
		Handle: "ornek_optout"}); err != nil {
		t.Fatal(err)
	}
	rows := []ingest.BulkSocialItem{
		{UniversityID: uni.ID, ClubName: "ROBOTİK TOPLULUĞU", Handle: "https://www.instagram.com/Ornek_Robotik/?igsh=x"},
		{UniversityID: uni.ID, ClubID: &robotik, Handle: "@ornek_robotik2"},
		{UniversityID: uni.ID, ClubName: "Robotik Kulübü", Handle: "ornek_robotik"},
		{UniversityID: uni.ID, ClubName: "Dans Kulübü", Handle: "ornek_dans"},
		{UniversityID: uni.ID, ClubName: "Olmayan Kulüp", Handle: "ornek_yok"},
		{UniversityID: uni.ID, ClubID: &satranc, Handle: "ornek_satranc"},
		{UniversityID: uni.ID, ClubName: "Robotik Kulübü", Handle: "https://www.instagram.com/p/ABC123/"},
		{UniversityID: uuid.NewV7(), ClubName: "Robotik Kulübü", Handle: "ornek_x"},
		{UniversityID: uni.ID, Handle: "ornek_z"},
		{UniversityID: uni.ID, ClubName: "Robotik Kulübü", Handle: "ornek_optout"},
	}
	res, err := e.svc.AdminBulkAddSocialSources(ctx, a, rows)
	if err != nil {
		t.Fatal(err)
	}
	if res.Created != 2 || res.Existing != 1 || res.Skipped != 7 || len(res.Rows) != len(rows) {
		t.Fatalf("result = %+v", res)
	}
	want := []struct {
		status   ingest.BulkStatus
		reason   string
		club     *uuid.UUID
		verified bool
	}{
		{ingest.BulkCreated, "", &robotik, false},
		{ingest.BulkCreated, "", &robotik, true},
		{ingest.BulkExisting, "", &robotik, false},
		{ingest.BulkSkipped, ingest.BulkClubAmbiguous, nil, false},
		{ingest.BulkSkipped, ingest.BulkClubNotFound, nil, false},
		{ingest.BulkSkipped, ingest.BulkClubElsewhere, nil, false},
		{ingest.BulkSkipped, ingest.BulkBadHandle, nil, false},
		{ingest.BulkSkipped, ingest.BulkUnknownUniversity, nil, false},
		{ingest.BulkSkipped, ingest.BulkNoClub, nil, false},
		{ingest.BulkSkipped, ingest.BulkOptedOut, &robotik, false},
	}
	for i, w := range want {
		r := res.Rows[i]
		if r.Index != i || r.Status != w.status || r.Reason != w.reason || r.ClubVerified != w.verified ||
			(w.club == nil) != (r.ClubID == nil) || w.club != nil && *r.ClubID != *w.club {
			t.Errorf("row %d = %+v, want %+v", i, r, w)
		}
		if (r.Status == ingest.BulkSkipped) == (r.SourceID != nil) {
			t.Errorf("row %d: source %v with status %s", i, r.SourceID, r.Status)
		}
	}
	if res.Rows[0].Handle != "ornek_robotik" || res.Rows[1].Handle != "ornek_robotik2" {
		t.Errorf("handles = %q %q", res.Rows[0].Handle, res.Rows[1].Handle)
	}
	srcs, err := e.store.ListSources(ctx, ingest.SourceFilter{Kind: ingest.KindSocial, Handle: "ornek_robotik"}, nil, 10)
	if err != nil || len(srcs) != 1 {
		t.Fatalf("sources = %+v %v", srcs, err)
	}
	if s := srcs[0]; s.Adapter != ingest.AdapterInstagramPublic || s.URL != "https://www.instagram.com/ornek_robotik/" ||
		s.Label != "Instagram @ornek_robotik" || s.ClubOrgID == nil || *s.ClubOrgID != robotik || s.UniversityID != uni.ID ||
		s.ClubVerified {
		t.Fatalf("source = %+v", s)
	}
	// BE-233: the stored match is the row's: by name not verified (its
	// events wait for review, unverified_club), by ID verified.
	byID, err := e.store.ListSources(ctx, ingest.SourceFilter{Kind: ingest.KindSocial, Handle: "ornek_robotik2"}, nil, 10)
	if err != nil || len(byID) != 1 || !byID[0].ClubVerified {
		t.Fatalf("source by club ID = %+v %v", byID, err)
	}

	problemtest.WantErr(t, func() error {
		_, err := e.svc.AdminBulkAddSocialSources(ctx, member(robotik), rows[:1])
		return err
	}(), authz.ErrForbidden)
	problemtest.WantProblem(t, func() error {
		_, err := e.svc.AdminBulkAddSocialSources(ctx, a, nil)
		return err
	}(), 422, "validation_failed")
}
