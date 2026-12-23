package stats_test

import (
	"cmp"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz/authztest"
	"koro/internal/directory"
	"koro/internal/events"
	"koro/internal/platform/civil"
	"koro/internal/platform/clock"
	"koro/internal/stats"
	"koro/internal/students"
)

// The period figures of the university panel (BE-326): whole calendar
// months, read off one rounded running total.

// rosterStart and rosterDays are the 12 calendar months that end today.
var rosterStart = civil.Date{Year: 2025, Month: time.November, Day: 1}

const rosterDays = 365

// series is a running total by day: how many there are at the end of each
// day from rosterStart on.
type series []int

// roster is a university by day: the students of each department and the
// participants of each club, which holds one event every day.
type roster struct {
	clk          *clock.Fake
	depts, clubs map[uuid.UUID]series
}

// before is s's value at the instant t: nothing after today exists yet.
func (r *roster) before(s series, t time.Time) int {
	today := civil.Today(r.clk.Now()).AddDays(1).In(clock.Istanbul())
	if t.After(today) {
		t = today
	}
	days := int(t.Sub(rosterStart.In(clock.Istanbul())) / (24 * time.Hour))
	if days <= 0 {
		return 0
	}
	return s[min(days, len(s))-1]
}

// students answers like the students module: groups below KThreshold left
// out, the period from its running totals.
func (r *roster) students(q students.StudentStatsQuery) students.UniversityStudents {
	total, before, until := 0, 0, 0
	byDept, byFaculty := map[string]int{}, map[string]int{}
	for d, s := range r.depts {
		if len(q.Departments) > 0 && !slices.Contains(q.Departments, d) {
			continue
		}
		n := r.before(s, r.clk.Now().Add(24*time.Hour))
		total, before, until = total+n, before+r.before(s, q.From), until+r.before(s, q.To)
		byDept[d.String()] += n
		if f, ok := q.FacultyOf[d]; ok {
			byFaculty[f.String()] += n
		}
	}
	return students.UniversityStudents{Total: atLeastK(total), NewInRange: students.PeriodCount(before, until),
		ByDepartment: groups(byDept), ByFaculty: groups(byFaculty)}
}

func atLeastK(n int) *int {
	if n < students.KThreshold {
		return nil
	}
	return &n
}

func groups(m map[string]int) []students.StudentGroup {
	var out []students.StudentGroup
	for k, n := range m {
		if n >= students.KThreshold {
			out = append(out, students.StudentGroup{Key: k, Count: n})
		}
	}
	slices.SortFunc(out, func(a, b students.StudentGroup) int { return cmp.Compare(a.Key, b.Key) })
	return out
}

// eventTotals answers like the events module: one event a day per club.
func (r *roster) eventTotals(ids []uuid.UUID, from, to time.Time) map[uuid.UUID]events.EventTotals {
	first := rosterStart.In(clock.Istanbul())
	if from.Before(first) {
		from = first
	}
	out := map[uuid.UUID]events.EventTotals{}
	for _, id := range ids {
		if s, ok := r.clubs[id]; ok && from.Before(to) {
			out[id] = events.EventTotals{Events: int(to.Sub(from) / (24 * time.Hour)), Registered: r.before(s, to) - r.before(s, from)}
		}
	}
	return out
}

// campus is the panel of a university with one faculty of two departments
// and two clubs, over a roster.
type campus struct {
	f                   *fake
	svc                 stats.Service
	clk                 *clock.Fake
	faculty, big, small uuid.UUID
	bigClub, smallClub  uuid.UUID
	filters             []stats.RangeQuery
}

func newCampus(t *testing.T) *campus {
	t.Helper()
	c := &campus{clk: clock.NewFake(now), faculty: uuid.NewV7(), big: uuid.NewV7(), small: uuid.NewV7(),
		bigClub: authztest.ID("club_a"), smallClub: authztest.ID("club_unclaimed")}
	c.f, c.svc = worldAt(t, c.clk)
	uni := authztest.UniversityID("uni_a")
	c.f.uniClubs = directory.UniversityClubs{UniversityID: uni, Clubs: []directory.ClubBrief{{OrgID: c.bigClub}, {OrgID: c.smallClub}}}
	c.f.structure[uni] = directory.UniversityStructure{Faculties: []uuid.UUID{c.faculty},
		Departments: []directory.DepartmentBrief{{ID: c.big, FacultyID: &c.faculty}, {ID: c.small, FacultyID: &c.faculty}}}
	c.filters = []stats.RangeQuery{{}, {FacultyID: c.faculty.String()}, {DepartmentID: c.big.String(), ClubID: c.bigClub.String()},
		{DepartmentID: c.small.String(), ClubID: c.smallClub.String()}}
	return c
}

// answers is what the panel and the home page say about a university of
// two departments (and clubs) with these running totals: on every fourth
// day of the year the default range and the month under way, on the last
// day every range of whole months, each with every filter.
func (c *campus) answers(t *testing.T, big, small series) []string {
	t.Helper()
	ctx, rep, org := t.Context(), persona(t, "university_rep"), authztest.ID("uni_a")
	c.f.roster = &roster{clk: c.clk, depts: map[uuid.UUID]series{c.big: big, c.small: small},
		clubs: map[uuid.UUID]series{c.bigClub: big, c.smallClub: small}}
	var out []string
	add := func(v any, err error) {
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(b))
	}
	ask := func(from, to string) {
		for _, q := range c.filters {
			q.From, q.To = from, to
			add(c.svc.University(ctx, rep, org, q))
		}
	}
	for d := 0; d < rosterDays; d += 4 {
		c.clk.Set(now.AddDate(0, 0, d-rosterDays+1))
		today := rosterStart.AddDays(d)
		ask("", "")
		ask(today.String(), "")
		add(c.svc.Home(ctx, rep, org))
	}
	c.clk.Set(now)
	for from := range 12 {
		for to := from; to < 12; to++ {
			ask(monthDay(from, 1).String(), monthDay(to+1, 0).String())
		}
	}
	return out
}

// monthDay is a day of the m-th month of the roster (day 0: the last day
// of the month before).
func monthDay(m, day int) civil.Date {
	return civil.From(time.Date(rosterStart.Year, rosterStart.Month+time.Month(m), day, 0, 0, 0, 0, time.UTC))
}

// dayOf is the index of the first day of the roster's m-th month.
func dayOf(m int) int {
	return int(monthDay(m, 1).In(time.UTC).Sub(rosterStart.In(time.UTC)) / (24 * time.Hour))
}

// total sums daily into a running total.
func total(daily func(day int) int) series {
	s, n := make(series, rosterDays), 0
	for d := range s {
		n += daily(d)
		s[d] = n
	}
	return s
}

// ten is a running total rounded down to a multiple of 10.
func ten(n int) int { return n - n%10 }

func wantSame(t *testing.T, name string, got, want []string) {
	t.Helper()
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: answer %d differs:\n%s\n%s", name, i, got[i], want[i])
		}
	}
}

// TestUniversity_PeriodFiguresFollowTheRoundedRunningTotal: two
// universities whose running totals round to the same tens get the same
// answers for every period on every day, whatever each month's own number
// is. In every month the two compared below differ by 9.
func TestUniversity_PeriodFiguresFollowTheRoundedRunningTotal(t *testing.T) {
	t.Parallel()
	c := newCampus(t)
	quiet := make(series, rosterDays)
	base := total(func(d int) int { return map[bool]int{true: 1}[d%4 == 1] }) // 7 or 8 a month
	want := c.answers(t, base, quiet)
	low := make(series, rosterDays)
	for d := range low {
		low[d] = ten(base[d])
	}
	wantSame(t, "the tens", c.answers(t, low, quiet), want)
	for m := range 12 {
		more := slices.Clone(low)
		for d := dayOf(m); d < rosterDays; d++ {
			more[d] += 9
		}
		wantSame(t, monthDay(m, 1).String()[:7], c.answers(t, more, quiet), want)
	}
}

// TestUniversity_SmallDepartmentStaysSmall: a department and a club below
// 10 stay without a number next to a big one, and the figures of the
// faculty and of the big one are the same whether the small one has 1 or 9.
func TestUniversity_SmallDepartmentStaysSmall(t *testing.T) {
	t.Parallel()
	c := newCampus(t)
	big := total(func(d int) int { return [...]int{3, 1, 5, 0, 2, 6, 4}[d%7] })
	small := total(func(d int) int { return map[int]int{20: 1, 75: 1, 140: 1, 300: 1}[d] })
	want := c.answers(t, big, small)
	apart := func(d int) bool { return ten(big[d]) != ten(big[d]+small[d]) }
	// other is a university with n(day) people in the small one that rounds to the same tens.
	other := func(n func(d int) int) (b, s series) {
		b, s = make(series, rosterDays), make(series, rosterDays)
		for d := range b {
			b[d], s[d] = ten(big[d]), n(d)
			if apart(d) {
				b[d] += 10 - s[d]
			}
		}
		return b, s
	}
	b, s := other(func(int) int { return 1 })
	wantSame(t, "one", c.answers(t, b, s), want)
	for m := range 12 {
		from := dayOf(m) + 1
		for apart(from) || apart(from-1) {
			from++
		}
		b, s := other(func(d int) int {
			if d < from {
				return 1
			}
			return 9
		})
		if !slices.IsSorted(b) || from >= dayOf(m+1) {
			t.Fatalf("month %d: not a running total", m)
		}
		wantSame(t, monthDay(m, 1).String()[:7], c.answers(t, b, s), want)
	}
	c.f.roster = &roster{clk: c.clk, depts: map[uuid.UUID]series{c.small: small}, clubs: map[uuid.UUID]series{c.smallClub: small}}
	st, err := c.svc.University(t.Context(), persona(t, "university_rep"), authztest.ID("uni_a"), stats.RangeQuery{})
	if err != nil || !st.Students.Total.BelowThreshold || !st.Students.NewInRange.BelowThreshold || !st.Clubs.Participants.BelowThreshold {
		t.Fatalf("the small one alone = %+v, %v", st, err)
	}
}

// TestUniversity_SmallYearKeepsItsNumber: 7 or 8 new students a month have
// no number month by month, and the year they make has one.
func TestUniversity_SmallYearKeepsItsNumber(t *testing.T) {
	t.Parallel()
	c := newCampus(t)
	year := total(func(d int) int { return map[bool]int{true: 1}[d%4 == 1] })
	c.f.roster = &roster{clk: c.clk, depts: map[uuid.UUID]series{c.big: year}, clubs: map[uuid.UUID]series{c.bigClub: year}}
	ask := func(q stats.RangeQuery) stats.UniversityStats {
		st, err := c.svc.University(t.Context(), persona(t, "university_rep"), authztest.ID("uni_a"), q)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	st := ask(stats.RangeQuery{})
	if n := year[rosterDays-1]; n != 91 {
		t.Fatalf("the year has %d", n)
	}
	if st.Students.NewInRange.Count == nil || *st.Students.NewInRange.Count != 80 || *st.Clubs.Participants.Count != 80 ||
		*st.Clubs.Items[0].Participants.Count != 80 {
		t.Fatalf("the year = %+v, %+v", st.Students.NewInRange, st.Clubs)
	}
	for m := range 12 {
		if st := ask(stats.RangeQuery{From: monthDay(m, 1).String(), To: monthDay(m, 9).String()}); !st.Students.NewInRange.BelowThreshold ||
			st.Students.NewInRange.Count != nil || !st.Clubs.Participants.BelowThreshold {
			t.Fatalf("month %d = %+v, %+v", m, st.Students.NewInRange, st.Clubs.Participants)
		}
	}
}

// TestUniversity_RangeIsWholeMonths: the panel answers the calendar months
// the asked range touches, the month under way up to today, and says so in
// range; a last day after today stays as asked. The asked range is
// validated as before.
func TestUniversity_RangeIsWholeMonths(t *testing.T) {
	t.Parallel()
	f, svc := world(t) // 2026-10-31
	clk := clock.NewFake(time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC))
	mid, midSvc := worldAt(t, clk)
	ctx, rep, org := t.Context(), persona(t, "university_rep"), authztest.ID("uni_a")
	for _, w := range []*fake{f, mid} {
		w.uniClubs = directory.UniversityClubs{UniversityID: authztest.UniversityID("uni_a")}
	}
	for _, tc := range []struct{ from, to, wantFrom, wantTo string }{
		{"", "", "2025-11-01", "2026-10-12"},
		{"2026-03-10", "2026-03-10", "2026-03-01", "2026-03-31"},
		{"2026-02-28", "2026-04-01", "2026-02-01", "2026-04-30"},
		{"2026-10-05", "2026-10-06", "2026-10-01", "2026-10-12"},
		{"2026-10-05", "", "2026-10-01", "2026-10-12"},
		{"2026-09-30", "2026-10-20", "2026-09-01", "2026-10-20"},
		{"2026-11-15", "2026-11-20", "2026-11-01", "2026-11-20"},
		{"2025-10-13", "2026-10-13", "2025-10-01", "2026-10-13"}, // 366 days asked
		{"", "2024-02-10", "2023-03-01", "2024-02-29"},
	} {
		st, err := midSvc.University(ctx, rep, org, stats.RangeQuery{From: tc.from, To: tc.to})
		if err != nil {
			t.Fatalf("%s–%s: %v", tc.from, tc.to, err)
		}
		if st.Range != (stats.RangeDTO{From: tc.wantFrom, To: tc.wantTo}) {
			t.Fatalf("%s–%s answered %+v, want %s–%s", tc.from, tc.to, st.Range, tc.wantFrom, tc.wantTo)
		}
		from, _ := civil.Parse(tc.wantFrom)
		to, _ := civil.Parse(tc.wantTo)
		if q := mid.studentQ; !q.From.Equal(from.In(clock.Istanbul())) || !q.To.Equal(to.AddDays(1).In(clock.Istanbul())) {
			t.Fatalf("%s–%s asked students %v – %v", tc.from, tc.to, q.From, q.To)
		}
	}
	for _, q := range []stats.RangeQuery{{From: "2026-13-01"}, {To: "31.10.2026"}, {From: "2026-10-05", To: "2026-10-04"},
		{From: "2025-10-30", To: "2026-10-31"}} {
		_, err := svc.University(ctx, rep, org, q)
		wantStatus(t, err, http.StatusUnprocessableEntity)
	}
}

// TestUniversity_BreakdownsAreInPublishedOrder (BE-326): every breakdown is
// ordered by the numbers it shows, equal ones by key. Which of two groups
// of the same bucket is larger does not change the answer.
func TestUniversity_BreakdownsAreInPublishedOrder(t *testing.T) {
	t.Parallel()
	type group = students.StudentGroup
	want := []stats.KeyEstimate{{Key: "d", Count: 100}, {Key: "e", Count: 100}, {Key: "c", Count: 30}, {Key: "a", Count: 10}, {Key: "b", Count: 10}}
	for _, gs := range [][]group{
		{{Key: "e", Count: 149}, {Key: "d", Count: 101}, {Key: "c", Count: 34}, {Key: "b", Count: 18}, {Key: "a", Count: 11}},
		{{Key: "d", Count: 149}, {Key: "e", Count: 101}, {Key: "c", Count: 34}, {Key: "a", Count: 18}, {Key: "b", Count: 11}},
		{{Key: "a", Count: 11}, {Key: "b", Count: 18}, {Key: "c", Count: 34}, {Key: "d", Count: 101}, {Key: "e", Count: 149}},
	} {
		f, svc := world(t)
		f.uniClubs = directory.UniversityClubs{UniversityID: authztest.UniversityID("uni_a")}
		f.students = students.UniversityStudents{Total: ptr(313), ByDegreeLevel: gs, ByClassYear: gs, ByDepartment: gs, ByFaculty: gs}
		st, err := svc.University(t.Context(), persona(t, "university_rep"), authztest.ID("uni_a"), stats.RangeQuery{})
		if err != nil {
			t.Fatal(err)
		}
		for name, got := range map[string][]stats.KeyEstimate{"degree level": st.Students.ByDegreeLevel, "class year": st.Students.ByClassYear,
			"department": st.Students.ByDepartment, "faculty": st.Students.ByFaculty} {
			if !slices.Equal(got, want) {
				t.Errorf("%s of %v = %v, want %v", name, gs, got, want)
			}
		}
	}
}
