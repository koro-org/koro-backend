package students

import (
	"context"
	"fmt"
	"time"
	"uuid"
)

// Statistics is the student read of a university's panel (stats, BE-163;
// SR §8 "kendi öğrencilerinin toplu istatistikleri"; 10 kişinin altındaki
// gruplar gösterilmez): counts of the university's active student
// profiles, every group below KThreshold suppressed here, so a count of
// fewer than 10 people never leaves the module (the caller rounds the
// rest to buckets). It is a system read without authorisation: the caller
// authorises its own read (stats.university.read).
type Statistics interface {
	// UniversityStudentStats returns the figures of q.UniversityID's
	// active student profiles (of q.Departments when set); NewInRange is
	// the period [q.From, q.To) by creation (PeriodCount).
	UniversityStudentStats(ctx context.Context, q StudentStatsQuery) (UniversityStudents, error)
}

// StudentStatsQuery is what a university panel asks (BE-190: its faculty
// and department filters, its faculty breakdown). The caller resolves the
// university and its departments for its own panel (the directory's
// reference data: students does not read faculties).
type StudentStatsQuery struct {
	UniversityID uuid.UUID
	From, To     time.Time
	// Departments keeps only the students of these departments when not
	// empty (a department or faculty filter); every figure, the total
	// included, then covers them only, groups below KThreshold still
	// suppressed. A filter that names no department is the caller's to
	// answer (nothing to count).
	Departments []uuid.UUID
	// FacultyOf maps a department to its faculty; ByFaculty sums the
	// departments by it before the suppression (a faculty is published
	// when it reaches KThreshold, whatever its departments' sizes).
	// Students of a department without a faculty are in no faculty group.
	FacultyOf map[uuid.UUID]uuid.UUID
}

// StudentGroup is one group of a breakdown with at least KThreshold
// students: Key is the degree level, the class year ("1"–"8"), the
// department ID or the faculty ID.
type StudentGroup struct {
	Key   string
	Count int
}

// UniversityStudents are a university's student figures. Total is nil below
// KThreshold and NewInRange is a PeriodCount; a breakdown lists only its
// groups of at least KThreshold students, in no particular order (the
// caller orders them by the numbers it publishes), and students without a
// class year, department or faculty are in no group of that breakdown. One breakdown at a time over the students asked: the
// breakdowns are never crossed with each other, which would single out
// small intersections. (A department filter narrows the students first:
// its breakdowns are again groups of at least KThreshold students.)
type UniversityStudents struct {
	Total         *int
	NewInRange    *int
	ByDegreeLevel []StudentGroup
	ByClassYear   []StudentGroup
	ByDepartment  []StudentGroup
	ByFaculty     []StudentGroup
}

// ProfileCounts are the exact counts behind UniversityStudents; they stay
// in the package (Statistics suppresses the groups below KThreshold).
type ProfileCounts struct {
	Total int
	// Before and Until are the profiles created before the range and
	// before its end: the running total around it.
	Before, Until int
	ByDegreeLevel map[string]int
	ByClassYear   map[string]int
	ByDepartment  map[string]int
}

// statsStore is the persistence of Statistics, part of Store, keyed by the
// university the caller resolved for its own panel.
type statsStore interface {
	// ProfileCounts counts universityID's active student profiles, only
	// those of departments when it is not empty.
	ProfileCounts(ctx context.Context, universityID uuid.UUID, departments []uuid.UUID, from, to time.Time) (ProfileCounts, error)
}

var _ Statistics = (*service)(nil)

// UniversityStudentStats implements Statistics.
func (s *service) UniversityStudentStats(ctx context.Context, q StudentStatsQuery) (UniversityStudents, error) {
	c, err := s.stats().ProfileCounts(ctx, q.UniversityID, q.Departments, q.From, q.To)
	if err != nil {
		return UniversityStudents{}, fmt.Errorf("students: university stats: %w", err)
	}
	return UniversityStudents{Total: atLeastK(c.Total), NewInRange: PeriodCount(c.Before, c.Until),
		ByDegreeLevel: groups(c.ByDegreeLevel), ByClassYear: groups(c.ByClassYear), ByDepartment: groups(c.ByDepartment),
		ByFaculty: groups(byFaculty(c.ByDepartment, q.FacultyOf))}, nil
}

// byFaculty sums the exact department counts by faculty (before any
// suppression); departments without a faculty in facultyOf are left out.
func byFaculty(depts map[string]int, facultyOf map[uuid.UUID]uuid.UUID) map[string]int {
	out := map[string]int{}
	for k, n := range depts {
		id, err := uuid.Parse(k)
		if err != nil {
			continue
		}
		if f, ok := facultyOf[id]; ok {
			out[f.String()] += n
		}
	}
	return out
}

// PeriodCount is the published number of people a running total gained in a
// period, from its value before the period to its value at the end of it.
// Both values are first rounded down to a multiple of KThreshold: every
// period is read off the same rounded running total, so the figures of
// different periods and of the total itself agree with each other. The
// number is a lower bound, 1 to 2·KThreshold−1 below the exact one; a
// period of fewer than KThreshold people never has a number (nil), one of
// 2·KThreshold or more always has.
func PeriodCount(before, until int) *int {
	return atLeastK(until - until%KThreshold - (before - before%KThreshold) - KThreshold)
}

// atLeastK returns n when it reaches KThreshold, nil otherwise.
func atLeastK(n int) *int {
	if n < KThreshold {
		return nil
	}
	return &n
}

// groups returns the groups of at least KThreshold, in no particular order.
func groups(counts map[string]int) []StudentGroup {
	out := []StudentGroup{}
	for k, n := range counts {
		if n >= KThreshold {
			out = append(out, StudentGroup{Key: k, Count: n})
		}
	}
	return out
}

// newProfileCounts returns counts with empty maps.
func newProfileCounts() ProfileCounts {
	return ProfileCounts{ByDegreeLevel: map[string]int{}, ByClassYear: map[string]int{}, ByDepartment: map[string]int{}}
}
