package pipeline

import (
	"context"
	"net/http"
	"slices"
	"uuid"

	"github.com/danielgtaylor/huma/v2"

	"koro/internal/authz"
	"koro/internal/platform/civil"
	"koro/internal/platform/httpx"
	"koro/internal/platform/httpx/op"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/page"
	"koro/internal/platform/problem"
)

// tag is the OpenAPI tag of the module's operations.
const tag = "pipeline"

// Register adds the eight operations of slice 1 (BE-286) and the calendar
// and the CSV export of slice 2 (BE-287; design §5.1) to api. svc may be nil (`koro openapi`): handlers only touch it when called.
func Register(api huma.API, svc Service) {
	h := handler{svc: svc}
	const who = " Only the company's recruiters and admins; platform staff and the club never see a record."

	op.Register(api, tag, huma.Operation{
		OperationID: "listPipelineItems", Method: http.MethodGet, Path: "/orgs/{org_id}/pipeline/items",
		Summary: "List the company's follow-up records",
		Description: "The company's own records of events and clubs (the board and the list of 'İzlenenler'). Filters: stage " +
			"(repeatable), assignee (me: assigned to the caller; none: nobody's), host_org_id (one club or university), " +
			"event_id (the record of one event), due (open records whose next step is due: overdue = before today, " +
			"today = today or before, week = within seven days or before; Europe/Istanbul). sort: last_activity " +
			"(default, newest first), next_step_on or event_starts_at (soonest first, records without the value last; " +
			"the event's start is the one taken when the record was opened). counts=true adds counts_by_stage: the " +
			"records per stage under the same filters, the stage filter and the page aside." + who,
	}, op.Meta{Action: string(authz.PipelineItemList), Surface: op.SurfaceOrg}, h.list)

	op.Register(api, tag, huma.Operation{
		OperationID: "createPipelineItem", Method: http.MethodPost, Path: "/orgs/{org_id}/pipeline/items",
		DefaultStatus: http.StatusCreated,
		Summary:       "Follow an event or a club",
		Description: "Exactly one of event_id and host_org_id. An event must be one the caller may read (otherwise 404), " +
			"public and published or over (422 pipeline.event_not_trackable for a draft, a cancelled or a non-public " +
			"one); its club or university is the record's counterpart. Without an event the record follows an active " +
			"club or university (422 pipeline.host_not_trackable). One record per event and one per club without an " +
			"event: a second is 409 pipeline.item_exists (find it with listPipelineItems?event_id= or ?host_org_id=). " +
			"stage defaults to interested; assignee_user_id defaults to the caller, an empty string leaves the record " +
			"without one, another value must be an active recruiter or admin of the company (422 " +
			"pipeline.assignee_not_member). note adds a first note. A suspended company writes nothing (403 " +
			"orgs.org_suspended); one pending review may." + who,
	}, op.Meta{Action: string(authz.PipelineItemCreate), Surface: op.SurfaceOrg, Idempotency: op.IdempotencyOptional}, h.create)

	op.Register(api, tag, huma.Operation{
		OperationID: "getPipelineItem", Method: http.MethodGet, Path: "/orgs/{org_id}/pipeline/items/{item_id}",
		Summary: "Get a follow-up record",
		Description: "The ETag is the If-Match value of updatePipelineItem; a note does not change it. The event is " +
			"read now when it is public (live: true); otherwise, or once it is deleted (deleted: true), the title " +
			"and start taken when the record was opened." + who,
	}, op.Meta{Action: string(authz.PipelineItemRead), Surface: op.SurfaceOrg}, h.get)

	op.Register(api, tag, huma.Operation{
		OperationID: "updatePipelineItem", Method: http.MethodPatch, Path: "/orgs/{org_id}/pipeline/items/{item_id}",
		Summary: "Update a follow-up record",
		Description: "If-Match with the ETag of getPipelineItem is required: missing → 428, stale → 412 (reload and " +
			"show 'the record changed while you were looking'). An empty string clears lost_reason, " +
			"assignee_user_id, next_step or next_step_on. won and lost close the record; an open stage reopens it. " +
			"lost_reason only with lost (422 pipeline.lost_reason_stage); leaving lost clears it. An empty patch " +
			"is 422 pipeline.empty_patch; a patch that changes nothing writes nothing." + who,
	}, op.Meta{Action: string(authz.PipelineItemUpdate), Surface: op.SurfaceOrg}, h.update)

	op.Register(api, tag, huma.Operation{
		OperationID: "deletePipelineItem", Method: http.MethodDelete, Path: "/orgs/{org_id}/pipeline/items/{item_id}",
		DefaultStatus: http.StatusNoContent,
		Summary:       "Delete a follow-up record",
		Description: "The record goes with its notes and history. A recruiter deletes the records it opened (403 " +
			"otherwise); an admin any." + who,
	}, op.Meta{Action: string(authz.PipelineItemDelete), Surface: op.SurfaceOrg}, h.remove)

	op.Register(api, tag, huma.Operation{
		OperationID: "listPipelineItemTimeline", Method: http.MethodGet, Path: "/orgs/{org_id}/pipeline/items/{item_id}/timeline",
		Summary: "List a record's notes and history",
		Description: "Newest first: the notes (type note, with their text) and the history (type activity: codes " +
			"only, from_value → to_value: stages or next step days; ref: the user of an assignment, the note of a " +
			"deletion). An entry without an actor is Koro's (system: true). can_delete: the caller may delete the note." + who,
	}, op.Meta{Action: string(authz.PipelineItemRead), Surface: op.SurfaceOrg}, h.timeline)

	op.Register(api, tag, huma.Operation{
		OperationID: "addPipelineNote", Method: http.MethodPost, Path: "/orgs/{org_id}/pipeline/items/{item_id}/notes",
		DefaultStatus: http.StatusCreated,
		Summary:       "Add a note to a record",
		Description: "kind: note, call, email or meeting (contact made outside Koro); occurred_on: the day it happened " +
			"(not in the future). 1–2000 characters; a note never changes (a correction is a new note). Do not write " +
			"students' or club members' personal data here. The record's ETag stays." + who,
	}, op.Meta{Action: string(authz.PipelineNoteCreate), Surface: op.SurfaceOrg, Idempotency: op.IdempotencyOptional}, h.addNote)

	op.Register(api, tag, huma.Operation{
		OperationID: "deletePipelineNote", Method: http.MethodDelete,
		Path:          "/orgs/{org_id}/pipeline/items/{item_id}/notes/{note_id}",
		DefaultStatus: http.StatusNoContent,
		Summary:       "Delete a note",
		Description: "A recruiter deletes the notes it wrote (403 otherwise); an admin any. The history keeps a " +
			"note_deleted line." + who,
	}, op.Meta{Action: string(authz.PipelineNoteDelete), Surface: op.SurfaceOrg}, h.removeNote)

	op.Register(api, tag, huma.Operation{
		OperationID: "listCompanyCalendar", Method: http.MethodGet, Path: "/orgs/{org_id}/pipeline/calendar",
		Summary: "List the company's event calendar",
		Description: "The public, published (or completed) events of clubs and universities that start between from and to " +
			"(days in Europe/Istanbul, both included; from defaults to today, to to from + 41 days; at most 62 days, 422 " +
			"otherwise), soonest first: what a visitor sees, never a draft, a members' or a university-only event. " +
			"university_id and host_org_id (repeatable, ORed within, intersected together), category, format and city " +
			"narrow the events like listEvents; tracked=true keeps the events the company follows, stage (repeatable) those " +
			"it follows at one of the stages. Each event carries its organiser's public card and, when the company follows " +
			"it, tracking (the record, its stage, assignee and next step day). sponsored (the company holds a line of an " +
			"order of the event that was not cancelled, did not expire and was not refunded) and has_open_offerings (the " +
			"marketplace sells a package of the event) come only to the company's admins (those who may buy: " +
			"orders.order.create), never null otherwise. No cursor: at most 500 events, truncated=true when more start in " +
			"the window (narrow it by university or category)." + who,
	}, op.Meta{Action: string(authz.PipelineCalendarRead), Surface: op.SurfaceOrg,
		QuerySyntax: map[string]op.ParamSyntax{"from": op.Day, "to": op.Day}}, h.calendar)

	exportOp := huma.Operation{
		OperationID: "exportPipelineItems", Method: http.MethodGet, Path: "/orgs/{org_id}/pipeline/export",
		Summary: "Export the company's follow-up records as CSV",
		Description: "The records of listPipelineItems' filters (stage, assignee, host_org_id, event_id, due, sort) as a " +
			"CSV file for spreadsheets: UTF-8 with a byte order mark, ';' between cells, CRLF line ends, one header row " +
			"(Turkish), dates as DD.MM.YYYY [HH:MM] in Europe/Istanbul; a cell that starts with =, +, -, @, tab or " +
			"carriage return gets a leading apostrophe. Notes are never exported; people are shown as first name and " +
			"last initial. At most 2000 records: a filter that matches more is 422 pipeline.export_too_large. The " +
			"file name is koro-izlenenler-YYYY-MM-DD.csv. Every export is audited with its row count and filters." + who,
		Responses: map[string]*huma.Response{"200": {
			Description: "The CSV file",
			Content:     map[string]*huma.MediaType{"text/csv": {Schema: &huma.Schema{Type: "string"}}},
		}},
	}
	op.Register(api, tag, exportOp, op.Meta{Action: string(authz.PipelineItemExport), Surface: op.SurfaceOrg,
		RateLimit: op.RateExport}, h.export)
}

type handler struct{ svc Service }

// Cursor sort key of the timeline.
const sortTimeline = "-created_at"

// OrgPath is the org_id path parameter.
type OrgPath struct {
	OrgID string `path:"org_id" doc:"Company org ID (an unknown or malformed ID is 404)"`
}

// ItemPath is the org_id and item_id path parameters.
type ItemPath struct {
	OrgID  string `path:"org_id" doc:"Company org ID (an unknown or malformed ID is 404)"`
	ItemID string `path:"item_id" doc:"Record ID (an unknown, malformed or other company's ID is 404)"`
}

// ---- listPipelineItems

type listPipelineItemsInput struct {
	OrgPath
	page.Params
	Stage     []string `query:"stage,explode" maxItems:"5" enum:"interested,contacted,negotiating,won,lost" doc:"Stages (repeat the parameter); none: every stage"`
	Assignee  string   `query:"assignee" enum:"me,none" doc:"me: assigned to the caller; none: without an assignee; absent: everyone's"`
	HostOrgID string   `query:"host_org_id" format:"uuid" doc:"The records of one club or university"`
	EventID   string   `query:"event_id" format:"uuid" doc:"The record of one event"`
	Due       string   `query:"due" enum:"overdue,today,week" doc:"Open records whose next step is due (Europe/Istanbul)"`
	Sort      string   `query:"sort" enum:"last_activity,next_step_on,event_starts_at" doc:"Order (default last_activity)"`
	Counts    bool     `query:"counts" doc:"Add counts_by_stage"`
}

type listOutput struct{ Body PipelineItemList }

func (h handler) list(ctx context.Context, in *listPipelineItemsInput) (*listOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	host, err := httpx.OptID("query.host_org_id", in.HostOrgID)
	if err != nil {
		return nil, err
	}
	event, err := httpx.OptID("query.event_id", in.EventID)
	if err != nil {
		return nil, err
	}
	stages := page.Set[Stage](in.Stage)
	sort := Sort(in.Sort)
	if sort == "" {
		sort = SortLastActivity
	}
	fp := page.Fingerprint("listPipelineItems", in.OrgID, page.SetKey(stages), in.Assignee, in.HostOrgID, in.EventID, in.Due)
	after, err := itemCursor(in.Cursor, sort, fp)
	if err != nil {
		return nil, err
	}
	p, err := h.svc.ListItems(ctx, a, httpx.ParseID(in.OrgID), ListQuery{
		Stages: stages, AssigneeMe: in.Assignee == "me", AssigneeNone: in.Assignee == "none", HostOrgID: host, EventID: event,
		Due: Due(in.Due), Sort: sort, After: after, Limit: in.Limit, Counts: in.Counts,
	})
	if err != nil {
		return nil, err
	}
	out := &listOutput{Body: PipelineItemList{Items: make([]PipelineItemDTO, len(p.Items))}}
	for i, v := range p.Items {
		out.Body.Items[i] = itemDTO(v)
	}
	if p.Next != nil {
		out.Body.NextCursor = nextItemCursor(*p.Next, p.Sort, fp)
	}
	if p.Counts != nil {
		c := stageCounts(p.Counts)
		out.Body.CountsByStage = &c
	}
	return out, nil
}

// itemCursor decodes a list cursor of sort s: the sort value and the ID.
func itemCursor(raw string, s Sort, fp string) (*ItemKey, error) {
	c, err := page.Decode(raw, string(s), fp, 2)
	if err != nil || c == nil {
		return nil, err
	}
	id, err := c.UUID(1)
	if err != nil {
		return nil, err
	}
	k := ItemKey{ID: id}
	if s == SortNextStepOn {
		d, err := civil.Parse(c.Vals[0])
		if err != nil {
			return nil, page.ErrInvalidCursor
		}
		k.Day = d
		return &k, nil
	}
	if k.At, err = c.Time(0); err != nil {
		return nil, err
	}
	return &k, nil
}

func nextItemCursor(k ItemKey, s Sort, fp string) string {
	if s == SortNextStepOn {
		return page.Next(string(s), fp, k.Day.String(), page.UUIDVal(k.ID))
	}
	return page.Next(string(s), fp, page.TimeVal(k.At), page.UUIDVal(k.ID))
}

// ---- createPipelineItem

type createPipelineItemInput struct {
	idempotency.OptionalHeader
	OrgPath
	Body struct {
		EventID        string  `json:"event_id,omitempty" format:"uuid" doc:"The event to follow (its club or university is the counterpart)"`
		HostOrgID      string  `json:"host_org_id,omitempty" format:"uuid" doc:"The club or university to follow without an event"`
		Stage          string  `json:"stage,omitempty" enum:"interested,contacted,negotiating,won,lost" doc:"Default interested"`
		LostReason     string  `json:"lost_reason,omitempty" enum:"budget,timing,no_response,club_declined,audience_mismatch,other" doc:"Only with stage lost"`
		AssigneeUserID *string `json:"assignee_user_id,omitempty" maxLength:"36" doc:"An active recruiter or admin of the company; absent: the caller; empty string: nobody"`
		NextStep       string  `json:"next_step,omitempty" maxLength:"800" doc:"The next step, 1-200 characters"`
		NextStepOn     string  `json:"next_step_on,omitempty" format:"date" doc:"The next step's day (YYYY-MM-DD)"`
		Note           string  `json:"note,omitempty" maxLength:"8000" doc:"A first note (kind note), 1-2000 characters"`
	}
}

type itemOutput struct {
	ETag string `header:"ETag"`
	Body PipelineItemDTO
}

func itemOut(v ItemView) *itemOutput { return &itemOutput{ETag: v.ETag, Body: itemDTO(v)} }

func (h handler) create(ctx context.Context, in *createPipelineItemInput) (*itemOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	b := in.Body
	var ci CreateInput
	if ci.EventID, err = httpx.OptID("body.event_id", b.EventID); err != nil {
		return nil, err
	}
	if ci.HostOrgID, err = httpx.OptID("body.host_org_id", b.HostOrgID); err != nil {
		return nil, err
	}
	ci.Stage = Stage(b.Stage)
	if b.LostReason != "" {
		r := LostReason(b.LostReason)
		ci.LostReason = &r
	}
	if b.AssigneeUserID != nil {
		if *b.AssigneeUserID == "" {
			ci.AssigneeNone = true
		} else if ci.AssigneeID, err = httpx.OptID("body.assignee_user_id", *b.AssigneeUserID); err != nil {
			return nil, err
		}
	}
	if b.NextStep != "" {
		ci.NextStep = &b.NextStep
	}
	if ci.NextStepOn, err = optDay("body.next_step_on", b.NextStepOn); err != nil {
		return nil, err
	}
	if b.Note != "" {
		ci.Note = &b.Note
	}
	v, err := h.svc.CreateItem(ctx, a, httpx.ParseID(in.OrgID), ci)
	if err != nil {
		return nil, err
	}
	return itemOut(v), nil
}

// optDay parses an optional day ("" → nil).
func optDay(loc, s string) (*civil.Date, error) {
	if s == "" {
		return nil, nil
	}
	d, err := civil.Parse(s)
	if err != nil {
		return nil, problem.Field(loc, "must be a date (YYYY-MM-DD)")
	}
	return &d, nil
}

// ---- getPipelineItem

type pipelineItemInput struct {
	ItemPath
}

func (h handler) get(ctx context.Context, in *pipelineItemInput) (*itemOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	v, err := h.svc.GetItem(ctx, a, httpx.ParseID(in.OrgID), httpx.ParseID(in.ItemID))
	if err != nil {
		return nil, err
	}
	return itemOut(v), nil
}

// ---- updatePipelineItem

type updatePipelineItemInput struct {
	ItemPath
	IfMatch string `header:"If-Match" doc:"ETag of getPipelineItem (required: missing → 428, stale → 412)"`
	Body    struct {
		Stage          *string `json:"stage,omitempty" enum:"interested,contacted,negotiating,won,lost"`
		LostReason     *string `json:"lost_reason,omitempty" maxLength:"40" doc:"budget, timing, no_response, club_declined, audience_mismatch or other; empty string clears it"`
		AssigneeUserID *string `json:"assignee_user_id,omitempty" maxLength:"36" doc:"An active recruiter or admin of the company; empty string: nobody"`
		NextStep       *string `json:"next_step,omitempty" maxLength:"800" doc:"1-200 characters; empty string clears it"`
		NextStepOn     *string `json:"next_step_on,omitempty" maxLength:"10" doc:"YYYY-MM-DD; empty string clears it"`
	}
}

func (h handler) update(ctx context.Context, in *updatePipelineItemInput) (*itemOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	b := in.Body
	var p Patch
	if b.Stage != nil {
		st := Stage(*b.Stage)
		p.Stage = &st
	}
	if b.LostReason != nil {
		if *b.LostReason == "" {
			p.ClearLost = true
		} else {
			r := LostReason(*b.LostReason)
			p.LostReason = &r
		}
	}
	if b.AssigneeUserID != nil {
		if *b.AssigneeUserID == "" {
			p.ClearAssignee = true
		} else if p.AssigneeID, err = httpx.OptID("body.assignee_user_id", *b.AssigneeUserID); err != nil {
			return nil, err
		}
	}
	if b.NextStep != nil {
		if *b.NextStep == "" {
			p.ClearNextStep = true
		} else {
			p.NextStep = b.NextStep
		}
	}
	if b.NextStepOn != nil {
		if *b.NextStepOn == "" {
			p.ClearNextOn = true
		} else if p.NextStepOn, err = optDay("body.next_step_on", *b.NextStepOn); err != nil {
			return nil, err
		}
	}
	v, err := h.svc.UpdateItem(ctx, a, httpx.ParseID(in.OrgID), httpx.ParseID(in.ItemID), in.IfMatch, p)
	if err != nil {
		return nil, err
	}
	return itemOut(v), nil
}

// ---- deletePipelineItem

func (h handler) remove(ctx context.Context, in *pipelineItemInput) (*struct{}, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	return nil, h.svc.DeleteItem(ctx, a, httpx.ParseID(in.OrgID), httpx.ParseID(in.ItemID))
}

// ---- listPipelineItemTimeline

type pipelineTimelineInput struct {
	ItemPath
	page.Params
}

type timelineOutput struct{ Body PipelineTimeline }

func (h handler) timeline(ctx context.Context, in *pipelineTimelineInput) (*timelineOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	fp := page.Fingerprint("listPipelineItemTimeline", in.OrgID, in.ItemID)
	var after *EntryKey
	c, err := page.Decode(in.Cursor, sortTimeline, fp, 2)
	if err != nil {
		return nil, err
	}
	if c != nil {
		at, err := c.Time(0)
		if err != nil {
			return nil, err
		}
		id, err := c.UUID(1)
		if err != nil {
			return nil, err
		}
		after = &EntryKey{At: at, ID: id}
	}
	p, err := h.svc.Timeline(ctx, a, httpx.ParseID(in.OrgID), httpx.ParseID(in.ItemID), after, in.Limit)
	if err != nil {
		return nil, err
	}
	out := &timelineOutput{Body: PipelineTimeline{Items: make([]PipelineTimelineEntryDTO, len(p.Items))}}
	for i, e := range p.Items {
		out.Body.Items[i] = entryDTO(e)
	}
	if p.Next != nil {
		out.Body.NextCursor = page.Next(sortTimeline, fp, page.TimeVal(p.Next.At), page.UUIDVal(p.Next.ID))
	}
	return out, nil
}

// ---- addPipelineNote

type addPipelineNoteInput struct {
	idempotency.OptionalHeader
	ItemPath
	Body struct {
		Kind       string `json:"kind" enum:"note,call,email,meeting" doc:"note, or the contact made outside Koro"`
		Body       string `json:"body" minLength:"1" maxLength:"8000" doc:"1-2000 characters (after trimming); no students' or club members' personal data"`
		OccurredOn string `json:"occurred_on,omitempty" format:"date" doc:"The day the call, e-mail or meeting happened (not in the future)"`
	}
}

type entryOutput struct{ Body PipelineTimelineEntryDTO }

func (h handler) addNote(ctx context.Context, in *addPipelineNoteInput) (*entryOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	day, err := optDay("body.occurred_on", in.Body.OccurredOn)
	if err != nil {
		return nil, err
	}
	e, err := h.svc.AddNote(ctx, a, httpx.ParseID(in.OrgID), httpx.ParseID(in.ItemID),
		NoteInput{Kind: NoteKind(in.Body.Kind), Body: in.Body.Body, OccurredOn: day})
	if err != nil {
		return nil, err
	}
	return &entryOutput{Body: entryDTO(e)}, nil
}

// ---- deletePipelineNote

type pipelineNoteInput struct {
	OrgID  string `path:"org_id" doc:"Company org ID (an unknown or malformed ID is 404)"`
	ItemID string `path:"item_id" doc:"Record ID (an unknown, malformed or other company's ID is 404)"`
	NoteID string `path:"note_id" doc:"Note ID (an unknown, malformed or other record's ID is 404)"`
}

func (h handler) removeNote(ctx context.Context, in *pipelineNoteInput) (*struct{}, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	return nil, h.svc.DeleteNote(ctx, a, httpx.ParseID(in.OrgID), httpx.ParseID(in.ItemID), httpx.ParseID(in.NoteID))
}

// ---- listCompanyCalendar

type listCompanyCalendarInput struct {
	OrgPath
	From         string   `query:"from" maxLength:"10" doc:"First day (YYYY-MM-DD, Europe/Istanbul); default today"`
	To           string   `query:"to" maxLength:"10" doc:"Last day, included (YYYY-MM-DD); default from + 41 days; at most 62 days"`
	UniversityID []string `query:"university_id,explode" maxItems:"20" doc:"University IDs: the university's own org and its clubs (repeat the parameter)"`
	HostOrgID    []string `query:"host_org_id,explode" maxItems:"20" doc:"Organiser org IDs: clubs or universities (repeat the parameter)"`
	Category     string   `query:"category" enum:"workshop,talk,competition,career,social,trip,sports,culture,volunteering,other"`
	Format       string   `query:"format" enum:"in_person,online,hybrid"`
	City         string   `query:"city" maxLength:"60"`
	Tracked      bool     `query:"tracked" doc:"Only the events the company follows"`
	Stage        []string `query:"stage,explode" maxItems:"5" enum:"interested,contacted,negotiating,won,lost" doc:"Only the events the company follows at one of these stages (repeat the parameter)"`
}

type calendarOutput struct{ Body PipelineCalendar }

func (h handler) calendar(ctx context.Context, in *listCompanyCalendarInput) (*calendarOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	q := CalendarQuery{From: in.From, To: in.To, Category: in.Category, Format: in.Format, City: in.City, Tracked: in.Tracked,
		Stages: page.Set[Stage](in.Stage)}
	if q.UniversityIDs, err = ids("query.university_id", in.UniversityID); err != nil {
		return nil, err
	}
	if q.HostOrgIDs, err = ids("query.host_org_id", in.HostOrgID); err != nil {
		return nil, err
	}
	c, err := h.svc.Calendar(ctx, a, httpx.ParseID(in.OrgID), q)
	if err != nil {
		return nil, err
	}
	return &calendarOutput{Body: calendarDTO(c)}, nil
}

// ids parses repeated UUID query values (422 naming loc for a malformed one).
func ids(loc string, raw []string) ([]uuid.UUID, error) {
	var out []uuid.UUID
	for _, v := range raw {
		id, err := httpx.OptID(loc, v)
		if err != nil {
			return nil, err
		}
		if id != nil && !slices.Contains(out, *id) {
			out = append(out, *id)
		}
	}
	return out, nil
}

// ---- exportPipelineItems

type exportPipelineItemsInput struct {
	OrgPath
	Stage     []string `query:"stage,explode" maxItems:"5" enum:"interested,contacted,negotiating,won,lost" doc:"Stages (repeat the parameter); none: every stage"`
	Assignee  string   `query:"assignee" enum:"me,none" doc:"me: assigned to the caller; none: without an assignee; absent: everyone's"`
	HostOrgID string   `query:"host_org_id" format:"uuid" doc:"The records of one club or university"`
	EventID   string   `query:"event_id" format:"uuid" doc:"The record of one event"`
	Due       string   `query:"due" enum:"overdue,today,week" doc:"Open records whose next step is due (Europe/Istanbul)"`
	Sort      string   `query:"sort" enum:"last_activity,next_step_on,event_starts_at" doc:"Order (default last_activity)"`
}

type exportOutput struct {
	ContentType        string `header:"Content-Type"`
	ContentDisposition string `header:"Content-Disposition"`
	CacheControl       string `header:"Cache-Control"`
	Body               []byte
}

func (h handler) export(ctx context.Context, in *exportPipelineItemsInput) (*exportOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	host, err := httpx.OptID("query.host_org_id", in.HostOrgID)
	if err != nil {
		return nil, err
	}
	event, err := httpx.OptID("query.event_id", in.EventID)
	if err != nil {
		return nil, err
	}
	f, err := h.svc.Export(ctx, a, httpx.ParseID(in.OrgID), ListQuery{
		Stages: page.Set[Stage](in.Stage), AssigneeMe: in.Assignee == "me", AssigneeNone: in.Assignee == "none",
		HostOrgID: host, EventID: event, Due: Due(in.Due), Sort: Sort(in.Sort),
	})
	if err != nil {
		return nil, err
	}
	return &exportOutput{ContentType: "text/csv; charset=utf-8", ContentDisposition: `attachment; filename="` + f.Name + `"`,
		CacheControl: "no-store", Body: f.Body}, nil
}
