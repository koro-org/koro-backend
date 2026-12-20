package pipeline

import (
	"cmp"
	"context"
	"slices"
	"uuid"

	"koro/internal/platform/civil"
)

// The LinkStore of MemStore (BE-288).

// EventItems implements Store.
func (m *MemStore) EventItems(_ context.Context, eventID uuid.UUID) ([]Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Item
	for _, it := range m.items {
		if it.EventID != nil && *it.EventID == eventID {
			out = append(out, cloneItem(it))
		}
	}
	slices.SortFunc(out, func(a, b Item) int { return cmp.Compare(a.ID.String(), b.ID.String()) })
	return out, nil
}

// LockEventItem implements Store (no locking in memory).
func (m *MemStore) LockEventItem(_ context.Context, orgID, eventID uuid.UUID) (Item, error) {
	return m.find(orgID, func(it Item) bool { return it.EventID != nil && *it.EventID == eventID })
}

// LockHostItem implements Store (no locking in memory).
func (m *MemStore) LockHostItem(_ context.Context, orgID, hostOrgID uuid.UUID) (Item, error) {
	return m.find(orgID, func(it Item) bool {
		return it.EventID == nil && it.EventTitleSnapshot == nil && it.HostOrgID == hostOrgID
	})
}

func (m *MemStore) find(orgID uuid.UUID, match func(Item) bool) (Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if orgID == uuid.Nil() {
		return Item{}, errMissingScope
	}
	for _, it := range m.items {
		if it.OrgID == orgID && match(it) {
			return cloneItem(it), nil
		}
	}
	return Item{}, ErrNotFound
}

// AssignedItems implements Store.
func (m *MemStore) AssignedItems(_ context.Context, orgID, userID uuid.UUID) ([]Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if orgID == uuid.Nil() {
		return nil, errMissingScope
	}
	var out []Item
	for _, it := range m.items {
		if it.OrgID == orgID && sameUser(it.AssigneeUserID, userID) {
			out = append(out, cloneItem(it))
		}
	}
	slices.SortFunc(out, func(a, b Item) int { return cmp.Compare(a.ID.String(), b.ID.String()) })
	return out, nil
}

// SaveSnapshot implements Store.
func (m *MemStore) SaveSnapshot(_ context.Context, it Item) (Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, err := m.item(it.OrgID, it.ID)
	if err != nil {
		return Item{}, err
	}
	next := cur
	next.EventTitleSnapshot, next.EventStartsAtSnapshot = clonePtr(it.EventTitleSnapshot), clonePtr(it.EventStartsAtSnapshot)
	if editableChanged(cur, next) {
		next.UpdatedAt = m.stamp()
	}
	m.items[it.ID] = cloneItem(next)
	return cloneItem(next), nil
}

// HasActivity implements Store.
func (m *MemStore) HasActivity(_ context.Context, orgID, itemID uuid.UUID, kind ActivityKind, ref *uuid.UUID) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if orgID == uuid.Nil() {
		return false, errMissingScope
	}
	for _, a := range m.acts {
		if a.OrgID == orgID && a.ItemID == itemID && a.Kind == kind && (ref == nil || eqPtr(a.RefID, ref)) {
			return true, nil
		}
	}
	return false, nil
}

// ActivityRefs implements Store.
func (m *MemStore) ActivityRefs(_ context.Context, orgID, itemID uuid.UUID, kind ActivityKind, limit int) ([]uuid.UUID, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if orgID == uuid.Nil() {
		return nil, errMissingScope
	}
	var rows []Activity
	for _, a := range m.acts {
		if a.OrgID == orgID && a.ItemID == itemID && a.Kind == kind && a.RefID != nil {
			rows = append(rows, a)
		}
	}
	slices.SortFunc(rows, func(a, b Activity) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(b.ID.String(), a.ID.String())
	})
	var out []uuid.UUID
	for _, a := range rows {
		if !slices.Contains(out, *a.RefID) {
			out = append(out, *a.RefID)
		}
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

// DueAssignees implements Store.
func (m *MemStore) DueAssignees(_ context.Context, day civil.Date, after *DuePair, limit int) ([]DuePair, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	counts := map[[2]uuid.UUID]int{}
	for _, it := range m.items {
		if it.ClosedAt != nil || it.AssigneeUserID == nil || it.NextStepOn == nil || it.NextStepOn.After(day) {
			continue
		}
		counts[[2]uuid.UUID{it.OrgID, *it.AssigneeUserID}]++
	}
	out := make([]DuePair, 0, len(counts))
	for k, n := range counts {
		p := DuePair{OrgID: k[0], UserID: k[1], Count: n}
		if after != nil && comparePairs(p, *after) <= 0 {
			continue
		}
		out = append(out, p)
	}
	slices.SortFunc(out, comparePairs)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// comparePairs orders pairs by company then user, as uuid columns sort in
// PostgreSQL (bytewise, which is the canonical text's order).
func comparePairs(a, b DuePair) int {
	if c := cmp.Compare(a.OrgID.String(), b.OrgID.String()); c != 0 {
		return c
	}
	return cmp.Compare(a.UserID.String(), b.UserID.String())
}
