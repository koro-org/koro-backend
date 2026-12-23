package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/events"
	"koro/internal/messaging"
	"koro/internal/notify"
	"koro/internal/orders"
	"koro/internal/orgs"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/outbox"
	"koro/internal/platform/queue"
)

// Koro's own events on the records (BE-288, design §3.2-5, §4.4). Each is
// an outbox subscription (06 H-2: no synchronous write across modules):
//
//   - order.placed (the buyer is a company): per event of its lines, and per
//     seller club or university of its lines without an event, the
//     company's record gets an order_placed line; a record at interested
//     or contacted moves to negotiating; without a record one is opened at
//     negotiating, created by the placer and assigned to them while they
//     sit on the company's panel.
//   - order.cancelled, order.expired: the records of the same targets get an
//     order_cancelled line (to_value cancelled | expired); the stage stays.
//   - event.cancelled: every company's record of the event gets an
//     event_cancelled line and its assignee (or, without one, the
//     company's admins) an in-app notice; the stage stays.
//   - event.schedule_changed: a record whose snapshot start differs from
//     the event's start gets an event_rescheduled line (the former and the
//     new start), the new snapshot and the same notice.
//   - event.updated: a record's title snapshot follows the event's title
//     (no line: the screen reads the event live; the snapshot is for an
//     event that is deleted or no longer public).
//     Both follow the event only while it may show on a company's record
//     (liveEvent: public): otherwise the record keeps the title and the
//     start it had and nobody is told. The edit that makes the event public
//     again (event.updated naming visibility) brings both up to date
//     (BE-325). A cancellation is told either way.
//   - membership.ended (a company's panel): the records assigned to a user
//     who no longer sits on the panel lose their assignee (assignee_left).
//   - club_inquiry.created (BE-289: the company wrote to the host): the
//     company's record of the event, or of the host without one, gets an
//     inquiry_sent line; one at interested moves to contacted; without a
//     record one is opened at contacted, created by the sender and assigned
//     to them while they sit on the panel.
//   - club_inquiry.answered: an existing record gets an inquiry_answered
//     line (to_value accepted | declined); an acceptance moves one at
//     interested or contacted to negotiating, a decline moves nothing.
//     While the inquiries are closed (MESSAGING_CLUB_INQUIRIES_ENABLED)
//     messaging knows no inquiry and both do nothing.
//
// Koro moves a stage only forwards and never closes or reopens a record
// (won and lost are a person's call). Every handler is idempotent: a line
// is written once per (record, kind, ref) (design §4.4), a snapshot
// compares before it writes, a notice carries a dedupe key of the event
// and is sent before the line so that a retry after a failed send sends
// it again. A deleted event needs no topic: only a draft is deleted (never
// followed) and the foreign key keeps the snapshot (ON DELETE SET NULL).

// Worker task and job names (01 §6.2, §7).
const (
	LinkOrderPlacedTaskName      = "pipeline.link_order_placed"
	LinkOrderCancelledTaskName   = "pipeline.link_order_cancelled"
	LinkOrderExpiredTaskName     = "pipeline.link_order_expired"
	LinkEventCancelledTaskName   = "pipeline.link_event_cancelled"
	LinkEventRescheduledTaskName = "pipeline.link_event_rescheduled"
	RefreshEventTitleTaskName    = "pipeline.refresh_event_title"
	ReleaseAssigneeTaskName      = "pipeline.release_assignee"
	LinkInquirySentTaskName      = "pipeline.link_inquiry_sent"     // BE-289
	LinkInquiryAnsweredTaskName  = "pipeline.link_inquiry_answered" // BE-289
	DueStepRemindersJobName      = "pipeline.due_step_reminders"
)

// Notice templates (internal/notify/templates/pipeline): in-app, fixed
// texts; the data carries the record's IDs only.
const (
	tmplEventCancelled   = "pipeline.event_cancelled"
	tmplEventRescheduled = "pipeline.event_rescheduled"
	tmplDueSteps         = "pipeline.due_steps"
)

// Codes of an order_cancelled line's to_value.
const (
	orderEndCancelled = "cancelled"
	orderEndExpired   = "expired"
)

// maxLinkedOrders bounds the orders a record's card lists.
const maxLinkedOrders = 20

// Subscribe registers the subscriptions of pipeline (01 §6.2; BE-288).
func (m Module) Subscribe(r *outbox.Registry) {
	q := outbox.Queue(queue.Default)
	r.Subscribe(domainevent.TopicOrderPlaced, LinkOrderPlacedTaskName, m.svc.handleOrderPlaced, q)
	r.Subscribe(domainevent.TopicOrderCancelled, LinkOrderCancelledTaskName, m.svc.handleOrderCancelled, q)
	r.Subscribe(domainevent.TopicOrderExpired, LinkOrderExpiredTaskName, m.svc.handleOrderExpired, q)
	r.Subscribe(domainevent.TopicEventCancelled, LinkEventCancelledTaskName, m.svc.handleEventCancelled, q)
	r.Subscribe(domainevent.TopicEventScheduleChanged, LinkEventRescheduledTaskName, m.svc.handleEventRescheduled, q)
	r.Subscribe(domainevent.TopicEventUpdated, RefreshEventTitleTaskName, m.svc.handleEventUpdated, outbox.Queue(queue.Low))
	r.Subscribe(domainevent.TopicMembershipEnded, ReleaseAssigneeTaskName, m.svc.handleMembershipEnded, q)
	r.Subscribe(domainevent.TopicClubInquiryCreated, LinkInquirySentTaskName, m.svc.handleInquirySent, q)
	r.Subscribe(domainevent.TopicClubInquiryAnswered, LinkInquiryAnsweredTaskName, m.svc.handleInquiryAnswered, q)
}

// orderTarget is what a line of an order concerns: its event (and the
// event's organiser) or, without one, its seller; an inquiry the same: its
// event or its host.
type orderTarget struct {
	eventID *uuid.UUID
	host    uuid.UUID
}

// orderTargets returns the distinct targets of lines, in line order.
func orderTargets(lines []orders.Line) []orderTarget {
	var out []orderTarget
	for _, l := range lines {
		t := orderTarget{host: l.SellerOrgID}
		if l.EventID != nil {
			t = orderTarget{eventID: new(*l.EventID)}
		}
		if !slices.ContainsFunc(out, func(o orderTarget) bool { return sameTarget(o, t) }) {
			out = append(out, t)
		}
	}
	return out
}

func sameTarget(a, b orderTarget) bool {
	if a.eventID != nil || b.eventID != nil {
		return eqPtr(a.eventID, b.eventID)
	}
	return a.host == b.host
}

// companyOrder reads the order of an order event when a company bought it
// and the company is not closed; ok is false otherwise (a stale task, a
// club's purchase).
func (s *service) companyOrder(ctx context.Context, id uuid.UUID) (orders.Order, []orders.Line, bool, error) {
	o, lines, err := s.d.Orders.ForBilling(ctx, id)
	switch {
	case errors.Is(err, orders.ErrNotFound):
		return orders.Order{}, nil, false, nil
	case err != nil:
		return orders.Order{}, nil, false, fmt.Errorf("pipeline: order %s: %w", id, err)
	case o.OrgKind != string(orgs.KindCompany):
		return orders.Order{}, nil, false, nil
	}
	co, err := s.d.Orgs.Get(ctx, o.OrgID)
	switch {
	case errors.Is(err, orgs.ErrNotFound):
		return orders.Order{}, nil, false, nil
	case err != nil:
		return orders.Order{}, nil, false, err
	case co.Status == orgs.StatusClosed:
		return orders.Order{}, nil, false, nil
	}
	return o, lines, true, nil
}

// lockTarget returns the company's record of t held, or ErrNotFound.
func (s *service) lockTarget(ctx context.Context, orgID uuid.UUID, t orderTarget) (Item, error) {
	if t.eventID != nil {
		return s.links().LockEventItem(ctx, orgID, *t.eventID)
	}
	return s.links().LockHostItem(ctx, orgID, t.host)
}

// handleOrderPlaced is pipeline.link_order_placed.
func (s *service) handleOrderPlaced(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.OrderPlaced](e)
	if err != nil {
		return queue.Permanent(err)
	}
	o, lines, ok, err := s.companyOrder(ctx, p.OrderID)
	if err != nil || !ok {
		return err
	}
	live := slices.DeleteFunc(slices.Clone(lines), func(l orders.Line) bool { return l.Dropped() })
	for _, t := range orderTargets(live) {
		if err := s.linkOrderPlaced(ctx, o, t); err != nil {
			return err
		}
	}
	return nil
}

// linkOrderPlaced writes the order on the company's record of t, or opens
// one at negotiating.
func (s *service) linkOrderPlaced(ctx context.Context, o orders.Order, t orderTarget) error {
	return s.link(ctx, linkedEvent{
		sys: authz.SystemActor(LinkOrderPlacedTaskName), orgID: o.OrgID, target: t, line: ActivityOrderPlaced, ref: o.ID,
		from: []Stage{StageInterested, StageContacted}, to: StageNegotiating, opens: true, by: new(o.PlacedByUserID),
		source: domainevent.TopicOrderPlaced, refKey: "order_id",
	})
}

// linkedEvent is what one of Koro's own events does to the company's record
// of its target (design §4.4).
type linkedEvent struct {
	sys    authz.Actor
	orgID  uuid.UUID
	target orderTarget
	line   ActivityKind // written once per ref
	value  *string      // the line's to_value (a code)
	ref    uuid.UUID
	// from are the stages the event moves to to (none: the stage stays);
	// Koro moves a record only forwards.
	from []Stage
	to   Stage
	// opens: a target without a record gets one at to, created by by (nil:
	// an erased account) and assigned to them while they sit on the
	// company's panel.
	opens bool
	by    *uuid.UUID
	// The audit metadata: the event's topic and the key of ref.
	source, refKey string
}

// link applies l in one transaction: the line, the stage and the audit
// record of a moved stage; a repeated delivery changes nothing.
func (s *service) link(ctx context.Context, l linkedEvent) error {
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		it, err := s.lockTarget(ctx, l.orgID, l.target)
		switch {
		case errors.Is(err, ErrNotFound) && l.opens:
			return s.openLinked(ctx, l)
		case errors.Is(err, ErrNotFound):
			return nil
		case err != nil:
			return err
		}
		done, err := s.links().HasActivity(ctx, it.OrgID, it.ID, l.line, &l.ref)
		if err != nil || done {
			return err
		}
		next := cloneItem(it)
		next.LastActivityAt = s.now()
		acts := []Activity{activity(it, nil, l.line, nil, l.value, new(l.ref))}
		moved := slices.Contains(l.from, it.Stage)
		if moved {
			next.Stage = l.to
			acts = append(acts, activity(it, nil, ActivityStageChanged, text(string(it.Stage)), text(string(l.to)), nil))
		}
		if _, err := s.items().SaveItem(ctx, next); err != nil {
			return err
		}
		if err := s.insertActivities(ctx, acts); err != nil {
			return err
		}
		if !moved {
			return nil
		}
		return s.d.Audit.Log(ctx, auditEvent(l.sys, authz.PipelineItemUpdate, auditItemResource, it.ID, it.OrgID, map[string]any{
			"fields": []string{"stage"}, "from_stage": string(it.Stage), "to_stage": string(l.to),
			"source": l.source, l.refKey: l.ref.String(),
		}))
	})
}

// openLinked opens the company's record of l's target at l.to (design
// §4.4). A target that is no club or university (a platform package), or an
// event gone meanwhile, opens nothing.
func (s *service) openLinked(ctx context.Context, l linkedEvent) error {
	tg, ok, err := s.orderTargetOf(ctx, l.target)
	if err != nil || !ok {
		return err
	}
	var assignee *uuid.UUID
	if l.by != nil {
		member, err := s.d.Orgs.HasRole(ctx, l.orgID, *l.by, panelRoles...)
		if err != nil {
			return err
		}
		if member {
			assignee = new(*l.by)
		}
	}
	saved, err := s.items().InsertItem(ctx, Item{
		ID: uuid.NewV7(), OrgID: l.orgID, HostOrgID: tg.host, HostOrgKind: tg.hostKind, EventID: tg.eventID,
		EventTitleSnapshot: tg.title, EventStartsAtSnapshot: tg.startsAt, Stage: l.to, AssigneeUserID: assignee,
		CreatedBy: l.by, LastActivityAt: s.now(),
	})
	if err != nil {
		return err // a record opened meanwhile (ErrItemExists): the retry writes on it
	}
	acts := []Activity{activity(saved, nil, ActivityCreated, nil, text(string(l.to)), nil)}
	if assignee != nil {
		acts = append(acts, activity(saved, nil, ActivityAssigned, nil, nil, assignee))
	}
	acts = append(acts, activity(saved, nil, l.line, nil, l.value, new(l.ref)))
	if err := s.insertActivities(ctx, acts); err != nil {
		return err
	}
	meta := map[string]any{"stage": string(l.to), "host_org_id": tg.host.String(), "host_kind": string(tg.hostKind),
		"assigned": assignee != nil, "source": l.source, l.refKey: l.ref.String()}
	if tg.eventID != nil {
		meta["event_id"] = tg.eventID.String()
	}
	return s.d.Audit.Log(ctx, auditEvent(l.sys, authz.PipelineItemCreate, auditItemResource, saved.ID, l.orgID, meta))
}

// orderTargetOf resolves t for a new record: the event's organiser (06
// H-38) and snapshot, or the seller; a club or university of any status
// but closed (the company bought from it).
func (s *service) orderTargetOf(ctx context.Context, t orderTarget) (target, bool, error) {
	tg := target{host: t.host}
	if t.eventID != nil {
		ev, err := s.d.Events.Get(ctx, *t.eventID)
		switch {
		case errors.Is(err, ErrNotFound):
			return target{}, false, nil
		case err != nil:
			return target{}, false, err
		}
		title, starts := ev.Title, ev.StartsAt.UTC()
		tg = target{host: ev.OrgID, eventID: new(ev.ID), title: &title, startsAt: &starts}
	}
	o, err := s.d.Orgs.Get(ctx, tg.host)
	switch {
	case errors.Is(err, orgs.ErrNotFound):
		return target{}, false, nil
	case err != nil:
		return target{}, false, err
	case o.Status == orgs.StatusClosed:
		return target{}, false, nil
	}
	switch o.Kind {
	case orgs.KindClub:
		tg.hostKind = HostClub
	case orgs.KindUniversity:
		tg.hostKind = HostUniversity
	default:
		return target{}, false, nil
	}
	return tg, true, nil
}

// handleOrderCancelled is pipeline.link_order_cancelled.
func (s *service) handleOrderCancelled(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.OrderCancelled](e)
	if err != nil {
		return queue.Permanent(err)
	}
	return s.linkOrderEnded(ctx, p.OrderID, orderEndCancelled)
}

// handleOrderExpired is pipeline.link_order_expired.
func (s *service) handleOrderExpired(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.OrderExpired](e)
	if err != nil {
		return queue.Permanent(err)
	}
	return s.linkOrderEnded(ctx, p.OrderID, orderEndExpired)
}

// linkOrderEnded writes order_cancelled on the company's existing records
// of the order's targets (every line: a line dropped before still named
// its event); it opens none and moves no stage.
func (s *service) linkOrderEnded(ctx context.Context, orderID uuid.UUID, code string) error {
	o, lines, ok, err := s.companyOrder(ctx, orderID)
	if err != nil || !ok {
		return err
	}
	for _, t := range orderTargets(lines) {
		err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
			it, err := s.lockTarget(ctx, o.OrgID, t)
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			done, err := s.links().HasActivity(ctx, it.OrgID, it.ID, ActivityOrderCancelled, &o.ID)
			if err != nil || done {
				return err
			}
			if err := s.history().InsertActivity(ctx, activity(it, nil, ActivityOrderCancelled, nil, text(code), new(o.ID))); err != nil {
				return err
			}
			return s.items().TouchItem(ctx, it.OrgID, it.ID, s.now())
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// handleEventCancelled is pipeline.link_event_cancelled. An event that is
// not cancelled (a stale or forged payload) changes nothing.
func (s *service) handleEventCancelled(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.EventCancelled](e)
	if err != nil {
		return queue.Permanent(err)
	}
	ev, err := s.d.Events.Get(ctx, p.EventID)
	switch {
	case errors.Is(err, ErrNotFound):
		return nil
	case err != nil:
		return err
	case ev.Status != events.StatusCancelled:
		return nil
	}
	items, err := s.links().EventItems(ctx, ev.ID)
	if err != nil {
		return err
	}
	for _, it := range items {
		done, err := s.links().HasActivity(ctx, it.OrgID, it.ID, ActivityEventCancelled, nil)
		if err != nil {
			return err
		}
		if done {
			continue
		}
		if it.Stage != StageLost {
			if err := s.tellFollowers(ctx, it, tmplEventCancelled, e.ID); err != nil {
				return err
			}
		}
		err = s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
			cur, err := s.items().LockItem(ctx, it.OrgID, it.ID)
			if errors.Is(err, ErrNotFound) {
				return nil // deleted meanwhile
			}
			if err != nil {
				return err
			}
			done, err := s.links().HasActivity(ctx, cur.OrgID, cur.ID, ActivityEventCancelled, nil)
			if err != nil || done {
				return err
			}
			if err := s.history().InsertActivity(ctx, activity(cur, nil, ActivityEventCancelled, nil, nil, nil)); err != nil {
				return err
			}
			return s.items().TouchItem(ctx, cur.OrgID, cur.ID, s.now())
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// publicEvent reads an event whose facts a record may take now; ok is false
// for one that is gone or not live (liveEvent).
func (s *service) publicEvent(ctx context.Context, id uuid.UUID) (ev events.EventSummary, ok bool, err error) {
	ev, err = s.d.Events.Get(ctx, id)
	switch {
	case hidden(err):
		return events.EventSummary{}, false, nil
	case err != nil:
		return events.EventSummary{}, false, err
	}
	return ev, liveEvent(ev.Status, ev.Visibility), nil
}

// handleEventRescheduled is pipeline.link_event_rescheduled.
func (s *service) handleEventRescheduled(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.EventScheduleChanged](e)
	if err != nil {
		return queue.Permanent(err)
	}
	ev, ok, err := s.publicEvent(ctx, p.EventID)
	if err != nil || !ok {
		return err
	}
	return s.followStart(ctx, ev, e.ID)
}

// followStart brings the records of ev whose snapshot start is not its
// start up to date (an end or a place alone is no new date): the line, the
// snapshot and the notice, keyed by the domain event cause. ev comes from
// publicEvent.
func (s *service) followStart(ctx context.Context, ev events.EventSummary, cause uuid.UUID) error {
	starts := ev.StartsAt.UTC()
	moved := func(it Item) bool {
		return it.EventStartsAtSnapshot == nil || !it.EventStartsAtSnapshot.Equal(starts)
	}
	items, err := s.links().EventItems(ctx, ev.ID)
	if err != nil {
		return err
	}
	for _, it := range items {
		if !moved(it) {
			continue
		}
		if it.EventStartsAtSnapshot != nil && it.Stage != StageLost && ev.Status != events.StatusCancelled {
			if err := s.tellFollowers(ctx, it, tmplEventRescheduled, cause); err != nil {
				return err
			}
		}
		err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
			cur, err := s.items().LockItem(ctx, it.OrgID, it.ID)
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil || !moved(cur) {
				return err
			}
			next := cloneItem(cur)
			next.EventStartsAtSnapshot = &starts
			if _, err := s.links().SaveSnapshot(ctx, next); err != nil {
				return err
			}
			if cur.EventStartsAtSnapshot == nil {
				return nil // no former start to tell of
			}
			from, to := cur.EventStartsAtSnapshot.UTC().Format(time.RFC3339), starts.Format(time.RFC3339)
			if err := s.history().InsertActivity(ctx, activity(cur, nil, ActivityEventRescheduled, &from, &to, nil)); err != nil {
				return err
			}
			return s.items().TouchItem(ctx, cur.OrgID, cur.ID, s.now())
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// handleEventUpdated is pipeline.refresh_event_title: the title snapshot
// follows the event. The start is event.schedule_changed's, but for an
// event that became public again: what moved meanwhile was not followed.
func (s *service) handleEventUpdated(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.EventUpdated](e)
	if err != nil {
		return queue.Permanent(err)
	}
	ev, ok, err := s.publicEvent(ctx, p.EventID)
	if err != nil || !ok {
		return err
	}
	if err := s.followTitle(ctx, ev); err != nil {
		return err
	}
	if !slices.Contains(p.Fields, "visibility") || slices.Contains(p.Fields, "starts_at") {
		return nil // a start changed in the same edit has its own schedule_changed
	}
	return s.followStart(ctx, ev, e.ID)
}

// followTitle brings the title snapshot of ev's records up to date. ev
// comes from publicEvent.
func (s *service) followTitle(ctx context.Context, ev events.EventSummary) error {
	items, err := s.links().EventItems(ctx, ev.ID)
	if err != nil {
		return err
	}
	for _, it := range items {
		if it.EventTitleSnapshot != nil && *it.EventTitleSnapshot == ev.Title {
			continue
		}
		err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
			cur, err := s.items().LockItem(ctx, it.OrgID, it.ID)
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			next := cloneItem(cur)
			next.EventTitleSnapshot = new(ev.Title)
			_, err = s.links().SaveSnapshot(ctx, next)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// handleMembershipEnded is pipeline.release_assignee: a user who no longer
// sits on the company's panel (a role dropped while another stays changes
// nothing) leaves its records without an assignee.
func (s *service) handleMembershipEnded(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.MembershipEnded](e)
	if err != nil {
		return queue.Permanent(err)
	}
	if p.OrgKind != string(orgs.KindCompany) {
		return nil
	}
	still, err := s.d.Orgs.HasRole(ctx, p.OrgID, p.UserID, panelRoles...)
	if err != nil || still {
		return err
	}
	items, err := s.links().AssignedItems(ctx, p.OrgID, p.UserID)
	if err != nil {
		return err
	}
	sys := authz.SystemActor(ReleaseAssigneeTaskName)
	for _, it := range items {
		err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
			cur, err := s.items().LockItem(ctx, it.OrgID, it.ID)
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil || !sameUser(cur.AssigneeUserID, p.UserID) {
				return err
			}
			next := cloneItem(cur)
			next.AssigneeUserID, next.LastActivityAt = nil, s.now()
			if _, err := s.items().SaveItem(ctx, next); err != nil {
				return err
			}
			if err := s.history().InsertActivity(ctx, activity(cur, nil, ActivityAssigneeLeft, nil, nil, new(p.UserID))); err != nil {
				return err
			}
			return s.d.Audit.Log(ctx, auditEvent(sys, authz.PipelineItemUpdate, auditItemResource, cur.ID, cur.OrgID,
				map[string]any{"fields": []string{"assignee_user_id"}, "source": domainevent.TopicMembershipEnded}))
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// companyInquiry reads the inquiry of an inquiry event when its company is
// not closed; ok is false otherwise, and while the inquiries are closed
// (messaging knows none then).
func (s *service) companyInquiry(ctx context.Context, id uuid.UUID) (messaging.InquiryFacts, bool, error) {
	f, err := s.d.Inquiries.InquiryFacts(ctx, id)
	switch {
	case errors.Is(err, messaging.ErrNotFound):
		return messaging.InquiryFacts{}, false, nil
	case err != nil:
		return messaging.InquiryFacts{}, false, fmt.Errorf("pipeline: inquiry %s: %w", id, err)
	}
	co, err := s.d.Orgs.Get(ctx, f.OrgID)
	switch {
	case errors.Is(err, orgs.ErrNotFound):
		return messaging.InquiryFacts{}, false, nil
	case err != nil:
		return messaging.InquiryFacts{}, false, err
	}
	return f, co.Status != orgs.StatusClosed, nil
}

// handleInquirySent is pipeline.link_inquiry_sent.
func (s *service) handleInquirySent(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.ClubInquiryCreated](e)
	if err != nil {
		return queue.Permanent(err)
	}
	f, ok, err := s.companyInquiry(ctx, p.ClubInquiryID)
	if err != nil || !ok {
		return err
	}
	return s.link(ctx, linkedEvent{
		sys: authz.SystemActor(LinkInquirySentTaskName), orgID: f.OrgID, target: orderTarget{eventID: f.EventID, host: f.HostOrgID},
		line: ActivityInquirySent, ref: f.ID, from: []Stage{StageInterested}, to: StageContacted, opens: true, by: f.SenderUserID,
		source: domainevent.TopicClubInquiryCreated, refKey: "club_inquiry_id",
	})
}

// handleInquiryAnswered is pipeline.link_inquiry_answered. An inquiry that
// is not answered (a stale or forged payload) changes nothing.
func (s *service) handleInquiryAnswered(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.ClubInquiryAnswered](e)
	if err != nil {
		return queue.Permanent(err)
	}
	f, ok, err := s.companyInquiry(ctx, p.ClubInquiryID)
	if err != nil || !ok {
		return err
	}
	l := linkedEvent{
		sys: authz.SystemActor(LinkInquiryAnsweredTaskName), orgID: f.OrgID, target: orderTarget{eventID: f.EventID, host: f.HostOrgID},
		line: ActivityInquiryAnswered, value: text(string(f.Status)), ref: f.ID,
		source: domainevent.TopicClubInquiryAnswered, refKey: "club_inquiry_id",
	}
	switch f.Status {
	case messaging.InquiryAccepted:
		l.from, l.to = []Stage{StageInterested, StageContacted}, StageNegotiating
	case messaging.InquiryDeclined: // the record stays where the company put it
	default:
		return nil
	}
	return s.link(ctx, l)
}

// insertActivities appends history rows in order.
func (s *service) insertActivities(ctx context.Context, acts []Activity) error {
	for _, a := range acts {
		if err := s.history().InsertActivity(ctx, a); err != nil {
			return err
		}
	}
	return nil
}

// tellFollowers sends tmpl about it to its assignee while they sit on the
// company's panel or, without one, to the company's admins: the company
// hears of its followed event either way. A closed or suspended company
// hears nothing. The dedupe key (the event, the record, the recipient)
// makes a retried task a no-op.
func (s *service) tellFollowers(ctx context.Context, it Item, tmpl string, eventID uuid.UUID) error {
	to, err := s.followers(ctx, it)
	if err != nil {
		return err
	}
	data := map[string]any{"item_id": it.ID, "org_id": it.OrgID}
	if it.EventID != nil {
		data["event_id"] = *it.EventID
	}
	for _, u := range to {
		key := tmpl + ":" + eventID.String() + ":" + it.ID.String() + ":" + u.String()
		if err := s.notice(ctx, u, it.HostOrgID, it.OrgID, tmpl, key, data); err != nil {
			return err
		}
	}
	return nil
}

// followers returns who hears of a record's event.
func (s *service) followers(ctx context.Context, it Item) ([]uuid.UUID, error) {
	co, err := s.d.Orgs.Get(ctx, it.OrgID)
	switch {
	case errors.Is(err, orgs.ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, err
	case co.Status == orgs.StatusClosed || co.Status == orgs.StatusSuspended:
		return nil, nil
	}
	if it.AssigneeUserID != nil {
		ok, err := s.d.Orgs.HasRole(ctx, it.OrgID, *it.AssigneeUserID, panelRoles...)
		if err != nil || ok {
			return []uuid.UUID{*it.AssigneeUserID}, err
		}
	}
	ids, err := s.d.Orgs.ActiveMemberIDs(ctx, it.OrgID)
	if err != nil {
		return nil, err
	}
	var out []uuid.UUID
	for _, id := range ids {
		ok, err := s.d.Orgs.HasRole(ctx, it.OrgID, id, authz.MemberCompanyAdmin, authz.MemberCompanyOwner)
		if err != nil {
			return nil, err
		}
		if ok && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, nil
}

// notice sends one in-app notice (IDs only) linking the company's panel; a
// permanent failure is logged and skipped (a retry changes nothing).
func (s *service) notice(ctx context.Context, to, source, company uuid.UUID, tmpl, key string, data map[string]any) error {
	_, err := s.d.Sender.Send(ctx, notify.Message{
		UserID: new(to), Channel: notify.ChannelInApp, Category: notify.CategoryTransactional, Template: tmpl,
		SourceOrgID: new(source), LinkPath: notify.OrgLink(company), DedupeKey: key, Data: data,
	})
	switch {
	case err == nil:
		return nil
	case notify.IsPermanent(err):
		s.d.Log.LogAttrs(ctx, slog.LevelError, "pipeline notice not deliverable", slog.String("template", tmpl),
			slog.String("user_id", to.String()), slog.String("err", err.Error()))
		return nil
	}
	return err
}
