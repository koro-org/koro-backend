package messaging

import (
	"context"
	"errors"
	"log/slog"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/notify"
	"koro/internal/orgs"
	"koro/internal/platform/db"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/queue"
)

// Worker names of the inquiries (BE-289; 01 §6.2, §7 doc patch).
const (
	ExpireInquiriesJobName        = "messaging.expire_club_inquiries"
	NotifyInquiryReceivedTaskName = "messaging.notify_inquiry_received" // club_inquiry.created
	NotifyInquiryAnsweredTaskName = "messaging.notify_inquiry_answered" // club_inquiry.answered
	NotifyInquiryMessageTaskName  = "messaging.notify_inquiry_message"  // club_inquiry.message_sent
)

// Notice templates of the inquiries (internal/notify/templates/messaging):
// the channels and the preference (contact_requests) of the module's other
// notices. The in-app and push texts are fixed and name nobody, the data
// carries the inquiry's ID, the in-app source org is the other
// organization; the e-mail adds that organization's name. Never a person,
// the subject or a message.
const (
	tmplInquiryReceived = "messaging.club_inquiry_received" // the host's members
	tmplInquiryAccepted = "messaging.club_inquiry_accepted" // the company
	tmplInquiryDeclined = "messaging.club_inquiry_declined" // the company
	tmplInquiryMessage  = "messaging.club_inquiry_message"  // the other side of a message
)

// expireInquiriesJob is messaging.expire_club_inquiries (every hour at :45,
// default queue).
func (s *service) expireInquiriesJob() queue.Job {
	return queue.Job{Name: ExpireInquiriesJobName, Cron: "45 * * * *", Queue: queue.Default, Unique: 50 * time.Minute,
		Handle: s.ExpireInquiries}
}

// ExpireInquiries closes every unanswered inquiry past its 30 days, in
// batches of ExpireBatch (one transaction each). It runs whether the
// feature is open or closed: it tells nobody and emits nothing, and an
// inquiry left open would never reach its retention (club_inquiry_closed).
func (s *service) ExpireInquiries(ctx context.Context) error {
	if err := authz.Can(ctx, authz.SystemActor(ExpireInquiriesJobName), authz.MessagingClubInquiryExpire, authz.Resource{}); err != nil {
		return err
	}
	total, err := db.Batches(ctx, s.d.Tx, ExpireBatch, func(ctx context.Context) (int, error) {
		now := s.now()
		rows, err := s.inquiries().DueInquiries(ctx, now, ExpireBatch)
		if err != nil {
			return 0, err
		}
		for _, q := range rows {
			if err := s.expireInquiry(ctx, q, now); err != nil {
				return 0, err
			}
		}
		return len(rows), nil
	})
	if err != nil {
		return err
	}
	if total > 0 {
		s.d.Log.LogAttrs(ctx, slog.LevelInfo, "club inquiries expired", slog.Int("count", total))
	}
	return nil
}

// expireInquiry closes a locked, unanswered inquiry past its 30 days in the
// caller's transaction, with the system's audit record in the company's
// scope.
func (s *service) expireInquiry(ctx context.Context, q Inquiry, now time.Time) error {
	next, err := s.inquiries().SaveInquiry(ctx, q.ended(InquiryExpired, now))
	if err != nil {
		return err
	}
	return s.d.Audit.Log(ctx, inquiryEvent(authz.MessagingClubInquiryExpire, next, InquiryCompany, nil).
		By(authz.SystemActor(ExpireInquiriesJobName)))
}

// inquiryNotice reads what a notice task of inquiry id needs: the inquiry
// and the two organizations. ok=false when there is nobody to tell: the
// feature is closed, the inquiry or one of its organizations is gone.
func (s *service) inquiryNotice(ctx context.Context, id uuid.UUID) (q Inquiry, company, host orgs.OrgSummary, ok bool, err error) {
	if !s.d.ClubInquiries {
		return Inquiry{}, orgs.OrgSummary{}, orgs.OrgSummary{}, false, nil
	}
	q, err = s.inquiries().InquiryByID(ctx, id)
	switch {
	case errors.Is(err, ErrNotFound):
		return Inquiry{}, orgs.OrgSummary{}, orgs.OrgSummary{}, false, nil
	case err != nil:
		return Inquiry{}, orgs.OrgSummary{}, orgs.OrgSummary{}, false, err
	}
	cards, err := s.d.Orgs.GetMany(ctx, []uuid.UUID{q.OrgID, q.HostOrgID})
	if err != nil {
		return Inquiry{}, orgs.OrgSummary{}, orgs.OrgSummary{}, false, err
	}
	company, foundCompany := cards[q.OrgID]
	host, foundHost := cards[q.HostOrgID]
	return q, company, host, foundCompany && foundHost, nil
}

// notifyInquiry sends an inquiry's notice to the members to of org about
// the other organization from.
func (s *service) notifyInquiry(ctx context.Context, tmpl string, q Inquiry, ref uuid.UUID, org, from orgs.OrgSummary, to []uuid.UUID,
	channels []notify.Channel,
) error {
	source := from.ID
	return s.deliver(ctx, notice{tmpl: tmpl, ref: ref, data: map[string]any{"club_inquiry_id": q.ID.String()},
		link: notify.OrgLink(org.ID), source: &source, channels: channels, mail: map[string]any{"org_name": from.Name}}, to)
}

// handleInquiryCreated tells the host's members that a company wrote. An
// inquiry already opened by the host, withdrawn or expired is skipped, and
// so is a host that is no longer active.
func (s *service) handleInquiryCreated(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.ClubInquiryCreated](e)
	if err != nil {
		return queue.Permanent(err)
	}
	q, company, host, ok, err := s.inquiryNotice(ctx, p.ClubInquiryID)
	if err != nil || !ok || q.Effective(s.now()) != InquirySent || host.Status != orgs.StatusActive {
		return err
	}
	to, err := s.hostMembers(ctx, host)
	if err != nil {
		return err
	}
	return s.notifyInquiry(ctx, tmplInquiryReceived, q, q.ID, host, company, to, noticeChannels)
}

// handleInquiryAnswered tells the company the host's decision: the sender
// while still an active member, otherwise the owner and admins.
func (s *service) handleInquiryAnswered(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.ClubInquiryAnswered](e)
	if err != nil {
		return queue.Permanent(err)
	}
	q, company, host, ok, err := s.inquiryNotice(ctx, p.ClubInquiryID)
	if err != nil || !ok {
		return err
	}
	var tmpl string
	switch q.Status {
	case InquiryAccepted:
		tmpl = tmplInquiryAccepted
	case InquiryDeclined:
		tmpl = tmplInquiryDeclined
	default: // a stale or forged payload
		return nil
	}
	to, err := s.inquiryCompanyMembers(ctx, q)
	if err != nil {
		return err
	}
	return s.notifyInquiry(ctx, tmpl, q, q.ID, company, host, to, noticeChannels)
}

// inquiryCompanyMembers is who hears of an inquiry for its company.
func (s *service) inquiryCompanyMembers(ctx context.Context, q Inquiry) ([]uuid.UUID, error) {
	sender := uuid.Nil() // an erased sender: the owner and admins
	if q.SenderUserID != nil {
		sender = *q.SenderUserID
	}
	return s.senderOrAdmins(ctx, q.OrgID, sender)
}

// handleInquiryMessage tells the other side that a message arrived: only
// the message that opened its unread run, and only while it is still
// unread, so a run is told once.
func (s *service) handleInquiryMessage(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.ClubInquiryMessageSent](e)
	if err != nil {
		return queue.Permanent(err)
	}
	if !p.FirstUnread {
		return nil
	}
	q, company, host, ok, err := s.inquiryNotice(ctx, p.ClubInquiryID)
	if err != nil || !ok {
		return err
	}
	var to []uuid.UUID
	org, from, side := host, company, InquirySide(p.SenderSide).other()
	if side == InquiryCompany {
		org, from = company, host
	}
	if q.Unread(side) == 0 || org.Status != orgs.StatusActive || !q.Effective(s.now()).Open() {
		return nil
	}
	if side == InquiryCompany {
		to, err = s.inquiryCompanyMembers(ctx, q)
	} else {
		to, err = s.hostMembers(ctx, host)
	}
	if err != nil {
		return err
	}
	return s.notifyInquiry(ctx, tmplInquiryMessage, q, p.MessageID, org, from, to, messageChannels)
}
