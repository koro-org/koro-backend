package pipeline

import (
	"context"
	"fmt"
	"time"
	"uuid"

	"koro/internal/platform/civil"
	"koro/internal/platform/db"
)

// errMissingScope is a store call of a company's surface without the
// company (a programmer error, never a client's).
var errMissingScope = fmt.Errorf("pipeline: %w", db.ErrMissingOrgScope)

// Store is the persistence of pipeline (05 §2.2): pipeline_items,
// pipeline_notes and pipeline_activities. Every method of a company's
// surface takes the company (orgID) and scopes its rows by it; another
// company's row is ErrNotFound (IDOR). The KVKK and retention methods are
// cross-org by nature (a user's rows, a period's rows), and so are the
// reads of Koro's own events (an event's records in every company, the
// morning's due steps). The service reaches it through narrow views
// (items, notes, history, links; 05 §2.2) and the KVKK provider through
// the whole of it.
type Store interface {
	ItemStore
	NoteStore
	HistoryStore
	SubjectStore
	LinkStore
}

// ItemStore is the records' aggregate.
type ItemStore interface {
	// InsertItem writes a record (created_at, updated_at: the database).
	// The company's second record of an event, or of a club without one,
	// is ErrItemExists.
	InsertItem(ctx context.Context, it Item) (Item, error)
	// GetItem returns the company's record or ErrNotFound.
	GetItem(ctx context.Context, orgID, id uuid.UUID) (Item, error)
	// LockItem is GetItem holding the row (FOR UPDATE) until the
	// transaction carried by ctx ends.
	LockItem(ctx context.Context, orgID, id uuid.UUID) (Item, error)
	// SaveItem writes the editable columns of it (stage, lost_reason,
	// closed_at, assignee, next step) and last_activity_at; it returns the
	// row (updated_at moves only when an editable column changed).
	SaveItem(ctx context.Context, it Item) (Item, error)
	// TouchItem moves last_activity_at alone (a note): the ETag stays.
	TouchItem(ctx context.Context, orgID, id uuid.UUID, at time.Time) error
	// RemoveItem deletes the company's record with its notes and history
	// (CASCADE); an unknown one is ErrNotFound.
	RemoveItem(ctx context.Context, orgID, id uuid.UUID) error
	// ListItems returns up to q.Limit records of the company in the order
	// of q.Sort after q.After.
	ListItems(ctx context.Context, orgID uuid.UUID, q ItemQuery) ([]Item, error)
	// CountItemsByStage counts the company's records under f per stage
	// (f.Stages is ignored: the board's column headers); a stage without a
	// record has no key.
	CountItemsByStage(ctx context.Context, orgID uuid.UUID, f ItemFilter) (map[Stage]int, error)

	// The retention of 02 §24.2 (design §4.5), cross-org: closed records
	// whose closing is before cutoff, open ones whose last activity is.
	CountClosedBefore(ctx context.Context, cutoff time.Time) (int, error)
	PurgeClosed(ctx context.Context, cutoff time.Time, limit int) (int, error)
	CountStaleBefore(ctx context.Context, cutoff time.Time) (int, error)
	PurgeStale(ctx context.Context, cutoff time.Time, limit int) (int, error)
}

// NoteStore is the notes of a record.
type NoteStore interface {
	// InsertNote writes a note (created_at: the database).
	InsertNote(ctx context.Context, n Note) (Note, error)
	// GetNote returns a note of the company's record or ErrNotFound.
	GetNote(ctx context.Context, orgID, itemID, noteID uuid.UUID) (Note, error)
	// RemoveNote deletes a note of the company; an unknown one is
	// ErrNotFound.
	RemoveNote(ctx context.Context, orgID, noteID uuid.UUID) error
}

// HistoryStore is the user-facing history of a record (design §4.3).
type HistoryStore interface {
	// InsertActivity appends a history row.
	InsertActivity(ctx context.Context, a Activity) error
	// Timeline returns up to limit entries of the company's record, notes
	// and history rows together (note_added rows left out), newest first
	// after after.
	Timeline(ctx context.Context, orgID, itemID uuid.UUID, after *EntryKey, limit int) ([]Entry, error)
}

// SubjectStore is a data subject's rows across companies (the KVKK
// provider, design §4.6).
type SubjectStore interface {
	// ItemsOf returns the records userID created or is assigned to.
	ItemsOf(ctx context.Context, userID uuid.UUID) ([]Item, error)
	// NotesBy returns the notes userID wrote.
	NotesBy(ctx context.Context, userID uuid.UUID) ([]Note, error)
	// ActivitiesBy returns the history rows of userID's own actions.
	ActivitiesBy(ctx context.Context, userID uuid.UUID) ([]Activity, error)
	// ClearUser removes userID from every record and history row
	// (assignee, creator, actor, and the reference of an assignment) and
	// returns how many rows changed. Notes are removed by the caller first.
	ClearUser(ctx context.Context, userID uuid.UUID) (int, error)
}

// LinkStore is what Koro's own events and the morning reminder reach
// (BE-288, design §4.4, §3.2-6).
type LinkStore interface {
	// EventItems returns the records of eventID in every company (an
	// event's cancellation, rescheduling or new title concerns them all).
	EventItems(ctx context.Context, eventID uuid.UUID) ([]Item, error)
	// LockEventItem returns the company's record of eventID held (FOR
	// UPDATE) until the transaction carried by ctx ends, or ErrNotFound.
	LockEventItem(ctx context.Context, orgID, eventID uuid.UUID) (Item, error)
	// LockHostItem returns the company's club-level record of hostOrgID
	// (no event, never had one) held, or ErrNotFound.
	LockHostItem(ctx context.Context, orgID, hostOrgID uuid.UUID) (Item, error)
	// AssignedItems returns the company's records assigned to userID.
	AssignedItems(ctx context.Context, orgID, userID uuid.UUID) ([]Item, error)
	// SaveSnapshot writes the event snapshot of it (title and start) and
	// returns the row.
	SaveSnapshot(ctx context.Context, it Item) (Item, error)
	// HasActivity reports whether the company's record has a history row
	// of kind (about ref when ref is not nil): a subscription writes its
	// line once (design §4.4: (record, kind, ref_id)).
	HasActivity(ctx context.Context, orgID, itemID uuid.UUID, kind ActivityKind, ref *uuid.UUID) (bool, error)
	// ActivityRefs returns the distinct ref_ids of the company's record's
	// rows of kind, newest first, at most limit.
	ActivityRefs(ctx context.Context, orgID, itemID uuid.UUID, kind ActivityKind, limit int) ([]uuid.UUID, error)
	// DueAssignees returns, across companies, each (company, assignee)
	// with open records whose next step falls on or before day and their
	// count, in (org_id, user_id) order after after, at most limit.
	DueAssignees(ctx context.Context, day civil.Date, after *DuePair, limit int) ([]DuePair, error)
}

// DuePair is a company's member with due steps (the morning reminder).
type DuePair struct {
	OrgID  uuid.UUID `gorm:"type:uuid;column:org_id"`
	UserID uuid.UUID `gorm:"type:uuid;column:user_id"`
	Count  int       `gorm:"column:n"`
}
