package pipeline

import (
	"time"

	"koro/internal/platform/db"
	"koro/internal/platform/httpx"
)

// PipelinePersonDTO is a member of the company on a record: the first name
// and the initial of the last name (empty for an erased account).
type PipelinePersonDTO struct {
	UserID      string `json:"user_id" format:"uuid"`
	DisplayName string `json:"display_name" doc:"First name and last initial (\"Ayşe K.\"); empty for an erased account"`
}

// PipelineEventDTO is the event of a record.
type PipelineEventDTO struct {
	EventID  string     `json:"event_id,omitempty" format:"uuid" doc:"Absent once the event is deleted"`
	Live     bool       `json:"live" doc:"true: read now (public; published, cancelled or over); false: the title and start taken when the record was opened"`
	Deleted  bool       `json:"deleted" doc:"The event no longer exists"`
	Slug     string     `json:"slug,omitempty" doc:"The public page's slug (live only)"`
	Title    string     `json:"title"`
	Status   string     `json:"status,omitempty" enum:"published,cancelled,completed" doc:"Live only"`
	StartsAt *time.Time `json:"starts_at,omitempty"`
	EndsAt   *time.Time `json:"ends_at,omitempty" doc:"Live only"`
	Category string     `json:"category,omitempty" doc:"getPipelineItem, live only"`
	Format   string     `json:"format,omitempty" doc:"getPipelineItem, live only"`
	City     string     `json:"city,omitempty" doc:"getPipelineItem, live only"`
	CoverURL string     `json:"cover_public_url,omitempty" doc:"getPipelineItem, live only: the permanent public cover"`
}

// PipelineUniversityDTO is the university of a club counterpart.
type PipelineUniversityDTO struct {
	UniversityID string `json:"university_id" format:"uuid"`
	Name         string `json:"name"`
	ShortName    string `json:"short_name,omitempty"`
}

// PipelineHostDTO is the counterpart of a record (its public card).
type PipelineHostDTO struct {
	OrgID         string                 `json:"org_id" format:"uuid"`
	Kind          string                 `json:"kind" enum:"club,university"`
	Name          string                 `json:"name"`
	Slug          string                 `json:"slug,omitempty"`
	Status        string                 `json:"status,omitempty" doc:"The org's status (active, suspended, closed)"`
	LogoPublicURL string                 `json:"logo_public_url,omitempty"`
	University    *PipelineUniversityDTO `json:"university,omitempty" doc:"A club's university"`
	Claimed       *bool                  `json:"claimed,omitempty" doc:"getPipelineItem of a club's record: the club is run on Koro by its admins"`
}

// PipelineItemDTO is a follow-up record (design §5.1).
type PipelineItemDTO struct {
	ItemID         string              `json:"item_id" format:"uuid"`
	Stage          string              `json:"stage" enum:"interested,contacted,negotiating,won,lost"`
	LostReason     string              `json:"lost_reason,omitempty" enum:"budget,timing,no_response,club_declined,audience_mismatch,other"`
	ClosedAt       *time.Time          `json:"closed_at,omitempty" doc:"Set while won or lost"`
	Assignee       *PipelinePersonDTO  `json:"assignee,omitempty"`
	NextStep       string              `json:"next_step,omitempty"`
	NextStepOn     string              `json:"next_step_on,omitempty" format:"date"`
	Overdue        bool                `json:"overdue" doc:"Open and the next step's day is before today (Europe/Istanbul)"`
	Event          *PipelineEventDTO   `json:"event,omitempty" doc:"Absent on a club-level record"`
	Host           PipelineHostDTO     `json:"host"`
	CreatedBy      *PipelinePersonDTO  `json:"created_by,omitempty" doc:"Absent once the creator's account is erased"`
	LastActivityAt time.Time           `json:"last_activity_at"`
	CreatedAt      time.Time           `json:"created_at"`
	UpdatedAt      time.Time           `json:"updated_at"`
	Inquiry        *PipelineInquiryDTO `json:"inquiry,omitempty" doc:"The company's inquiry about the record's event or, on a club-level record, to its club or university (BE-292): the open one, otherwise the latest. Absent without one and while the inquiries are closed (getClubInquiryStatus)"`
	Orders         *[]PipelineOrderDTO `json:"orders,omitempty" doc:"getPipelineItem and the writes' answers, only for the company's admins (company_owner, company_admin: orders.order.create, as the calendar's sponsored mark; absent for a recruiter): the company's orders at the record's event or, without one, those Koro linked to it (order.placed); at most 20, newest first"`
}

// PipelineInquiryDTO is the state of the inquiry of a record (BE-292): the
// board tells an answer from it without reading the inquiry.
type PipelineInquiryDTO struct {
	ClubInquiryID string     `json:"club_inquiry_id" format:"uuid" doc:"getSentClubInquiry"`
	Status        string     `json:"status" enum:"sent,seen,accepted,declined,withdrawn,expired" doc:"ClubInquiryDTO's status"`
	RespondedAt   *time.Time `json:"responded_at,omitempty" doc:"When the club or university accepted or declined"`
	EndedAt       *time.Time `json:"ended_at,omitempty" doc:"An accepted inquiry whose correspondence a side ended"`
	UnreadCount   int        `json:"unread_count" doc:"The club's or university's messages the company has not opened"`
}

// PipelineOrderDTO is an order linked to a record (BE-288).
type PipelineOrderDTO struct {
	OrderID     string    `json:"order_id" format:"uuid"`
	OrderNo     string    `json:"order_no" doc:"The bank transfer reference code"`
	Status      string    `json:"status" doc:"The order's status (getOrder's buyer view)"`
	TotalAmount int64     `json:"total_amount" doc:"In kuruş"`
	Currency    string    `json:"currency"`
	PlacedAt    time.Time `json:"placed_at"`
}

// PipelineStageCountsDTO is the number of records per stage.
type PipelineStageCountsDTO struct {
	Interested  int `json:"interested"`
	Contacted   int `json:"contacted"`
	Negotiating int `json:"negotiating"`
	Won         int `json:"won"`
	Lost        int `json:"lost"`
}

// PipelineItemList is the body of listPipelineItems.
type PipelineItemList struct {
	Items         []PipelineItemDTO       `json:"items"`
	NextCursor    string                  `json:"next_cursor,omitempty"`
	CountsByStage *PipelineStageCountsDTO `json:"counts_by_stage,omitempty" doc:"With counts=true"`
}

// PipelineRefDTO is what a history row speaks of.
type PipelineRefDTO struct {
	Kind string `json:"kind" enum:"user,note,order,inquiry"`
	ID   string `json:"id" format:"uuid"`
}

// PipelineTimelineEntryDTO is one line of a record's timeline.
type PipelineTimelineEntryDTO struct {
	EntryID    string             `json:"entry_id" format:"uuid"`
	Type       string             `json:"type" enum:"note,activity"`
	Kind       string             `json:"kind" doc:"A note: note, call, email, meeting. An activity: created, stage_changed, reopened, assigned, unassigned, next_step_set, note_deleted; Koro's own (system: true; BE-288): order_placed, order_cancelled, event_cancelled, event_rescheduled, assignee_left, inquiry_sent, inquiry_answered (BE-289)"`
	Body       string             `json:"body,omitempty" doc:"A note's text"`
	OccurredOn string             `json:"occurred_on,omitempty" format:"date" doc:"A note: the day the contact happened"`
	FromValue  string             `json:"from_value,omitempty" doc:"An activity: the former code (a stage, a day, the former start of event_rescheduled; empty: none)"`
	ToValue    string             `json:"to_value,omitempty" doc:"An activity: the new code (a stage, a day, a note's kind, the new start of event_rescheduled (RFC 3339), cancelled or expired on order_cancelled, accepted or declined on inquiry_answered; empty: none)"`
	Ref        *PipelineRefDTO    `json:"ref,omitempty" doc:"An activity: the user assigned, unassigned or who left (assignee_left), the note deleted, the order placed or cancelled (order: getOrder of the company's panel), the inquiry sent or answered (inquiry: getSentClubInquiry)"`
	Actor      *PipelinePersonDTO `json:"actor,omitempty" doc:"Who wrote or did it; absent: Koro (system) or an erased account"`
	System     bool               `json:"system" doc:"No actor: Koro's own line (or an erased account's)"`
	CanDelete  bool               `json:"can_delete" doc:"A note the caller may delete"`
	CreatedAt  time.Time          `json:"created_at"`
}

// PipelineTimeline is the body of listPipelineItemTimeline.
type PipelineTimeline struct {
	Items      []PipelineTimelineEntryDTO `json:"items"`
	NextCursor string                     `json:"next_cursor,omitempty"`
}

func personDTO(p *Person) *PipelinePersonDTO {
	if p == nil {
		return nil
	}
	return &PipelinePersonDTO{UserID: p.UserID.String(), DisplayName: p.DisplayName}
}

func itemDTO(v ItemView) PipelineItemDTO {
	it := v.Item
	out := PipelineItemDTO{
		ItemID: it.ID.String(), Stage: string(it.Stage), ClosedAt: db.UTCPtr(it.ClosedAt), Assignee: personDTO(v.Assignee),
		Overdue: v.Overdue, Host: hostDTO(v.Host), CreatedBy: personDTO(v.CreatedBy), LastActivityAt: it.LastActivityAt.UTC(),
		CreatedAt: it.CreatedAt.UTC(), UpdatedAt: it.UpdatedAt.UTC(),
	}
	if it.LostReason != nil {
		out.LostReason = string(*it.LostReason)
	}
	if it.NextStep != nil {
		out.NextStep = *it.NextStep
	}
	if it.NextStepOn != nil {
		out.NextStepOn = it.NextStepOn.String()
	}
	if q := v.Inquiry; q != nil {
		out.Inquiry = &PipelineInquiryDTO{ClubInquiryID: q.ID.String(), Status: string(q.Status), RespondedAt: db.UTCPtr(q.RespondedAt),
			EndedAt: db.UTCPtr(q.EndedAt), UnreadCount: q.Unread}
	}
	if v.Orders != nil {
		os := make([]PipelineOrderDTO, len(*v.Orders))
		for i, o := range *v.Orders {
			os[i] = PipelineOrderDTO{OrderID: o.ID.String(), OrderNo: o.OrderNo, Status: o.Status, TotalAmount: o.TotalAmount,
				Currency: o.Currency, PlacedAt: o.PlacedAt.UTC()}
		}
		out.Orders = &os
	}
	if e := v.Event; e != nil {
		out.Event = &PipelineEventDTO{
			EventID: httpx.IDStr(e.ID), Live: e.Live, Deleted: e.Deleted, Slug: e.Slug, Title: e.Title, Status: e.Status,
			StartsAt: db.UTCPtr(e.StartsAt), EndsAt: db.UTCPtr(e.EndsAt), Category: e.Category, Format: e.Format, City: e.City,
			CoverURL: e.CoverURL,
		}
	}
	return out
}

func hostDTO(h HostCard) PipelineHostDTO {
	out := PipelineHostDTO{OrgID: h.OrgID.String(), Kind: string(h.Kind), Name: h.Name, Slug: h.Slug, Status: h.Status,
		LogoPublicURL: h.LogoURL, Claimed: h.Claimed}
	if u := h.University; u != nil {
		out.University = &PipelineUniversityDTO{UniversityID: u.ID.String(), Name: u.Name, ShortName: u.ShortName}
	}
	return out
}

func stageCounts(m map[Stage]int) PipelineStageCountsDTO {
	return PipelineStageCountsDTO{Interested: m[StageInterested], Contacted: m[StageContacted],
		Negotiating: m[StageNegotiating], Won: m[StageWon], Lost: m[StageLost]}
}

func entryDTO(e EntryView) PipelineTimelineEntryDTO {
	out := PipelineTimelineEntryDTO{EntryID: e.ID.String(), Type: string(e.Type), Kind: e.Kind, Body: e.Body,
		Actor: personDTO(e.Actor), System: e.ActorUserID == nil, CanDelete: e.CanDelete, CreatedAt: e.CreatedAt.UTC()}
	if e.OccurredOn != nil {
		out.OccurredOn = e.OccurredOn.String()
	}
	if e.FromValue != nil {
		out.FromValue = *e.FromValue
	}
	if e.ToValue != nil {
		out.ToValue = *e.ToValue
	}
	if e.RefID != nil {
		out.Ref = &PipelineRefDTO{Kind: ActivityKind(e.Kind).RefKind(), ID: e.RefID.String()}
	}
	return out
}

// PipelineCalendarEventDTO is the public facts of a calendar event.
type PipelineCalendarEventDTO struct {
	EventID  string    `json:"event_id" format:"uuid"`
	Slug     string    `json:"slug" doc:"The public page's slug"`
	Title    string    `json:"title"`
	Status   string    `json:"status" enum:"published,completed"`
	StartsAt time.Time `json:"starts_at"`
	EndsAt   time.Time `json:"ends_at"`
	Category string    `json:"category"`
	Format   string    `json:"format"`
	City     string    `json:"city,omitempty"`
	CoverURL string    `json:"cover_public_url,omitempty" doc:"The permanent public cover"`
}

// PipelineTrackingDTO is the company's record of a calendar event.
type PipelineTrackingDTO struct {
	ItemID     string             `json:"item_id" format:"uuid" doc:"getPipelineItem's record"`
	Stage      string             `json:"stage" enum:"interested,contacted,negotiating,won,lost"`
	Assignee   *PipelinePersonDTO `json:"assignee,omitempty"`
	NextStepOn string             `json:"next_step_on,omitempty" format:"date"`
	Overdue    bool               `json:"overdue" doc:"Open and the next step's day is before today (Europe/Istanbul)"`
}

// PipelineCalendarEntryDTO is one event of the company calendar with the
// company's own marks.
type PipelineCalendarEntryDTO struct {
	Event            PipelineCalendarEventDTO `json:"event"`
	Host             PipelineHostDTO          `json:"host" doc:"The organiser (claimed is not given here: getPipelineItem)"`
	Tracking         *PipelineTrackingDTO     `json:"tracking,omitempty" doc:"Present when the company follows the event"`
	Sponsored        *bool                    `json:"sponsored,omitempty" doc:"The company's admins only: it holds a line of a live order of the event"`
	HasOpenOfferings *bool                    `json:"has_open_offerings,omitempty" doc:"The company's admins only: the marketplace sells a package of the event"`
}

// PipelineCalendar is the body of listCompanyCalendar.
type PipelineCalendar struct {
	From      string                     `json:"from" format:"date" doc:"The window's first day"`
	To        string                     `json:"to" format:"date" doc:"The window's last day (included)"`
	Items     []PipelineCalendarEntryDTO `json:"items" doc:"Soonest first"`
	Truncated bool                       `json:"truncated" doc:"More events start in the window than the 500 listed: narrow it"`
}

func calendarDTO(c Calendar) PipelineCalendar {
	out := PipelineCalendar{From: c.From.String(), To: c.To.String(), Truncated: c.Truncated,
		Items: make([]PipelineCalendarEntryDTO, len(c.Items))}
	for i, e := range c.Items {
		ev := e.Event
		d := PipelineCalendarEntryDTO{
			Event: PipelineCalendarEventDTO{EventID: ev.ID.String(), Slug: ev.Slug, Title: ev.Title, Status: ev.Status,
				StartsAt: ev.StartsAt.UTC(), EndsAt: ev.EndsAt.UTC(), Category: ev.Category, Format: ev.Format, City: ev.City,
				CoverURL: ev.CoverURL},
			Host: hostDTO(e.Host), Sponsored: e.Sponsored, HasOpenOfferings: e.HasOfferings,
		}
		if t := e.Tracking; t != nil {
			d.Tracking = &PipelineTrackingDTO{ItemID: t.ItemID.String(), Stage: string(t.Stage), Assignee: personDTO(t.Assignee),
				Overdue: t.Overdue}
			if t.NextStepOn != nil {
				d.Tracking.NextStepOn = t.NextStepOn.String()
			}
		}
		out.Items[i] = d
	}
	return out
}
