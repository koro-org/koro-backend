package pipeline_test

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/events"
	"koro/internal/pipeline"
	"koro/internal/platform/civil"
	"koro/internal/platform/clock"
	"koro/internal/platform/problem"
	"koro/internal/platform/problem/problemtest"
)

// january is the window of the env's events (they start 2027-01-15 on,
// one a day).
var january = pipeline.CalendarQuery{From: "2027-01-15", To: "2027-01-31"}

func calendarIDs(c pipeline.Calendar) []uuid.UUID {
	out := make([]uuid.UUID, len(c.Items))
	for i, e := range c.Items {
		out[i] = e.Event.ID
	}
	return out
}

// TestPipeline_CalendarShowsPublicClubAndUniversityEvents (design §3.3):
// the calendar lists, soonest first, the published and completed public
// events of clubs and universities that start in the window, read as the
// anonymous visitor over Istanbul days (to included); never a draft, a
// cancelled, a members' event, nor a company's own event. Each carries its
// organiser's public card.
func TestPipeline_CalendarShowsPublicClubAndUniversityEvents(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	c, err := e.svc.Calendar(t.Context(), recruiter, companyA, january)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := calendarIDs(c), []uuid.UUID{eventA, eventB, eventUni, eventPast}; !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	if c.From.String() != "2027-01-15" || c.To.String() != "2027-01-31" || c.Truncated {
		t.Fatalf("window = %s..%s truncated %v", c.From, c.To, c.Truncated)
	}
	if len(e.events.kinds) != 1 || e.events.kinds[0] != authz.KindAnonymous {
		t.Fatalf("listEvents read as %v, want the anonymous visitor once", e.events.kinds)
	}
	q := e.events.lists[0]
	ist := clock.Istanbul()
	if !q.StartsFrom.Equal(time.Date(2027, 1, 15, 0, 0, 0, 0, ist)) || !q.StartsTo.Equal(time.Date(2027, 2, 1, 0, 0, 0, 0, ist)) ||
		q.Sort != events.SortStartsAt || q.Limit != 100 {
		t.Fatalf("listEvents query = %+v", q)
	}
	a := c.Items[0]
	if a.Event.Title != "Kariyer Günü" || a.Event.Slug != "kariyer-gunu" || a.Event.Status != "published" || a.Event.City != "İstanbul" ||
		a.Event.Category != "career" || a.Event.CoverURL == "" || a.Host.OrgID != clubA || a.Host.Kind != pipeline.HostClub ||
		a.Host.LogoURL == "" || a.Host.University == nil || a.Host.University.ShortName != "BOUN" || a.Tracking != nil {
		t.Fatalf("event_a = %+v", a)
	}
	if u := c.Items[2]; u.Host.Kind != pipeline.HostUniversity || u.Host.OrgID != uniA {
		t.Fatalf("event_uni host = %+v", u.Host)
	}
	// The events module's filters pass through.
	host, uni := clubB, authzUni()
	if _, err := e.svc.Calendar(t.Context(), recruiter, companyA, pipeline.CalendarQuery{From: "2027-01-15", To: "2027-01-31",
		HostOrgIDs: []uuid.UUID{host}, UniversityIDs: []uuid.UUID{uni}, Category: "career", Format: "online", City: "Ankara"}); err != nil {
		t.Fatal(err)
	}
	q = e.events.lists[1]
	if !slices.Equal(q.OrgIDs, []uuid.UUID{host}) || !slices.Equal(q.UniversityIDs, []uuid.UUID{uni}) || q.Category != "career" ||
		q.Format != "online" || q.City != "Ankara" {
		t.Fatalf("filters = %+v", q)
	}
}

func authzUni() uuid.UUID { return uuid.MustParse("00000000-0000-7000-8000-00000000a001") }

// TestPipeline_CalendarMarksTrackingAndCommerce (design §5.1, §6.2): an
// event the company follows carries its record (stage, assignee "Ayşe
// K.", next step day, overdue); tracked keeps those, stage those at one of
// the stages. sponsored and has_offerings come to the company's admins
// only (orders.order.create): a recruiter gets neither, and the commerce
// reads are not made for it.
func TestPipeline_CalendarMarksTrackingAndCommerce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	day := civil.Date{Year: 2026, Month: 12, Day: 20}
	it := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: ptr(eventA), Stage: pipeline.StageContacted, NextStepOn: &day})
	e.follow(t, otherCo, companyB, pipeline.CreateInput{EventID: ptr(eventB)}) // another company's record: no mark here
	e.shop.sponsored[eventA], e.shop.offered[eventB] = true, true

	c, err := e.svc.Calendar(ctx, recruiter, companyA, january)
	if err != nil {
		t.Fatal(err)
	}
	tr := c.Items[0].Tracking
	if tr == nil || tr.ItemID != it.Item.ID || tr.Stage != pipeline.StageContacted || tr.Assignee == nil ||
		tr.Assignee.DisplayName != "Ayşe K." || tr.NextStepOn == nil || *tr.NextStepOn != day || !tr.Overdue {
		t.Fatalf("tracking = %+v", tr)
	}
	for _, en := range c.Items {
		if en.Sponsored != nil || en.HasOfferings != nil {
			t.Fatalf("a recruiter got the commerce marks: %+v", en)
		}
		if en.Event.ID != eventA && en.Tracking != nil {
			t.Fatalf("%s is marked tracked", en.Event.ID)
		}
	}
	if e.shop.asked != 0 {
		t.Fatal("the commerce reads were made for a recruiter")
	}

	c, err = e.svc.Calendar(ctx, admin, companyA, january)
	if err != nil {
		t.Fatal(err)
	}
	marks := map[uuid.UUID][2]bool{}
	for _, en := range c.Items {
		if en.Sponsored == nil || en.HasOfferings == nil {
			t.Fatalf("an admin lacks the commerce marks: %+v", en)
		}
		marks[en.Event.ID] = [2]bool{*en.Sponsored, *en.HasOfferings}
	}
	if marks[eventA] != [2]bool{true, false} || marks[eventB] != [2]bool{false, true} || marks[eventUni] != [2]bool{} {
		t.Fatalf("marks = %v", marks)
	}

	for _, tc := range []struct {
		name string
		q    pipeline.CalendarQuery
		want []uuid.UUID
	}{
		{"tracked", pipeline.CalendarQuery{From: january.From, To: january.To, Tracked: true}, []uuid.UUID{eventA}},
		{"stage", pipeline.CalendarQuery{From: january.From, To: january.To, Stages: []pipeline.Stage{pipeline.StageContacted}},
			[]uuid.UUID{eventA}},
		{"other stage", pipeline.CalendarQuery{From: january.From, To: january.To, Stages: []pipeline.Stage{pipeline.StageWon}}, []uuid.UUID{}},
	} {
		c, err := e.svc.Calendar(ctx, admin, companyA, tc.q)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := calendarIDs(c); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestPipeline_CalendarWindow: from defaults to today (Istanbul), to to
// from + 41 days; to before from, a window over 62 days, a malformed day
// or an unknown stage is 422 naming the parameter (after the
// authorisation: an outsider still gets 404).
func TestPipeline_CalendarWindow(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	c, err := e.svc.Calendar(ctx, recruiter, companyA, pipeline.CalendarQuery{})
	if err != nil || c.From.String() != "2026-12-21" || c.To.String() != "2027-01-31" {
		t.Fatalf("default window = %s..%s, %v", c.From, c.To, err)
	}
	if c, err := e.svc.Calendar(ctx, recruiter, companyA, pipeline.CalendarQuery{From: "2027-01-01", To: "2027-03-03"}); err != nil ||
		c.To.String() != "2027-03-03" {
		t.Fatalf("62 days = %v", err)
	}
	for _, q := range []pipeline.CalendarQuery{
		{From: "2027-01-10", To: "2027-01-09"},
		{From: "2027-01-01", To: "2027-03-04"},
		{From: "15.01.2027"},
		{To: "2027-13-01"},
		{Stages: []pipeline.Stage{"done"}},
	} {
		_, err := e.svc.Calendar(ctx, recruiter, companyA, q)
		problemtest.WantErr(t, err, problem.ErrValidation)
		_, err = e.svc.Calendar(ctx, clubAdmin, companyA, q)
		problemtest.WantErr(t, err, problem.ErrNotFound)
	}
}

// TestPipeline_CalendarTruncates: the calendar reads at most five pages of
// 100 events; when more start in the window it says truncated.
func TestPipeline_CalendarTruncates(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	start := time.Date(2027, 3, 1, 9, 0, 0, 0, time.UTC)
	add := func(n int) {
		for i := range n {
			e.events.put(events.Event{ID: uuid.NewV7(), OrgID: clubA, Title: fmt.Sprintf("Etkinlik %d", i), Slug: fmt.Sprintf("e-%d", i),
				Status: events.StatusPublished, Visibility: events.VisibilityPublic, StartsAt: start.Add(time.Duration(i) * time.Minute),
				EndsAt: start.Add(time.Hour)})
		}
	}
	add(pipeline.MaxCalendarEvents)
	q := pipeline.CalendarQuery{From: "2027-03-01", To: "2027-03-02"}
	c, err := e.svc.Calendar(t.Context(), recruiter, companyA, q)
	if err != nil || len(c.Items) != pipeline.MaxCalendarEvents || c.Truncated {
		t.Fatalf("500 events = %d truncated %v, %v", len(c.Items), c.Truncated, err)
	}
	add(1)
	reads := len(e.events.lists)
	c, err = e.svc.Calendar(t.Context(), recruiter, companyA, q)
	if err != nil || len(c.Items) != pipeline.MaxCalendarEvents || !c.Truncated || len(e.events.lists)-reads != 5 {
		t.Fatalf("501 events = %d truncated %v after %d reads, %v", len(c.Items), c.Truncated, len(e.events.lists)-reads, err)
	}
}

// TestPipeline_CalendarOnlyTheCompanySees (03 §5.26): the company's
// recruiter and admins read its calendar; another company, the club, a
// student get 404, platform roles 403, a club's own path 403.
func TestPipeline_CalendarOnlyTheCompanySees(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for _, tc := range []struct {
		who  authz.Actor
		org  uuid.UUID
		want error
	}{
		{otherCo, companyA, problem.ErrNotFound},
		{clubAdmin, companyA, problem.ErrNotFound},
		{actor("student"), companyA, problem.ErrNotFound},
		{padmin, companyA, problem.ErrForbidden},
		{actor("support"), companyA, problem.ErrForbidden},
		{clubAdmin, clubA, problem.ErrForbidden},
	} {
		_, err := e.svc.Calendar(t.Context(), tc.who, tc.org, january)
		problemtest.WantErr(t, err, tc.want)
		_, err = e.svc.Export(t.Context(), tc.who, tc.org, pipeline.ListQuery{})
		problemtest.WantErr(t, err, tc.want)
		_, err = e.mod.Service.(pipeline.Reminders).DueSteps(t.Context(), tc.who, tc.org)
		problemtest.WantErr(t, err, tc.want)
	}
	for _, a := range []authz.Actor{recruiter, admin, owner} {
		if _, err := e.svc.Calendar(t.Context(), a, companyA, january); err != nil {
			t.Fatalf("%v: %v", a, err)
		}
	}
}

// readCSV parses an export: the byte order mark, ";" and CRLF.
func readCSV(t *testing.T, f pipeline.ExportFile) [][]string {
	t.Helper()
	if !bytes.HasPrefix(f.Body, []byte("\uFEFF")) {
		t.Fatal("no byte order mark")
	}
	if !bytes.Contains(f.Body, []byte("\r\n")) {
		t.Fatal("no CRLF")
	}
	r := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(f.Body, []byte("\uFEFF"))))
	r.Comma = ';'
	rows, err := r.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// TestPipeline_ExportCSV (design §3.2-7, §7-9): the records of the list's
// filters as an Excel-TR CSV: a Turkish header, stages and dates in
// Turkish, the assignee as "Ayşe K.", no note text, formula injection
// neutralised; the file is named after today; the export is audited with
// its row count and filters (no text).
func TestPipeline_ExportCSV(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	day := civil.Date{Year: 2026, Month: 12, Day: 23}
	a := e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: ptr(eventA), NextStep: ptr("=HYPERLINK(\"x\")"),
		NextStepOn: &day, Note: ptr("GİZLİ NOT METNİ")})
	e.follow(t, admin, companyA, pipeline.CreateInput{HostOrgID: ptr(clubB), Stage: pipeline.StageLost,
		LostReason: ptr(pipeline.LostBudget)})

	f, err := e.svc.Export(ctx, recruiter, companyA, pipeline.ListQuery{Sort: pipeline.SortNextStepOn})
	if err != nil {
		t.Fatal(err)
	}
	if f.Name != "koro-izlenenler-2026-12-21.csv" || f.Rows != 2 {
		t.Fatalf("file = %s, %d rows", f.Name, f.Rows)
	}
	if bytes.Contains(f.Body, []byte("GİZLİ NOT")) {
		t.Fatal("a note's text is in the export")
	}
	rows := readCSV(t, f)
	if len(rows) != 3 || rows[0][0] != "Etkinlik" || rows[0][6] != "Aşama" || len(rows[0]) != 16 {
		t.Fatalf("header = %v (%d rows)", rows[0], len(rows))
	}
	first := rows[1]
	want := []string{"Kariyer Günü", "15.01.2027 18:00", "Yayında", "Org " + clubA.String()[:8], "Kulüp", "Matris Üniversitesi",
		"İlgileniliyor", "", "Ayşe K.", `'=HYPERLINK("x")`, "23.12.2026", "Hayır", "21.12.2026 09:00", "Ayşe K.", "",
		a.Item.ID.String()}
	first[14] = "" // created_at comes from the store's clock
	if !slices.Equal(first, want) {
		t.Fatalf("row = %q\nwant  %q", first, want)
	}
	if lost := rows[2]; lost[0] != "" || lost[6] != "Vazgeçildi" || lost[7] != "Bütçe" || lost[4] != "Kulüp" {
		t.Fatalf("club-level row = %q", lost)
	}
	audits := e.audit.Of(authz.PipelineItemExport)
	if len(audits) != 1 || audits[0].Metadata["rows"] != 2 || audits[0].Metadata["sort"] != "next_step_on" ||
		audits[0].ResourceID != nil || *audits[0].OrgID != companyA {
		t.Fatalf("audit = %+v", audits)
	}
	for _, v := range audits[0].Metadata {
		if s, ok := v.(string); ok && strings.Contains(s, "HYPERLINK") {
			t.Fatal("text in the audit record")
		}
	}
	// The list's filters apply.
	f, err = e.svc.Export(ctx, admin, companyA, pipeline.ListQuery{Stages: []pipeline.Stage{pipeline.StageLost}})
	if err != nil || f.Rows != 1 {
		t.Fatalf("lost only = %d, %v", f.Rows, err)
	}
	_, err = e.svc.Export(ctx, admin, companyA, pipeline.ListQuery{Due: "soon"})
	problemtest.WantErr(t, err, problem.ErrValidation)
}

// TestPipeline_ExportRefusesMoreThan2000: a filter that matches more than
// 2000 records is 422 pipeline.export_too_large (no cut file, no audit).
func TestPipeline_ExportRefusesMoreThan2000(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	for range pipeline.MaxExportRows + 1 {
		it := pipeline.Item{ID: uuid.NewV7(), OrgID: companyA, HostOrgID: clubA, HostOrgKind: pipeline.HostClub,
			EventID: ptr(uuid.NewV7()), EventTitleSnapshot: ptr("Eski"), EventStartsAtSnapshot: ptr(t0),
			Stage: pipeline.StageInterested, LastActivityAt: t0}
		if _, err := e.store.InsertItem(ctx, it); err != nil {
			t.Fatal(err)
		}
	}
	_, err := e.svc.Export(ctx, admin, companyA, pipeline.ListQuery{})
	problemtest.WantErr(t, err, pipeline.ErrExportTooLarge)
	if n := len(e.audit.Of(authz.PipelineItemExport)); n != 0 {
		t.Fatalf("%d audit records of a refused export", n)
	}
}

// TestPipeline_DueSteps (03 k40 pipeline_due): the open records whose next
// step falls today or before (Istanbul) that are the caller's or nobody's;
// a colleague's, a later one, a closed one and one without a day are not
// counted.
func TestPipeline_DueSteps(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	today, yesterday, later := civil.Date{Year: 2026, Month: 12, Day: 21}, civil.Date{Year: 2026, Month: 12, Day: 20},
		civil.Date{Year: 2026, Month: 12, Day: 22}
	e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: ptr(eventA), NextStepOn: &today})                                // mine, today
	e.follow(t, admin, companyA, pipeline.CreateInput{EventID: ptr(eventB), NextStepOn: &yesterday, AssigneeNone: true})            // nobody's, overdue
	e.follow(t, admin, companyA, pipeline.CreateInput{EventID: ptr(eventUni), NextStepOn: &yesterday})                              // the admin's
	e.follow(t, recruiter, companyA, pipeline.CreateInput{EventID: ptr(eventPast), NextStepOn: &later})                             // later
	e.follow(t, recruiter, companyA, pipeline.CreateInput{HostOrgID: ptr(clubA), NextStepOn: &yesterday, Stage: pipeline.StageWon}) // closed
	e.follow(t, recruiter, companyA, pipeline.CreateInput{HostOrgID: ptr(clubB)})                                                   // no day
	r := e.mod.Service.(pipeline.Reminders)
	if n, err := r.DueSteps(ctx, recruiter, companyA); err != nil || n != 2 {
		t.Fatalf("recruiter's due steps = %d, %v, want 2", n, err)
	}
	if n, err := r.DueSteps(ctx, admin, companyA); err != nil || n != 2 {
		t.Fatalf("admin's due steps = %d, %v, want 2", n, err)
	}
	if n, err := r.DueSteps(ctx, otherCo, companyB); err != nil || n != 0 {
		t.Fatalf("company_b's due steps = %d, %v", n, err)
	}
}
