package students

import (
	"cmp"
	"slices"
	"testing"
	"time"
	"uuid"
)

// TestStats_GroupsBelowKSuppressed: a count below KThreshold never leaves
// the module (SR §8: 10 kişinin altındaki gruplar gösterilmez).
func TestStats_GroupsBelowKSuppressed(t *testing.T) {
	t.Parallel()
	if atLeastK(9) != nil || *atLeastK(10) != 10 {
		t.Fatal("atLeastK must drop 9 and keep 10")
	}
	got := groups(map[string]int{"a": 9, "b": 10, "c": 40, "d": 10, "e": 1})
	slices.SortFunc(got, func(a, b StudentGroup) int { return cmp.Compare(a.Key, b.Key) }) // the order is the caller's
	want := []StudentGroup{{Key: "b", Count: 10}, {Key: "c", Count: 40}, {Key: "d", Count: 10}}
	if !slices.Equal(got, want) {
		t.Fatalf("groups = %+v, want %+v", got, want)
	}
	if g := groups(map[string]int{}); g == nil || len(g) != 0 {
		t.Fatalf("no group = %#v, want an empty list", g)
	}
}

// TestStats_FacultySumsDepartmentsBeforeSuppression (BE-190): a faculty
// sums the exact counts of its departments, so two departments of 6 make
// a published faculty of 12 while neither department is published; a
// department outside the map is in no faculty.
func TestStats_FacultySumsDepartmentsBeforeSuppression(t *testing.T) {
	t.Parallel()
	d1, d2, d3, loose := uuid.NewV7(), uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	f1, f2 := uuid.NewV7(), uuid.NewV7()
	counts := map[string]int{d1.String(): 6, d2.String(): 6, d3.String(): 4, loose.String(): 30, "not-an-id": 50}
	got := groups(byFaculty(counts, map[uuid.UUID]uuid.UUID{d1: f1, d2: f1, d3: f2}))
	if want := []StudentGroup{{Key: f1.String(), Count: 12}}; !slices.Equal(got, want) {
		t.Fatalf("faculties = %+v, want %+v", got, want)
	}
	if g := groups(counts); len(g) != 2 {
		t.Fatalf("departments = %+v (only the two of at least 10)", g)
	}
}

// TestStats_PeriodCount (BE-326): a period is read off the running total
// rounded to tens. Its number is a lower bound by at most 19, absent below
// 10 people and always there from 20 on.
func TestStats_PeriodCount(t *testing.T) {
	t.Parallel()
	for before := range 45 {
		for people := range 120 {
			got := PeriodCount(before, before+people)
			switch {
			case got == nil && people >= 2*KThreshold, got != nil && people < KThreshold:
				t.Fatalf("%d people after %d: %v", people, before, got)
			case got == nil:
			case *got < KThreshold, people-*got < 1, people-*got > 2*KThreshold-1:
				t.Fatalf("%d people after %d: %d", people, before, *got)
			}
			tens := PeriodCount(before-before%KThreshold, (before+people)/KThreshold*KThreshold)
			if (got == nil) != (tens == nil) || got != nil && *got != *tens {
				t.Fatalf("%d people after %d differ from their tens", people, before)
			}
		}
	}
}

// TestStats_NewInRangeIsAPeriodCount (BE-326): the profiles created before
// the range are part of the reading, those created after it are not, and a
// department filter applies to all of it.
func TestStats_NewInRangeIsAPeriodCount(t *testing.T) {
	t.Parallel()
	from, to := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	at := from
	store := NewMemStore(func() time.Time { return at })
	uni, dept := uuid.NewV7(), uuid.NewV7()
	join := func(n int, when time.Time, d *uuid.UUID) {
		t.Helper()
		at = when
		for range n {
			if _, ok, err := store.InsertProfile(t.Context(), Profile{UserID: uuid.NewV7(), UniversityID: uni, DepartmentID: d,
				DegreeLevel: DegreeBachelor, Status: ProfileActive}); err != nil || !ok {
				t.Fatalf("InsertProfile: %v %v", ok, err)
			}
		}
	}
	join(8, from.Add(-time.Second), &dept)
	join(5, from.Add(-time.Hour), nil)
	join(22, from, &dept)
	join(4, to.Add(-time.Second), nil)
	join(40, to, &dept)
	svc := &service{d: Deps{Store: store}}
	for _, tc := range []struct {
		departments []uuid.UUID
		want        int
	}{{nil, 10}, {[]uuid.UUID{dept}, 20}} { // 13 → 39; 8 → 30
		st, err := svc.UniversityStudentStats(t.Context(), StudentStatsQuery{UniversityID: uni, From: from, To: to, Departments: tc.departments})
		if err != nil || st.NewInRange == nil || *st.NewInRange != tc.want {
			t.Fatalf("departments %v: %+v, %v, want %d", tc.departments, st, err, tc.want)
		}
	}
}
