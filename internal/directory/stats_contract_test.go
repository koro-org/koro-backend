package directory_test

import (
	"errors"
	"testing"
	"uuid"

	"koro/internal/directory"
	"koro/internal/orgs"
)

func TestStatsStore_Contract_Mem(t *testing.T) {
	t.Parallel()
	statsContract(t, newMemPair)
}

// statsContract is the reads of the panels (BE-163): the university of an
// org, its clubs by org ID, and CountClaims, which counts what ListClaims
// lists for the same filter (the rep's scope leaves sensitive clubs out).
func statsContract(t *testing.T, newStore func(t *testing.T) (directory.Store, world)) {
	t.Helper()
	t.Run("university clubs and claim counts", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		uni := func(name string) directory.University {
			t.Helper()
			u, err := s.InsertUniversity(ctx, directory.University{ID: uuid.NewV7(), OrgID: w.org(t, orgs.KindUniversity, name),
				YokCode: "Y-" + next(), Name: name, City: "Bursa", Type: directory.UniversityState, IsActive: true})
			if err != nil {
				t.Fatalf("InsertUniversity: %v", err)
			}
			return u
		}
		club := func(u directory.University, name string) directory.Club {
			t.Helper()
			c, err := s.InsertClub(ctx, directory.Club{OrgID: w.org(t, orgs.KindClub, name), UniversityID: u.ID,
				Category: directory.CategoryCulture, JoinPolicy: directory.JoinApproval, ClaimStatus: directory.ClaimUnclaimed})
			if err != nil {
				t.Fatalf("InsertClub: %v", err)
			}
			return c
		}
		u, other := uni("İstatistik Üniversitesi"), uni("Başka Üniversite")
		c1, c2, sens := club(u, "Birinci Kulüp"), club(u, "İkinci Kulüp"), club(u, "Hassas Kulüp")
		cOther := club(other, "Öteki Kulüp")
		reason, by, now := directory.SensitiveReason("religion"), w.user(t), t0
		sens.IsSensitive, sens.SensitiveReason, sens.SensitivitySetBy, sens.SensitivitySetAt = true, &reason, &by, &now
		if _, err := s.UpdateClub(ctx, sens); err != nil {
			t.Fatal(err)
		}
		for _, c := range []uuid.UUID{c1.OrgID, c2.OrgID, sens.OrgID, cOther.OrgID} {
			if _, err := s.InsertClaim(ctx, directory.ClubClaim{ID: uuid.NewV7(), ClubOrgID: c, ClaimantUserID: w.user(t),
				Status: directory.ClaimPending, RoleInClub: "Başkan"}); err != nil {
				t.Fatal(err)
			}
		}

		if got, err := s.UniversityByOrg(ctx, u.OrgID); err != nil || got.ID != u.ID {
			t.Fatalf("UniversityByOrg = %+v, %v", got, err)
		}
		if _, err := s.UniversityByOrg(ctx, c1.OrgID); !errors.Is(err, directory.ErrNotFound) {
			t.Fatalf("UniversityByOrg of a club org: %v", err)
		}
		clubs, err := s.ClubsOf(ctx, u.ID)
		if err != nil || len(clubs) != 3 {
			t.Fatalf("ClubsOf = %d, %v", len(clubs), err)
		}
		for i, c := range clubs {
			if i > 0 && clubs[i-1].OrgID.String() >= c.OrgID.String() {
				t.Fatalf("ClubsOf is not by org ID: %v", clubs)
			}
			if c.IsSensitive != (c.OrgID == sens.OrgID) {
				t.Fatalf("sensitive flag of %v", c)
			}
		}
		for name, f := range map[string]directory.ClaimFilter{
			"every pending":  {Status: directory.ClaimPending},
			"rep scope":      {Status: directory.ClaimPending, RepUniversityOrgs: []uuid.UUID{u.OrgID}},
			"one university": {Status: directory.ClaimPending, UniversityOrg: &u.OrgID},
			"approved":       {Status: directory.ClaimApproved},
		} {
			n, err := s.CountClaims(ctx, f)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := s.ListClaims(ctx, f, nil, 100)
			if err != nil || n != len(rows) {
				t.Fatalf("%s: CountClaims %d, ListClaims %d, %v", name, n, len(rows), err)
			}
		}
		if n, _ := s.CountClaims(ctx, directory.ClaimFilter{Status: directory.ClaimPending, RepUniversityOrgs: []uuid.UUID{u.OrgID}}); n != 2 {
			t.Fatalf("rep scope = %d, want 2 (the sensitive club's claim is platform staff's)", n)
		}
	})
	t.Run("open clubs and the oldest claim", func(t *testing.T) {
		// BE-293: CountOpenClubs counts the clubs among the orgs that are not
		// sensitive (another kind of org is passed over); OldestClaim is the
		// first claim of ListClaims' filter.
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		u, err := s.InsertUniversity(ctx, directory.University{ID: uuid.NewV7(), OrgID: w.org(t, orgs.KindUniversity, "Açık Üniversite"),
			YokCode: "Y-" + next(), Name: "Açık Üniversite", City: "Bursa", Type: directory.UniversityState, IsActive: true})
		if err != nil {
			t.Fatal(err)
		}
		club := func(sensitive bool) uuid.UUID {
			t.Helper()
			c := directory.Club{OrgID: w.org(t, orgs.KindClub, "Açık Kulüp "+next()), UniversityID: u.ID, Category: directory.CategoryCulture,
				JoinPolicy: directory.JoinApproval, ClaimStatus: directory.ClaimUnclaimed}
			if sensitive {
				reason, by, now := directory.SensitiveReason("religion"), w.user(t), t0
				c.IsSensitive, c.SensitiveReason, c.SensitivitySetBy, c.SensitivitySetAt = true, &reason, &by, &now
			}
			if _, err := s.InsertClub(ctx, c); err != nil {
				t.Fatal(err)
			}
			return c.OrgID
		}
		a, b, sens := club(false), club(false), club(true)
		for name, tc := range map[string]struct {
			orgs []uuid.UUID
			want int
		}{"clubs, a sensitive one, a university": {[]uuid.UUID{a, b, sens, u.OrgID}, 2}, "one": {[]uuid.UUID{a}, 1},
			"sensitive only": {[]uuid.UUID{sens}, 0}, "none": {[]uuid.UUID{}, 0}} {
			if n, err := s.CountOpenClubs(ctx, tc.orgs); err != nil || n != tc.want {
				t.Errorf("CountOpenClubs(%s) = %d, %v; want %d", name, n, err, tc.want)
			}
		}

		of := directory.ClaimFilter{Status: directory.ClaimPending, UniversityOrg: &u.OrgID}
		if at, err := s.OldestClaim(ctx, of); err != nil || at != nil {
			t.Fatalf("OldestClaim without a claim = %v, %v", at, err)
		}
		for _, c := range []uuid.UUID{a, b} {
			if _, err := s.InsertClaim(ctx, directory.ClubClaim{ID: uuid.NewV7(), ClubOrgID: c, ClaimantUserID: w.user(t),
				Status: directory.ClaimPending, RoleInClub: "Başkan"}); err != nil {
				t.Fatal(err)
			}
		}
		rows, err := s.ListClaims(ctx, of, nil, 10)
		if err != nil || len(rows) != 2 {
			t.Fatalf("ListClaims = %d, %v", len(rows), err)
		}
		if at, err := s.OldestClaim(ctx, of); err != nil || at == nil || !at.Equal(rows[0].CreatedAt) {
			t.Fatalf("OldestClaim = %v, %v; want %v", at, err, rows[0].CreatedAt)
		}
	})
	t.Run("departments of a university", func(t *testing.T) {
		// BE-190: every department of the university, active or not, with
		// its faculty, by ID; another university's are left out.
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		uni := func(name string) directory.University {
			t.Helper()
			u, err := s.InsertUniversity(ctx, directory.University{ID: uuid.NewV7(), OrgID: w.org(t, orgs.KindUniversity, name),
				YokCode: "Y-" + next(), Name: name, City: "Bursa", Type: directory.UniversityState, IsActive: true})
			if err != nil {
				t.Fatalf("InsertUniversity: %v", err)
			}
			return u
		}
		u, other := uni("Bölüm Üniversitesi"), uni("Öteki Üniversite")
		f, err := s.InsertFaculty(ctx, directory.Faculty{ID: uuid.NewV7(), UniversityID: u.ID, Name: "Fen Fakültesi", IsActive: true})
		if err != nil {
			t.Fatal(err)
		}
		dept := func(uid uuid.UUID, fac *uuid.UUID, name string, active bool) directory.Department {
			t.Helper()
			d, err := s.InsertDepartment(ctx, directory.Department{ID: uuid.NewV7(), UniversityID: uid, FacultyID: fac, Name: name,
				DegreeLevel: directory.DegreeBachelor, IsActive: active})
			if err != nil {
				t.Fatal(err)
			}
			return d
		}
		inFac, closed := dept(u.ID, &f.ID, "Fizik", true), dept(u.ID, nil, "Kapanan", false)
		dept(other.ID, nil, "Başka", true)
		got, err := s.DepartmentsOf(ctx, u.ID)
		if err != nil || len(got) != 2 {
			t.Fatalf("DepartmentsOf = %+v, %v", got, err)
		}
		if got[0].ID.Compare(got[1].ID) >= 0 {
			t.Fatalf("DepartmentsOf is not by ID: %+v", got)
		}
		for _, d := range got {
			switch d.ID {
			case inFac.ID:
				if d.FacultyID == nil || *d.FacultyID != f.ID {
					t.Fatalf("faculty of %+v", d)
				}
			case closed.ID:
				if d.FacultyID != nil || d.IsActive {
					t.Fatalf("closed department %+v", d)
				}
			default:
				t.Fatalf("unexpected department %+v", d)
			}
		}
		if none, err := s.DepartmentsOf(ctx, uuid.NewV7()); err != nil || len(none) != 0 {
			t.Fatalf("unknown university = %+v, %v", none, err)
		}
	})
	t.Run("public catalog counts", func(t *testing.T) {
		// BE-232: CountClubs and CountUniversities count what ListClubs and
		// ListUniversities list for the same filter, over every page
		// (sensitive clubs included, inactive universities left out).
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		uni := func(name string, active bool) directory.University {
			t.Helper()
			u, err := s.InsertUniversity(ctx, directory.University{ID: uuid.NewV7(), OrgID: w.org(t, orgs.KindUniversity, name),
				YokCode: "Y-" + next(), Name: name, City: "Bursa", Type: directory.UniversityState, IsActive: active})
			if err != nil {
				t.Fatalf("InsertUniversity: %v", err)
			}
			return u
		}
		u, other, closed := uni("Sayım Üniversitesi", true), uni("Sayım Öteki", true), uni("Sayım Kapalı", false)
		for i, uid := range []uuid.UUID{u.ID, u.ID, u.ID, other.ID} {
			c := directory.Club{OrgID: w.org(t, orgs.KindClub, "Sayım Kulübü "+next()), UniversityID: uid,
				Category: directory.CategoryCulture, JoinPolicy: directory.JoinApproval, ClaimStatus: directory.ClaimUnclaimed}
			if i == 2 {
				reason, by, now := directory.SensitiveReason("religion"), w.user(t), t0
				c.IsSensitive, c.SensitiveReason, c.SensitivitySetBy, c.SensitivitySetAt = true, &reason, &by, &now
			}
			if _, err := s.InsertClub(ctx, c); err != nil {
				t.Fatalf("InsertClub: %v", err)
			}
		}
		f := directory.ClubFilter{UniversityID: &u.ID}
		n, err := s.CountClubs(ctx, f)
		rows, lerr := s.ListClubs(ctx, f, nil, 2) // a page shorter than the count
		if err != nil || lerr != nil || n != 3 || len(rows) != 2 {
			t.Fatalf("CountClubs = %d, %v; ListClubs = %d, %v", n, err, len(rows), lerr)
		}
		if n, err := s.CountClubs(ctx, directory.ClubFilter{UniversityID: &closed.ID}); err != nil || n != 0 {
			t.Fatalf("CountClubs(no clubs) = %d, %v", n, err)
		}
		for _, tc := range []struct {
			u    directory.University
			want int
		}{{u, 1}, {other, 1}, {closed, 0}} {
			if n, err := s.CountUniversities(ctx, directory.UniversityFilter{OrgID: &tc.u.OrgID}); err != nil || n != tc.want {
				t.Fatalf("CountUniversities(%s) = %d, %v, want %d", tc.u.Name, n, err, tc.want)
			}
		}
	})
}
