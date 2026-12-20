package pipeline

import (
	"context"
	"fmt"
	"strings"
	"time"
	"uuid"

	"gorm.io/gorm"

	"koro/internal/platform/civil"
	"koro/internal/platform/db"
)

// gormStore is the PostgreSQL Store (000222_create_pipeline).
type gormStore struct{ orm *gorm.DB }

// NewGormStore returns the GORM-backed Store.
func NewGormStore(orm *gorm.DB) Store { return gormStore{orm: orm} }

// constraints maps the named constraints of 000222 to the module's errors
// (the unique indexes: one record per event, one club-level record per
// counterpart).
var constraints = db.Constraints{
	"pipeline_items_event_uq": ErrItemExists,
	"pipeline_items_host_uq":  ErrItemExists,
}

func wrap(op string, err error) error {
	return fmt.Errorf("pipeline: %s: %w", op, constraints.Translate(err))
}

const itemCols = `id, org_id, host_org_id, host_org_kind, event_id, event_title_snapshot, event_starts_at_snapshot, stage,
	lost_reason, closed_at, assignee_user_id, next_step, next_step_on, created_by, last_activity_at, created_at, updated_at`

const noteCols = `id, item_id, org_id, author_user_id, kind, body, occurred_on, created_at`

const activityCols = `id, item_id, org_id, actor_user_id, kind, from_value, to_value, ref_id, created_at`

// items runs a record query.
//
// cross-org: an executor; every caller writes its own scope into sql.
func (s gormStore) items(ctx context.Context, op, sql string, args map[string]any) ([]Item, error) {
	var out []Item
	if err := db.Conn(ctx, s.orm).Raw(sql, args).Scan(&out).Error; err != nil {
		return nil, wrap(op, err)
	}
	return out, nil
}

// one runs a record query expecting one row (ErrNotFound without).
//
// cross-org: an executor; every caller writes its own scope into sql.
func (s gormStore) one(ctx context.Context, op, sql string, args map[string]any) (Item, error) {
	rows, err := s.items(ctx, op, sql, args)
	switch {
	case err != nil:
		return Item{}, err
	case len(rows) == 0:
		return Item{}, ErrNotFound
	}
	return rows[0], nil
}

// exec runs a write and returns the rows it touched.
//
// cross-org: an executor; every caller writes its own scope into sql.
func (s gormStore) exec(ctx context.Context, op, sql string, args map[string]any) (int, error) {
	res := db.Conn(ctx, s.orm).Exec(sql, args)
	if res.Error != nil {
		return 0, wrap(op, res.Error)
	}
	return int(res.RowsAffected), nil
}

func optText[T ~string](p *T) *string {
	if p == nil {
		return nil
	}
	v := string(*p)
	return &v
}

// InsertItem implements Store. created_at and updated_at come from the
// column defaults (02 §0.1).
//
// cross-org: org_id is the row's own scope (the path's company; the
// composite FK binds it to a company org).
func (s gormStore) InsertItem(ctx context.Context, it Item) (Item, error) {
	if it.OrgID == uuid.Nil() {
		return Item{}, errMissingScope
	}
	if it.Stage == "" {
		it.Stage = StageInterested
	}
	return s.one(ctx, "insert item", `INSERT INTO pipeline_items
		(id, org_id, host_org_id, host_org_kind, event_id, event_title_snapshot, event_starts_at_snapshot, stage, lost_reason,
		 closed_at, assignee_user_id, next_step, next_step_on, created_by, last_activity_at)
		VALUES ( @id, @org_id, @host, @host_kind, @event, @title, @starts, @stage, @lost, @closed, @assignee, @next_step,
		 @next_on, @created_by, @activity)
		RETURNING `+itemCols, map[string]any{
		"id": it.ID, "org_id": it.OrgID, "host": it.HostOrgID, "host_kind": string(it.HostOrgKind), "event": it.EventID,
		"title": it.EventTitleSnapshot, "starts": it.EventStartsAtSnapshot, "stage": string(it.Stage),
		"lost": optText(it.LostReason), "closed": it.ClosedAt, "assignee": it.AssigneeUserID, "next_step": it.NextStep,
		"next_on": it.NextStepOn, "created_by": it.CreatedBy, "activity": it.LastActivityAt,
	})
}

// GetItem implements Store.
func (s gormStore) GetItem(ctx context.Context, orgID, id uuid.UUID) (Item, error) {
	if orgID == uuid.Nil() {
		return Item{}, errMissingScope
	}
	return s.one(ctx, "get item", `SELECT `+itemCols+` FROM pipeline_items WHERE id = @id AND org_id = @org_id`,
		map[string]any{"id": id, "org_id": orgID})
}

// LockItem implements Store.
func (s gormStore) LockItem(ctx context.Context, orgID, id uuid.UUID) (Item, error) {
	if orgID == uuid.Nil() {
		return Item{}, errMissingScope
	}
	return s.one(ctx, "lock item", `SELECT `+itemCols+` FROM pipeline_items WHERE id = @id AND org_id = @org_id FOR UPDATE`,
		map[string]any{"id": id, "org_id": orgID})
}

// SaveItem implements Store: a targeted update of the editable columns
// (06 H-56: no Save of the frozen ones); the trigger moves updated_at when
// one of them changed.
func (s gormStore) SaveItem(ctx context.Context, it Item) (Item, error) {
	if it.OrgID == uuid.Nil() {
		return Item{}, errMissingScope
	}
	return s.one(ctx, "save item", `UPDATE pipeline_items SET stage = @stage, lost_reason = @lost, closed_at = @closed,
		assignee_user_id = @assignee, next_step = @next_step, next_step_on = @next_on, last_activity_at = @activity
		WHERE id = @id AND org_id = @org_id
		RETURNING `+itemCols, map[string]any{
		"id": it.ID, "org_id": it.OrgID, "stage": string(it.Stage), "lost": optText(it.LostReason), "closed": it.ClosedAt,
		"assignee": it.AssigneeUserID, "next_step": it.NextStep, "next_on": it.NextStepOn, "activity": it.LastActivityAt,
	})
}

// TouchItem implements Store.
func (s gormStore) TouchItem(ctx context.Context, orgID, id uuid.UUID, at time.Time) error {
	if orgID == uuid.Nil() {
		return errMissingScope
	}
	n, err := s.exec(ctx, "touch item", `UPDATE pipeline_items SET last_activity_at = @at WHERE id = @id AND org_id = @org_id`,
		map[string]any{"id": id, "org_id": orgID, "at": at})
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

// RemoveItem implements Store.
func (s gormStore) RemoveItem(ctx context.Context, orgID, id uuid.UUID) error {
	if orgID == uuid.Nil() {
		return errMissingScope
	}
	n, err := s.exec(ctx, "remove item", `DELETE FROM pipeline_items WHERE id = @id AND org_id = @org_id`,
		map[string]any{"id": id, "org_id": orgID})
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

// filterSQL renders f (stages included when withStages) as AND-ed
// conditions over pipeline_items, with their arguments added to args.
func filterSQL(f ItemFilter, withStages bool, args map[string]any) string {
	var w []string
	if withStages && len(f.Stages) > 0 {
		st := make([]string, len(f.Stages))
		for i, v := range f.Stages {
			st[i] = string(v)
		}
		w, args["stages"] = append(w, `stage IN @stages`), st
	}
	if f.Assignee != nil {
		switch {
		case f.Assignee.None:
			w = append(w, `assignee_user_id IS NULL`)
		case f.Assignee.OrNone:
			w, args["assignee"] = append(w, `(assignee_user_id = @assignee OR assignee_user_id IS NULL)`), f.Assignee.UserID
		default:
			w, args["assignee"] = append(w, `assignee_user_id = @assignee`), f.Assignee.UserID
		}
	}
	if f.HostOrgID != nil {
		w, args["host"] = append(w, `host_org_id = @host`), *f.HostOrgID
	}
	if f.EventID != nil {
		w, args["event"] = append(w, `event_id = @event`), *f.EventID
	}
	if f.EventIDs != nil {
		w, args["event_ids"] = append(w, `event_id = ANY( @event_ids)`), db.UUIDArray(f.EventIDs)
	}
	if f.DueBy != nil || f.DueBefore != nil {
		w = append(w, `closed_at IS NULL AND next_step_on IS NOT NULL`)
	}
	if f.DueBy != nil {
		w, args["due_by"] = append(w, `next_step_on <= @due_by`), *f.DueBy
	}
	if f.DueBefore != nil {
		w, args["due_before"] = append(w, `next_step_on < @due_before`), *f.DueBefore
	}
	if len(w) == 0 {
		return ""
	}
	return " AND " + strings.Join(w, " AND ")
}

// The sort expressions of ListItems: the ascending keys put a record
// without the value last (the sentinels of KeyOf).
const (
	nextStepKey    = `COALESCE(next_step_on, DATE '9999-12-31')`
	eventStartsKey = `COALESCE(event_starts_at_snapshot, TIMESTAMPTZ '9999-12-31 00:00:00+00')`
)

// ListItems implements Store.
//
// GORM ends a named parameter only at a space, a comma, a parenthesis, a
// quote or a semicolon: "@after_id::uuid" would reach PostgreSQL as the
// prefix operator @ on a column "after_id", so the keyset cursors (here
// and in Timeline) are typed with CAST( @name AS type).
func (s gormStore) ListItems(ctx context.Context, orgID uuid.UUID, q ItemQuery) ([]Item, error) {
	if orgID == uuid.Nil() {
		return nil, errMissingScope
	}
	args := map[string]any{"org_id": orgID, "limit": q.Limit}
	where := `org_id = @org_id` + filterSQL(q.ItemFilter, true, args)
	var order string
	switch q.Sort {
	case SortNextStepOn:
		order = nextStepKey + ` ASC, id ASC`
		if q.After != nil {
			where += ` AND (` + nextStepKey + `, id) > (CAST( @after_day AS date), CAST( @after_id AS uuid))`
			args["after_day"], args["after_id"] = q.After.Day, q.After.ID
		}
	case SortEventStartsAt:
		order = eventStartsKey + ` ASC, id ASC`
		if q.After != nil {
			where += ` AND (` + eventStartsKey + `, id) > (CAST( @after_at AS timestamptz), CAST( @after_id AS uuid))`
			args["after_at"], args["after_id"] = q.After.At, q.After.ID
		}
	default:
		order = `last_activity_at DESC, id DESC`
		if q.After != nil {
			where += ` AND (last_activity_at, id) < (CAST( @after_at AS timestamptz), CAST( @after_id AS uuid))`
			args["after_at"], args["after_id"] = q.After.At, q.After.ID
		}
	}
	return s.items(ctx, "list items", `SELECT `+itemCols+` FROM pipeline_items WHERE `+where+` ORDER BY `+order+` LIMIT @limit`, args)
}

// CountItemsByStage implements Store.
func (s gormStore) CountItemsByStage(ctx context.Context, orgID uuid.UUID, f ItemFilter) (map[Stage]int, error) {
	if orgID == uuid.Nil() {
		return nil, errMissingScope
	}
	args := map[string]any{"org_id": orgID}
	var rows []struct {
		Stage Stage `gorm:"column:stage"`
		N     int   `gorm:"column:n"`
	}
	if err := db.Conn(ctx, s.orm).Raw(`SELECT stage, count(*) AS n FROM pipeline_items WHERE org_id = @org_id`+
		filterSQL(f, false, args)+` GROUP BY stage`, args).Scan(&rows).Error; err != nil {
		return nil, wrap("count items", err)
	}
	out := make(map[Stage]int, len(rows))
	for _, r := range rows {
		out[r.Stage] = r.N
	}
	return out, nil
}

// CountClosedBefore implements Store.
//
// cross-org: the retention of every company's records (kvkk.retention_sweep).
func (s gormStore) CountClosedBefore(ctx context.Context, cutoff time.Time) (int, error) {
	return s.count(ctx, "count closed", `closed_at IS NOT NULL AND closed_at < @cutoff`, cutoff)
}

// CountStaleBefore implements Store.
//
// cross-org: the retention of every company's records (kvkk.retention_sweep).
func (s gormStore) CountStaleBefore(ctx context.Context, cutoff time.Time) (int, error) {
	return s.count(ctx, "count stale", `closed_at IS NULL AND last_activity_at < @cutoff`, cutoff)
}

// count counts the records cond keeps.
//
// cross-org: the retention's executor.
func (s gormStore) count(ctx context.Context, op, cond string, cutoff time.Time) (int, error) {
	var n int64
	if err := db.Conn(ctx, s.orm).Raw(`SELECT count(*) FROM pipeline_items WHERE `+cond,
		map[string]any{"cutoff": cutoff}).Scan(&n).Error; err != nil {
		return 0, wrap(op, err)
	}
	return int(n), nil
}

// PurgeClosed implements Store: the oldest closings first.
//
// cross-org: the retention of every company's records (kvkk.retention_sweep).
func (s gormStore) PurgeClosed(ctx context.Context, cutoff time.Time, limit int) (int, error) {
	return s.exec(ctx, "purge closed", `DELETE FROM pipeline_items WHERE id IN (
		SELECT id FROM pipeline_items WHERE closed_at IS NOT NULL AND closed_at < @cutoff
		ORDER BY closed_at, id LIMIT @limit FOR UPDATE SKIP LOCKED)`, map[string]any{"cutoff": cutoff, "limit": limit})
}

// PurgeStale implements Store: the longest silent first.
//
// cross-org: the retention of every company's records (kvkk.retention_sweep).
func (s gormStore) PurgeStale(ctx context.Context, cutoff time.Time, limit int) (int, error) {
	return s.exec(ctx, "purge stale", `DELETE FROM pipeline_items WHERE id IN (
		SELECT id FROM pipeline_items WHERE closed_at IS NULL AND last_activity_at < @cutoff
		ORDER BY last_activity_at, id LIMIT @limit FOR UPDATE SKIP LOCKED)`, map[string]any{"cutoff": cutoff, "limit": limit})
}

// InsertNote implements Store. org_id is the record's (06 H-38): the row
// is written only when the record belongs to the note's company.
func (s gormStore) InsertNote(ctx context.Context, n Note) (Note, error) {
	if n.OrgID == uuid.Nil() {
		return Note{}, errMissingScope
	}
	var out []Note
	if err := db.Conn(ctx, s.orm).Raw(`INSERT INTO pipeline_notes (id, item_id, org_id, author_user_id, kind, body, occurred_on)
		SELECT @id, i.id, i.org_id, @author, @kind, @body, @occurred FROM pipeline_items i WHERE i.id = @item AND i.org_id = @org_id
		RETURNING `+noteCols, map[string]any{
		"id": n.ID, "item": n.ItemID, "org_id": n.OrgID, "author": n.AuthorUserID, "kind": string(n.Kind), "body": n.Body,
		"occurred": n.OccurredOn,
	}).Scan(&out).Error; err != nil {
		return Note{}, wrap("insert note", err)
	}
	if len(out) == 0 {
		return Note{}, ErrNotFound
	}
	return out[0], nil
}

// GetNote implements Store.
func (s gormStore) GetNote(ctx context.Context, orgID, itemID, noteID uuid.UUID) (Note, error) {
	if orgID == uuid.Nil() {
		return Note{}, errMissingScope
	}
	var out []Note
	if err := db.Conn(ctx, s.orm).Raw(`SELECT `+noteCols+` FROM pipeline_notes WHERE id = @id AND item_id = @item AND org_id = @org_id`,
		map[string]any{"id": noteID, "item": itemID, "org_id": orgID}).Scan(&out).Error; err != nil {
		return Note{}, wrap("get note", err)
	}
	if len(out) == 0 {
		return Note{}, ErrNotFound
	}
	return out[0], nil
}

// RemoveNote implements Store.
func (s gormStore) RemoveNote(ctx context.Context, orgID, noteID uuid.UUID) error {
	if orgID == uuid.Nil() {
		return errMissingScope
	}
	n, err := s.exec(ctx, "remove note", `DELETE FROM pipeline_notes WHERE id = @id AND org_id = @org_id`,
		map[string]any{"id": noteID, "org_id": orgID})
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

// InsertActivity implements Store. org_id is the record's (06 H-38).
func (s gormStore) InsertActivity(ctx context.Context, a Activity) error {
	if a.OrgID == uuid.Nil() {
		return errMissingScope
	}
	n, err := s.exec(ctx, "insert activity", `INSERT INTO pipeline_activities (id, item_id, org_id, actor_user_id, kind, from_value,
		to_value, ref_id)
		SELECT @id, i.id, i.org_id, @actor, @kind, @from, @to, @ref FROM pipeline_items i WHERE i.id = @item AND i.org_id = @org_id`,
		map[string]any{"id": a.ID, "item": a.ItemID, "org_id": a.OrgID, "actor": a.ActorUserID, "kind": string(a.Kind),
			"from": a.FromValue, "to": a.ToValue, "ref": a.RefID})
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

// entryRow is one row of Timeline's union.
type entryRow struct {
	Type        string      `gorm:"column:type"`
	ID          uuid.UUID   `gorm:"type:uuid;column:id"`
	Kind        string      `gorm:"column:kind"`
	Body        *string     `gorm:"column:body"`
	OccurredOn  *civil.Date `gorm:"column:occurred_on"`
	FromValue   *string     `gorm:"column:from_value"`
	ToValue     *string     `gorm:"column:to_value"`
	RefID       *uuid.UUID  `gorm:"type:uuid;column:ref_id"`
	ActorUserID *uuid.UUID  `gorm:"type:uuid;column:actor_user_id"`
	CreatedAt   time.Time   `gorm:"column:created_at"`
}

// Timeline implements Store.
func (s gormStore) Timeline(ctx context.Context, orgID, itemID uuid.UUID, after *EntryKey, limit int) ([]Entry, error) {
	if orgID == uuid.Nil() {
		return nil, errMissingScope
	}
	args := map[string]any{"org_id": orgID, "item": itemID, "limit": limit, "note_added": string(ActivityNoteAdded)}
	cursor := ""
	if after != nil {
		cursor, args["after_at"], args["after_id"] = ` WHERE (t.created_at, t.id) < (CAST( @after_at AS timestamptz), CAST( @after_id AS uuid))`, after.At, after.ID
	}
	var rows []entryRow
	if err := db.Conn(ctx, s.orm).Raw(`SELECT t.* FROM (
		SELECT 'note' AS type, id, kind, body, occurred_on, NULL::text AS from_value, NULL::text AS to_value, NULL::uuid AS ref_id,
		       author_user_id AS actor_user_id, created_at
		  FROM pipeline_notes WHERE item_id = @item AND org_id = @org_id
		UNION ALL
		SELECT 'activity', id, kind, NULL, NULL, from_value, to_value, ref_id, actor_user_id, created_at
		  FROM pipeline_activities WHERE item_id = @item AND org_id = @org_id AND kind <> @note_added
		) t`+cursor+` ORDER BY t.created_at DESC, t.id DESC LIMIT @limit`, args).Scan(&rows).Error; err != nil {
		return nil, wrap("timeline", err)
	}
	out := make([]Entry, len(rows))
	for i, r := range rows {
		e := Entry{Type: EntryType(r.Type), ID: r.ID, Kind: r.Kind, OccurredOn: r.OccurredOn, FromValue: r.FromValue,
			ToValue: r.ToValue, RefID: r.RefID, ActorUserID: r.ActorUserID, CreatedAt: r.CreatedAt}
		if r.Body != nil {
			e.Body = *r.Body
		}
		out[i] = e
	}
	return out, nil
}

// ItemsOf implements Store.
//
// cross-org: a data subject's records in every company (KVKK export).
func (s gormStore) ItemsOf(ctx context.Context, userID uuid.UUID) ([]Item, error) {
	return s.items(ctx, "items of user", `SELECT `+itemCols+` FROM pipeline_items
		WHERE created_by = @user OR assignee_user_id = @user ORDER BY id`, map[string]any{"user": userID})
}

// NotesBy implements Store.
//
// cross-org: a data subject's notes in every company (KVKK).
func (s gormStore) NotesBy(ctx context.Context, userID uuid.UUID) ([]Note, error) {
	var out []Note
	if err := db.Conn(ctx, s.orm).Raw(`SELECT `+noteCols+` FROM pipeline_notes WHERE author_user_id = @user ORDER BY id`,
		map[string]any{"user": userID}).Scan(&out).Error; err != nil {
		return nil, wrap("notes by user", err)
	}
	return out, nil
}

// ActivitiesBy implements Store.
//
// cross-org: a data subject's actions in every company (KVKK export).
func (s gormStore) ActivitiesBy(ctx context.Context, userID uuid.UUID) ([]Activity, error) {
	var out []Activity
	if err := db.Conn(ctx, s.orm).Raw(`SELECT `+activityCols+` FROM pipeline_activities WHERE actor_user_id = @user ORDER BY id`,
		map[string]any{"user": userID}).Scan(&out).Error; err != nil {
		return nil, wrap("activities by user", err)
	}
	return out, nil
}

// ClearUser implements Store.
//
// cross-org: a data subject's references in every company (KVKK erasure).
func (s gormStore) ClearUser(ctx context.Context, userID uuid.UUID) (int, error) {
	args := map[string]any{"user": userID, "user_refs": []string{string(ActivityAssigned), string(ActivityUnassigned), string(ActivityAssigneeLeft)}}
	total := 0
	for _, q := range []struct{ op, sql string }{
		{"clear item users", `UPDATE pipeline_items SET
			assignee_user_id = CASE WHEN assignee_user_id = @user THEN NULL ELSE assignee_user_id END,
			created_by = CASE WHEN created_by = @user THEN NULL ELSE created_by END
			WHERE assignee_user_id = @user OR created_by = @user`},
		{"clear activity users", `UPDATE pipeline_activities SET
			actor_user_id = CASE WHEN actor_user_id = @user THEN NULL ELSE actor_user_id END,
			ref_id = CASE WHEN ref_id = @user AND kind IN @user_refs THEN NULL ELSE ref_id END
			WHERE actor_user_id = @user OR (ref_id = @user AND kind IN @user_refs)`},
	} {
		n, err := s.exec(ctx, q.op, q.sql, args)
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}
