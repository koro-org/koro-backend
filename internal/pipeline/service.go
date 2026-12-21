package pipeline

import (
	"context"
	"errors"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/events"
	"koro/internal/orgs"
	"koro/internal/platform/civil"
	"koro/internal/platform/httpx"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/page"
	"koro/internal/platform/problem"
)

// Audit resource types (audit_events.resource_type).
const (
	auditItemResource = "pipeline_item"
	auditNoteResource = "pipeline_note"
)

// panelRoles are the company's panel roles: an assignee holds one of them.
var panelRoles = []authz.MemberRole{authz.MemberRecruiter, authz.MemberCompanyAdmin, authz.MemberCompanyOwner}

// surface is the authz view of the company path before a record is read
// (06 H-27: the owner is not known yet, the stage is empty).
func surface(orgID uuid.UUID) authz.Resource {
	org, nobody := orgID, uuid.Nil()
	return authz.Resource{Type: authz.TypePipelineItem, OrgID: &org, OwnerUserID: &nobody,
		Attrs: map[string]string{authz.AttrPipelineStage: ""}}
}

// itemResource is the authz view of a record: its company and its creator
// (the O cell of the recruiter's delete).
func itemResource(it Item) authz.Resource {
	org, owner := it.OrgID, uuid.Nil()
	if it.CreatedBy != nil {
		owner = *it.CreatedBy
	}
	return authz.Resource{Type: authz.TypePipelineItem, ID: it.ID, OrgID: &org, OwnerUserID: &owner,
		Attrs: map[string]string{authz.AttrPipelineStage: string(it.Stage)}}
}

// noteResource is the authz view of a note: its company and its author.
func noteResource(id, orgID uuid.UUID, author *uuid.UUID) authz.Resource {
	org, owner := orgID, uuid.Nil()
	if author != nil {
		owner = *author
	}
	return authz.Resource{Type: authz.TypePipelineNote, ID: id, OrgID: &org, OwnerUserID: &owner}
}

// company reads the company of the path (03 §2.3, kP1): an unknown org or
// one that is no company is not found; write: a suspended company writes
// nothing (403 orgs.org_suspended), a closed one is not found. A company
// pending review may prepare its records.
func (s *service) company(ctx context.Context, orgID uuid.UUID, write bool) error {
	_, err := s.companyOrg(ctx, orgID, write)
	return err
}

// companyOrg is company returning the company's row (the calendar's gate
// of the commerce marks takes its kind and status).
func (s *service) companyOrg(ctx context.Context, orgID uuid.UUID, write bool) (orgs.OrgSummary, error) {
	o, err := s.d.Orgs.Get(ctx, orgID)
	switch {
	case errors.Is(err, orgs.ErrNotFound):
		return orgs.OrgSummary{}, ErrNotFound
	case err != nil:
		return orgs.OrgSummary{}, err
	case o.Kind != orgs.KindCompany:
		return orgs.OrgSummary{}, ErrNotFound
	}
	if !write {
		return o, nil
	}
	switch o.Status {
	case orgs.StatusSuspended:
		return orgs.OrgSummary{}, orgs.ErrOrgSuspended
	case orgs.StatusClosed:
		return orgs.OrgSummary{}, ErrNotFound
	}
	return o, nil
}

// auditEvent is the audit record of a write: codes and IDs only (design §7).
func auditEvent(a authz.Actor, act authz.Action, resource string, id, orgID uuid.UUID, meta map[string]any) audit.Event {
	org := orgID
	return audit.Event{
		Action: string(act), Outcome: audit.Success, ActorOrgID: &org, OrgID: &org, ResourceType: resource,
		ResourceID: &id, Metadata: meta,
	}.By(a)
}

// activity is a history row of a record by a (nil actor: Koro).
func activity(it Item, a *uuid.UUID, kind ActivityKind, from, to *string, ref *uuid.UUID) Activity {
	return Activity{ID: uuid.NewV7(), ItemID: it.ID, OrgID: it.OrgID, ActorUserID: a, Kind: kind, FromValue: from,
		ToValue: to, RefID: ref}
}

func text(s string) *string { return &s }

// dayText is a history value of a day ("" for none).
func dayText(d *civil.Date) *string {
	if d == nil {
		return text("")
	}
	return text(d.String())
}

// ListItems implements Service.
func (s *service) ListItems(ctx context.Context, a authz.Actor, orgID uuid.UUID, q ListQuery) (ItemPage, error) {
	if err := authz.Can(ctx, a, authz.PipelineItemList, surface(orgID)); err != nil {
		return ItemPage{}, err
	}
	if err := s.company(ctx, orgID, false); err != nil {
		return ItemPage{}, err
	}
	f, err := s.filter(a, q)
	if err != nil {
		return ItemPage{}, err
	}
	sort := q.Sort
	if sort == "" {
		sort = SortLastActivity
	}
	if !sort.Valid() {
		return ItemPage{}, problem.Field("query.sort", "must be last_activity, next_step_on or event_starts_at")
	}
	limit := page.ClampLimit(q.Limit)
	rows, err := s.items().ListItems(ctx, orgID, ItemQuery{ItemFilter: f, Sort: sort, After: q.After, Limit: limit + 1})
	if err != nil {
		return ItemPage{}, err
	}
	rows, more := page.Cut(rows, limit)
	out := ItemPage{Sort: sort}
	if out.Items, err = s.views(ctx, a, rows, false); err != nil {
		return ItemPage{}, err
	}
	if err := s.linkInquiries(ctx, orgID, out.Items); err != nil {
		return ItemPage{}, err
	}
	if more {
		k := KeyOf(rows[len(rows)-1], sort)
		out.Next = &k
	}
	if q.Counts {
		if out.Counts, err = s.items().CountItemsByStage(ctx, orgID, f); err != nil {
			return ItemPage{}, err
		}
	}
	return out, nil
}

// filter is the store filter of q for a.
func (s *service) filter(a authz.Actor, q ListQuery) (ItemFilter, error) {
	f := ItemFilter{HostOrgID: q.HostOrgID, EventID: q.EventID}
	for _, st := range q.Stages {
		if !st.Valid() {
			return ItemFilter{}, problem.Field("query.stage", "must be interested, contacted, negotiating, won or lost")
		}
		f.Stages = append(f.Stages, st)
	}
	n := 0
	for _, set := range []bool{q.AssigneeMe, q.AssigneeNone, q.AssigneeID != nil} {
		if set {
			n++
		}
	}
	switch {
	case n > 1:
		return ItemFilter{}, problem.Field("query.assignee", "must be me, none or one member's ID")
	case q.AssigneeMe:
		f.Assignee = &AssigneeFilter{UserID: a.UserID}
	case q.AssigneeNone:
		f.Assignee = &AssigneeFilter{None: true}
	case q.AssigneeID != nil:
		f.Assignee = &AssigneeFilter{UserID: *q.AssigneeID}
	}
	today := s.today()
	switch q.Due {
	case "":
	case DueOverdue:
		f.DueBefore = &today
	case DueToday:
		f.DueBy = &today
	case DueWeek:
		week := today.AddDays(7)
		f.DueBy = &week
	default:
		return ItemFilter{}, problem.Field("query.due", "must be overdue, today or week")
	}
	return f, nil
}

// GetItem implements Service.
func (s *service) GetItem(ctx context.Context, a authz.Actor, orgID, id uuid.UUID) (ItemView, error) {
	it, err := s.readable(ctx, a, orgID, id)
	if err != nil {
		return ItemView{}, err
	}
	return s.detail(ctx, a, it)
}

// readable reads a record of the company path for a reader: authz on the
// surface first (403 for staff and members without a company role, 404
// for outsiders), then the company, then the row of that company (another
// company's record is 404), then authz on the record itself.
func (s *service) readable(ctx context.Context, a authz.Actor, orgID, id uuid.UUID) (Item, error) {
	if err := authz.Can(ctx, a, authz.PipelineItemRead, surface(orgID)); err != nil {
		return Item{}, err
	}
	if err := s.company(ctx, orgID, false); err != nil {
		return Item{}, err
	}
	it, err := s.items().GetItem(ctx, orgID, id)
	if err != nil {
		return Item{}, err
	}
	if err := authz.Can(ctx, a, authz.PipelineItemRead, itemResource(it)); err != nil {
		return Item{}, err
	}
	return it, nil
}

// detail is the view of one record (getPipelineItem and the writes' answers).
func (s *service) detail(ctx context.Context, a authz.Actor, it Item) (ItemView, error) {
	vs, err := s.views(ctx, a, []Item{it}, true)
	if err != nil {
		return ItemView{}, err
	}
	if vs[0].Orders, err = s.linkedOrders(ctx, a, it); err != nil {
		return ItemView{}, err
	}
	if err := s.linkInquiries(ctx, it.OrgID, vs); err != nil {
		return ItemView{}, err
	}
	return vs[0], nil
}

// target is what a new record follows: the counterpart (from the event's
// row when there is one, 06 H-38) and the event's snapshot.
type target struct {
	host     uuid.UUID
	hostKind HostKind
	eventID  *uuid.UUID
	title    *string
	startsAt *time.Time
}

// CreateItem implements Service.
func (s *service) CreateItem(ctx context.Context, a authz.Actor, orgID uuid.UUID, in CreateInput) (ItemView, error) {
	if err := authz.Can(ctx, a, authz.PipelineItemCreate, surface(orgID)); err != nil {
		return ItemView{}, err
	}
	if err := s.company(ctx, orgID, true); err != nil {
		return ItemView{}, err
	}
	in, err := cleanCreate(in)
	if err != nil {
		return ItemView{}, err
	}
	tg, err := s.target(ctx, a, in)
	if err != nil {
		return ItemView{}, err
	}
	var assignee *uuid.UUID
	switch {
	case in.AssigneeNone:
	case in.AssigneeID != nil:
		if err := s.member(ctx, orgID, *in.AssigneeID, "body.assignee_user_id"); err != nil {
			return ItemView{}, err
		}
		assignee = in.AssigneeID
	default:
		me := a.UserID
		assignee = &me
	}
	hash, err := idempotency.Hash(struct {
		Op         string
		Org        uuid.UUID
		In         CreateInput
		Assignee   *uuid.UUID
		HostOrgID  uuid.UUID
		EventTitle *string
	}{"create", orgID, in, assignee, tg.host, tg.title})
	if err != nil {
		return ItemView{}, err
	}
	id, _, err := idempotency.Do(ctx, s.d.Idempotency, hash, func(ctx context.Context) (uuid.UUID, error) {
		now, me := s.now(), a.UserID
		it := Item{
			ID: uuid.NewV7(), OrgID: orgID, HostOrgID: tg.host, HostOrgKind: tg.hostKind, EventID: tg.eventID,
			EventTitleSnapshot: tg.title, EventStartsAtSnapshot: tg.startsAt, Stage: in.Stage, LostReason: in.LostReason,
			AssigneeUserID: assignee, NextStep: in.NextStep, NextStepOn: in.NextStepOn, CreatedBy: &me, LastActivityAt: now,
		}
		if it.Stage.Closed() {
			it.ClosedAt = &now
		}
		saved, err := s.items().InsertItem(ctx, it)
		if err != nil {
			return uuid.Nil(), err
		}
		acts := []Activity{activity(saved, &me, ActivityCreated, nil, text(string(saved.Stage)), nil)}
		if assignee != nil {
			acts = append(acts, activity(saved, &me, ActivityAssigned, nil, nil, assignee))
		}
		if in.NextStep != nil || in.NextStepOn != nil {
			acts = append(acts, activity(saved, &me, ActivityNextStepSet, text(""), dayText(in.NextStepOn), nil))
		}
		for _, act := range acts {
			if err := s.history().InsertActivity(ctx, act); err != nil {
				return uuid.Nil(), err
			}
		}
		meta := map[string]any{"stage": string(saved.Stage), "host_org_id": tg.host.String(), "host_kind": string(tg.hostKind),
			"assigned": assignee != nil, "next_step": in.NextStep != nil, "next_step_on": in.NextStepOn != nil,
			"note": in.Note != nil}
		if tg.eventID != nil {
			meta["event_id"] = tg.eventID.String()
		}
		if in.LostReason != nil {
			meta["lost_reason"] = string(*in.LostReason)
		}
		if err := s.d.Audit.Log(ctx, auditEvent(a, authz.PipelineItemCreate, auditItemResource, saved.ID, orgID, meta)); err != nil {
			return uuid.Nil(), err
		}
		if in.Note != nil {
			if _, err := s.insertNote(ctx, a, saved, NoteInput{Kind: NoteNote, Body: *in.Note}, now); err != nil {
				return uuid.Nil(), err
			}
		}
		return saved.ID, nil
	})
	if err != nil {
		return ItemView{}, err
	}
	it, err := s.items().GetItem(ctx, orgID, id)
	if err != nil {
		return ItemView{}, err
	}
	return s.detail(ctx, a, it)
}

// target resolves what in follows (kP1): an event the caller may read
// (events.event.read; the events module's 404 otherwise), public and
// published or over, whose organiser is an active club or university; or
// such a club or university itself.
func (s *service) target(ctx context.Context, a authz.Actor, in CreateInput) (target, error) {
	if in.EventID == nil {
		kind, err := s.host(ctx, *in.HostOrgID)
		return target{host: *in.HostOrgID, hostKind: kind}, err
	}
	v, err := s.d.Events.GetEvent(ctx, a, *in.EventID)
	if err != nil {
		return target{}, err
	}
	e := v.Event
	if e.Visibility != events.VisibilityPublic || (e.Status != events.StatusPublished && e.Status != events.StatusCompleted) {
		return target{}, ErrEventNotTrackable
	}
	kind, err := s.host(ctx, e.OrgID)
	switch {
	case errors.Is(err, ErrHostNotTrackable):
		return target{}, ErrEventNotTrackable
	case err != nil:
		return target{}, err
	}
	id, title, starts := e.ID, e.Title, e.StartsAt.UTC()
	return target{host: e.OrgID, hostKind: kind, eventID: &id, title: &title, startsAt: &starts}, nil
}

// host checks a counterpart: an active club or university (422
// otherwise, an unknown org included).
func (s *service) host(ctx context.Context, orgID uuid.UUID) (HostKind, error) {
	o, err := s.d.Orgs.Get(ctx, orgID)
	switch {
	case errors.Is(err, orgs.ErrNotFound):
		return "", ErrHostNotTrackable
	case err != nil:
		return "", err
	case o.Status != orgs.StatusActive:
		return "", ErrHostNotTrackable
	}
	switch o.Kind {
	case orgs.KindClub:
		return HostClub, nil
	case orgs.KindUniversity:
		return HostUniversity, nil
	}
	return "", ErrHostNotTrackable
}

// member checks that userID is an active panel member of the company.
func (s *service) member(ctx context.Context, orgID, userID uuid.UUID, loc string) error {
	ok, err := s.d.Orgs.HasRole(ctx, orgID, userID, panelRoles...)
	switch {
	case err != nil:
		return err
	case !ok:
		return ErrAssigneeNotMember.WithFields(problem.FieldError{Location: loc, Message: "not an active member of the company"})
	}
	return nil
}

// UpdateItem implements Service.
func (s *service) UpdateItem(ctx context.Context, a authz.Actor, orgID, id uuid.UUID, ifMatch string, p Patch) (ItemView, error) {
	if err := authz.Can(ctx, a, authz.PipelineItemUpdate, surface(orgID)); err != nil {
		return ItemView{}, err
	}
	if err := s.company(ctx, orgID, true); err != nil {
		return ItemView{}, err
	}
	if p.Empty() {
		return ItemView{}, ErrEmptyPatch
	}
	p, err := cleanPatch(p)
	if err != nil {
		return ItemView{}, err
	}
	if p.AssigneeID != nil {
		if err := s.member(ctx, orgID, *p.AssigneeID, "body.assignee_user_id"); err != nil {
			return ItemView{}, err
		}
	}
	var out Item
	err = s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		cur, err := s.items().LockItem(ctx, orgID, id)
		if err != nil {
			return err
		}
		if err := authz.Can(ctx, a, authz.PipelineItemUpdate, itemResource(cur)); err != nil {
			return err
		}
		if err := httpx.CheckIfMatch(ifMatch, httpx.ETag(cur.UpdatedAt)); err != nil {
			return err
		}
		now, me := s.now(), a.UserID
		next, acts, meta, err := apply(cur, p, now, &me)
		if err != nil {
			return err
		}
		if fields, _ := meta["fields"].([]string); len(fields) == 0 {
			out = cur
			return nil
		}
		next.LastActivityAt = now
		if out, err = s.items().SaveItem(ctx, next); err != nil {
			return err
		}
		for _, act := range acts {
			if err := s.history().InsertActivity(ctx, act); err != nil {
				return err
			}
		}
		return s.d.Audit.Log(ctx, auditEvent(a, authz.PipelineItemUpdate, auditItemResource, cur.ID, orgID, meta))
	})
	if err != nil {
		return ItemView{}, err
	}
	return s.detail(ctx, a, out)
}

// apply is p on cur at now by actor: the next row, its history rows and
// the audited field names and codes (meta["fields"]: empty when nothing
// changes).
func apply(cur Item, p Patch, now time.Time, actor *uuid.UUID) (Item, []Activity, map[string]any, error) {
	next := cloneItem(cur)
	var (
		acts   []Activity
		fields []string
		meta   = map[string]any{}
	)
	if p.Stage != nil && *p.Stage != cur.Stage {
		next.Stage = *p.Stage
		kind := ActivityStageChanged
		if cur.Stage.Closed() && !next.Stage.Closed() {
			kind = ActivityReopened
		}
		acts = append(acts, activity(cur, actor, kind, text(string(cur.Stage)), text(string(next.Stage)), nil))
		fields = append(fields, "stage")
		meta["from_stage"], meta["to_stage"] = string(cur.Stage), string(next.Stage)
		switch {
		case next.Stage.Closed():
			next.ClosedAt = &now
		default:
			next.ClosedAt = nil
		}
	}
	switch {
	case p.ClearLost:
		next.LostReason = nil
	case p.LostReason != nil:
		if next.Stage != StageLost {
			return Item{}, nil, nil, ErrLostReasonStage.WithFields(problem.FieldError{Location: "body.lost_reason",
				Message: "only with the lost stage"})
		}
		next.LostReason = p.LostReason
	}
	if next.Stage != StageLost {
		next.LostReason = nil
	}
	if !eqPtr(cur.LostReason, next.LostReason) {
		fields = append(fields, "lost_reason") // the record shows it; no history row of its own
		if next.LostReason != nil {
			meta["lost_reason"] = string(*next.LostReason)
		}
	}
	switch {
	case p.ClearAssignee:
		next.AssigneeUserID = nil
	case p.AssigneeID != nil:
		id := *p.AssigneeID
		next.AssigneeUserID = &id
	}
	if !eqPtr(cur.AssigneeUserID, next.AssigneeUserID) {
		fields = append(fields, "assignee_user_id")
		if next.AssigneeUserID == nil {
			acts = append(acts, activity(cur, actor, ActivityUnassigned, nil, nil, cur.AssigneeUserID))
		} else {
			acts = append(acts, activity(cur, actor, ActivityAssigned, nil, nil, next.AssigneeUserID))
		}
	}
	switch {
	case p.ClearNextStep:
		next.NextStep = nil
	case p.NextStep != nil:
		next.NextStep = p.NextStep
	}
	switch {
	case p.ClearNextOn:
		next.NextStepOn = nil
	case p.NextStepOn != nil:
		next.NextStepOn = p.NextStepOn
	}
	stepChanged := !eqPtr(cur.NextStep, next.NextStep)
	dayChanged := !eqPtr(cur.NextStepOn, next.NextStepOn)
	if stepChanged {
		fields = append(fields, "next_step")
	}
	if dayChanged {
		fields = append(fields, "next_step_on")
	}
	if stepChanged || dayChanged {
		acts = append(acts, activity(cur, actor, ActivityNextStepSet, dayText(cur.NextStepOn), dayText(next.NextStepOn), nil))
	}
	meta["fields"] = fields
	return next, acts, meta, nil
}

// DeleteItem implements Service: the record goes with its notes and
// history (design §5.1); a recruiter deletes the records it opened only.
func (s *service) DeleteItem(ctx context.Context, a authz.Actor, orgID, id uuid.UUID) error {
	if err := authz.Can(ctx, a, authz.PipelineItemRead, surface(orgID)); err != nil {
		return err
	}
	if err := s.company(ctx, orgID, true); err != nil {
		return err
	}
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		it, err := s.items().LockItem(ctx, orgID, id)
		if err != nil {
			return err
		}
		if err := authz.Can(ctx, a, authz.PipelineItemDelete, itemResource(it)); err != nil {
			return err
		}
		if err := s.items().RemoveItem(ctx, orgID, id); err != nil {
			return err
		}
		meta := map[string]any{"stage": string(it.Stage), "host_org_id": it.HostOrgID.String(), "own": it.CreatedBy != nil &&
			*it.CreatedBy == a.UserID}
		return s.d.Audit.Log(ctx, auditEvent(a, authz.PipelineItemDelete, auditItemResource, it.ID, orgID, meta))
	})
}

// Timeline implements Service.
func (s *service) Timeline(ctx context.Context, a authz.Actor, orgID, id uuid.UUID, after *EntryKey, limit int) (TimelinePage, error) {
	it, err := s.readable(ctx, a, orgID, id)
	if err != nil {
		return TimelinePage{}, err
	}
	limit = page.ClampLimit(limit)
	rows, err := s.history().Timeline(ctx, it.OrgID, it.ID, after, limit+1)
	if err != nil {
		return TimelinePage{}, err
	}
	rows, more := page.Cut(rows, limit)
	var users []uuid.UUID
	for _, e := range rows {
		if e.ActorUserID != nil {
			users = appendOnce(users, *e.ActorUserID)
		}
	}
	names, err := s.people(ctx, users)
	if err != nil {
		return TimelinePage{}, err
	}
	out := TimelinePage{Items: make([]EntryView, len(rows))}
	for i, e := range rows {
		v := EntryView{Entry: e}
		if e.ActorUserID != nil {
			v.Actor = names.of(*e.ActorUserID)
		}
		if e.Type == EntryNote {
			v.CanDelete = authz.Can(ctx, a, authz.PipelineNoteDelete, noteResource(e.ID, it.OrgID, e.ActorUserID)) == nil
		}
		out.Items[i] = v
	}
	if more {
		last := rows[len(rows)-1]
		out.Next = &EntryKey{At: last.CreatedAt, ID: last.ID}
	}
	return out, nil
}

// AddNote implements Service.
func (s *service) AddNote(ctx context.Context, a authz.Actor, orgID, itemID uuid.UUID, in NoteInput) (EntryView, error) {
	if err := authz.Can(ctx, a, authz.PipelineNoteCreate, surface(orgID)); err != nil {
		return EntryView{}, err
	}
	if err := s.company(ctx, orgID, true); err != nil {
		return EntryView{}, err
	}
	in, err := s.cleanNote(in)
	if err != nil {
		return EntryView{}, err
	}
	hash, err := idempotency.Hash(struct {
		Op   string
		Org  uuid.UUID
		Item uuid.UUID
		In   NoteInput
	}{"note", orgID, itemID, in})
	if err != nil {
		return EntryView{}, err
	}
	noteID, _, err := idempotency.Do(ctx, s.d.Idempotency, hash, func(ctx context.Context) (uuid.UUID, error) {
		it, err := s.items().LockItem(ctx, orgID, itemID)
		if err != nil {
			return uuid.Nil(), err
		}
		if err := authz.Can(ctx, a, authz.PipelineNoteCreate, itemResource(it)); err != nil {
			return uuid.Nil(), err
		}
		n, err := s.insertNote(ctx, a, it, in, s.now())
		return n.ID, err
	})
	if err != nil {
		return EntryView{}, err
	}
	n, err := s.notes().GetNote(ctx, orgID, itemID, noteID)
	if err != nil {
		return EntryView{}, err
	}
	names, err := s.people(ctx, []uuid.UUID{a.UserID})
	if err != nil {
		return EntryView{}, err
	}
	return EntryView{Entry: noteEntry(n), Actor: names.of(a.UserID),
		CanDelete: authz.Can(ctx, a, authz.PipelineNoteDelete, noteResource(n.ID, n.OrgID, n.AuthorUserID)) == nil}, nil
}

// insertNote writes a note of it by a in the transaction carried by ctx:
// the note, its note_added history row, the record's last activity and the
// audit record (the kind, never the text).
func (s *service) insertNote(ctx context.Context, a authz.Actor, it Item, in NoteInput, now time.Time) (Note, error) {
	me := a.UserID
	n, err := s.notes().InsertNote(ctx, Note{ID: uuid.NewV7(), ItemID: it.ID, OrgID: it.OrgID, AuthorUserID: &me, Kind: in.Kind,
		Body: in.Body, OccurredOn: in.OccurredOn})
	if err != nil {
		return Note{}, err
	}
	if err := s.history().InsertActivity(ctx, activity(it, &me, ActivityNoteAdded, nil, text(string(n.Kind)), &n.ID)); err != nil {
		return Note{}, err
	}
	if err := s.items().TouchItem(ctx, it.OrgID, it.ID, now); err != nil {
		return Note{}, err
	}
	meta := map[string]any{"item_id": it.ID.String(), "kind": string(n.Kind), "occurred_on": n.OccurredOn != nil}
	return n, s.d.Audit.Log(ctx, auditEvent(a, authz.PipelineNoteCreate, auditNoteResource, n.ID, it.OrgID, meta))
}

// DeleteNote implements Service: a recruiter deletes the notes it wrote
// only; the history keeps a note_deleted line.
func (s *service) DeleteNote(ctx context.Context, a authz.Actor, orgID, itemID, noteID uuid.UUID) error {
	if err := authz.Can(ctx, a, authz.PipelineItemRead, surface(orgID)); err != nil {
		return err
	}
	if err := s.company(ctx, orgID, true); err != nil {
		return err
	}
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		it, err := s.items().LockItem(ctx, orgID, itemID)
		if err != nil {
			return err
		}
		n, err := s.notes().GetNote(ctx, orgID, itemID, noteID)
		if err != nil {
			return err
		}
		if err := authz.Can(ctx, a, authz.PipelineNoteDelete, noteResource(n.ID, n.OrgID, n.AuthorUserID)); err != nil {
			return err
		}
		me := a.UserID
		if err := s.removeNote(ctx, it, n, &me); err != nil {
			return err
		}
		if err := s.items().TouchItem(ctx, orgID, itemID, s.now()); err != nil {
			return err
		}
		meta := map[string]any{"item_id": it.ID.String(), "kind": string(n.Kind), "own": n.AuthorUserID != nil &&
			*n.AuthorUserID == a.UserID}
		return s.d.Audit.Log(ctx, auditEvent(a, authz.PipelineNoteDelete, auditNoteResource, n.ID, orgID, meta))
	})
}

// removeNote deletes n of it and writes its note_deleted history row by
// actor (nil: Koro, the KVKK erasure).
func (s *service) removeNote(ctx context.Context, it Item, n Note, actor *uuid.UUID) error {
	if err := s.notes().RemoveNote(ctx, n.OrgID, n.ID); err != nil {
		return err
	}
	return s.history().InsertActivity(ctx, activity(it, actor, ActivityNoteDeleted, nil, text(string(n.Kind)), &n.ID))
}
