package stats

import (
	"time"

	"koro/internal/students"
)

// Estimate is a count about people the panel's org does not see one by
// one (06 H-61; students.AudienceCountDTO: null below 10, rounded down to
// its bucket from 10 on).
type Estimate = students.AudienceCountDTO

// RangeDTO is the period of a panel: whole days in Europe/Istanbul.
type RangeDTO struct {
	From string `json:"from" format:"date" doc:"First day (Europe/Istanbul), inclusive"`
	To   string `json:"to" format:"date" doc:"Last day (Europe/Istanbul), inclusive"`
}

// KeyCount is one row of an exact breakdown.
type KeyCount struct {
	Key   string `json:"key"`
	Count int    `json:"count"`
}

// KeyEstimate is one row of a breakdown about people: groups below 10 are
// left out, the others rounded down to their bucket.
type KeyEstimate struct {
	Key   string `json:"key"`
	Count int    `json:"count" doc:"Rounded down to its bucket (10 below 100, 50 below 1000, 100 below 10000, then 1000)"`
}

// ---- platform (getAdminStats)

// PlatformStats is the platform admin's summary (SR §8 Admin; §16-6).
type PlatformStats struct {
	Range   RangeDTO           `json:"range"`
	Users   PlatformUsersDTO   `json:"users"`
	Orgs    PlatformOrgsDTO    `json:"orgs"`
	Clubs   PlatformClubsDTO   `json:"clubs"`
	Content PlatformContentDTO `json:"content"`
	Events  PlatformEventsDTO  `json:"events"`
	Queues  PlatformQueuesDTO  `json:"queues"`
}

// PlatformUsersDTO counts the accounts.
type PlatformUsersDTO struct {
	Total            int        `json:"total" doc:"Every account, tombstones (erased) included"`
	ByStatus         []KeyCount `json:"by_status" doc:"pending_email, active, suspended, erased"`
	ByPersona        []KeyCount `json:"by_persona" doc:"Accounts that are not erased, by the role chosen at sign-up"`
	EmailVerified    int        `json:"email_verified" doc:"Accounts that are not erased with a verified e-mail address"`
	VerifiedStudents int        `json:"verified_students" doc:"Users with a student verification in effect now"`
	NewInRange       int        `json:"new_in_range" doc:"Accounts created in the range"`
}

// PlatformOrgsDTO counts the orgs by kind.
type PlatformOrgsDTO struct {
	ByKind     []OrgKindDTO `json:"by_kind"`
	NewInRange int          `json:"new_in_range" doc:"Orgs created in the range"`
}

// OrgKindDTO is the orgs of one kind by status.
type OrgKindDTO struct {
	Kind       string     `json:"kind" enum:"platform,university,club,company,ngo"`
	Total      int        `json:"total"`
	ByStatus   []KeyCount `json:"by_status" doc:"pending_review, active, suspended, closed"`
	NewInRange int        `json:"new_in_range"`
}

// PlatformClubsDTO is the activity of the clubs (BE-293).
type PlatformClubsDTO struct {
	ActiveInRange int `json:"active_in_range" doc:"Active clubs that held at least one event starting in the range (published or completed, started by now). Sensitive clubs and events of a sensitive category are left out"`
}

// PlatformContentDTO counts the posts and content reports.
type PlatformContentDTO struct {
	PostsByStatus    []KeyCount `json:"posts_by_status" doc:"draft, pending_review, published, hidden, removed"`
	PublishedInRange int        `json:"published_in_range" doc:"Posts first published in the range, whatever their status now"`
	ReportsByStatus  []KeyCount `json:"reports_by_status" doc:"open, in_review, actioned, dismissed"`
	ReportsInRange   int        `json:"reports_in_range" doc:"Content reports filed in the range"`
}

// PlatformEventsDTO counts the events.
type PlatformEventsDTO struct {
	Upcoming         int      `json:"upcoming" doc:"Published events that start after now, of any category and club"`
	HeldInRange      int      `json:"held_in_range" doc:"Published or completed events that started in the range by now. Like every figure of the range, without events of a sensitive category or of a sensitive club"`
	CancelledInRange int      `json:"cancelled_in_range" doc:"Cancelled events that were to start in the range"`
	Registered       int      `json:"registered" doc:"Places kept (confirmed, checked in, no-show) in the events held in the range"`
	CheckedIn        int      `json:"checked_in" doc:"Check-ins of those places"`
	AttendanceRate   *float64 `json:"attendance_rate" doc:"Check-ins / places kept over those events that use check-in (0–1; BE-291); null without a registration to one"`
}

// PlatformQueuesDTO is the size of the review queues.
type PlatformQueuesDTO struct {
	OrgReviews     int `json:"org_reviews" doc:"Orgs awaiting verification (pending_review)"`
	TaxIDReviews   int `json:"tax_id_reviews" doc:"Companies whose new tax identifier awaits a decision (adminListOrgs?tax_id_review=true; BE-206)"`
	ClubClaims     int `json:"club_claims" doc:"Pending club claims, every university"`
	ContentReports int `json:"content_reports" doc:"Content reports open or in review"`
	// The two below are shown only to a caller who may work the queue
	// (BE-192); null otherwise.
	KvkkRequests     *int `json:"kvkk_requests" doc:"Data subject (KVKK) requests awaiting action that the caller may work: every open request for the dpo, those awaiting the second approval for platform_admin; null without kvkk.dsr.list"`
	StudentDocuments *int `json:"student_documents" doc:"Student documents awaiting review; null without identity.edu_verification.list (support, platform_admin)"`
}

// ---- queues (getAdminQueues)

// QueueStats is the size of the platform's review queues for the caller
// (getAdminQueues; BE-196): every platform role asks, and each counter is
// a number only for a role that may work that queue (the queue's own list
// action, the rule of BE-192), null otherwise. Counts only, now.
type QueueStats struct {
	OrgReviews       *int `json:"org_reviews" doc:"Orgs awaiting verification (pending_review); null without orgs.org.list_admin (moderator, support, platform_admin)"`
	TaxIDReviews     *int `json:"tax_id_reviews" doc:"Companies whose new tax identifier awaits a decision (adminListOrgs?tax_id_review=true; BE-206); null without orgs.org.list_admin (moderator, support, platform_admin)"`
	ClubClaims       *int `json:"club_claims" doc:"Pending club claims, every university; null without directory.club_claim.list (support, platform_admin)"`
	ContentReports   *int `json:"content_reports" doc:"Content reports open or in review; null without feed.report.list (moderator, platform_admin)"`
	KvkkRequests     *int `json:"kvkk_requests" doc:"Data subject (KVKK) requests awaiting action that the caller may work: every open request for the dpo, those awaiting the second approval for platform_admin; null without kvkk.dsr.list"`
	StudentDocuments *int `json:"student_documents" doc:"Student documents awaiting review; null without identity.edu_verification.list (support, platform_admin)"`
	// The keys are the queues' own.
	OldestWaitingAt OldestWaitingDTO `json:"oldest_waiting_at" doc:"Since when the oldest item of each queue waits (BE-293); null when the queue is empty or not the caller's"`
}

// OldestWaitingDTO is the time the oldest item of each queue started waiting.
type OldestWaitingDTO struct {
	OrgReviews       *time.Time `json:"org_reviews" doc:"Its application"`
	TaxIDReviews     *time.Time `json:"tax_id_reviews" doc:"The change of its tax identifier"`
	ClubClaims       *time.Time `json:"club_claims" doc:"When the claim was made"`
	ContentReports   *time.Time `json:"content_reports" doc:"When the report was filed. Reports the caller has a stake in are passed over, as in adminListReports: it may be null with content_reports above 0"`
	KvkkRequests     *time.Time `json:"kvkk_requests" doc:"When the request was received (the legal period runs from it), among those kvkk_requests counts for the caller"`
	StudentDocuments *time.Time `json:"student_documents" doc:"When the document was sent"`
}

// ---- club (getClubStats)

// ClubStats is a club's panel (SR §8 Kulüp).
type ClubStats struct {
	Range       RangeDTO           `json:"range"`
	Members     ClubMembersDTO     `json:"members"`
	Events      ClubEventsDTO      `json:"events"`
	Sponsorship ClubSponsorshipDTO `json:"sponsorship"`
}

// ClubMembersDTO is the club's members and their growth.
type ClubMembersDTO struct {
	Active          int        `json:"active" doc:"Active members now (every role)"`
	PendingRequests int        `json:"pending_requests" doc:"Join requests awaiting a decision now"`
	JoinedInRange   int        `json:"joined_in_range" doc:"Memberships that started in the range (a role change is not a join)"`
	LeftInRange     int        `json:"left_in_range" doc:"Memberships that ended in the range (a role change is not a departure)"`
	NetGrowth       int        `json:"net_growth" doc:"joined_in_range − left_in_range"`
	Monthly         []MonthDTO `json:"monthly" doc:"Every calendar month of the range (Europe/Istanbul), oldest first"`
}

// MonthDTO is one month of the membership growth.
type MonthDTO struct {
	Month  string `json:"month" doc:"YYYY-MM"`
	Joined int    `json:"joined"`
	Left   int    `json:"left"`
}

// ClubEventsDTO is the club's events that start in the range.
type ClubEventsDTO struct {
	Count      int `json:"count" doc:"Events that start in the range and were published (cancelled ones excluded)"`
	Cancelled  int `json:"cancelled"`
	Registered int `json:"registered" doc:"Places kept (confirmed, checked in, no-show) in the events held by now"`
	CheckedIn  int `json:"checked_in"`
	NoShow     int `json:"no_show"`
	// The rate's own figures: an event without check-in has no check-ins to count.
	AttendanceRegistered int            `json:"attendance_registered" doc:"Of registered, the places kept in events that use check-in (checkin_enabled)"`
	AttendanceCheckedIn  int            `json:"attendance_checked_in" doc:"Of checked_in, those of events that use check-in"`
	AttendanceRate       *float64       `json:"attendance_rate" doc:"attendance_checked_in / attendance_registered (0–1; BE-291): the events held by now that use check-in; null without a registration to one"`
	Items                []ClubEventDTO `json:"items" doc:"The latest events of the range first, at most 50"`
	Partial              bool           `json:"partial" doc:"The range holds more than 500 events: the figures cover the latest 500"`
}

// ClubEventDTO is one event of the club's panel.
type ClubEventDTO struct {
	EventID        string    `json:"event_id" format:"uuid"`
	Title          string    `json:"title"`
	Status         string    `json:"status" enum:"published,cancelled,completed"`
	StartsAt       time.Time `json:"starts_at"`
	EndsAt         time.Time `json:"ends_at"`
	CheckinEnabled bool      `json:"checkin_enabled" doc:"The event uses check-in: false leaves it out of the attendance rates"`
	Held           bool      `json:"held" doc:"The event started by now and was not cancelled"`
	Registered     int       `json:"registered"`
	CheckedIn      int       `json:"checked_in"`
	NoShow         int       `json:"no_show"`
	AttendanceRate *float64  `json:"attendance_rate" doc:"checked_in / registered once held; null before, without a registration or without check-in (checkin_enabled false)"`
}

// ClubSponsorshipDTO is the orders companies placed on the club's
// offerings in the range (sponsorship requests), each once.
type ClubSponsorshipDTO struct {
	Orders   int        `json:"orders"`
	ByStatus []KeyCount `json:"by_status" doc:"Order status now: awaiting_payment, paid, in_fulfilment, completed, cancelled, expired, partially_refunded, refunded, disputed"`
}

// ---- club (getClubRegistrationTrend)

// ClubTrend is how the places of a club's next event filled up, next to
// its previous event (BE-293). Counts by day only; no person.
type ClubTrend struct {
	Next     *EventTrendDTO `json:"next" doc:"The club's published event that takes registrations and starts first after now (up to a year ahead); null when there is none"`
	Previous *EventTrendDTO `json:"previous" doc:"The event to compare with: the club's latest event that is over, was not cancelled, took registrations, started in the last 12 months and kept at least 10 places; null when there is none, or no next event"`
}

// EventTrendDTO is one event's places held by day.
type EventTrendDTO struct {
	_        struct{}      `nullable:"true"`
	EventID  string        `json:"event_id" format:"uuid"`
	Title    string        `json:"title"`
	StartsAt time.Time     `json:"starts_at"`
	Days     []TrendDayDTO `json:"days" doc:"Every day from the first registration (at most 366 days before the event; before the first day nobody was registered) to today for next, to the event's start for previous; oldest first"`
}

// TrendDayDTO is one day of the trend.
type TrendDayDTO struct {
	Date       string `json:"date" format:"date" doc:"Europe/Istanbul"`
	DaysLeft   int    `json:"days_left" minimum:"0" doc:"Days from date to the day the event starts: match the two events on it"`
	Registered int    `json:"registered" minimum:"0" doc:"Places held at the end of the day (confirmed by then and not cancelled by then); by now for today"`
}

// ---- company (getCompanyStats)

// CompanyStats is a company's panel (SR §8 Şirket). New sections are new
// fields (the web reads the ones it knows).
type CompanyStats struct {
	Range           RangeDTO              `json:"range"`
	Audience        CompanyAudienceDTO    `json:"audience"`
	Posts           CompanyPostsDTO       `json:"posts"`
	Dispatches      CompanyDispatchesDTO  `json:"dispatches"`
	ContactRequests CompanyContactsDTO    `json:"contact_requests"`
	Package         []FeatureUsageDTO     `json:"package"`
	Sponsorship     CompanySponsorshipDTO `json:"sponsorship"`
}

// CompanyAudienceDTO is the company's saved audiences with their stored
// estimates (no new count: the daily count budget is not spent). Other
// filters are countAudience's.
type CompanyAudienceDTO struct {
	ActiveSegments int                  `json:"active_segments"`
	Segments       []SegmentEstimateDTO `json:"segments" doc:"Largest estimate first, at most 20"`
}

// SegmentEstimateDTO is one saved audience.
type SegmentEstimateDTO struct {
	SegmentID string     `json:"segment_id" format:"uuid"`
	Name      string     `json:"name"`
	Estimate  Estimate   `json:"estimate"`
	CountedAt *time.Time `json:"counted_at,omitempty"`
}

// CompanyPostsDTO is the reach of the posts published in the range.
type CompanyPostsDTO struct {
	Published int `json:"published"`
	Targeted  int `json:"targeted" doc:"Of which targeted (segment audience)"`
	Likes     int `json:"likes" doc:"Likes the posts hold now"`
	Saves     int `json:"saves" doc:"Saves the posts hold now"`
}

// CompanyDispatchesDTO is the notification dispatches created in the range.
type CompanyDispatchesDTO struct {
	Count    int        `json:"count"`
	ByStatus []KeyCount `json:"by_status" doc:"scheduled, running, completed, cancelled, failed"`
	Eligible Estimate   `json:"eligible" doc:"Students the dispatches addressed, as one estimate"`
	Sent     Estimate   `json:"sent" doc:"Students notified, as one estimate"`
}

// CompanyContactsDTO is the contact requests sent in the range.
type CompanyContactsDTO struct {
	Sent           int        `json:"sent"`
	ByStatus       []KeyCount `json:"by_status" doc:"Effective status: pending, accepted, declined, expired, withdrawn"`
	AcceptanceRate *float64   `json:"acceptance_rate" doc:"accepted / (accepted + declined + expired) (0–1); null before any answer"`
}

// FeatureUsageDTO is one feature of the company's package over its rights
// usable now.
type FeatureUsageDTO struct {
	Feature     string     `json:"feature" enum:"targeted_post,targeted_dispatch,contact_request,discovery_access"`
	Total       int        `json:"total" doc:"Units of the usable rights (quota features)"`
	Used        int        `json:"used"`
	Remaining   int        `json:"remaining"`
	AccessUntil *time.Time `json:"access_until,omitempty" doc:"discovery_access: end of the running right"`
}

// CompanySponsorshipDTO is the orders the company placed in the range
// (the clubs' offerings and Koro's packages), their delivery, and the
// events its lines are bound to (BE-189; SR §8 "etkinlik ve sponsorluk
// sonuçları"). The company sees these orders one by one: the counts are
// exact; no amount and no person.
type CompanySponsorshipDTO struct {
	Orders               int                 `json:"orders" doc:"Orders placed in the range"`
	ByStatus             []KeyCount          `json:"by_status" doc:"Order status now: awaiting_payment, paid, in_fulfilment, completed, cancelled, expired, partially_refunded, refunded, disputed"`
	Lines                int                 `json:"lines" doc:"Lines of those orders delivered by a seller (Koro's feature rights and lines dropped from an unpaid order left out)"`
	ByFulfillment        []KeyCount          `json:"by_fulfillment" doc:"Delivery status of those lines now: pending, marked, fulfilled, disputed, cancelled"`
	Delivered            int                 `json:"delivered" doc:"Of the lines, fulfilled: the company confirmed, the dispute window elapsed or an admin resolved a dispute"`
	AwaitingDelivery     int                 `json:"awaiting_delivery" doc:"Open pending lines, including orders awaiting payment (listOrgPurchaseLines pending). Closed orders and fully refunded services are excluded"`
	AwaitingConfirmation int                 `json:"awaiting_confirmation" doc:"Open lines marked delivered by the seller (listOrgPurchaseLines marked). Closed orders and fully refunded services are excluded"`
	EventCount           int                 `json:"event_count" doc:"Events the lines of those orders are bound to"`
	Events               []SponsoredEventDTO `json:"events" doc:"Those events, the latest order first, at most 50 (event_count says how many there are)"`
}

// SponsoredEventDTO is one event the company's lines of the range are
// bound to (an offering of the event's organiser, 06 H-55).
type SponsoredEventDTO struct {
	EventID          string                     `json:"event_id" format:"uuid"`
	Title            string                     `json:"title" doc:"Empty, like starts_at and status absent, when the event cannot be read (it is kept while a line holds it)"`
	StartsAt         *time.Time                 `json:"starts_at,omitempty"`
	Status           string                     `json:"status,omitempty" enum:"draft,published,cancelled,completed" doc:"The event's status now"`
	Held             bool                       `json:"held" doc:"The event started by now and was not cancelled"`
	OrganizerID      string                     `json:"organizer_org_id" format:"uuid" doc:"The org that holds the event and sold the lines (a club, mostly)"`
	OrganizerName    string                     `json:"organizer_name"`
	OrganizerKind    string                     `json:"organizer_kind" enum:"platform,university,club,company,ngo"`
	Orders           int                        `json:"orders" doc:"Orders of the range that hold a line of the event"`
	OrderStatuses    []KeyCount                 `json:"order_statuses" doc:"Those orders by their status now (keys as sponsorship.by_status)"`
	Lines            int                        `json:"lines"`
	ByFulfillment    []KeyCount                 `json:"by_fulfillment" doc:"The event's lines by delivery status now (keys as sponsorship.by_fulfillment)"`
	Delivered        int                        `json:"delivered" doc:"Of the lines, fulfilled"`
	HasEvidence      bool                       `json:"has_evidence" doc:"The seller attached a delivery evidence to at least one line that was not rejected"`
	EvidenceAttached int                        `json:"evidence_attached" doc:"Lines with a delivery evidence, clean or not scanned yet (getOrderLineEvidence on the line)"`
	EvidenceRejected int                        `json:"evidence_rejected" doc:"Lines whose evidence the scan rejected: the seller uploads it again"`
	LastOrderedAt    time.Time                  `json:"last_ordered_at" doc:"The latest placement of those orders"`
	Participation    *SponsoredParticipationDTO `json:"participation" doc:"null before the event is held, for an event of a sensitive category or a sensitive club, or when the figure is not available"`
}

// SponsoredParticipationDTO is the participation of a held sponsored event,
// as estimates (06 H-61: the company does not see the participants).
type SponsoredParticipationDTO struct {
	_          struct{} `nullable:"true"`
	Registered Estimate `json:"registered" doc:"Places kept: confirmed, checked in, no-show"`
	CheckedIn  Estimate `json:"checked_in"`
}

// ---- university (getUniversityStats)

// UniversityStats is a university's panel (SR §8 Kurum / Yönetici).
type UniversityStats struct {
	Range    RangeDTO              `json:"range" doc:"The period answered: the whole calendar months the asked range touches, the month under way up to today. It can be wider than the asked range; show this one"`
	Students UniversityStudentsDTO `json:"students"`
	Clubs    UniversityClubsDTO    `json:"clubs"`
	Pending  UniversityPendingDTO  `json:"pending"`
}

// UniversityStudentsDTO is the university's active students, one
// breakdown at a time; a group below 10 is left out.
type UniversityStudentsDTO struct {
	Total         Estimate      `json:"total"`
	NewInRange    Estimate      `json:"new_in_range" doc:"Active student profiles created in the range: at least count, a lower bound that can be up to 19 below the exact number before the rounding to its bucket. null: fewer than 20 (always below 10)"`
	ByDegreeLevel []KeyEstimate `json:"by_degree_level" doc:"associate, bachelor, master, doctorate"`
	ByClassYear   []KeyEstimate `json:"by_class_year" doc:"1–8"`
	ByDepartment  []KeyEstimate `json:"by_department" doc:"Department IDs (names: the directory's departments)"`
	ByFaculty     []KeyEstimate `json:"by_faculty" doc:"Faculty IDs (names: the directory's faculties); a faculty sums its departments, students of a department outside any faculty are in none"`
}

// UniversityClubsDTO is the event density of the university's clubs.
// Sensitive clubs and events of a sensitive category are left out of the
// activity figures.
type UniversityClubsDTO struct {
	Total         int               `json:"total" doc:"Clubs of the university in the catalog"`
	Claimed       int               `json:"claimed" doc:"Clubs with a club_admin"`
	ActiveInRange int               `json:"active_in_range" doc:"Clubs with at least one event in the range"`
	EventsInRange int               `json:"events_in_range"`
	Participants  Estimate          `json:"participants" doc:"Places kept in the clubs' events held by now, a lower bound like students.new_in_range (null: fewer than 20)"`
	Items         []ClubActivityDTO `json:"items" doc:"The most active clubs first, at most 50"`
}

// ClubActivityDTO is one club's events of the range.
type ClubActivityDTO struct {
	OrgID        string   `json:"org_id" format:"uuid"`
	Name         string   `json:"name"`
	Events       int      `json:"events"`
	Participants Estimate `json:"participants" doc:"Places kept in the club's events held by now, a lower bound like students.new_in_range (null: fewer than 20)"`
}

// UniversityPendingDTO is what waits for the university's decision now.
type UniversityPendingDTO struct {
	ClubClaims        int `json:"club_claims" doc:"Pending claims of its non-sensitive clubs, not yet escalated to the platform"`
	OfferingApprovals int `json:"offering_approvals" doc:"Offerings of its clubs that wait for its decision"`
}

// ---- the org panels' home page (getOrgHomeSummary; BE-234)

// HomeSummary is an org panel's home page ("what should I do today"): what
// waits for the caller now, a club's next event and four figures of the
// last 30 days. It holds only what the caller may work: a to-do item the
// caller may not work is not in Todos, and NextEvent and Metrics are left
// out (not null) when the caller may not read them.
type HomeSummary struct {
	OrgKind   string            `json:"org_kind" enum:"club,company,university"`
	Range     RangeDTO          `json:"range" doc:"The period of metrics: the last 30 days, today included (Europe/Istanbul)"`
	Todos     []HomeTodoDTO     `json:"todos" doc:"The to-do items of the org's kind that the caller may work, in the order to show; each is gated by the list action of its module and missing without it. A count of 0 means nothing to do (hide the row); an empty list means no work the caller may see. club: membership_requests (orgs.member.list), event_suggestions (ingest.suggestion.list), orders_to_deliver (orders.line.list_sales), payout_account_missing (catalog.offering.list_org and parties.payee.list); company: orders_awaiting_payment, deliveries_to_confirm (orders.order.list), pipeline_due (pipeline.item.list: the open follow-up records whose next step is today or before, the caller's or nobody's); university: offering_approvals (catalog.offering.university_decide), club_claims (directory.club_claim.list, the representative's queue)"`
	NextEvent *HomeNextEventDTO `json:"next_event,omitempty" doc:"A club's next event: its published event that has not ended and starts first (one under way included, up to a year ahead). Missing when there is none, for another kind of org, or without events.event.list_org"`
	Metrics   []HomeMetricDTO   `json:"metrics,omitempty" doc:"Four figures of the range, in the order to show; missing without the kind's panel action (stats.club.read, stats.company.read, stats.university.read). club: members, registrations, attendance_rate, sponsorship_orders; company: posts_published, contact_requests_sent, contact_acceptance_rate, orders_placed; university: clubs, active_clubs, club_events, participants"`
}

// HomeTodoDTO is one to-do item of the home page: how many things wait now.
type HomeTodoDTO struct {
	Key   string `json:"key" enum:"membership_requests,event_suggestions,orders_to_deliver,payout_account_missing,orders_awaiting_payment,deliveries_to_confirm,pipeline_due,offering_approvals,club_claims" doc:"membership_requests: join requests awaiting a decision; event_suggestions: upcoming imported events waiting for the club (listClubImportedEvents); orders_to_deliver: orders on the club's offerings paid or in fulfilment; payout_account_missing: 1 when the club has an offering (drafts included) and no payee that can be paid now (active, with an approved bank account), else 0; orders_awaiting_payment: the company's orders awaiting payment; deliveries_to_confirm: lines of the company's orders marked delivered by the seller, awaiting the company's confirmation or dispute; pipeline_due: the company's open follow-up records (İzlenenler) whose next step falls today or before (Europe/Istanbul), assigned to the caller or to nobody; offering_approvals: offerings of the university's clubs awaiting its decision; club_claims: claims of its clubs its representative decides"`
	Count int    `json:"count" minimum:"0"`
	More  bool   `json:"more" doc:"There are more than count (event_suggestions counts the first 100): show it as count+"`
}

// HomeNextEventDTO is a club's next event: its title, time and the places kept.
type HomeNextEventDTO struct {
	EventID    string    `json:"event_id" format:"uuid"`
	Title      string    `json:"title"`
	StartsAt   time.Time `json:"starts_at"`
	EndsAt     time.Time `json:"ends_at"`
	Registered int       `json:"registered" doc:"Registrations that keep their place (confirmed, checked in, no-show)"`
}

// HomeMetricDTO is one figure of the home page's range.
type HomeMetricDTO struct {
	Key    string   `json:"key" enum:"members,registrations,attendance_rate,sponsorship_orders,posts_published,contact_requests_sent,contact_acceptance_rate,orders_placed,clubs,active_clubs,club_events,participants" doc:"members: active members now; registrations: places kept in the club's events held in the range; attendance_rate: checked in / registrations of those events that use check-in, null without such a registration; sponsorship_orders: orders placed on the club's offerings; posts_published: the company's posts published; contact_requests_sent: its contact requests; contact_acceptance_rate: accepted / answered (accepted, declined, expired); orders_placed: its orders; clubs: the university's clubs; active_clubs: its clubs with an event in the range; club_events: their events; participants: places kept in those events, a lower bound like getUniversityStats' (null: fewer than 20; sensitive clubs and events of a sensitive category left out)"`
	Format string   `json:"format" enum:"count,rate,estimate" doc:"count: an exact count; rate: a ratio from 0 to 1, three decimals; estimate: a count about people rounded down to its bucket (10 below 100, 50 below 1000, 100 below 10000, then 1000)"`
	Value  *float64 `json:"value" doc:"null: a rate without a whole, or an estimate too small to show (always below 10)"`
}
