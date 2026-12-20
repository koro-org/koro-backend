package pipeline

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"
	"uuid"
)

// MemStore is the in-memory Store of service, wiring and authz matrix
// tests (05 §13.2). It keeps the database's rules that the service relies
// on: the two unique indexes, the org scope, the cascade of a record's
// notes and history, the trigger that moves updated_at only when an
// editable column changes. A row inserted with CreatedAt/UpdatedAt keeps
// them (fixtures with a known ETag); otherwise now stamps it.
type MemStore struct {
	mu    sync.Mutex
	now   func() time.Time
	items map[uuid.UUID]Item
	notes map[uuid.UUID]Note
	acts  map[uuid.UUID]Activity
}

var _ Store = (*MemStore)(nil)

// NewMemStore returns an empty store stamping rows with now.
func NewMemStore(now func() time.Time) *MemStore {
	return &MemStore{now: now, items: map[uuid.UUID]Item{}, notes: map[uuid.UUID]Note{}, acts: map[uuid.UUID]Activity{}}
}

// stamp is the database clock: microseconds, UTC.
func (m *MemStore) stamp() time.Time { return m.now().UTC().Truncate(time.Microsecond) }

// InsertItem implements Store.
func (m *MemStore) InsertItem(_ context.Context, it Item) (Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if it.OrgID == uuid.Nil() {
		return Item{}, errMissingScope
	}
	if _, dup := m.items[it.ID]; dup {
		return Item{}, ErrItemExists
	}
	for _, o := range m.items {
		if o.OrgID != it.OrgID {
			continue
		}
		if it.EventID != nil && o.EventID != nil && *o.EventID == *it.EventID {
			return Item{}, ErrItemExists
		}
		if it.EventID == nil && it.EventTitleSnapshot == nil && o.EventID == nil && o.EventTitleSnapshot == nil &&
			o.HostOrgID == it.HostOrgID {
			return Item{}, ErrItemExists
		}
	}
	if it.Stage == "" {
		it.Stage = StageInterested
	}
	now := m.stamp()
	if it.CreatedAt.IsZero() {
		it.CreatedAt = now
	}
	if it.UpdatedAt.IsZero() {
		it.UpdatedAt = it.CreatedAt
	}
	if it.LastActivityAt.IsZero() {
		it.LastActivityAt = now
	}
	m.items[it.ID] = cloneItem(it)
	return cloneItem(it), nil
}

// GetItem implements Store.
func (m *MemStore) GetItem(_ context.Context, orgID, id uuid.UUID) (Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.item(orgID, id)
}

func (m *MemStore) item(orgID, id uuid.UUID) (Item, error) {
	if orgID == uuid.Nil() {
		return Item{}, errMissingScope
	}
	it, ok := m.items[id]
	if !ok || it.OrgID != orgID {
		return Item{}, ErrNotFound
	}
	return cloneItem(it), nil
}

// LockItem implements Store (no locking in memory).
func (m *MemStore) LockItem(ctx context.Context, orgID, id uuid.UUID) (Item, error) {
	return m.GetItem(ctx, orgID, id)
}

// SaveItem implements Store.
func (m *MemStore) SaveItem(_ context.Context, it Item) (Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, err := m.item(it.OrgID, it.ID)
	if err != nil {
		return Item{}, err
	}
	next := cur
	next.Stage, next.LostReason, next.ClosedAt = it.Stage, it.LostReason, it.ClosedAt
	next.AssigneeUserID, next.NextStep, next.NextStepOn = it.AssigneeUserID, it.NextStep, it.NextStepOn
	next.LastActivityAt = it.LastActivityAt
	if editableChanged(cur, next) {
		next.UpdatedAt = m.stamp()
	}
	m.items[it.ID] = cloneItem(next)
	return cloneItem(next), nil
}

// TouchItem implements Store.
func (m *MemStore) TouchItem(_ context.Context, orgID, id uuid.UUID, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, err := m.item(orgID, id)
	if err != nil {
		return err
	}
	cur.LastActivityAt = at
	m.items[id] = cur
	return nil
}

// RemoveItem implements Store.
func (m *MemStore) RemoveItem(_ context.Context, orgID, id uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.item(orgID, id); err != nil {
		return err
	}
	m.removeItems(func(it Item) bool { return it.ID == id })
	return nil
}

// removeItems deletes the items match keeps, with their notes and history
// (CASCADE), and returns how many went.
func (m *MemStore) removeItems(match func(Item) bool) int {
	n := 0
	for id, it := range m.items {
		if !match(it) {
			continue
		}
		delete(m.items, id)
		n++
		for nid, note := range m.notes {
			if note.ItemID == id {
				delete(m.notes, nid)
			}
		}
		for aid, a := range m.acts {
			if a.ItemID == id {
				delete(m.acts, aid)
			}
		}
	}
	return n
}

// ListItems implements Store.
func (m *MemStore) ListItems(_ context.Context, orgID uuid.UUID, q ItemQuery) ([]Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if orgID == uuid.Nil() {
		return nil, errMissingScope
	}
	sort := q.Sort
	if !sort.Valid() {
		sort = SortLastActivity
	}
	var out []Item
	for _, it := range m.items {
		if it.OrgID != orgID || !matches(it, q.ItemFilter) {
			continue
		}
		if len(q.Stages) > 0 && !slices.Contains(q.Stages, it.Stage) {
			continue
		}
		if q.After != nil && compareKeys(KeyOf(it, sort), *q.After, sort) <= 0 {
			continue
		}
		out = append(out, cloneItem(it))
	}
	slices.SortFunc(out, func(a, b Item) int { return compareKeys(KeyOf(a, sort), KeyOf(b, sort), sort) })
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

// compareKeys orders two positions of sort s: negative when a lists first.
func compareKeys(a, b ItemKey, s Sort) int {
	switch s {
	case SortNextStepOn:
		if c := a.Day.Compare(b.Day); c != 0 {
			return c
		}
		return cmp.Compare(a.ID.String(), b.ID.String())
	case SortEventStartsAt:
		if c := a.At.Compare(b.At); c != 0 {
			return c
		}
		return cmp.Compare(a.ID.String(), b.ID.String())
	default:
		if c := b.At.Compare(a.At); c != 0 {
			return c
		}
		return cmp.Compare(b.ID.String(), a.ID.String())
	}
}

// matches applies f but its stages.
func matches(it Item, f ItemFilter) bool {
	switch {
	case f.HostOrgID != nil && it.HostOrgID != *f.HostOrgID:
		return false
	case f.EventID != nil && (it.EventID == nil || *it.EventID != *f.EventID):
		return false
	case f.EventIDs != nil && (it.EventID == nil || !slices.Contains(f.EventIDs, *it.EventID)):
		return false
	case f.Assignee != nil && f.Assignee.None && it.AssigneeUserID != nil:
		return false
	case f.Assignee != nil && f.Assignee.OrNone && it.AssigneeUserID != nil && *it.AssigneeUserID != f.Assignee.UserID:
		return false
	case f.Assignee != nil && !f.Assignee.None && !f.Assignee.OrNone &&
		(it.AssigneeUserID == nil || *it.AssigneeUserID != f.Assignee.UserID):
		return false
	}
	if f.DueBy != nil || f.DueBefore != nil {
		if it.ClosedAt != nil || it.NextStepOn == nil {
			return false
		}
		if f.DueBy != nil && it.NextStepOn.After(*f.DueBy) {
			return false
		}
		if f.DueBefore != nil && !it.NextStepOn.Before(*f.DueBefore) {
			return false
		}
	}
	return true
}

// CountItemsByStage implements Store.
func (m *MemStore) CountItemsByStage(_ context.Context, orgID uuid.UUID, f ItemFilter) (map[Stage]int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if orgID == uuid.Nil() {
		return nil, errMissingScope
	}
	out := map[Stage]int{}
	for _, it := range m.items {
		if it.OrgID == orgID && matches(it, f) {
			out[it.Stage]++
		}
	}
	return out, nil
}

// CountClosedBefore implements Store.
func (m *MemStore) CountClosedBefore(_ context.Context, cutoff time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.count(func(it Item) bool { return closedBefore(it, cutoff) }), nil
}

// PurgeClosed implements Store.
func (m *MemStore) PurgeClosed(_ context.Context, cutoff time.Time, limit int) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.purge(func(it Item) bool { return closedBefore(it, cutoff) }, limit), nil
}

// CountStaleBefore implements Store.
func (m *MemStore) CountStaleBefore(_ context.Context, cutoff time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.count(func(it Item) bool { return staleBefore(it, cutoff) }), nil
}

// PurgeStale implements Store.
func (m *MemStore) PurgeStale(_ context.Context, cutoff time.Time, limit int) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.purge(func(it Item) bool { return staleBefore(it, cutoff) }, limit), nil
}

func closedBefore(it Item, cutoff time.Time) bool {
	return it.ClosedAt != nil && it.ClosedAt.Before(cutoff)
}

func staleBefore(it Item, cutoff time.Time) bool {
	return it.ClosedAt == nil && it.LastActivityAt.Before(cutoff)
}

func (m *MemStore) count(match func(Item) bool) int {
	n := 0
	for _, it := range m.items {
		if match(it) {
			n++
		}
	}
	return n
}

// purge deletes the oldest limit records match keeps (by last activity).
func (m *MemStore) purge(match func(Item) bool, limit int) int {
	var ids []Item
	for _, it := range m.items {
		if match(it) {
			ids = append(ids, it)
		}
	}
	slices.SortFunc(ids, func(a, b Item) int { return a.LastActivityAt.Compare(b.LastActivityAt) })
	if limit > 0 && len(ids) > limit {
		ids = ids[:limit]
	}
	gone := map[uuid.UUID]bool{}
	for _, it := range ids {
		gone[it.ID] = true
	}
	return m.removeItems(func(it Item) bool { return gone[it.ID] })
}

// InsertNote implements Store.
func (m *MemStore) InsertNote(_ context.Context, n Note) (Note, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	it, ok := m.items[n.ItemID]
	if !ok || it.OrgID != n.OrgID {
		return Note{}, ErrNotFound
	}
	if n.CreatedAt.IsZero() {
		n.CreatedAt = m.stamp()
	}
	m.notes[n.ID] = cloneNote(n)
	return cloneNote(n), nil
}

// GetNote implements Store.
func (m *MemStore) GetNote(_ context.Context, orgID, itemID, noteID uuid.UUID) (Note, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if orgID == uuid.Nil() {
		return Note{}, errMissingScope
	}
	n, ok := m.notes[noteID]
	if !ok || n.OrgID != orgID || n.ItemID != itemID {
		return Note{}, ErrNotFound
	}
	return cloneNote(n), nil
}

// RemoveNote implements Store.
func (m *MemStore) RemoveNote(_ context.Context, orgID, noteID uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if orgID == uuid.Nil() {
		return errMissingScope
	}
	n, ok := m.notes[noteID]
	if !ok || n.OrgID != orgID {
		return ErrNotFound
	}
	delete(m.notes, noteID)
	return nil
}

// InsertActivity implements Store.
func (m *MemStore) InsertActivity(_ context.Context, a Activity) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	it, ok := m.items[a.ItemID]
	if !ok || it.OrgID != a.OrgID {
		return ErrNotFound
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = m.stamp()
	}
	m.acts[a.ID] = cloneActivity(a)
	return nil
}

// Timeline implements Store.
func (m *MemStore) Timeline(_ context.Context, orgID, itemID uuid.UUID, after *EntryKey, limit int) ([]Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if orgID == uuid.Nil() {
		return nil, errMissingScope
	}
	var out []Entry
	for _, n := range m.notes {
		if n.OrgID == orgID && n.ItemID == itemID {
			out = append(out, noteEntry(cloneNote(n)))
		}
	}
	for _, a := range m.acts {
		if a.OrgID == orgID && a.ItemID == itemID && a.Kind != ActivityNoteAdded {
			out = append(out, activityEntry(cloneActivity(a)))
		}
	}
	newestFirst := func(a, b Entry) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(b.ID.String(), a.ID.String())
	}
	slices.SortFunc(out, newestFirst)
	if after != nil {
		out = slices.DeleteFunc(out, func(e Entry) bool {
			return newestFirst(e, Entry{CreatedAt: after.At, ID: after.ID}) <= 0
		})
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ItemsOf implements Store.
func (m *MemStore) ItemsOf(_ context.Context, userID uuid.UUID) ([]Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Item
	for _, it := range m.items {
		if sameUser(it.CreatedBy, userID) || sameUser(it.AssigneeUserID, userID) {
			out = append(out, cloneItem(it))
		}
	}
	slices.SortFunc(out, func(a, b Item) int { return cmp.Compare(a.ID.String(), b.ID.String()) })
	return out, nil
}

// NotesBy implements Store.
func (m *MemStore) NotesBy(_ context.Context, userID uuid.UUID) ([]Note, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Note
	for _, n := range m.notes {
		if sameUser(n.AuthorUserID, userID) {
			out = append(out, cloneNote(n))
		}
	}
	slices.SortFunc(out, func(a, b Note) int { return cmp.Compare(a.ID.String(), b.ID.String()) })
	return out, nil
}

// ActivitiesBy implements Store.
func (m *MemStore) ActivitiesBy(_ context.Context, userID uuid.UUID) ([]Activity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Activity
	for _, a := range m.acts {
		if sameUser(a.ActorUserID, userID) {
			out = append(out, cloneActivity(a))
		}
	}
	slices.SortFunc(out, func(a, b Activity) int { return cmp.Compare(a.ID.String(), b.ID.String()) })
	return out, nil
}

// ClearUser implements Store.
func (m *MemStore) ClearUser(_ context.Context, userID uuid.UUID) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for id, it := range m.items {
		next := it
		if sameUser(next.AssigneeUserID, userID) {
			next.AssigneeUserID = nil
		}
		if sameUser(next.CreatedBy, userID) {
			next.CreatedBy = nil
		}
		if next.AssigneeUserID != it.AssigneeUserID || next.CreatedBy != it.CreatedBy {
			if editableChanged(it, next) {
				next.UpdatedAt = m.stamp()
			}
			m.items[id] = next
			n++
		}
	}
	for id, a := range m.acts {
		next, changed := a, false
		if sameUser(a.ActorUserID, userID) {
			next.ActorUserID, changed = nil, true
		}
		if userRef(a.Kind) && sameUser(a.RefID, userID) {
			next.RefID, changed = nil, true
		}
		if changed {
			m.acts[id] = next
			n++
		}
	}
	return n, nil
}

// userRef reports the history kinds whose ref_id is a user.
func userRef(k ActivityKind) bool {
	return k == ActivityAssigned || k == ActivityUnassigned || k == ActivityAssigneeLeft
}

func sameUser(p *uuid.UUID, id uuid.UUID) bool { return p != nil && *p == id }

// editableChanged reports whether the columns of the touch trigger's WHEN
// clause differ (000222).
func editableChanged(a, b Item) bool {
	return a.Stage != b.Stage || !eqPtr(a.LostReason, b.LostReason) || !eqTime(a.ClosedAt, b.ClosedAt) ||
		!eqPtr(a.AssigneeUserID, b.AssigneeUserID) || !eqPtr(a.NextStep, b.NextStep) || !eqPtr(a.NextStepOn, b.NextStepOn) ||
		!eqPtr(a.EventID, b.EventID) || !eqPtr(a.EventTitleSnapshot, b.EventTitleSnapshot) ||
		!eqTime(a.EventStartsAtSnapshot, b.EventStartsAtSnapshot) || !eqPtr(a.CreatedBy, b.CreatedBy)
}

func eqPtr[T comparable](a, b *T) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

func eqTime(a, b *time.Time) bool { return (a == nil) == (b == nil) && (a == nil || a.Equal(*b)) }

func cloneItem(it Item) Item {
	it.EventID, it.EventTitleSnapshot, it.EventStartsAtSnapshot = clonePtr(it.EventID), clonePtr(it.EventTitleSnapshot), clonePtr(it.EventStartsAtSnapshot)
	it.LostReason, it.ClosedAt, it.AssigneeUserID = clonePtr(it.LostReason), clonePtr(it.ClosedAt), clonePtr(it.AssigneeUserID)
	it.NextStep, it.NextStepOn, it.CreatedBy = clonePtr(it.NextStep), clonePtr(it.NextStepOn), clonePtr(it.CreatedBy)
	return it
}

func cloneNote(n Note) Note {
	n.AuthorUserID, n.OccurredOn = clonePtr(n.AuthorUserID), clonePtr(n.OccurredOn)
	return n
}

func cloneActivity(a Activity) Activity {
	a.ActorUserID, a.FromValue, a.ToValue, a.RefID = clonePtr(a.ActorUserID), clonePtr(a.FromValue), clonePtr(a.ToValue), clonePtr(a.RefID)
	return a
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// noteEntry and activityEntry are the timeline lines of the two tables.
func noteEntry(n Note) Entry {
	return Entry{Type: EntryNote, ID: n.ID, Kind: string(n.Kind), Body: n.Body, OccurredOn: n.OccurredOn,
		ActorUserID: n.AuthorUserID, CreatedAt: n.CreatedAt}
}

func activityEntry(a Activity) Entry {
	return Entry{Type: EntryActivity, ID: a.ID, Kind: string(a.Kind), FromValue: a.FromValue, ToValue: a.ToValue,
		RefID: a.RefID, ActorUserID: a.ActorUserID, CreatedAt: a.CreatedAt}
}
