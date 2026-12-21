package directory

import (
	"cmp"
	"context"
	"math"
	"slices"
	"uuid"
)

// UniversityByOrg implements StatsStore.
func (s *MemStore) UniversityByOrg(_ context.Context, orgID uuid.UUID) (University, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, u := range s.unis {
		if u.OrgID == orgID {
			return u, nil
		}
	}
	return University{}, ErrNotFound
}

// ClubsOf implements StatsStore.
func (s *MemStore) ClubsOf(_ context.Context, universityID uuid.UUID) ([]Club, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Club{}
	for _, c := range s.clubs {
		if c.UniversityID == universityID {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b Club) int { return cmp.Compare(a.OrgID.String(), b.OrgID.String()) })
	return out, nil
}

// DepartmentsOf implements StatsStore.
func (s *MemStore) DepartmentsOf(_ context.Context, universityID uuid.UUID) ([]Department, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Department{}
	for _, d := range s.depts {
		if d.UniversityID == universityID {
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b Department) int { return a.ID.Compare(b.ID) })
	return out, nil
}

// CountUniversities implements StatsStore: ListUniversities over every page.
func (s *MemStore) CountUniversities(ctx context.Context, f UniversityFilter) (int, error) {
	rows, err := s.ListUniversities(ctx, f, nil, math.MaxInt)
	return len(rows), err
}

// CountClubs implements StatsStore: ListClubs over every page.
func (s *MemStore) CountClubs(ctx context.Context, f ClubFilter) (int, error) {
	rows, err := s.ListClubs(ctx, f, nil, math.MaxInt)
	return len(rows), err
}

// CountOpenClubs implements StatsStore.
func (s *MemStore) CountOpenClubs(ctx context.Context, orgIDs []uuid.UUID) (int, error) {
	clubs, err := s.GetClubs(ctx, orgIDs)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, c := range clubs {
		if s.orgs == nil || c.IsSensitive {
			continue
		}
		if o, ok := s.orgs(ctx, c.OrgID); ok && o.Status == "active" {
			n++
		}
	}
	return n, nil
}
