package directory

import (
	"context"
	"uuid"

	"koro/internal/platform/db"
)

// UniversityByOrg implements StatsStore.
//
// cross-org: the public reference catalog, looked up by the university's org.
func (s gormStore) UniversityByOrg(ctx context.Context, orgID uuid.UUID) (University, error) {
	return take[University]("university by org", uniCols, db.Conn(ctx, s.orm).Where("org_id = ?", orgID))
}

// ClubsOf implements StatsStore.
//
// cross-org: the public club catalog of one university.
func (s gormStore) ClubsOf(ctx context.Context, universityID uuid.UUID) ([]Club, error) {
	var out []Club
	err := db.Conn(ctx, s.orm).Select(clubCols).Where("university_id = ?", universityID).Order("org_id").Find(&out).Error
	if err != nil {
		return nil, wrap("clubs of", err)
	}
	return out, nil
}

// DepartmentsOf implements StatsStore.
//
// cross-org: public reference data of one university.
func (s gormStore) DepartmentsOf(ctx context.Context, universityID uuid.UUID) ([]Department, error) {
	var out []Department
	err := db.Conn(ctx, s.orm).Select(deptCols).Where("university_id = ?", universityID).Order("id").Find(&out).Error
	if err != nil {
		return nil, wrap("departments of", err)
	}
	return out, nil
}

// CountUniversities implements StatsStore.
//
// cross-org: public reference data.
func (s gormStore) CountUniversities(ctx context.Context, f UniversityFilter) (int, error) {
	var n int64
	if err := universitiesWhere(db.Conn(ctx, s.orm).Model(&University{}), f).Count(&n).Error; err != nil {
		return 0, wrap("count universities", err)
	}
	return int(n), nil
}

// CountClubs implements StatsStore.
//
// cross-org: the public club catalog.
func (s gormStore) CountClubs(ctx context.Context, f ClubFilter) (int, error) {
	var n int64
	if err := clubsWhere(db.Conn(ctx, s.orm).Table("clubs c"), f).Count(&n).Error; err != nil {
		return 0, wrap("count clubs", err)
	}
	return int(n), nil
}

// CountOpenClubs implements StatsStore. The org's status is read from
// organizations (read-only join, 01 §1.4).
//
// cross-org: the platform panel's active clubs; only a count leaves.
func (s gormStore) CountOpenClubs(ctx context.Context, orgIDs []uuid.UUID) (int, error) {
	var n int64
	err := db.Conn(ctx, s.orm).Table("clubs c").Joins("JOIN organizations o ON o.id = c.org_id").
		Where("o.status = 'active' AND NOT c.is_sensitive AND c.org_id = ANY( ?)", db.UUIDArray(orgIDs)).Count(&n).Error
	if err != nil {
		return 0, wrap("count open clubs", err)
	}
	return int(n), nil
}
