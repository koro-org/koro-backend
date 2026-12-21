package directory

import (
	"context"
	"fmt"
	"slices"
	"time"
	"uuid"
)

// Statistics is the club catalog and claim read of the panels (stats,
// BE-163; SR §8 "doğrulama bekleyen kulüpler"): IDs, flags and counts
// only, no claimant leaves. It is a system read without authorisation: the
// caller authorises its own read (stats.university.read,
// stats.platform.read).
type Statistics interface {
	// UniversityClubStats returns the clubs of the university whose org is
	// universityOrgID and the size of its representatives' claim queue;
	// ErrNotFound when no university has that org.
	UniversityClubStats(ctx context.Context, universityOrgID uuid.UUID) (UniversityClubs, error)
	// PendingClaims counts every pending claim (the platform's queue,
	// sensitive clubs and escalated claims included) and returns when the
	// oldest of them was made (nil without one; BE-293).
	PendingClaims(ctx context.Context) (n int, oldest *time.Time, err error)
	// CountOpenClubs counts the clubs among orgIDs (other orgs are passed
	// over) that are not sensitive and whose org is active (BE-293: the
	// platform panel's active clubs).
	CountOpenClubs(ctx context.Context, orgIDs []uuid.UUID) (int, error)
	// UniversityStructure returns the departments of universityID with
	// their faculty and its faculties (public reference data; BE-190: the
	// faculty breakdown and the faculty and department filters of the
	// university panel). An unknown university has none.
	UniversityStructure(ctx context.Context, universityID uuid.UUID) (UniversityStructure, error)
	// PublicCatalogCounts counts what anonymous listUniversities and
	// listClubs show (BE-232: the public summary): the active universities
	// and the clubs whose org is active or suspended; with universityID,
	// that university (1) and its clubs, ErrNotFound when it is unknown or
	// inactive (getUniversity's 404).
	PublicCatalogCounts(ctx context.Context, universityID *uuid.UUID) (PublicCatalog, error)
}

// PublicCatalog are the public catalog's sizes (PublicCatalogCounts).
type PublicCatalog struct {
	Universities int
	Clubs        int
}

// DepartmentBrief is one department of a university and its faculty (nil:
// a department outside any faculty).
type DepartmentBrief struct {
	ID        uuid.UUID
	FacultyID *uuid.UUID
}

// UniversityStructure is a university's faculties and departments by ID.
// Departments holds every department, active or not (a student profile
// may still name a department that closed); Faculties the active
// faculties and every faculty a department names.
type UniversityStructure struct {
	Faculties   []uuid.UUID
	Departments []DepartmentBrief
}

// ClubBrief is one club of a university's catalog.
type ClubBrief struct {
	OrgID     uuid.UUID
	Sensitive bool // clubs.is_sensitive (03 Y2)
	Claimed   bool // claim_status claimed
}

// UniversityClubs are a university's clubs and its claim queue.
// PendingClaims is what its university_rep decides (adminListClubClaims'
// rep scope, 06 H-58): pending claims of its non-sensitive clubs that have
// not been escalated to platform staff (younger than ClaimEscalateAfter).
type UniversityClubs struct {
	UniversityID  uuid.UUID
	Clubs         []ClubBrief // by org ID
	PendingClaims int
}

// StatsStore is the persistence of Statistics, part of Store.
type StatsStore interface {
	// UniversityByOrg returns the university of an org or ErrNotFound.
	UniversityByOrg(ctx context.Context, orgID uuid.UUID) (University, error)
	// ClubsOf returns the clubs of a university by org ID.
	ClubsOf(ctx context.Context, universityID uuid.UUID) ([]Club, error)
	// CountClaims counts the claims of f (ListClaims' filter, unpaged).
	CountClaims(ctx context.Context, f ClaimFilter) (int, error)
	// OldestClaim returns when the oldest claim of f was made (nil: none).
	OldestClaim(ctx context.Context, f ClaimFilter) (*time.Time, error)
	// CountOpenClubs counts the non-sensitive clubs of active orgs among orgIDs.
	CountOpenClubs(ctx context.Context, orgIDs []uuid.UUID) (int, error)
	// DepartmentsOf returns every department of a university, active or
	// not, by ID.
	DepartmentsOf(ctx context.Context, universityID uuid.UUID) ([]Department, error)
	// CountUniversities counts what ListUniversities would return for f
	// over every page (BE-232).
	CountUniversities(ctx context.Context, f UniversityFilter) (int, error)
	// CountClubs counts what ListClubs would return for f over every page
	// (BE-232).
	CountClubs(ctx context.Context, f ClubFilter) (int, error)
}

var _ Statistics = (*service)(nil)

// UniversityClubStats implements Statistics.
func (s *service) UniversityClubStats(ctx context.Context, universityOrgID uuid.UUID) (UniversityClubs, error) {
	u, err := s.d.Store.UniversityByOrg(ctx, universityOrgID)
	if err != nil {
		return UniversityClubs{}, err
	}
	clubs, err := s.d.Store.ClubsOf(ctx, u.ID)
	if err != nil {
		return UniversityClubs{}, fmt.Errorf("directory: university clubs: %w", err)
	}
	since := s.now().Add(-ClaimEscalateAfter)
	pending, err := s.d.Store.CountClaims(ctx, ClaimFilter{Status: ClaimPending, RepUniversityOrgs: []uuid.UUID{universityOrgID},
		RepPendingSince: &since})
	if err != nil {
		return UniversityClubs{}, fmt.Errorf("directory: university claims: %w", err)
	}
	out := UniversityClubs{UniversityID: u.ID, Clubs: make([]ClubBrief, len(clubs)), PendingClaims: pending}
	for i, c := range clubs {
		out.Clubs[i] = ClubBrief{OrgID: c.OrgID, Sensitive: c.IsSensitive, Claimed: c.ClaimStatus == ClaimClaimed}
	}
	return out, nil
}

// PendingClaims implements Statistics.
func (s *service) PendingClaims(ctx context.Context) (int, *time.Time, error) {
	pending := ClaimFilter{Status: ClaimPending}
	n, err := s.d.Store.CountClaims(ctx, pending)
	if err != nil {
		return 0, nil, fmt.Errorf("directory: pending claims: %w", err)
	}
	oldest, err := s.d.Store.OldestClaim(ctx, pending)
	if err != nil {
		return 0, nil, fmt.Errorf("directory: oldest pending claim: %w", err)
	}
	return n, oldest, nil
}

// CountOpenClubs implements Statistics.
func (s *service) CountOpenClubs(ctx context.Context, orgIDs []uuid.UUID) (int, error) {
	if len(orgIDs) == 0 {
		return 0, nil
	}
	n, err := s.d.Store.CountOpenClubs(ctx, orgIDs)
	if err != nil {
		return 0, fmt.Errorf("directory: count open clubs: %w", err)
	}
	return n, nil
}

// UniversityStructure implements Statistics.
func (s *service) UniversityStructure(ctx context.Context, universityID uuid.UUID) (UniversityStructure, error) {
	depts, err := s.d.Store.DepartmentsOf(ctx, universityID)
	if err != nil {
		return UniversityStructure{}, fmt.Errorf("directory: university departments: %w", err)
	}
	facs, err := s.d.Store.FacultiesOf(ctx, universityID)
	if err != nil {
		return UniversityStructure{}, fmt.Errorf("directory: university faculties: %w", err)
	}
	out := UniversityStructure{Faculties: make([]uuid.UUID, 0, len(facs)), Departments: make([]DepartmentBrief, len(depts))}
	for _, f := range facs {
		out.Faculties = append(out.Faculties, f.ID)
	}
	for i, d := range depts {
		out.Departments[i] = DepartmentBrief{ID: d.ID, FacultyID: d.FacultyID}
		if d.FacultyID != nil {
			out.Faculties = append(out.Faculties, *d.FacultyID)
		}
	}
	slices.SortFunc(out.Faculties, uuid.UUID.Compare)
	out.Faculties = slices.Compact(out.Faculties)
	return out, nil
}

// PublicCatalogCounts implements Statistics.
func (s *service) PublicCatalogCounts(ctx context.Context, universityID *uuid.UUID) (PublicCatalog, error) {
	var out PublicCatalog
	if universityID != nil {
		u, err := s.d.Store.GetUniversity(ctx, *universityID)
		if err != nil {
			return PublicCatalog{}, err
		}
		if !u.IsActive {
			return PublicCatalog{}, ErrNotFound
		}
		out.Universities = 1
	} else {
		n, err := s.d.Store.CountUniversities(ctx, UniversityFilter{})
		if err != nil {
			return PublicCatalog{}, fmt.Errorf("directory: count universities: %w", err)
		}
		out.Universities = n
	}
	n, err := s.d.Store.CountClubs(ctx, ClubFilter{UniversityID: universityID})
	if err != nil {
		return PublicCatalog{}, fmt.Errorf("directory: count clubs: %w", err)
	}
	out.Clubs = n
	return out, nil
}
