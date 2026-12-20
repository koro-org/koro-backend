package pipeline_test

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
	"uuid"

	"koro/internal/pipeline"
	"koro/internal/platform/civil"
	"koro/internal/platform/db/dbtest"
)

// world creates the parent rows a store needs: orgs, users and events (FKs
// in PostgreSQL; plain IDs in memory).
type world struct {
	company func(t *testing.T) uuid.UUID
	club    func(t *testing.T) uuid.UUID
	user    func(t *testing.T) uuid.UUID
	event   func(t *testing.T, org uuid.UUID) uuid.UUID
}

func memWorld() world {
	id := func(*testing.T) uuid.UUID { return uuid.NewV7() }
	return world{company: id, club: id, user: id, event: func(*testing.T, uuid.UUID) uuid.UUID { return uuid.NewV7() }}
}

// tickingClock is a clock that moves one millisecond on every read: the
// in-memory store's stamps differ like the database's statements do.
func tickingClock() func() time.Time {
	var mu sync.Mutex
	at := t0
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		at = at.Add(time.Millisecond)
		return at
	}
}

func TestStore_Contract_Mem(t *testing.T) {
	t.Parallel()
	storeContract(t, func(t *testing.T) (pipeline.Store, world) {
		return pipeline.NewMemStore(tickingClock()), memWorld()
	})
}

// TestStore_ReachedThroughNarrowViews keeps the split of the store (05
// §2.2): the service files reach it through items(), notes() and history()
// (module.go); only the KVKK provider (privacy.go) holds the whole Store.
func TestStore_ReachedThroughNarrowViews(t *testing.T) {
	t.Parallel()
	dbtest.CheckStoreViews(t, "privacy.go")
}

// newItem is a record of company following event (or host without one).
func newItem(company, host uuid.UUID, event *uuid.UUID, by uuid.UUID, at time.Time) pipeline.Item {
	it := pipeline.Item{ID: uuid.NewV7(), OrgID: company, HostOrgID: host, HostOrgKind: pipeline.HostClub, EventID: event,
		Stage: pipeline.StageInterested, CreatedBy: &by, LastActivityAt: at}
	if event != nil {
		title, starts := "Kariyer Günü", at.Add(72*time.Hour)
		it.EventTitleSnapshot, it.EventStartsAtSnapshot = &title, &starts
	}
	return it
}

// storeContract is the contract both stores pass (05 §13.3).
func storeContract(t *testing.T, newStore func(t *testing.T) (pipeline.Store, world)) {
	t.Helper()
	at := time.Now().UTC().Truncate(time.Microsecond)

	t.Run("insert, get, org scope and the unique records", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		co, other, club, by := w.company(t), w.company(t), w.club(t), w.user(t)
		ev := w.event(t, club)
		got, err := s.InsertItem(ctx, newItem(co, club, &ev, by, at))
		if err != nil {
			t.Fatalf("InsertItem: %v", err)
		}
		if got.CreatedAt.IsZero() || !got.UpdatedAt.Equal(got.CreatedAt) || got.Stage != pipeline.StageInterested || *got.EventID != ev {
			t.Fatalf("InsertItem returned %+v", got)
		}
		if _, err := s.GetItem(ctx, other, got.ID); !errors.Is(err, pipeline.ErrNotFound) {
			t.Fatalf("another company's GetItem = %v", err)
		}
		if _, err := s.LockItem(ctx, co, got.ID); err != nil {
			t.Fatalf("LockItem: %v", err)
		}
		if _, err := s.InsertItem(ctx, newItem(co, club, &ev, by, at)); !errors.Is(err, pipeline.ErrItemExists) {
			t.Fatalf("second record of the event = %v", err)
		}
		if _, err := s.InsertItem(ctx, newItem(other, club, &ev, by, at)); err != nil {
			t.Fatalf("another company's record of the event: %v", err)
		}
		clubLevel, err := s.InsertItem(ctx, newItem(co, club, nil, by, at))
		if err != nil {
			t.Fatalf("club-level record: %v", err)
		}
		if _, err := s.InsertItem(ctx, newItem(co, club, nil, by, at)); !errors.Is(err, pipeline.ErrItemExists) {
			t.Fatalf("second club-level record = %v", err)
		}
		// A record whose event is gone (event NULL, snapshot kept) is no club-level record.
		gone := newItem(co, club, nil, by, at)
		title := "Silinen etkinlik"
		gone.EventTitleSnapshot = &title
		if _, err := s.InsertItem(ctx, gone); err != nil {
			t.Fatalf("a deleted event's record next to the club-level one: %v", err)
		}
		if _, err := s.GetItem(ctx, uuid.Nil(), clubLevel.ID); err == nil {
			t.Fatal("GetItem without a company ran")
		}
		if err := s.RemoveItem(ctx, other, clubLevel.ID); !errors.Is(err, pipeline.ErrNotFound) {
			t.Fatalf("another company's RemoveItem = %v", err)
		}
	})

	t.Run("save moves the ETag, touch does not", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		co, club, by := w.company(t), w.club(t), w.user(t)
		it, err := s.InsertItem(ctx, newItem(co, club, nil, by, at))
		if err != nil {
			t.Fatal(err)
		}
		later := at.Add(time.Hour)
		if err := s.TouchItem(ctx, co, it.ID, later); err != nil {
			t.Fatal(err)
		}
		touched, _ := s.GetItem(ctx, co, it.ID)
		if !touched.UpdatedAt.Equal(it.UpdatedAt) || !touched.LastActivityAt.Equal(later) {
			t.Fatalf("touch: updated_at %v → %v, last activity %v", it.UpdatedAt, touched.UpdatedAt, touched.LastActivityAt)
		}
		next := touched
		closed, reason, step, day := at.Add(2*time.Hour), pipeline.LostTiming, "Bütçe sor", civil.Date{Year: 2027, Month: 1, Day: 2}
		next.Stage, next.ClosedAt, next.LostReason, next.NextStep, next.NextStepOn = pipeline.StageLost, &closed, &reason, &step, &day
		next.AssigneeUserID, next.LastActivityAt = &by, closed
		saved, err := s.SaveItem(ctx, next)
		if err != nil {
			t.Fatal(err)
		}
		if !saved.UpdatedAt.After(it.UpdatedAt) || saved.Stage != pipeline.StageLost || *saved.LostReason != reason ||
			*saved.NextStep != step || *saved.NextStepOn != day || !saved.ClosedAt.Equal(closed) || *saved.AssigneeUserID != by {
			t.Fatalf("saved = %+v", saved)
		}
		// Saving the same editable values: the ETag stays.
		again, err := s.SaveItem(ctx, saved)
		if err != nil || !again.UpdatedAt.Equal(saved.UpdatedAt) {
			t.Fatalf("an unchanged save moved updated_at: %v → %v (%v)", saved.UpdatedAt, again.UpdatedAt, err)
		}
		if err := s.TouchItem(ctx, w.company(t), it.ID, later); !errors.Is(err, pipeline.ErrNotFound) {
			t.Fatalf("another company's TouchItem = %v", err)
		}
	})

	t.Run("list, filters, sorts and counts", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		co, other, club, club2, by, them := w.company(t), w.company(t), w.club(t), w.club(t), w.user(t), w.user(t)
		mk := func(host uuid.UUID, ev bool, stage pipeline.Stage, assignee *uuid.UUID, next *civil.Date, act time.Time) pipeline.Item {
			t.Helper()
			var e *uuid.UUID
			if ev {
				id := w.event(t, host)
				e = &id
			}
			it := newItem(co, host, e, by, act)
			it.Stage, it.AssigneeUserID, it.NextStepOn = stage, assignee, next
			if stage.Closed() {
				it.ClosedAt = &act
			}
			out, err := s.InsertItem(ctx, it)
			if err != nil {
				t.Fatal(err)
			}
			return out
		}
		d := func(n int) *civil.Date { v := civil.Date{Year: 2027, Month: 1, Day: n}; return &v }
		a := mk(club, true, pipeline.StageInterested, &by, d(10), at.Add(1*time.Minute))
		b := mk(club, true, pipeline.StageContacted, &them, d(5), at.Add(2*time.Minute))
		c := mk(club2, true, pipeline.StageWon, nil, d(1), at.Add(3*time.Minute))
		dd := mk(club2, false, pipeline.StageInterested, nil, nil, at.Add(4*time.Minute))
		if _, err := s.InsertItem(ctx, newItem(other, club, nil, by, at)); err != nil {
			t.Fatal(err)
		}
		list := func(q pipeline.ItemQuery) []uuid.UUID {
			t.Helper()
			rows, err := s.ListItems(ctx, co, q)
			if err != nil {
				t.Fatal(err)
			}
			out := make([]uuid.UUID, len(rows))
			for i, r := range rows {
				out[i] = r.ID
			}
			return out
		}
		for _, tc := range []struct {
			name string
			q    pipeline.ItemQuery
			want []uuid.UUID
		}{
			{"activity", pipeline.ItemQuery{Limit: 10}, []uuid.UUID{dd.ID, c.ID, b.ID, a.ID}},
			{"stages", pipeline.ItemQuery{ItemFilter: pipeline.ItemFilter{Stages: []pipeline.Stage{pipeline.StageWon, pipeline.StageContacted}}, Limit: 10},
				[]uuid.UUID{c.ID, b.ID}},
			{"assignee", pipeline.ItemQuery{ItemFilter: pipeline.ItemFilter{Assignee: &pipeline.AssigneeFilter{UserID: them}}, Limit: 10}, []uuid.UUID{b.ID}},
			{"no assignee", pipeline.ItemQuery{ItemFilter: pipeline.ItemFilter{Assignee: &pipeline.AssigneeFilter{None: true}}, Limit: 10},
				[]uuid.UUID{dd.ID, c.ID}},
			{"host", pipeline.ItemQuery{ItemFilter: pipeline.ItemFilter{HostOrgID: &club2}, Limit: 10}, []uuid.UUID{dd.ID, c.ID}},
			{"event", pipeline.ItemQuery{ItemFilter: pipeline.ItemFilter{EventID: b.EventID}, Limit: 10}, []uuid.UUID{b.ID}},
			{"due by (open only)", pipeline.ItemQuery{ItemFilter: pipeline.ItemFilter{DueBy: d(5)}, Limit: 10}, []uuid.UUID{b.ID}},
			{"due before", pipeline.ItemQuery{ItemFilter: pipeline.ItemFilter{DueBefore: d(10)}, Limit: 10}, []uuid.UUID{b.ID}},
			{"next step", pipeline.ItemQuery{Sort: pipeline.SortNextStepOn, Limit: 10}, []uuid.UUID{c.ID, b.ID, a.ID, dd.ID}},
			{"next step after b", pipeline.ItemQuery{Sort: pipeline.SortNextStepOn, After: ptr(pipeline.KeyOf(b, pipeline.SortNextStepOn)), Limit: 10},
				[]uuid.UUID{a.ID, dd.ID}},
			{"event start", pipeline.ItemQuery{Sort: pipeline.SortEventStartsAt, Limit: 10}, []uuid.UUID{a.ID, b.ID, c.ID, dd.ID}},
			{"event start after c", pipeline.ItemQuery{Sort: pipeline.SortEventStartsAt, After: ptr(pipeline.KeyOf(c, pipeline.SortEventStartsAt)), Limit: 10},
				[]uuid.UUID{dd.ID}},
			{"activity after c, limit 1", pipeline.ItemQuery{After: ptr(pipeline.KeyOf(c, pipeline.SortLastActivity)), Limit: 1}, []uuid.UUID{b.ID}},
			// BE-287: the calendar's events and the home page's "mine or nobody's".
			{"events", pipeline.ItemQuery{ItemFilter: pipeline.ItemFilter{EventIDs: []uuid.UUID{*a.EventID, *c.EventID, uuid.NewV7()}}, Limit: 10},
				[]uuid.UUID{c.ID, a.ID}},
			{"no event asked", pipeline.ItemQuery{ItemFilter: pipeline.ItemFilter{EventIDs: []uuid.UUID{}}, Limit: 10}, []uuid.UUID{}},
			{"mine or nobody's", pipeline.ItemQuery{ItemFilter: pipeline.ItemFilter{Assignee: &pipeline.AssigneeFilter{UserID: by, OrNone: true}}, Limit: 10},
				[]uuid.UUID{dd.ID, c.ID, a.ID}},
		} {
			if got := list(tc.q); !slices.Equal(got, tc.want) {
				t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
			}
		}
		counts, err := s.CountItemsByStage(ctx, co, pipeline.ItemFilter{Stages: []pipeline.Stage{pipeline.StageWon}, HostOrgID: &club})
		if err != nil {
			t.Fatal(err)
		}
		if len(counts) != 2 || counts[pipeline.StageInterested] != 1 || counts[pipeline.StageContacted] != 1 {
			t.Fatalf("counts = %v (stages ignored, host applied)", counts)
		}
		due, err := s.CountItemsByStage(ctx, co, pipeline.ItemFilter{Assignee: &pipeline.AssigneeFilter{UserID: them, OrNone: true}, DueBy: d(5)})
		if err != nil || len(due) != 1 || due[pipeline.StageContacted] != 1 {
			t.Fatalf("due counts = %v, %v (b only: c is closed, dd has no day, a is by's)", due, err)
		}
		if _, err := s.ListItems(ctx, uuid.Nil(), pipeline.ItemQuery{}); err == nil {
			t.Fatal("ListItems without a company ran")
		}
	})

	t.Run("notes, history, timeline and the cascade", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		co, other, club, by := w.company(t), w.company(t), w.club(t), w.user(t)
		it, err := s.InsertItem(ctx, newItem(co, club, nil, by, at))
		if err != nil {
			t.Fatal(err)
		}
		act := func(kind pipeline.ActivityKind, ref *uuid.UUID) pipeline.Activity {
			to := "interested"
			return pipeline.Activity{ID: uuid.NewV7(), ItemID: it.ID, OrgID: co, ActorUserID: &by, Kind: kind, ToValue: &to, RefID: ref}
		}
		if err := s.InsertActivity(ctx, act(pipeline.ActivityCreated, nil)); err != nil {
			t.Fatal(err)
		}
		day := civil.Date{Year: 2026, Month: 12, Day: 1}
		n, err := s.InsertNote(ctx, pipeline.Note{ID: uuid.NewV7(), ItemID: it.ID, OrgID: co, AuthorUserID: &by,
			Kind: pipeline.NoteCall, Body: "Görüştük", OccurredOn: &day})
		if err != nil {
			t.Fatalf("InsertNote: %v", err)
		}
		if n.CreatedAt.IsZero() || *n.OccurredOn != day {
			t.Fatalf("InsertNote returned %+v", n)
		}
		if err := s.InsertActivity(ctx, act(pipeline.ActivityNoteAdded, &n.ID)); err != nil {
			t.Fatal(err)
		}
		if err := s.InsertActivity(ctx, act(pipeline.ActivityAssigned, &by)); err != nil {
			t.Fatal(err)
		}
		// Another company's record is not found for a note or a history row (06 H-38).
		if _, err := s.InsertNote(ctx, pipeline.Note{ID: uuid.NewV7(), ItemID: it.ID, OrgID: other, Kind: pipeline.NoteNote, Body: "x"}); !errors.Is(err, pipeline.ErrNotFound) {
			t.Fatalf("a note on another company's record = %v", err)
		}
		if err := s.InsertActivity(ctx, pipeline.Activity{ID: uuid.NewV7(), ItemID: it.ID, OrgID: other, Kind: pipeline.ActivityCreated}); !errors.Is(err, pipeline.ErrNotFound) {
			t.Fatalf("a history row on another company's record = %v", err)
		}
		if _, err := s.GetNote(ctx, other, it.ID, n.ID); !errors.Is(err, pipeline.ErrNotFound) {
			t.Fatalf("another company's GetNote = %v", err)
		}
		tl, err := s.Timeline(ctx, co, it.ID, nil, 10)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range tl {
			got = append(got, string(e.Type)+":"+e.Kind)
		}
		if !slices.Equal(got, []string{"activity:assigned", "note:call", "activity:created"}) {
			t.Fatalf("timeline = %v (newest first, note_added left out)", got)
		}
		if tl[1].Body != "Görüştük" || tl[1].ActorUserID == nil || *tl[1].ActorUserID != by || tl[0].RefID == nil {
			t.Fatalf("timeline entries = %+v", tl)
		}
		page2, err := s.Timeline(ctx, co, it.ID, &pipeline.EntryKey{At: tl[0].CreatedAt, ID: tl[0].ID}, 1)
		if err != nil || len(page2) != 1 || page2[0].ID != tl[1].ID {
			t.Fatalf("timeline page 2 = %+v, %v", page2, err)
		}
		if other, _ := s.Timeline(ctx, other, it.ID, nil, 10); len(other) != 0 {
			t.Fatalf("another company's timeline = %v", other)
		}
		if err := s.RemoveNote(ctx, other, n.ID); !errors.Is(err, pipeline.ErrNotFound) {
			t.Fatalf("another company's RemoveNote = %v", err)
		}
		if err := s.RemoveNote(ctx, co, n.ID); err != nil {
			t.Fatal(err)
		}
		n2, err := s.InsertNote(ctx, pipeline.Note{ID: uuid.NewV7(), ItemID: it.ID, OrgID: co, AuthorUserID: &by, Kind: pipeline.NoteNote, Body: "y"})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.RemoveItem(ctx, co, it.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.GetNote(ctx, co, it.ID, n2.ID); !errors.Is(err, pipeline.ErrNotFound) {
			t.Fatalf("a note outlived its record: %v", err)
		}
		if acts, _ := s.ActivitiesBy(ctx, by); len(acts) != 0 {
			t.Fatalf("history outlived its record: %v", acts)
		}
	})

	t.Run("a data subject's rows", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		co, club, club2, subject, colleague := w.company(t), w.club(t), w.club(t), w.user(t), w.user(t)
		mine := newItem(co, club, nil, subject, at)
		mine.AssigneeUserID = &colleague
		held := newItem(co, club2, nil, colleague, at)
		held.AssigneeUserID = &subject
		for _, it := range []pipeline.Item{mine, held} {
			if _, err := s.InsertItem(ctx, it); err != nil {
				t.Fatal(err)
			}
		}
		note, err := s.InsertNote(ctx, pipeline.Note{ID: uuid.NewV7(), ItemID: held.ID, OrgID: co, AuthorUserID: &subject, Kind: pipeline.NoteNote, Body: "z"})
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range []pipeline.Activity{
			{ID: uuid.NewV7(), ItemID: held.ID, OrgID: co, ActorUserID: &subject, Kind: pipeline.ActivityCreated},
			{ID: uuid.NewV7(), ItemID: held.ID, OrgID: co, ActorUserID: &colleague, Kind: pipeline.ActivityAssigned, RefID: &subject},
			{ID: uuid.NewV7(), ItemID: held.ID, OrgID: co, ActorUserID: &colleague, Kind: pipeline.ActivityNoteDeleted, RefID: &note.ID},
		} {
			if err := s.InsertActivity(ctx, a); err != nil {
				t.Fatal(err)
			}
		}
		items, _ := s.ItemsOf(ctx, subject)
		notes, _ := s.NotesBy(ctx, subject)
		acts, _ := s.ActivitiesBy(ctx, subject)
		if len(items) != 2 || len(notes) != 1 || len(acts) != 1 {
			t.Fatalf("subject's rows: %d items, %d notes, %d activities", len(items), len(notes), len(acts))
		}
		n, err := s.ClearUser(ctx, subject)
		if err != nil || n != 4 {
			t.Fatalf("ClearUser = %d, %v (two records, the actor and the assignment reference)", n, err)
		}
		if items, _ := s.ItemsOf(ctx, subject); len(items) != 0 {
			t.Fatalf("records still name the subject: %v", items)
		}
		if acts, _ := s.ActivitiesBy(ctx, subject); len(acts) != 0 {
			t.Fatalf("history still names the subject: %v", acts)
		}
		mineAfter, _ := s.GetItem(ctx, co, mine.ID)
		if mineAfter.CreatedBy != nil || mineAfter.AssigneeUserID == nil || *mineAfter.AssigneeUserID != colleague {
			t.Fatalf("the colleague's assignment changed: %+v", mineAfter)
		}
		colleagueActs, _ := s.ActivitiesBy(ctx, colleague)
		for _, a := range colleagueActs {
			switch a.Kind {
			case pipeline.ActivityAssigned:
				if a.RefID != nil {
					t.Fatalf("the assignment still names the subject: %+v", a)
				}
			case pipeline.ActivityNoteDeleted:
				if a.RefID == nil || *a.RefID != note.ID {
					t.Fatalf("a note reference was cleared: %+v", a)
				}
			}
		}
		if n, err := s.ClearUser(ctx, subject); err != nil || n != 0 {
			t.Fatalf("ClearUser again = %d, %v", n, err)
		}
	})

	t.Run("retention", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		co, by := w.company(t), w.user(t)
		old, recent := at.Add(-25*30*24*time.Hour), at.Add(-time.Hour)
		cutoff := at.Add(-24 * 30 * 24 * time.Hour)
		mk := func(closed bool, when time.Time) pipeline.Item {
			it := newItem(co, w.club(t), nil, by, when)
			if closed {
				it.Stage, it.ClosedAt = pipeline.StageWon, &when
			}
			if _, err := s.InsertItem(ctx, it); err != nil {
				t.Fatal(err)
			}
			return it
		}
		oldClosed, _, oldOpen, recentOpen := mk(true, old), mk(true, recent), mk(false, old), mk(false, recent)
		if _, err := s.InsertNote(ctx, pipeline.Note{ID: uuid.NewV7(), ItemID: oldClosed.ID, OrgID: co, AuthorUserID: &by, Kind: pipeline.NoteNote, Body: "eski"}); err != nil {
			t.Fatal(err)
		}
		if n, err := s.CountClosedBefore(ctx, cutoff); err != nil || n != 1 {
			t.Fatalf("CountClosedBefore = %d, %v", n, err)
		}
		if n, err := s.CountStaleBefore(ctx, cutoff); err != nil || n != 1 {
			t.Fatalf("CountStaleBefore = %d, %v", n, err)
		}
		if n, err := s.PurgeClosed(ctx, cutoff, 10); err != nil || n != 1 {
			t.Fatalf("PurgeClosed = %d, %v", n, err)
		}
		if n, err := s.PurgeStale(ctx, cutoff, 10); err != nil || n != 1 {
			t.Fatalf("PurgeStale = %d, %v", n, err)
		}
		for _, id := range []uuid.UUID{oldClosed.ID, oldOpen.ID} {
			if _, err := s.GetItem(ctx, co, id); !errors.Is(err, pipeline.ErrNotFound) {
				t.Fatalf("%s survived its retention: %v", id, err)
			}
		}
		if _, err := s.GetItem(ctx, co, recentOpen.ID); err != nil {
			t.Fatalf("a recent record went: %v", err)
		}
		if notes, _ := s.NotesBy(ctx, by); len(notes) != 0 {
			t.Fatalf("a purged record's note stayed: %v", notes)
		}
	})

	t.Run("links: an event's records, targets, assignees, snapshot, refs and due pairs", func(t *testing.T) {
		t.Parallel()
		s, w := newStore(t)
		ctx := t.Context()
		co, other, club, by, mate := w.company(t), w.company(t), w.club(t), w.user(t), w.user(t)
		ev := w.event(t, club)
		mk := func(company uuid.UUID, event *uuid.UUID, assignee *uuid.UUID, on *civil.Date) pipeline.Item {
			it := newItem(company, club, event, by, at)
			it.AssigneeUserID, it.NextStepOn = assignee, on
			got, err := s.InsertItem(ctx, it)
			if err != nil {
				t.Fatal(err)
			}
			return got
		}
		today := civil.Today(at)
		past := today.AddDays(-2)
		future := today.AddDays(5)
		a := mk(co, &ev, &by, &today)
		b := mk(other, &ev, &mate, &past)
		c := mk(co, nil, &by, &past)

		got, err := s.EventItems(ctx, ev)
		if err != nil || len(got) != 2 || !slices.ContainsFunc(got, func(i pipeline.Item) bool { return i.ID == a.ID }) ||
			!slices.ContainsFunc(got, func(i pipeline.Item) bool { return i.ID == b.ID }) {
			t.Fatalf("EventItems = %v, %v", got, err)
		}
		if it, err := s.LockEventItem(ctx, co, ev); err != nil || it.ID != a.ID {
			t.Fatalf("LockEventItem = %v, %v", it.ID, err)
		}
		if it, err := s.LockHostItem(ctx, co, club); err != nil || it.ID != c.ID {
			t.Fatalf("LockHostItem = %v, %v", it.ID, err)
		}
		if _, err := s.LockHostItem(ctx, other, club); !errors.Is(err, pipeline.ErrNotFound) {
			t.Fatalf("another company's club record = %v", err)
		}
		if _, err := s.LockEventItem(ctx, uuid.Nil(), ev); err == nil {
			t.Fatal("LockEventItem without the company")
		}
		mine, err := s.AssignedItems(ctx, co, by)
		if err != nil || len(mine) != 2 {
			t.Fatalf("AssignedItems = %d, %v", len(mine), err)
		}
		if theirs, _ := s.AssignedItems(ctx, co, mate); len(theirs) != 0 {
			t.Fatalf("another company's assignment leaked: %v", theirs)
		}

		// The snapshot moves the ETag, the editable columns stay.
		next := a
		title, starts := "Yeni başlık", at.Add(96*time.Hour)
		next.EventTitleSnapshot, next.EventStartsAtSnapshot, next.Stage = &title, &starts, pipeline.StageWon
		saved, err := s.SaveSnapshot(ctx, next)
		if err != nil {
			t.Fatal(err)
		}
		if *saved.EventTitleSnapshot != title || !saved.EventStartsAtSnapshot.Equal(starts) || saved.Stage != pipeline.StageInterested ||
			!saved.UpdatedAt.After(a.UpdatedAt) {
			t.Fatalf("SaveSnapshot = %+v", saved)
		}

		// History refs: the newest first, distinct; HasActivity by kind and ref.
		o1, o2 := uuid.NewV7(), uuid.NewV7()
		for _, ref := range []uuid.UUID{o1, o2, o1} {
			if err := s.InsertActivity(ctx, pipeline.Activity{ID: uuid.NewV7(), ItemID: c.ID, OrgID: co,
				Kind: pipeline.ActivityOrderPlaced, RefID: new(ref)}); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.InsertActivity(ctx, pipeline.Activity{ID: uuid.NewV7(), ItemID: a.ID, OrgID: co,
			Kind: pipeline.ActivityEventCancelled}); err != nil {
			t.Fatal(err)
		}
		refs, err := s.ActivityRefs(ctx, co, c.ID, pipeline.ActivityOrderPlaced, 10)
		if err != nil || len(refs) != 2 || !slices.Contains(refs, o1) || !slices.Contains(refs, o2) {
			t.Fatalf("ActivityRefs = %v, %v", refs, err)
		}
		if one, _ := s.ActivityRefs(ctx, co, c.ID, pipeline.ActivityOrderPlaced, 1); len(one) != 1 {
			t.Fatalf("ActivityRefs limit = %v", one)
		}
		for _, tc := range []struct {
			org, item uuid.UUID
			kind      pipeline.ActivityKind
			ref       *uuid.UUID
			want      bool
		}{
			{co, c.ID, pipeline.ActivityOrderPlaced, &o2, true},
			{co, c.ID, pipeline.ActivityOrderPlaced, new(uuid.NewV7()), false},
			{co, c.ID, pipeline.ActivityOrderCancelled, &o1, false},
			{co, a.ID, pipeline.ActivityEventCancelled, nil, true},
			{other, a.ID, pipeline.ActivityEventCancelled, nil, false},
		} {
			if got, err := s.HasActivity(ctx, tc.org, tc.item, tc.kind, tc.ref); err != nil || got != tc.want {
				t.Fatalf("HasActivity(%s, %v) = %v, %v", tc.kind, tc.ref, got, err)
			}
		}

		// Due pairs: open, assigned, due on or before the day; across companies, keyset paged.
		later := newItem(co, w.club(t), nil, by, at) // another club: one club-level record per club
		later.AssigneeUserID, later.NextStepOn = &mate, &future
		if _, err := s.InsertItem(ctx, later); err != nil { // future: not due
			t.Fatal(err)
		}
		pairs, err := s.DueAssignees(ctx, today, nil, 10)
		if err != nil {
			t.Fatal(err)
		}
		want := []pipeline.DuePair{{OrgID: co, UserID: by, Count: 2}, {OrgID: other, UserID: mate, Count: 1}}
		slices.SortFunc(want, func(x, y pipeline.DuePair) int { return compareID(x.OrgID, y.OrgID) })
		var mineDue []pipeline.DuePair
		for _, p := range pairs {
			if p.OrgID == co || p.OrgID == other {
				mineDue = append(mineDue, p)
			}
		}
		if !slices.Equal(mineDue, want) {
			t.Fatalf("DueAssignees = %v, want %v", mineDue, want)
		}
		if rest, _ := s.DueAssignees(ctx, today, &want[0], 10); slices.Contains(rest, want[0]) || !slices.Contains(rest, want[1]) {
			t.Fatalf("DueAssignees after %v = %v", want[0], rest)
		}
	})
}
