package pipeline

import (
	"context"
	"uuid"

	"koro/internal/platform/civil"
	"koro/internal/platform/db"
)

// The LinkStore of gormStore (BE-288).

// EventItems implements Store.
//
// cross-org: an event's records in every company (its cancellation,
// rescheduling or new title concerns them all; design §4.4).
func (s gormStore) EventItems(ctx context.Context, eventID uuid.UUID) ([]Item, error) {
	return s.items(ctx, "event items", `SELECT `+itemCols+` FROM pipeline_items WHERE event_id = @event ORDER BY id`,
		map[string]any{"event": eventID})
}

// LockEventItem implements Store.
func (s gormStore) LockEventItem(ctx context.Context, orgID, eventID uuid.UUID) (Item, error) {
	if orgID == uuid.Nil() {
		return Item{}, errMissingScope
	}
	return s.one(ctx, "lock event item", `SELECT `+itemCols+` FROM pipeline_items
		WHERE org_id = @org_id AND event_id = @event FOR UPDATE`, map[string]any{"org_id": orgID, "event": eventID})
}

// LockHostItem implements Store: the club-level record (pipeline_items_host_uq).
func (s gormStore) LockHostItem(ctx context.Context, orgID, hostOrgID uuid.UUID) (Item, error) {
	if orgID == uuid.Nil() {
		return Item{}, errMissingScope
	}
	return s.one(ctx, "lock host item", `SELECT `+itemCols+` FROM pipeline_items
		WHERE org_id = @org_id AND host_org_id = @host AND event_id IS NULL AND event_title_snapshot IS NULL FOR UPDATE`,
		map[string]any{"org_id": orgID, "host": hostOrgID})
}

// AssignedItems implements Store.
func (s gormStore) AssignedItems(ctx context.Context, orgID, userID uuid.UUID) ([]Item, error) {
	if orgID == uuid.Nil() {
		return nil, errMissingScope
	}
	return s.items(ctx, "assigned items", `SELECT `+itemCols+` FROM pipeline_items
		WHERE org_id = @org_id AND assignee_user_id = @user ORDER BY id`, map[string]any{"org_id": orgID, "user": userID})
}

// SaveSnapshot implements Store: a targeted update of the snapshot (06
// H-56); the touch trigger moves updated_at when it changed.
func (s gormStore) SaveSnapshot(ctx context.Context, it Item) (Item, error) {
	if it.OrgID == uuid.Nil() {
		return Item{}, errMissingScope
	}
	return s.one(ctx, "save snapshot", `UPDATE pipeline_items SET event_title_snapshot = @title, event_starts_at_snapshot = @starts
		WHERE id = @id AND org_id = @org_id
		RETURNING `+itemCols, map[string]any{
		"id": it.ID, "org_id": it.OrgID, "title": it.EventTitleSnapshot, "starts": it.EventStartsAtSnapshot,
	})
}

// HasActivity implements Store.
func (s gormStore) HasActivity(ctx context.Context, orgID, itemID uuid.UUID, kind ActivityKind, ref *uuid.UUID) (bool, error) {
	if orgID == uuid.Nil() {
		return false, errMissingScope
	}
	var found bool
	if err := db.Conn(ctx, s.orm).Raw(`SELECT EXISTS (SELECT 1 FROM pipeline_activities
		WHERE org_id = @org_id AND item_id = @item AND kind = @kind AND ( CAST( @ref AS uuid) IS NULL OR ref_id = @ref))`,
		map[string]any{"org_id": orgID, "item": itemID, "kind": string(kind), "ref": ref}).Scan(&found).Error; err != nil {
		return false, wrap("has activity", err)
	}
	return found, nil
}

// ActivityRefs implements Store.
func (s gormStore) ActivityRefs(ctx context.Context, orgID, itemID uuid.UUID, kind ActivityKind, limit int) ([]uuid.UUID, error) {
	if orgID == uuid.Nil() {
		return nil, errMissingScope
	}
	var out []uuid.UUID
	if err := db.Conn(ctx, s.orm).Raw(`SELECT ref_id FROM pipeline_activities
		WHERE org_id = @org_id AND item_id = @item AND kind = @kind AND ref_id IS NOT NULL
		GROUP BY ref_id ORDER BY max(created_at) DESC, ref_id DESC LIMIT @limit`,
		map[string]any{"org_id": orgID, "item": itemID, "kind": string(kind), "limit": limit}).Scan(&out).Error; err != nil {
		return nil, wrap("activity refs", err)
	}
	return out, nil
}

// DueAssignees implements Store.
//
// cross-org: the morning reminder reads every company's due steps (counts
// and IDs only; pipeline_items_due_idx).
func (s gormStore) DueAssignees(ctx context.Context, day civil.Date, after *DuePair, limit int) ([]DuePair, error) {
	args := map[string]any{"day": day, "limit": limit}
	cond := ""
	if after != nil {
		cond, args["after_org"], args["after_user"] = ` AND (org_id, assignee_user_id) > ( @after_org, @after_user)`, after.OrgID, after.UserID
	}
	var out []DuePair
	if err := db.Conn(ctx, s.orm).Raw(`SELECT org_id, assignee_user_id AS user_id, count(*) AS n FROM pipeline_items
		WHERE closed_at IS NULL AND assignee_user_id IS NOT NULL AND next_step_on IS NOT NULL AND next_step_on <= @day`+cond+`
		GROUP BY org_id, assignee_user_id ORDER BY org_id, assignee_user_id LIMIT @limit`, args).Scan(&out).Error; err != nil {
		return nil, wrap("due assignees", err)
	}
	return out, nil
}
