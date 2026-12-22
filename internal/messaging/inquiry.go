package messaging

import (
	"context"
	"errors"
	"slices"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/events"
	"koro/internal/orgs"
	"koro/internal/platform/civil"
	"koro/internal/platform/clock"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/outbox"
	"koro/internal/platform/page"
	"koro/internal/platform/problem"
)

// ---- inquiries of companies to clubs and universities (BE-289)

// Limits of an inquiry (design §5.3, K3).
const (
	// InquiryTTL is how long an inquiry waits for the host's answer.
	InquiryTTL = 30 * 24 * time.Hour
	// MaxInquiriesPerDay is how many inquiries a company may write per
	// calendar day (Europe/Istanbul), whatever became of them.
	MaxInquiriesPerDay = 20
	// MaxInquiryUnanswered is how many messages the company may send, the
	// first one included, before the host answers or writes.
	MaxInquiryUnanswered = 3
	// InquiryDeclineCooldown is how long a company may not write to a host
	// again without an event after the host declined such an inquiry
	// (BE-292; the students' rule, 03 k19). An inquiry about an event is its
	// own subject: neither its decline nor its writing is concerned.
	InquiryDeclineCooldown = DeclineCooldown
	// minInquiryMessage bounds the first message of an inquiry; the later
	// ones and the host's take MinMessageText. MaxMessageText bounds all.
	minInquiryMessage = 10
)

// InquiryParty is the organization a caller acts for and its side.
type InquiryParty struct {
	Side  InquirySide
	OrgID uuid.UUID
}

// InquiryFrom is the path of the company orgID (/club-inquiries).
func InquiryFrom(orgID uuid.UUID) InquiryParty {
	return InquiryParty{Side: InquiryCompany, OrgID: orgID}
}

// InquiryTo is the path of the club or university orgID
// (/received-inquiries).
func InquiryTo(orgID uuid.UUID) InquiryParty { return InquiryParty{Side: InquiryHost, OrgID: orgID} }

// InquiryInput is createClubInquiry. Exactly one of EventID (its organiser
// is the host) and HostOrgID.
type InquiryInput struct {
	EventID   *uuid.UUID
	HostOrgID *uuid.UUID
	Topic     InquiryTopic
	Subject   string
	Message   string
}

// InquiryAnswer is respondClubInquiry: the decision and an optional message
// to the company (a reason, a question).
type InquiryAnswer struct {
	Decision Decision
	Message  *string
}

// InquiryListQuery narrows a list of inquiries; EventID and HostOrgID are
// the company's list only.
type InquiryListQuery struct {
	Status    InquiryStatus // "" = any
	Group     InquiryGroup  // "" = any (BE-292)
	EventID   *uuid.UUID
	HostOrgID *uuid.UUID
	After     *InquiryKey
	Limit     int
}

// InquiryOrg is a party as the other side sees it: the organization's
// public card, never a person.
type InquiryOrg struct {
	ID      uuid.UUID
	Kind    orgs.Kind
	Name    string
	Slug    string
	LogoURL string
}

// InquiryView is an inquiry as side Side sees it: the effective status, the
// two organizations and whether Side may write now.
type InquiryView struct {
	Inquiry Inquiry
	Side    InquirySide
	Status  InquiryStatus
	Company InquiryOrg
	Host    InquiryOrg
	CanSend bool
	// CompanyBlocked is set on the host's view alone: it blocked the company
	// (BE-292). The company's view never says so.
	CompanyBlocked bool
}

// InquiryPage is a page of an inquiry list.
type InquiryPage struct {
	Items []InquiryView
	Next  *InquiryKey
}

// InquiryThread is an inquiry with a page of its messages, newest first.
type InquiryThread struct {
	InquiryView
	Messages []InquiryMessage
	Next     *uuid.UUID // the oldest message of the page
}

// InquiryFacts are what another module may know of an inquiry (the
// pipeline's link, design §4.4): the parties, the event, the sender and the
// stored status; never its text.
type InquiryFacts struct {
	ID           uuid.UUID
	OrgID        uuid.UUID
	HostOrgID    uuid.UUID
	EventID      *uuid.UUID
	SenderUserID *uuid.UUID
	Status       InquiryStatus
}

// InquiryLink is a company's inquiry as its own pipeline shows it on a
// record (BE-292): the state, never the text.
type InquiryLink struct {
	ID          uuid.UUID
	HostOrgID   uuid.UUID
	EventID     *uuid.UUID    // nil: to the host itself
	Status      InquiryStatus // the effective one
	RespondedAt *time.Time
	EndedAt     *time.Time
	Unread      int // the host's messages the company has not opened
}

// InquiryAccess is getClubInquiryStatus: whether the feature is open and, if
// it is, whether this session must pass MFA before any other inquiry
// operation answers it (BE-304). It carries nothing of the inquiries.
type InquiryAccess struct {
	Enabled     bool
	MFARequired bool // only with Enabled
}

// ClubInquiries is the inquiry part of Service (BE-289): one method per use
// case, the company's and the host's path through InquiryParty. While
// Deps.ClubInquiries is false every method but InquiriesEnabled answers
// ErrNotFound, whoever asks, before any authorisation; otherwise every
// method calls authz.Can first (05 §5.3).
type ClubInquiries interface {
	// InquiriesEnabled is getClubInquiryStatus
	// (messaging.club_inquiry_status.read): whether the feature is open, for
	// the panels of both sides. The one inquiry use case that answers a
	// role without its MFA (k-mfa), so that a panel tells a missing MFA
	// from a closed feature (BE-304).
	InquiriesEnabled(ctx context.Context, a authz.Actor, orgID uuid.UUID) (InquiryAccess, error)
	// CreateInquiry is createClubInquiry (messaging.club_inquiry.create).
	CreateInquiry(ctx context.Context, a authz.Actor, orgID uuid.UUID, in InquiryInput) (InquiryView, error)
	// ListInquiries is listSentClubInquiries (messaging.club_inquiry.list_sent)
	// and listReceivedClubInquiries (messaging.club_inquiry.list_received).
	ListInquiries(ctx context.Context, a authz.Actor, p InquiryParty, q InquiryListQuery) (InquiryPage, error)
	// GetInquiry is getSentClubInquiry / getReceivedClubInquiry
	// (messaging.club_inquiry.read) with a page of the messages older than
	// before. Reading marks the messages read for the organization; the
	// host's first look turns sent into seen.
	GetInquiry(ctx context.Context, a authz.Actor, p InquiryParty, id uuid.UUID, before *uuid.UUID, limit int) (InquiryThread, error)
	// WithdrawInquiry is withdrawClubInquiry (messaging.club_inquiry.withdraw):
	// an unanswered inquiry only.
	WithdrawInquiry(ctx context.Context, a authz.Actor, orgID, id uuid.UUID) (InquiryView, error)
	// RespondInquiry is respondClubInquiry (messaging.club_inquiry.respond).
	RespondInquiry(ctx context.Context, a authz.Actor, hostOrgID, id uuid.UUID, in InquiryAnswer) (InquiryView, error)
	// SendInquiryMessage is sendClubInquiryMessage /
	// sendReceivedClubInquiryMessage (messaging.club_inquiry_message.send).
	SendInquiryMessage(ctx context.Context, a authz.Actor, p InquiryParty, id uuid.UUID, text string) (InquiryMessage, error)
	// EndInquiry is endClubInquiry / endReceivedClubInquiry
	// (messaging.club_inquiry.end; BE-292): either side ends the
	// correspondence of an accepted inquiry for good.
	EndInquiry(ctx context.Context, a authz.Actor, p InquiryParty, id uuid.UUID) (InquiryView, error)
	// CountInquiries is getClubInquiryCounts (messaging.club_inquiry.count;
	// BE-292), for the panels of both sides.
	CountInquiries(ctx context.Context, a authz.Actor, orgID uuid.UUID) (InquiryCounts, error)
	// InquiryFacts is a module call without an actor (the pipeline's
	// subscriptions); ErrNotFound while the feature is closed.
	InquiryFacts(ctx context.Context, id uuid.UUID) (InquiryFacts, error)
	// CurrentInquiries is a module call without an actor (the pipeline's
	// records; the caller authorised the read of its own company's): the
	// company's inquiry about each of eventIDs and, without an event, to
	// each of hostIDs: the open one, otherwise the latest. None while the
	// feature is closed.
	CurrentInquiries(ctx context.Context, orgID uuid.UUID, eventIDs, hostIDs []uuid.UUID) ([]InquiryLink, error)
}

// inquiriesOpen is the feature's gate (MESSAGING_CLUB_INQUIRIES_ENABLED; the
// pattern of talent.auditor_api_enabled, 03 k-flag): closed, everything is
// the same 404 for every signed-in user, before authz and before any read.
func (s *service) inquiriesOpen() error {
	if !s.d.ClubInquiries {
		return ErrNotFound
	}
	return nil
}

// hostRoles are the members who act for a club or university: the club's
// admins, the university's representatives and career staff.
func hostRoles(k orgs.Kind) []authz.MemberRole {
	switch k {
	case orgs.KindClub:
		return []authz.MemberRole{authz.MemberClubAdmin}
	case orgs.KindUniversity:
		return []authz.MemberRole{authz.MemberUniversityRep, authz.MemberCareerStaff}
	}
	return nil
}

// kinds are the org kinds of a side's path.
func (s InquirySide) kinds() []orgs.Kind {
	if s == InquiryCompany {
		return []orgs.Kind{orgs.KindCompany}
	}
	return []orgs.Kind{orgs.KindClub, orgs.KindUniversity}
}

// surface is the authz view of p's path before an inquiry is read.
func (p InquiryParty) surface() authz.Resource {
	org := p.OrgID
	return authz.Resource{Type: authz.TypeClubInquiry, OrgID: &org,
		Attrs: map[string]string{authz.AttrStatus: "", authz.AttrInquirySide: string(p.Side)}}
}

// resource is the authz view of q on p's path: the organization of p's side
// from the row (06 H-38).
func (p InquiryParty) resource(q Inquiry, now time.Time) authz.Resource {
	r := p.surface()
	org := q.org(p.Side)
	r.ID, r.OrgID = q.ID, &org
	r.Attrs[authz.AttrStatus] = string(q.Effective(now))
	return r
}

// inquiryOf reads inquiry id on p's path for act: the gate, authz on the
// surface (403 for staff and members without the role, 404 for outsiders),
// the organization of the path (its kind; any status: a suspended one
// reads), its own row (another organization's inquiry is 404), authz on
// the inquiry.
func (s *service) inquiryOf(ctx context.Context, a authz.Actor, act authz.Action, p InquiryParty, id uuid.UUID) (Inquiry, orgs.OrgSummary, error) {
	if err := s.inquiriesOpen(); err != nil {
		return Inquiry{}, orgs.OrgSummary{}, err
	}
	if err := authz.Can(ctx, a, act, p.surface()); err != nil {
		return Inquiry{}, orgs.OrgSummary{}, err
	}
	o, err := s.pathOrg(ctx, p.OrgID, false, false, p.Side.kinds()...)
	if err != nil {
		return Inquiry{}, orgs.OrgSummary{}, err
	}
	q, err := s.inquiries().InquiryOfOrg(ctx, p.Side, p.OrgID, id)
	if err != nil {
		return Inquiry{}, orgs.OrgSummary{}, err
	}
	return q, o, authz.Can(ctx, a, act, p.resource(q, s.now()))
}

// InquiriesEnabled implements Service. authz.ErrMFARequired is the one denial
// it answers: Can returns it only to an actor who sees the organization and
// holds a role of the action, when the MFA session is all that is missing
// (BE-304). Every other denial stays (403 without the role, 404 for
// outsiders).
func (s *service) InquiriesEnabled(ctx context.Context, a authz.Actor, orgID uuid.UUID) (InquiryAccess, error) {
	o := orgID
	err := authz.Can(ctx, a, authz.MessagingClubInquiryStatusRead, authz.Resource{Type: authz.TypeClubInquiry, OrgID: &o,
		Attrs: map[string]string{authz.AttrStatus: "", authz.AttrInquirySide: ""}})
	mfa := errors.Is(err, authz.ErrMFARequired)
	if err != nil && !mfa {
		return InquiryAccess{}, err
	}
	return InquiryAccess{Enabled: s.d.ClubInquiries, MFARequired: s.d.ClubInquiries && mfa}, nil
}

// CreateInquiry implements Service. Order: the gate → authz on the company's
// surface → the company (403 orgs.org_suspended / orgs.org_not_verified) →
// the body (422) → the event the caller may read (404), public and
// published or over (422), or the host → a host somebody answers for (422
// messaging.inquiry_host_unmanaged) → in one transaction with the
// Idempotency-Key: the lock of the two organizations (a block waits, or is
// seen) → no open inquiry of the target (409 messaging.inquiry_open; one past
// its 30 days is expired on the spot) → a host that takes it (409
// messaging.inquiry_not_taken) → the company's day (429
// messaging.inquiry_daily_limit) → the inquiry and its first message →
// club_inquiry.created (O, IDs only) → the audit record (codes and IDs,
// never the subject nor the message).
func (s *service) CreateInquiry(ctx context.Context, a authz.Actor, orgID uuid.UUID, in InquiryInput) (InquiryView, error) {
	if err := s.inquiriesOpen(); err != nil {
		return InquiryView{}, err
	}
	p := InquiryFrom(orgID)
	if err := authz.Can(ctx, a, authz.MessagingClubInquiryCreate, p.surface()); err != nil {
		return InquiryView{}, err
	}
	if _, err := s.company(ctx, orgID, true, true); err != nil {
		return InquiryView{}, err
	}
	in, err := cleanInquiry(in)
	if err != nil {
		return InquiryView{}, err
	}
	q, err := s.inquiryTarget(ctx, a, orgID, in)
	if err != nil {
		return InquiryView{}, err
	}
	hash, err := idempotency.Hash(struct {
		Op  string
		Org uuid.UUID
		In  InquiryInput
	}{"create_club_inquiry", orgID, in})
	if err != nil {
		return InquiryView{}, err
	}
	id, _, err := idempotency.Do(ctx, s.d.Idempotency, hash, func(ctx context.Context) (uuid.UUID, error) {
		return s.createInquiry(ctx, a, q, in.Message)
	})
	if err != nil {
		return InquiryView{}, err
	}
	return s.inquiryView(ctx, p, id)
}

// cleanInquiry validates createClubInquiry (422 naming the member).
func cleanInquiry(in InquiryInput) (InquiryInput, error) {
	if (in.EventID == nil) == (in.HostOrgID == nil) {
		return in, problem.Field("body", "give exactly one of event_id and host_org_id")
	}
	if !in.Topic.Valid() {
		return in, problem.Field("body.topic", "must be sponsorship, booth, speaker, collaboration or other")
	}
	var err error
	if in.Subject, err = cleanSubject(in.Subject); err != nil {
		return in, err
	}
	in.Message, err = cleanText("body.message", in.Message, minInquiryMessage, MaxMessageText)
	return in, err
}

// inquiryTarget is the new inquiry of company orgID before it is written:
// the host from the event's row when there is an event (06 H-38), with the
// title of that moment, and a host that can answer.
func (s *service) inquiryTarget(ctx context.Context, a authz.Actor, orgID uuid.UUID, in InquiryInput) (Inquiry, error) {
	q := Inquiry{OrgID: orgID, Topic: in.Topic, Subject: in.Subject}
	if in.EventID != nil {
		v, err := s.d.Events.GetEvent(ctx, a, *in.EventID)
		if err != nil {
			return Inquiry{}, err // the events module's 404 for an event the caller may not read
		}
		e := v.Event
		if e.Visibility != events.VisibilityPublic || (e.Status != events.StatusPublished && e.Status != events.StatusCompleted) {
			return Inquiry{}, ErrInquiryEvent
		}
		id, title := e.ID, e.Title
		q.HostOrgID, q.EventID, q.EventTitleSnapshot = e.OrgID, &id, &title
	} else {
		q.HostOrgID = *in.HostOrgID
	}
	host, err := s.d.Orgs.Get(ctx, q.HostOrgID)
	switch {
	case errors.Is(err, orgs.ErrNotFound):
		return Inquiry{}, ErrInquiryHostUnmanaged
	case err != nil:
		return Inquiry{}, err
	case !slices.Contains(InquiryHost.kinds(), host.Kind) && q.EventID != nil:
		return Inquiry{}, ErrInquiryEvent
	}
	q.HostOrgKind = host.Kind
	return q, s.hostAnswers(ctx, host)
}

// hostAnswers accepts an active club or university somebody answers for on
// Koro: a claimed club with an active admin, a university with an active
// representative or career staff (422 messaging.inquiry_host_unmanaged;
// one answer for every reason, the club's public links are the way then).
func (s *service) hostAnswers(ctx context.Context, host orgs.OrgSummary) error {
	if host.Status != orgs.StatusActive || !slices.Contains(InquiryHost.kinds(), host.Kind) {
		return ErrInquiryHostUnmanaged
	}
	if host.Kind == orgs.KindClub {
		c, err := s.d.Clubs.GetClub(ctx, host.ID)
		switch {
		case errors.Is(err, directory.ErrNotFound):
			return ErrInquiryHostUnmanaged
		case err != nil:
			return err
		case c.ClaimStatus != directory.ClaimClaimed:
			return ErrInquiryHostUnmanaged
		}
	}
	members, err := s.hostMembers(ctx, host)
	switch {
	case err != nil:
		return err
	case len(members) == 0:
		return ErrInquiryHostUnmanaged
	}
	return nil
}

// hostMembers are the active members who act for the club or university
// (hostRoles), once each.
func (s *service) hostMembers(ctx context.Context, host orgs.OrgSummary) ([]uuid.UUID, error) {
	var out []uuid.UUID
	for _, role := range hostRoles(host.Kind) {
		holders, err := s.d.Orgs.ActiveRoleHolders(ctx, []uuid.UUID{host.ID}, role)
		if err != nil {
			return nil, err
		}
		for _, id := range holders[host.ID] {
			if !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
	}
	return out, nil
}

// createInquiry is CreateInquiry's transaction.
func (s *service) createInquiry(ctx context.Context, a authz.Actor, q Inquiry, message string) (uuid.UUID, error) {
	if err := s.inquiryBlocks().LockInquiryParties(ctx, q.OrgID, q.HostOrgID); err != nil {
		return uuid.Nil(), err
	}
	now := s.now()
	switch cur, err := s.inquiries().LockOpenInquiry(ctx, InquiryTarget{OrgID: q.OrgID, HostOrgID: q.HostOrgID, EventID: q.EventID}); {
	case errors.Is(err, ErrNotFound):
	case err != nil:
		return uuid.Nil(), err
	case cur.OpenAt(now):
		return uuid.Nil(), ErrInquiryOpen
	default: // past its 30 days: the job has not closed it yet
		if err := s.expireInquiry(ctx, cur, now); err != nil {
			return uuid.Nil(), err
		}
	}
	// After the open inquiry's lock: a decline that was being written is seen.
	if err := s.hostTakes(ctx, q, now); err != nil {
		return uuid.Nil(), err
	}
	sender := a.UserID
	q.ID, q.Status, q.SenderUserID, q.ExpiresAt = uuid.NewV7(), InquirySent, &sender, now.Add(InquiryTTL)
	today := civil.Today(now)
	saved, err := s.inquiries().InsertInquiry(ctx, q.withMessage(InquiryCompany, now), today.In(clock.Istanbul()), MaxInquiriesPerDay)
	switch {
	case errors.Is(err, ErrInquiryDailyLimit):
		return uuid.Nil(), ErrInquiryDailyLimit.WithRetryAfter(today.AddDays(1).In(clock.Istanbul()).Sub(now))
	case err != nil:
		return uuid.Nil(), err
	}
	if _, err := s.inquiries().InsertInquiryMessage(ctx, newInquiryMessage(saved, InquiryCompany, sender, message, now)); err != nil {
		return uuid.Nil(), err
	}
	if err := s.emitInquiry(ctx, domainevent.ClubInquiryCreated{ClubInquiryID: saved.ID, OrgID: saved.OrgID, HostOrgID: saved.HostOrgID},
		saved.ID); err != nil {
		return uuid.Nil(), err
	}
	return saved.ID, s.d.Audit.Log(ctx, inquiryEvent(authz.MessagingClubInquiryCreate, saved, InquiryCompany,
		map[string]any{"topic": string(saved.Topic)}).By(a))
}

// hostTakes refuses a new inquiry its host does not take now (409
// messaging.inquiry_not_taken, the same whatever the reason): the host
// blocked the company, or it declined an inquiry without an event within
// InquiryDeclineCooldown and q has none either.
func (s *service) hostTakes(ctx context.Context, q Inquiry, now time.Time) error {
	blocks, err := s.inquiryBlocks().InquiryBlocksOf(ctx, q.HostOrgID, []uuid.UUID{q.OrgID})
	switch {
	case err != nil:
		return err
	case len(blocks) > 0:
		return ErrInquiryNotTaken
	case q.EventID != nil:
		return nil
	}
	declined, err := s.inquiries().DeclinedInquirySince(ctx, q.OrgID, q.HostOrgID, now.Add(-InquiryDeclineCooldown))
	if err == nil && declined {
		return ErrInquiryNotTaken
	}
	return err
}

func newInquiryMessage(q Inquiry, side InquirySide, sender uuid.UUID, body string, at time.Time) InquiryMessage {
	return InquiryMessage{ID: uuid.NewV7(), InquiryID: q.ID, SenderSide: side, SenderUserID: &sender, Body: body, CreatedAt: at}
}

// emitInquiry writes an outbox event of an inquiry in the transaction
// carried by ctx. The payloads carry IDs and codes only.
func (s *service) emitInquiry(ctx context.Context, p domainevent.Payload, id uuid.UUID) error {
	return outbox.Emit(ctx, s.d.Outbox, p, "club_inquiry", id)
}

// ListInquiries implements Service: last activity first.
func (s *service) ListInquiries(ctx context.Context, a authz.Actor, p InquiryParty, q InquiryListQuery) (InquiryPage, error) {
	if err := s.inquiriesOpen(); err != nil {
		return InquiryPage{}, err
	}
	act := authz.MessagingClubInquiryListSent
	if p.Side == InquiryHost {
		act = authz.MessagingClubInquiryListReceived
	}
	if err := authz.Can(ctx, a, act, p.surface()); err != nil {
		return InquiryPage{}, err
	}
	if _, err := s.pathOrg(ctx, p.OrgID, false, false, p.Side.kinds()...); err != nil {
		return InquiryPage{}, err
	}
	if q.Status != "" && !q.Status.Valid() {
		return InquiryPage{}, problem.Field("query.status", "must be sent, seen, accepted, declined, withdrawn or expired")
	}
	if q.Group != "" && !q.Group.Valid() {
		return InquiryPage{}, problem.Field("query.status_group", "must be open, waiting or closed")
	}
	limit := page.ClampLimit(q.Limit)
	rows, err := s.inquiries().ListInquiries(ctx, InquiryQuery{Side: p.Side, OrgID: p.OrgID, Status: q.Status, Group: q.Group, Now: s.now(),
		EventID: q.EventID, HostOrgID: q.HostOrgID, After: q.After, Limit: limit + 1})
	if err != nil {
		return InquiryPage{}, err
	}
	rows, more := page.Cut(rows, limit)
	views, err := s.inquiryViews(ctx, p.Side, rows)
	if err != nil {
		return InquiryPage{}, err
	}
	out := InquiryPage{Items: views}
	if more {
		last := rows[len(rows)-1]
		out.Next = &InquiryKey{At: last.LastActivityAt, ID: last.ID}
	}
	return out, nil
}

// inquiryOrgCards are the public cards of the organizations of inquiries.
type inquiryOrgCards struct {
	orgs  map[uuid.UUID]orgs.OrgSummary
	logos map[uuid.UUID]string
}

func (s *service) inquiryOrgs(ctx context.Context, ids []uuid.UUID) (inquiryOrgCards, error) {
	if len(ids) == 0 {
		return inquiryOrgCards{}, nil
	}
	rows, err := s.d.Orgs.GetMany(ctx, ids)
	if err != nil {
		return inquiryOrgCards{}, err
	}
	logos, err := s.d.Orgs.PublicLogoURLs(ctx, ids)
	return inquiryOrgCards{orgs: rows, logos: logos}, err
}

// card is the card of the organization id, of kind kind: only those two are
// known of one that is gone.
func (c inquiryOrgCards) card(id uuid.UUID, kind orgs.Kind) InquiryOrg {
	o := c.orgs[id]
	return InquiryOrg{ID: id, Kind: kind, Name: o.Name, Slug: o.Slug, LogoURL: c.logos[id]}
}

// inquiryViews adds the two organizations (public cards) to rows, whether
// side may write and, for a host, whether it blocked the company. rows are
// of one organization on side.
func (s *service) inquiryViews(ctx context.Context, side InquirySide, rows []Inquiry) ([]InquiryView, error) {
	out := make([]InquiryView, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	var ids []uuid.UUID
	for _, q := range rows {
		for _, id := range []uuid.UUID{q.OrgID, q.HostOrgID} {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	cards, err := s.inquiryOrgs(ctx, ids)
	if err != nil {
		return nil, err
	}
	blocked := map[uuid.UUID]bool{}
	if side == InquiryHost {
		blocks, err := s.inquiryBlocks().InquiryBlocksOf(ctx, rows[0].HostOrgID, ids)
		if err != nil {
			return nil, err
		}
		for _, b := range blocks {
			blocked[b.CompanyOrgID] = true
		}
	}
	now := s.now()
	for i, q := range rows {
		own, other := cards.orgs[q.org(side)], cards.orgs[q.org(side.other())]
		out[i] = InquiryView{Inquiry: q, Side: side, Status: q.Effective(now), Company: cards.card(q.OrgID, orgs.KindCompany),
			Host: cards.card(q.HostOrgID, q.HostOrgKind), CompanyBlocked: blocked[q.OrgID],
			CanSend: own.Status == orgs.StatusActive && canWriteInquiry(q, side, other.Status, now) == nil}
	}
	return out, nil
}

// inquiryView is p's view of one of its inquiries, read again.
func (s *service) inquiryView(ctx context.Context, p InquiryParty, id uuid.UUID) (InquiryView, error) {
	q, err := s.inquiries().InquiryOfOrg(ctx, p.Side, p.OrgID, id)
	if err != nil {
		return InquiryView{}, err
	}
	views, err := s.inquiryViews(ctx, p.Side, []Inquiry{q})
	if err != nil {
		return InquiryView{}, err
	}
	return views[0], nil
}

// canWriteInquiry is why side may not write in q now (nil: it may): a closed
// inquiry (an ended correspondence included), or one whose other organization is not active (it cannot
// answer), is 409 messaging.conversation_closed; the host answers before it
// writes (409 messaging.invalid_state); the company's unanswered limit is
// 409 messaging.inquiry_awaiting_reply. other is "" for an org that is gone.
func canWriteInquiry(q Inquiry, side InquirySide, other orgs.Status, now time.Time) error {
	switch {
	case !q.OpenAt(now), other != orgs.StatusActive:
		return ErrConversationClosed
	case side == InquiryHost && q.Status != InquiryAccepted:
		return ErrInvalidState
	case side == InquiryCompany && q.CompanyRemaining() == 0:
		return ErrInquiryAwaitingReply
	}
	return nil
}

// GetInquiry implements Service. The read marks: the organization has seen
// the other side's messages, and the host's first look turns sent into seen
// (audited: a change of status). A suspended organization reads without
// marking (03 §2.3: it writes nothing).
func (s *service) GetInquiry(ctx context.Context, a authz.Actor, p InquiryParty, id uuid.UUID, before *uuid.UUID, limit int) (InquiryThread, error) {
	q, o, err := s.inquiryOf(ctx, a, authz.MessagingClubInquiryRead, p, id)
	if err != nil {
		return InquiryThread{}, err
	}
	if o.Status == orgs.StatusActive {
		if err := s.markOpened(ctx, a, p.Side, q); err != nil {
			return InquiryThread{}, err
		}
	}
	limit = page.ClampLimit(limit)
	rows, err := s.inquiries().InquiryMessages(ctx, q.ID, before, limit+1)
	if err != nil {
		return InquiryThread{}, err
	}
	rows, more := page.Cut(rows, limit)
	v, err := s.inquiryView(ctx, p, q.ID)
	if err != nil {
		return InquiryThread{}, err
	}
	out := InquiryThread{InquiryView: v, Messages: rows}
	if more {
		last := rows[len(rows)-1].ID
		out.Next = &last
	}
	return out, nil
}

// markOpened records that side read q: nothing to write when it already
// had.
func (s *service) markOpened(ctx context.Context, a authz.Actor, side InquirySide, q Inquiry) error {
	opened := func(q Inquiry) (Inquiry, bool) {
		next := q.opened(side)
		if q.Effective(s.now()) == InquiryExpired { // the job closes it; it never turns seen
			next.Status = q.Status
		}
		return next, next.Status != q.Status || next.Unread(side) != q.Unread(side)
	}
	if _, changed := opened(q); !changed {
		return nil
	}
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		cur, err := s.inquiries().LockInquiry(ctx, q.ID)
		if err != nil {
			return err
		}
		next, changed := opened(cur)
		if !changed {
			return nil
		}
		if _, err := s.inquiries().SaveInquiry(ctx, next); err != nil {
			return err
		}
		if next.Status == cur.Status {
			return nil
		}
		return s.d.Audit.Log(ctx, inquiryEvent(authz.MessagingClubInquiryRead, next, side,
			map[string]any{"to_status": string(next.Status)}).By(a))
	})
}

// WithdrawInquiry implements Service: an unanswered inquiry becomes
// withdrawn (it still counts in the company's day); withdrawing a withdrawn
// one changes nothing, any other status is 409 messaging.invalid_state. The
// host is not notified (the inquiry shows as withdrawn).
func (s *service) WithdrawInquiry(ctx context.Context, a authz.Actor, orgID, id uuid.UUID) (InquiryView, error) {
	p := InquiryFrom(orgID)
	q, _, err := s.inquiryOf(ctx, a, authz.MessagingClubInquiryWithdraw, p, id)
	if err != nil {
		return InquiryView{}, err
	}
	if _, err := s.company(ctx, orgID, false, true); err != nil {
		return InquiryView{}, err
	}
	hash, err := idempotency.Hash(struct {
		Op string
		ID uuid.UUID
	}{"withdraw_club_inquiry", q.ID})
	if err != nil {
		return InquiryView{}, err
	}
	if _, _, err := idempotency.Do(ctx, s.d.Idempotency, hash, func(ctx context.Context) (uuid.UUID, error) {
		cur, err := s.inquiries().LockInquiry(ctx, q.ID)
		now := s.now()
		switch {
		case err != nil:
			return uuid.Nil(), err
		case cur.Status == InquiryWithdrawn:
			return cur.ID, nil
		case !cur.Effective(now).Waiting():
			return uuid.Nil(), ErrInvalidState
		}
		next, err := s.inquiries().SaveInquiry(ctx, cur.ended(InquiryWithdrawn, now))
		if err != nil {
			return uuid.Nil(), err
		}
		return next.ID, s.d.Audit.Log(ctx, inquiryEvent(authz.MessagingClubInquiryWithdraw, next, InquiryCompany, nil).By(a))
	}); err != nil {
		return InquiryView{}, err
	}
	return s.inquiryView(ctx, p, q.ID)
}

// RespondInquiry implements Service: the host accepts (the two
// organizations go on writing) or declines (closed for good), with an
// optional message to the company. Only an unanswered inquiry (409
// messaging.invalid_state); the same decision again changes nothing. An
// acceptance needs a company that can write (409
// messaging.conversation_closed while it is suspended or closed). In one
// transaction: the row lock, the answer, the message,
// club_inquiry.answered (O, the decision's code), the audit record.
func (s *service) RespondInquiry(ctx context.Context, a authz.Actor, hostOrgID, id uuid.UUID, in InquiryAnswer) (InquiryView, error) {
	p := InquiryTo(hostOrgID)
	q, _, err := s.inquiryOf(ctx, a, authz.MessagingClubInquiryRespond, p, id)
	if err != nil {
		return InquiryView{}, err
	}
	if _, err := s.pathOrg(ctx, hostOrgID, false, true, InquiryHost.kinds()...); err != nil {
		return InquiryView{}, err
	}
	if in.Decision != DecisionAccepted && in.Decision != DecisionDeclined {
		return InquiryView{}, problem.Field("body.decision", "must be accepted or declined")
	}
	if in.Message != nil {
		text, err := cleanText("body.message", *in.Message, MinMessageText, MaxMessageText)
		if err != nil {
			return InquiryView{}, err
		}
		in.Message = &text
	}
	hash, err := idempotency.Hash(struct {
		Op string
		ID uuid.UUID
		In InquiryAnswer
	}{"respond_club_inquiry", q.ID, in})
	if err != nil {
		return InquiryView{}, err
	}
	if _, _, err := idempotency.Do(ctx, s.d.Idempotency, hash, func(ctx context.Context) (uuid.UUID, error) {
		return q.ID, s.respondInquiry(ctx, a, q.ID, in)
	}); err != nil {
		return InquiryView{}, err
	}
	return s.inquiryView(ctx, p, q.ID)
}

// respondInquiry is RespondInquiry's transaction.
func (s *service) respondInquiry(ctx context.Context, a authz.Actor, id uuid.UUID, in InquiryAnswer) error {
	cur, err := s.inquiries().LockInquiry(ctx, id)
	if err != nil {
		return err
	}
	now := s.now()
	switch {
	case cur.Status == InquiryStatus(in.Decision): // the same answer again
		return nil
	case !cur.Effective(now).Waiting():
		return ErrInvalidState
	}
	if in.Decision == DecisionAccepted {
		if st, err := s.orgStatus(ctx, cur.OrgID); err != nil {
			return err
		} else if st != orgs.StatusActive {
			return ErrConversationClosed
		}
	}
	return s.answerInquiry(ctx, a, cur, in, now)
}

// answerInquiry writes the host's answer to cur, a locked inquiry that waits
// for it, in the caller's transaction: the message, the row,
// club_inquiry.answered (O) and the audit record.
func (s *service) answerInquiry(ctx context.Context, a authz.Actor, cur Inquiry, in InquiryAnswer, now time.Time) error {
	next := cur.opened(InquiryHost).answered(in.Decision, a.UserID, now)
	if in.Message != nil {
		if _, err := s.inquiries().InsertInquiryMessage(ctx, newInquiryMessage(cur, InquiryHost, a.UserID, *in.Message, now)); err != nil {
			return err
		}
		next = next.withMessage(InquiryHost, now)
	}
	next, err := s.inquiries().SaveInquiry(ctx, next)
	if err != nil {
		return err
	}
	if err := s.emitInquiry(ctx, domainevent.ClubInquiryAnswered{ClubInquiryID: next.ID, OrgID: next.OrgID, HostOrgID: next.HostOrgID,
		Outcome: string(next.Status)}, next.ID); err != nil {
		return err
	}
	return s.d.Audit.Log(ctx, inquiryEvent(authz.MessagingClubInquiryRespond, next, InquiryHost,
		map[string]any{"decision": string(in.Decision), "with_message": in.Message != nil}).By(a))
}

// EndInquiry implements Service: either side ends the correspondence of an
// accepted inquiry for good: nobody writes in it any more, both sides still
// read it, its place is free for a new inquiry and its retention
// (club_inquiry_closed) counts from now. Ending an ended one changes
// nothing, whoever ended it; an inquiry that waits for its answer (the
// company withdraws it, the host answers) or was closed otherwise is 409
// messaging.invalid_state. The other side is not notified: it sees when and
// by which side.
func (s *service) EndInquiry(ctx context.Context, a authz.Actor, p InquiryParty, id uuid.UUID) (InquiryView, error) {
	q, _, err := s.inquiryOf(ctx, a, authz.MessagingClubInquiryEnd, p, id)
	if err != nil {
		return InquiryView{}, err
	}
	if _, err := s.pathOrg(ctx, p.OrgID, false, true, p.Side.kinds()...); err != nil {
		return InquiryView{}, err
	}
	hash, err := idempotency.Hash(struct {
		Op   string
		ID   uuid.UUID
		Side InquirySide
	}{"end_club_inquiry", q.ID, p.Side})
	if err != nil {
		return InquiryView{}, err
	}
	if _, _, err := idempotency.Do(ctx, s.d.Idempotency, hash, func(ctx context.Context) (uuid.UUID, error) {
		cur, err := s.inquiries().LockInquiry(ctx, q.ID)
		switch {
		case err != nil:
			return uuid.Nil(), err
		case cur.EndedBySide != nil:
			return cur.ID, nil
		case cur.Status != InquiryAccepted:
			return uuid.Nil(), ErrInvalidState
		}
		return cur.ID, s.endInquiry(ctx, a, cur, p.Side, s.now())
	}); err != nil {
		return InquiryView{}, err
	}
	return s.inquiryView(ctx, p, q.ID)
}

// endInquiry ends cur, a locked open correspondence, for side in the
// caller's transaction, with its audit record.
func (s *service) endInquiry(ctx context.Context, a authz.Actor, cur Inquiry, side InquirySide, now time.Time) error {
	next, err := s.inquiries().SaveInquiry(ctx, cur.opened(side).endedBy(side, now))
	if err != nil {
		return err
	}
	return s.d.Audit.Log(ctx, inquiryEvent(authz.MessagingClubInquiryEnd, next, side, nil).By(a))
}

// orgStatus is the status of an org now; "" for one that is gone.
func (s *service) orgStatus(ctx context.Context, orgID uuid.UUID) (orgs.Status, error) {
	o, err := s.d.Orgs.Get(ctx, orgID)
	if errors.Is(err, orgs.ErrNotFound) {
		return "", nil
	}
	return o.Status, err
}

// SendInquiryMessage implements Service. Order: the inquiry on p's path →
// the organization writes (403 orgs.org_suspended) → the text (422) → in
// one transaction with the optional Idempotency-Key: the row lock and
// canWriteInquiry → the message, the counts (writing reads the inquiry) →
// club_inquiry.message_sent (O, IDs only) → the audit record (never the
// text).
func (s *service) SendInquiryMessage(ctx context.Context, a authz.Actor, p InquiryParty, id uuid.UUID, text string) (InquiryMessage, error) {
	q, _, err := s.inquiryOf(ctx, a, authz.MessagingClubInquiryMessageSend, p, id)
	if err != nil {
		return InquiryMessage{}, err
	}
	if _, err := s.pathOrg(ctx, p.OrgID, false, true, p.Side.kinds()...); err != nil {
		return InquiryMessage{}, err
	}
	body, err := cleanText("body.text", text, MinMessageText, MaxMessageText)
	if err != nil {
		return InquiryMessage{}, err
	}
	hash, err := idempotency.Hash(struct {
		Op   string
		ID   uuid.UUID
		Side InquirySide
		Text string
	}{"send_club_inquiry_message", q.ID, p.Side, body})
	if err != nil {
		return InquiryMessage{}, err
	}
	mid, _, err := idempotency.Do(ctx, s.d.Idempotency, hash, func(ctx context.Context) (uuid.UUID, error) {
		return s.sendInquiry(ctx, a, p.Side, q.ID, body)
	})
	if err != nil {
		return InquiryMessage{}, err
	}
	return s.inquiries().InquiryMessageIn(ctx, q.ID, mid)
}

// sendInquiry is SendInquiryMessage's transaction.
func (s *service) sendInquiry(ctx context.Context, a authz.Actor, side InquirySide, id uuid.UUID, body string) (uuid.UUID, error) {
	cur, err := s.inquiries().LockInquiry(ctx, id)
	if err != nil {
		return uuid.Nil(), err
	}
	other, err := s.orgStatus(ctx, cur.org(side.other()))
	if err != nil {
		return uuid.Nil(), err
	}
	now := s.now()
	if err := canWriteInquiry(cur, side, other, now); err != nil {
		return uuid.Nil(), err
	}
	m, err := s.inquiries().InsertInquiryMessage(ctx, newInquiryMessage(cur, side, a.UserID, body, now))
	if err != nil {
		return uuid.Nil(), err
	}
	next, err := s.inquiries().SaveInquiry(ctx, cur.opened(side).withMessage(side, now))
	if err != nil {
		return uuid.Nil(), err
	}
	if err := s.emitInquiry(ctx, domainevent.ClubInquiryMessageSent{ClubInquiryID: next.ID, MessageID: m.ID, OrgID: next.OrgID,
		HostOrgID: next.HostOrgID, SenderSide: string(side), FirstUnread: cur.Unread(side.other()) == 0}, next.ID); err != nil {
		return uuid.Nil(), err
	}
	return m.ID, s.d.Audit.Log(ctx, inquiryEvent(authz.MessagingClubInquiryMessageSend, next, side,
		map[string]any{"message_id": m.ID.String()}).By(a))
}

// InquiryFacts implements Service.
func (s *service) InquiryFacts(ctx context.Context, id uuid.UUID) (InquiryFacts, error) {
	if err := s.inquiriesOpen(); err != nil {
		return InquiryFacts{}, err
	}
	q, err := s.inquiries().InquiryByID(ctx, id)
	if err != nil {
		return InquiryFacts{}, err
	}
	return InquiryFacts{ID: q.ID, OrgID: q.OrgID, HostOrgID: q.HostOrgID, EventID: q.EventID, SenderUserID: q.SenderUserID,
		Status: q.Status}, nil
}

// CurrentInquiries implements Service.
func (s *service) CurrentInquiries(ctx context.Context, orgID uuid.UUID, eventIDs, hostIDs []uuid.UUID) ([]InquiryLink, error) {
	if !s.d.ClubInquiries || len(eventIDs)+len(hostIDs) == 0 {
		return nil, nil
	}
	rows, err := s.inquiries().CurrentInquiries(ctx, orgID, eventIDs, hostIDs)
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := make([]InquiryLink, len(rows))
	for i, q := range rows {
		out[i] = InquiryLink{ID: q.ID, HostOrgID: q.HostOrgID, EventID: q.EventID, Status: q.Effective(now), RespondedAt: q.RespondedAt,
			EndedAt: q.EndedAt(), Unread: q.CompanyUnread}
	}
	return out, nil
}

// CountInquiries implements Service. A suspended organization reads its
// counts like its inquiries.
func (s *service) CountInquiries(ctx context.Context, a authz.Actor, orgID uuid.UUID) (InquiryCounts, error) {
	if err := s.inquiriesOpen(); err != nil {
		return InquiryCounts{}, err
	}
	if err := authz.Can(ctx, a, authz.MessagingClubInquiryCount, InquiryParty{OrgID: orgID}.surface()); err != nil {
		return InquiryCounts{}, err
	}
	o, err := s.pathOrg(ctx, orgID, false, false, orgs.KindCompany, orgs.KindClub, orgs.KindUniversity)
	if err != nil {
		return InquiryCounts{}, err
	}
	side := InquiryHost
	if o.Kind == orgs.KindCompany {
		side = InquiryCompany
	}
	return s.inquiries().CountInquiries(ctx, side, orgID, s.now())
}

// inquiryEvent is the audit record of an inquiry's change by side: its own
// organization's scope (audit.event.list_org), so neither organization's
// trail shows who acted for the other. Codes and IDs only: the subject and
// the messages never enter it.
func inquiryEvent(action authz.Action, q Inquiry, side InquirySide, meta map[string]any) audit.Event {
	id, org := q.ID, q.org(side)
	if meta == nil {
		meta = map[string]any{}
	}
	if side == InquiryCompany {
		meta["host_org_id"] = q.HostOrgID.String()
	} else {
		meta["company_org_id"] = q.OrgID.String()
	}
	if q.EventID != nil {
		meta["event_id"] = q.EventID.String()
	}
	return audit.Event{Action: string(action), Outcome: audit.Success, OrgID: &org, ActorOrgID: &org,
		ResourceType: authz.TypeClubInquiry, ResourceID: &id, Metadata: meta}
}
