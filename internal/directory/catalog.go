package directory

import (
	"context"
	"errors"
	"slices"
	"uuid"
)

// GetClub implements Catalog.
func (s *service) GetClub(ctx context.Context, orgID uuid.UUID) (Club, error) {
	if orgID == uuid.Nil() {
		return Club{}, ErrNotFound
	}
	return s.d.Store.GetClub(ctx, orgID)
}

// SensitiveOrgIDs implements Catalog.
func (s *service) SensitiveOrgIDs(ctx context.Context, orgIDs []uuid.UUID) (map[uuid.UUID]bool, error) {
	ids, err := s.d.Store.SensitiveAmong(ctx, orgIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// TargetableClubCategories implements Catalog: one store read.
func (s *service) TargetableClubCategories(ctx context.Context, orgIDs []uuid.UUID) (map[uuid.UUID]Category, error) {
	out := map[uuid.UUID]Category{}
	if len(orgIDs) == 0 {
		return out, nil
	}
	clubs, err := s.d.Store.GetClubs(ctx, orgIDs)
	if err != nil {
		return nil, err
	}
	for _, c := range clubs {
		if !c.IsSensitive && c.Category.Targetable() {
			out[c.OrgID] = c.Category
		}
	}
	return out, nil
}

// GetUniversity implements Catalog.
func (s *service) GetUniversity(ctx context.Context, id uuid.UUID) (University, error) {
	return s.d.Store.GetUniversity(ctx, id)
}

// UniversityNames implements Catalog. An inactive university keeps its name:
// verifications made under it still show it.
func (s *service) UniversityNames(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	unis, err := s.d.Store.GetUniversities(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]string, len(unis))
	for _, u := range unis {
		out[u.ID] = u.Name
	}
	return out, nil
}

// ClubUniversities implements Catalog.
func (s *service) ClubUniversities(ctx context.Context, orgIDs []uuid.UUID) (map[uuid.UUID]University, error) {
	out := map[uuid.UUID]University{}
	if len(orgIDs) == 0 {
		return out, nil
	}
	clubs, err := s.d.Store.GetClubs(ctx, orgIDs)
	if err != nil || len(clubs) == 0 {
		return out, err
	}
	var ids []uuid.UUID
	for _, c := range clubs {
		if !slices.Contains(ids, c.UniversityID) {
			ids = append(ids, c.UniversityID)
		}
	}
	unis, err := s.d.Store.GetUniversities(ctx, ids)
	if err != nil {
		return nil, err
	}
	byID := make(map[uuid.UUID]University, len(unis))
	for _, u := range unis {
		byID[u.ID] = u
	}
	for _, c := range clubs {
		if u, ok := byID[c.UniversityID]; ok {
			out[c.OrgID] = u
		}
	}
	return out, nil
}

// UniversityByEmailDomain implements Catalog: ownership, the domain or a
// dot-suffix of it, any kind. The domain is a machine identifier: it is
// lower-cased without Turkish rules (05 §9.5).
func (s *service) UniversityByEmailDomain(ctx context.Context, domain string) (uuid.UUID, bool, error) {
	d := normalizeDomain(domain)
	if d == "" || len(d) > maxDomainLen {
		return uuid.Nil(), false, nil
	}
	m, found, err := s.matchDomain(ctx, domainCandidates(d))
	if !found || err != nil {
		return uuid.Nil(), false, err
	}
	return m.UniversityID, true, nil
}

// StudentUniversityByEmailDomain implements Catalog (BE-228, domain.go):
// the domain itself is an active student or mixed row of an active
// university. A subdomain of a listed domain (alumni.metu.edu.tr under
// metu.edu.tr) and a staff or alumni row prove nothing.
func (s *service) StudentUniversityByEmailDomain(ctx context.Context, domain string) (uuid.UUID, bool, error) {
	d := normalizeDomain(domain)
	if d == "" || len(d) > maxDomainLen {
		return uuid.Nil(), false, nil
	}
	m, found, err := s.matchDomain(ctx, []string{d})
	if !found || err != nil || !m.DomainKind.ProvesStudent() {
		return uuid.Nil(), false, err
	}
	return m.UniversityID, true, nil
}

// matchDomain is Store.MatchDomain with ErrNotFound as found=false.
func (s *service) matchDomain(ctx context.Context, candidates []string) (EmailDomain, bool, error) {
	m, err := s.d.Store.MatchDomain(ctx, candidates)
	switch {
	case errors.Is(err, ErrNotFound):
		return EmailDomain{}, false, nil
	case err != nil:
		return EmailDomain{}, false, err
	}
	return m, true, nil
}

// GetDepartment implements Catalog.
func (s *service) GetDepartment(ctx context.Context, id uuid.UUID) (Department, error) {
	return s.d.Store.GetDepartment(ctx, id)
}

// SkillsExist implements Catalog.
func (s *service) SkillsExist(ctx context.Context, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	uniq := uniqueIDs(ids)
	n, err := s.d.Store.CountActiveSkills(ctx, uniq)
	if err != nil {
		return err
	}
	if n != len(uniq) {
		return ErrUnknownSkill
	}
	return nil
}

// SkillNames implements Catalog: the IDs are deduplicated, then one store
// query.
func (s *service) SkillNames(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	if len(ids) == 0 {
		return map[uuid.UUID]string{}, nil
	}
	return s.d.Store.SkillNamesTR(ctx, uniqueIDs(ids))
}

// uniqueIDs returns ids sorted, without duplicates (ids is not changed).
func uniqueIDs(ids []uuid.UUID) []uuid.UUID {
	uniq := slices.Clone(ids)
	slices.SortFunc(uniq, func(a, b uuid.UUID) int { return compareUUID(a, b) })
	return slices.Compact(uniq)
}

func compareUUID(a, b uuid.UUID) int {
	for i := range a {
		switch {
		case a[i] < b[i]:
			return -1
		case a[i] > b[i]:
			return 1
		}
	}
	return 0
}

// UniversityOrgs implements Service: the university's own org and the
// orgs of its clubs (sensitive ones included: a club's existence is
// public, 03 §3.6). An unknown university has none.
func (s *service) UniversityOrgs(ctx context.Context, universityID uuid.UUID) ([]uuid.UUID, error) {
	u, err := s.d.Store.GetUniversity(ctx, universityID)
	switch {
	case errors.Is(err, ErrNotFound):
		return []uuid.UUID{}, nil
	case err != nil:
		return nil, err
	}
	clubs, err := s.d.Store.ClubOrgsOf(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	return append([]uuid.UUID{u.OrgID}, clubs...), nil
}
