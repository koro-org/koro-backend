// Package pipeline is the company's follow-up of club and university
// events and of the clubs themselves (BE-286; design
// sirket-takvim-takip-2026-12-21 §3–§5, slice 1): a follow-up record
// ("izleme kaydı") with a stage, an assignee, a next step and its day,
// notes of four kinds (a plain note, a call, an e-mail, a meeting: contact
// made outside Koro) and the history of who changed what and when. It is
// the company's internal record: the club never sees it, nor learns that
// a company follows it.
//
// Rules the package enforces:
//
//   - Who (03 §5.26): the company's recruiter (cmm) and company_admin/owner
//     (cma, MFA) act on its records; a recruiter deletes only the records
//     it opened and the notes it wrote, an admin any. Members of the path's
//     org without one of these roles and every platform role see the
//     surface (403); everyone else, the counterpart club included, gets
//     404. No platform role reads a record (K11: a data subject request is
//     the only way, through the KVKK provider).
//   - The company (kP1, 03 §2.3): a closed company's surface is 404 for
//     writes; a suspended one reads its records and writes none (403
//     orgs.org_suspended); one pending review may prepare its records.
//   - The target (kP1): a record follows an event the caller may read
//     (events.event.read: the events module's 404 otherwise) that is
//     public and published or over (422 pipeline.event_not_trackable for a
//     draft, a cancelled or a non-public one) or, without an event, a club
//     or university. The counterpart is the event's organiser (06 H-38:
//     never the request's) and must be an active club or university (422
//     pipeline.host_not_trackable). One record per event and one
//     club-level record per counterpart (409 pipeline.item_exists).
//   - Stages (K2): interested → contacted → negotiating → won | lost, set by
//     hand in any order. won and lost close the record (closed_at); moving
//     back to an open stage reopens it. A lost reason only with lost (422
//     pipeline.lost_reason_stage).
//   - The assignee is an active panel member of the company (422
//     pipeline.assignee_not_member); a new record is the caller's unless
//     the request names another member or nobody.
//   - Concurrency (04 §1.13): updatePipelineItem needs If-Match (428/412).
//     The ETag moves with the editable columns only: a note moves
//     last_activity_at, not the ETag.
//   - History: every change writes a pipeline_activities row (codes and
//     IDs only: a stage, a day, a note kind, a user), shown with the notes
//     as the record's timeline. Every write is audited in its transaction
//     with codes and field names only: a note's and a next step's text
//     never reach the audit log, a log line or an event (design §7).
//   - Limits: a note is 1–2000 characters, a next step 1–200 (the CHECKs);
//     a note's day is not in the future.
//   - Personal data (design §4.6, K10): the KVKK provider exports the
//     user's notes, the records they opened or hold and their own history
//     rows; the erasure deletes the notes they wrote (the history keeps a
//     note_deleted line by Koro) and clears them from every record and
//     history row. The company's records stay.
//   - Slice 2 (BE-287): the calendar (listCompanyCalendar: the public club
//     and university events of a window of at most 62 days, read from the
//     events module as the anonymous visitor, at most 500, with the
//     company's record of each; whether the company bought at the event and
//     whether packages are on sale only for its admins, orders.order.create),
//     the CSV export of a list filter (at most 2000 records, no note text,
//     audited) and the home page's count of due steps (Reminders).
//   - Slice 2 (BE-288): Koro's own events reach the records as system
//     lines of the timeline (links.go: an order placed, cancelled or
//     expired; an event cancelled or rescheduled; an assignee who left the
//     panel), moving a stage only forwards (an order: interested or
//     contacted → negotiating; without a record one opens at negotiating)
//     and never closing one; the followers of a cancelled or rescheduled
//     event and, each morning, the members with due steps get an in-app
//     notice (reminders.go); a record's detail lists its orders for the
//     company's admins (item_orders.go).
//   - A record shows the state of the company's inquiry about its event or,
//     without one, to its counterpart (BE-292; item_inquiry.go): the board
//     tells an answer without reading the inquiry; nothing while the
//     inquiries are closed.
//   - Retention (design §4.5, K8): a closed record goes 24 months after
//     its closing (pipeline_item_closed), an open one 24 months after its
//     last activity (pipeline_item_stale); notes and history go with it.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/platform/civil"
	"koro/internal/platform/clock"
	"koro/internal/platform/db"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/privacy"
)

// Limits of the CHECKs of 000222 (char_length).
const (
	MaxNextStep = 200
	MaxNote     = 2000
)

// Service is the pipeline service: the eight operations of slice 1 and the
// calendar and the export of slice 2 (design §5.1; BE-286, BE-287). Every
// method calls authz.Can first (05 §5.3).
type Service interface {
	// ListItems is listPipelineItems (pipeline.item.list).
	ListItems(ctx context.Context, a authz.Actor, orgID uuid.UUID, q ListQuery) (ItemPage, error)
	// CreateItem is createPipelineItem (pipeline.item.create, kP1).
	CreateItem(ctx context.Context, a authz.Actor, orgID uuid.UUID, in CreateInput) (ItemView, error)
	// GetItem is getPipelineItem (pipeline.item.read).
	GetItem(ctx context.Context, a authz.Actor, orgID, id uuid.UUID) (ItemView, error)
	// UpdateItem is updatePipelineItem (pipeline.item.update): ifMatch is
	// the If-Match header (missing → 428, stale → 412).
	UpdateItem(ctx context.Context, a authz.Actor, orgID, id uuid.UUID, ifMatch string, p Patch) (ItemView, error)
	// DeleteItem is deletePipelineItem (pipeline.item.delete).
	DeleteItem(ctx context.Context, a authz.Actor, orgID, id uuid.UUID) error
	// Timeline is listPipelineItemTimeline (pipeline.item.read).
	Timeline(ctx context.Context, a authz.Actor, orgID, id uuid.UUID, after *EntryKey, limit int) (TimelinePage, error)
	// AddNote is addPipelineNote (pipeline.note.create).
	AddNote(ctx context.Context, a authz.Actor, orgID, itemID uuid.UUID, in NoteInput) (EntryView, error)
	// DeleteNote is deletePipelineNote (pipeline.note.delete).
	DeleteNote(ctx context.Context, a authz.Actor, orgID, itemID, noteID uuid.UUID) error
	// Calendar is listCompanyCalendar (pipeline.calendar.read; BE-287).
	Calendar(ctx context.Context, a authz.Actor, orgID uuid.UUID, q CalendarQuery) (Calendar, error)
	// Export is exportPipelineItems (pipeline.item.export; BE-287): the
	// records of q as a CSV file.
	Export(ctx context.Context, a authz.Actor, orgID uuid.UUID, q ListQuery) (ExportFile, error)
}

// Reminders is the home page's read of pipeline (stats' getOrgHomeSummary,
// BE-287; 03 k40 pipeline_due): a count, no person. The service gates it
// itself with pipeline.item.list.
type Reminders interface {
	// DueSteps counts the company's open records whose next step falls
	// today or before (Europe/Istanbul) and that are the caller's or
	// nobody's.
	DueSteps(ctx context.Context, a authz.Actor, orgID uuid.UUID) (int, error)
}

// ListQuery is listPipelineItems (design §5.1). Exactly one of the
// assignee fields narrows by assignee, or none.
type ListQuery struct {
	Stages       []Stage
	AssigneeMe   bool
	AssigneeNone bool
	AssigneeID   *uuid.UUID
	HostOrgID    *uuid.UUID
	EventID      *uuid.UUID
	Due          Due
	Sort         Sort
	After        *ItemKey
	Limit        int
	// Counts asks for the records per stage under the same filters, the
	// stages and the page aside (the board's column headers).
	Counts bool
}

// ItemPage is a page of listPipelineItems.
type ItemPage struct {
	Items  []ItemView
	Next   *ItemKey
	Sort   Sort
	Counts map[Stage]int // nil unless asked
}

// CreateInput is createPipelineItem. Exactly one of EventID and HostOrgID.
// Assignee: nil → the caller; AssigneeNone → nobody.
type CreateInput struct {
	EventID      *uuid.UUID
	HostOrgID    *uuid.UUID
	Stage        Stage // "" → interested
	LostReason   *LostReason
	AssigneeID   *uuid.UUID
	AssigneeNone bool
	NextStep     *string
	NextStepOn   *civil.Date
	Note         *string // a first note (kind note)
}

// Patch is updatePipelineItem. A nil field does not change; the Clear
// flags empty an optional one.
type Patch struct {
	Stage         *Stage
	LostReason    *LostReason
	ClearLost     bool
	AssigneeID    *uuid.UUID
	ClearAssignee bool
	NextStep      *string
	ClearNextStep bool
	NextStepOn    *civil.Date
	ClearNextOn   bool
}

// Empty reports whether p changes nothing.
func (p Patch) Empty() bool {
	return p.Stage == nil && p.LostReason == nil && !p.ClearLost && p.AssigneeID == nil && !p.ClearAssignee &&
		p.NextStep == nil && !p.ClearNextStep && p.NextStepOn == nil && !p.ClearNextOn
}

// NoteInput is addPipelineNote.
type NoteInput struct {
	Kind       NoteKind
	Body       string
	OccurredOn *civil.Date
}

// Deps are the dependencies of the pipeline module; all are required.
type Deps struct {
	Store       Store
	Tx          db.TxManager
	Audit       AuditLogger
	Idempotency *idempotency.Keeper // Idempotency-Key of createPipelineItem and addPipelineNote (optional header)
	Clock       clock.Clock
	Log         *slog.Logger

	Events    Events
	Orgs      Orgs
	Clubs     Clubs
	Users     Users
	Purchases Purchases // the calendar's sponsored mark (BE-287)
	Offerings Offerings // the calendar's offerings mark (BE-287)
	Orders    Orders    // the links to Koro's orders and a record's orders (BE-288)
	Sender    Sender    // the notices of the followed events and the morning reminder (BE-288)
	Inquiries Inquiries // the links to the company's inquiries (BE-289)
}

func (d Deps) validate() error {
	var errs []error
	for _, c := range []struct {
		name string
		ok   bool
	}{
		{"Store", d.Store != nil}, {"Tx", d.Tx != nil}, {"Audit", d.Audit != nil}, {"Idempotency", d.Idempotency != nil},
		{"Clock", d.Clock != nil}, {"Log", d.Log != nil}, {"Events", d.Events != nil}, {"Orgs", d.Orgs != nil},
		{"Clubs", d.Clubs != nil}, {"Users", d.Users != nil}, {"Purchases", d.Purchases != nil},
		{"Offerings", d.Offerings != nil}, {"Orders", d.Orders != nil}, {"Sender", d.Sender != nil},
		{"Inquiries", d.Inquiries != nil},
	} {
		if !c.ok {
			errs = append(errs, fmt.Errorf("pipeline.Deps.%s is missing", c.name))
		}
	}
	return errors.Join(errs...)
}

// Module is what pipeline hands to the composition root.
type Module struct {
	Service Service
	// Privacy is the KVKK provider (pipeline_items, pipeline_notes,
	// pipeline_activities).
	Privacy privacy.Provider
	// Sweeper deletes the records past their retention
	// (pipeline_item_closed, pipeline_item_stale).
	Sweeper privacy.RetentionSweeper

	svc *service // Subscribe and Jobs (BE-288)
}

// New builds the pipeline module; a missing dependency is a wiring bug
// that stops the process at start.
func New(d Deps) (Module, error) {
	if err := d.validate(); err != nil {
		return Module{}, err
	}
	s := &service{d: d}
	return Module{Service: s, Privacy: privacyProvider{s: s}, Sweeper: sweeper{s: s}, svc: s}, nil
}

type service struct{ d Deps }

var (
	_ Service   = (*service)(nil)
	_ Reminders = (*service)(nil)
)

// now is the service clock in the database's precision (microseconds).
func (s *service) now() time.Time { return s.d.Clock.Now().UTC().Truncate(time.Microsecond) }

// today is the calendar day of now in Europe/Istanbul.
func (s *service) today() civil.Date { return civil.Today(s.d.Clock.Now()) }

// The narrow views of the store (05 §2.2): the service files reach the
// store only through them; the KVKK provider holds the whole of it.
func (s *service) items() ItemStore      { return s.d.Store }
func (s *service) notes() NoteStore      { return s.d.Store }
func (s *service) history() HistoryStore { return s.d.Store }
func (s *service) links() LinkStore      { return s.d.Store }
