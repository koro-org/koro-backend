package pipeline

import (
	"time"
	"uuid"

	"koro/internal/platform/civil"
)

// Stage is pipeline_items.stage (design §3.1 "Aşama"): five fixed stages in
// v1 (K2). won and lost close the record.
type Stage string

// Stages, in board order.
const (
	StageInterested  Stage = "interested"  // İlgileniliyor
	StageContacted   Stage = "contacted"   // Talep iletildi
	StageNegotiating Stage = "negotiating" // Görüşülüyor
	StageWon         Stage = "won"         // Anlaşıldı
	StageLost        Stage = "lost"        // Vazgeçildi
)

// Stages returns the five stages in board order.
func Stages() []Stage {
	return []Stage{StageInterested, StageContacted, StageNegotiating, StageWon, StageLost}
}

// Valid reports whether s is a stage of the CHECK.
func (s Stage) Valid() bool {
	switch s {
	case StageInterested, StageContacted, StageNegotiating, StageWon, StageLost:
		return true
	}
	return false
}

// Closed reports whether s closes a record (won, lost).
func (s Stage) Closed() bool { return s == StageWon || s == StageLost }

// LostReason is pipeline_items.lost_reason: why a company gave up (only
// with stage lost; optional).
type LostReason string

// Lost reasons.
const (
	LostBudget           LostReason = "budget"
	LostTiming           LostReason = "timing"
	LostNoResponse       LostReason = "no_response"
	LostClubDeclined     LostReason = "club_declined"
	LostAudienceMismatch LostReason = "audience_mismatch"
	LostOther            LostReason = "other"
)

// Valid reports whether r is a reason of the CHECK.
func (r LostReason) Valid() bool {
	switch r {
	case LostBudget, LostTiming, LostNoResponse, LostClubDeclined, LostAudienceMismatch, LostOther:
		return true
	}
	return false
}

// HostKind is pipeline_items.host_org_kind: the counterpart of a record.
type HostKind string

// Host kinds.
const (
	HostClub       HostKind = "club"
	HostUniversity HostKind = "university"
)

// NoteKind is pipeline_notes.kind: a plain note or the record of a contact
// made outside Koro (design §3.2-3).
type NoteKind string

// Note kinds.
const (
	NoteNote    NoteKind = "note"    // Not
	NoteCall    NoteKind = "call"    // Telefon
	NoteEmail   NoteKind = "email"   // E-posta
	NoteMeeting NoteKind = "meeting" // Toplantı
)

// Valid reports whether k is a kind of the CHECK.
func (k NoteKind) Valid() bool {
	switch k {
	case NoteNote, NoteCall, NoteEmail, NoteMeeting:
		return true
	}
	return false
}

// ActivityKind is pipeline_activities.kind: one line of the record's
// history. BE-286 writes the first eight, BE-288 and BE-289 Koro's own.
type ActivityKind string

// Activity kinds written by BE-286.
const (
	ActivityCreated      ActivityKind = "created"       // to_value: the first stage
	ActivityStageChanged ActivityKind = "stage_changed" // from_value → to_value: stages
	ActivityReopened     ActivityKind = "reopened"      // a closed stage → an open one
	ActivityAssigned     ActivityKind = "assigned"      // ref_id: the new assignee
	ActivityUnassigned   ActivityKind = "unassigned"    // ref_id: the former assignee
	ActivityNextStepSet  ActivityKind = "next_step_set" // from_value → to_value: the next step's dates ("" = none)
	ActivityNoteAdded    ActivityKind = "note_added"    // ref_id: the note, to_value: its kind
	ActivityNoteDeleted  ActivityKind = "note_deleted"  // ref_id: the note, to_value: its kind
)

// Activity kinds written by Koro itself from its own events (BE-288, BE-289,
// design §4.4): no actor. The record's stage moves only forwards on them
// and never closes.
const (
	ActivityOrderPlaced      ActivityKind = "order_placed"      // ref_id: the order
	ActivityOrderCancelled   ActivityKind = "order_cancelled"   // ref_id: the order, to_value: cancelled | expired
	ActivityEventCancelled   ActivityKind = "event_cancelled"   // the record's event was cancelled
	ActivityEventRescheduled ActivityKind = "event_rescheduled" // from_value → to_value: the start (RFC 3339, UTC)
	ActivityAssigneeLeft     ActivityKind = "assignee_left"     // ref_id: the former assignee, who left the company's panel
	ActivityInquirySent      ActivityKind = "inquiry_sent"      // ref_id: the company's inquiry to the host (BE-289)
	ActivityInquiryAnswered  ActivityKind = "inquiry_answered"  // ref_id: the inquiry, to_value: accepted | declined (BE-289)
)

// RefKind says what a history row's ref_id names (the timeline's ref.kind).
func (k ActivityKind) RefKind() string {
	switch k {
	case ActivityNoteAdded, ActivityNoteDeleted:
		return "note"
	case ActivityOrderPlaced, ActivityOrderCancelled:
		return "order"
	case ActivityInquirySent, ActivityInquiryAnswered:
		return "inquiry"
	}
	return "user"
}

// Item is a pipeline_items row (design §4.1): a company's follow-up record
// of an event (EventID) or, without one, of a club or university
// (HostOrgID). OrgID and the host come from the path and the event's row
// (06 H-38). An event deleted later leaves EventID nil and the snapshot
// (EventTitleSnapshot set). updated_at changes only when an editable
// column does (the ETag; the touch trigger's WHEN clause leaves
// last_activity_at out), created_at and updated_at come from the database.
type Item struct {
	ID                    uuid.UUID   `gorm:"type:uuid;column:id;primaryKey"`
	OrgID                 uuid.UUID   `gorm:"type:uuid;column:org_id"`
	HostOrgID             uuid.UUID   `gorm:"type:uuid;column:host_org_id"`
	HostOrgKind           HostKind    `gorm:"column:host_org_kind"`
	EventID               *uuid.UUID  `gorm:"type:uuid;column:event_id"`
	EventTitleSnapshot    *string     `gorm:"column:event_title_snapshot"`
	EventStartsAtSnapshot *time.Time  `gorm:"column:event_starts_at_snapshot"`
	Stage                 Stage       `gorm:"column:stage"`
	LostReason            *LostReason `gorm:"column:lost_reason"`
	ClosedAt              *time.Time  `gorm:"column:closed_at"`
	AssigneeUserID        *uuid.UUID  `gorm:"type:uuid;column:assignee_user_id"`
	NextStep              *string     `gorm:"column:next_step"`
	NextStepOn            *civil.Date `gorm:"column:next_step_on"`
	CreatedBy             *uuid.UUID  `gorm:"type:uuid;column:created_by"`
	LastActivityAt        time.Time   `gorm:"column:last_activity_at"`
	CreatedAt             time.Time   `gorm:"column:created_at;->"`
	UpdatedAt             time.Time   `gorm:"column:updated_at;->"`
}

// TableName implements gorm's Tabler.
func (Item) TableName() string { return "pipeline_items" }

// Overdue reports whether an open record's next step is due before today
// (Europe/Istanbul).
func (i Item) Overdue(today civil.Date) bool {
	return i.ClosedAt == nil && i.NextStepOn != nil && i.NextStepOn.Before(today)
}

// Note is a pipeline_notes row: immutable (a correction is a new note).
// OrgID is the record's (06 H-38). AuthorUserID is nil once the author's
// account is erased (the note goes with it, design §4.6).
type Note struct {
	ID           uuid.UUID   `gorm:"type:uuid;column:id;primaryKey"`
	ItemID       uuid.UUID   `gorm:"type:uuid;column:item_id"`
	OrgID        uuid.UUID   `gorm:"type:uuid;column:org_id"`
	AuthorUserID *uuid.UUID  `gorm:"type:uuid;column:author_user_id"`
	Kind         NoteKind    `gorm:"column:kind"`
	Body         string      `gorm:"column:body"`
	OccurredOn   *civil.Date `gorm:"column:occurred_on"`
	CreatedAt    time.Time   `gorm:"column:created_at;->"`
}

// TableName implements gorm's Tabler.
func (Note) TableName() string { return "pipeline_notes" }

// Activity is a pipeline_activities row: immutable. ActorUserID nil is
// Koro itself (or an erased account). FromValue and ToValue hold codes
// only (a stage, a date, a note kind), never free text; RefID names the
// note or the user the row speaks of.
type Activity struct {
	ID          uuid.UUID    `gorm:"type:uuid;column:id;primaryKey"`
	ItemID      uuid.UUID    `gorm:"type:uuid;column:item_id"`
	OrgID       uuid.UUID    `gorm:"type:uuid;column:org_id"`
	ActorUserID *uuid.UUID   `gorm:"type:uuid;column:actor_user_id"`
	Kind        ActivityKind `gorm:"column:kind"`
	FromValue   *string      `gorm:"column:from_value"`
	ToValue     *string      `gorm:"column:to_value"`
	RefID       *uuid.UUID   `gorm:"type:uuid;column:ref_id"`
	CreatedAt   time.Time    `gorm:"column:created_at;->"`
}

// TableName implements gorm's Tabler.
func (Activity) TableName() string { return "pipeline_activities" }

// EntryType says which table a timeline entry comes from.
type EntryType string

// Timeline entry types.
const (
	EntryNote     EntryType = "note"
	EntryActivity EntryType = "activity"
)

// Entry is one line of a record's timeline: a note or an activity
// (note_added activities are left out: the note itself is the line).
type Entry struct {
	Type        EntryType
	ID          uuid.UUID
	Kind        string // NoteKind or ActivityKind
	Body        string // notes only
	OccurredOn  *civil.Date
	FromValue   *string
	ToValue     *string
	RefID       *uuid.UUID
	ActorUserID *uuid.UUID // the note's author or the activity's actor
	CreatedAt   time.Time
}

// EntryKey is the position after a timeline entry (created_at DESC, id
// DESC across both tables).
type EntryKey struct {
	At time.Time
	ID uuid.UUID
}

// Sort is a sort key of listPipelineItems.
type Sort string

// Sort keys.
const (
	SortLastActivity  Sort = "last_activity"   // last_activity_at DESC, id DESC (default)
	SortNextStepOn    Sort = "next_step_on"    // next_step_on ASC (none last), id ASC
	SortEventStartsAt Sort = "event_starts_at" // event start (snapshot) ASC (none last), id ASC
)

// Valid reports whether s is a sort key.
func (s Sort) Valid() bool {
	return s == SortLastActivity || s == SortNextStepOn || s == SortEventStartsAt
}

// Sentinels of the ascending sorts: a record without the value sorts last.
var (
	noDay  = civil.Date{Year: 9999, Month: time.December, Day: 31}
	noTime = time.Date(9999, time.December, 31, 0, 0, 0, 0, time.UTC)
)

// ItemKey is the position after a listed record: the sort value of the
// list's key (At for last_activity and event_starts_at, Day for
// next_step_on; the sentinel when the record has none) and the ID.
type ItemKey struct {
	At  time.Time
	Day civil.Date
	ID  uuid.UUID
}

// KeyOf returns the position of i under sort s.
func KeyOf(i Item, s Sort) ItemKey {
	k := ItemKey{ID: i.ID}
	switch s {
	case SortNextStepOn:
		k.Day = noDay
		if i.NextStepOn != nil {
			k.Day = *i.NextStepOn
		}
	case SortEventStartsAt:
		k.At = noTime
		if i.EventStartsAtSnapshot != nil {
			k.At = i.EventStartsAtSnapshot.UTC()
		}
	default:
		k.At = i.LastActivityAt.UTC()
	}
	return k
}

// AssigneeFilter narrows a list by assignee: a user, the records without
// one, or (OrNone) a user's and the records without one (the home page's
// due steps, BE-287).
type AssigneeFilter struct {
	None   bool
	UserID uuid.UUID
	OrNone bool
}

// Due narrows a list to the open records whose next step is due.
type Due string

// Due filters, relative to today (Europe/Istanbul).
const (
	DueOverdue Due = "overdue" // before today
	DueToday   Due = "today"   // today or before
	DueWeek    Due = "week"    // within the next seven days, or before
)

// Valid reports whether d is a due filter.
func (d Due) Valid() bool { return d == DueOverdue || d == DueToday || d == DueWeek }

// ItemFilter is the store's filter of a record list (every field narrows;
// zero values do not).
type ItemFilter struct {
	Stages    []Stage
	Assignee  *AssigneeFilter
	HostOrgID *uuid.UUID
	EventID   *uuid.UUID
	// EventIDs keeps the records of these events when non-nil (an empty,
	// non-nil slice matches nothing): the calendar's marks (BE-287).
	EventIDs []uuid.UUID
	// DueBy keeps the open records whose next step falls on or before it;
	// DueBefore those strictly before it (overdue).
	DueBy     *civil.Date
	DueBefore *civil.Date
}

// ItemQuery is a page of a record list.
type ItemQuery struct {
	ItemFilter
	Sort  Sort
	After *ItemKey
	Limit int
}
