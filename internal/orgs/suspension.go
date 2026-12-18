package orgs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/notify"
	"koro/internal/platform/applink"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/outbox"
	"koro/internal/platform/queue"
)

// The notices of a suspension (BE-252, user decision Q-111): the org's
// admins hear that the platform suspended it, and that the suspension ended,
// in-app and by e-mail. The ways an org becomes suspended, each told once:
//
//	adminSuspendOrg         org.suspension_changed (suspended), here
//	adminRejectTaxIdChange  org.review_decided (tax_id_rejected): its own
//	                        notice says that the company is suspended and why
//	                        (tax_review.go), so no second event is written
//
// adminReactivateOrg ends either one: org.suspension_changed (reactivated).
// A moderator's suspend_org is another thing, the feed's posting ban (the org
// stays active), and has its own notice (feed.org_moderated).
//
// The operation's reason is the staff's internal note: it goes to the audit
// record only, as before. What the org reads is a separate text the admin
// writes for it (Suspension.OrgReason → organizations.suspension_reason,
// migration 000202), in the e-mail and on the org for its editors while the
// suspension lasts. The event never carries it (01 §5.4).

// NotifySuspensionTaskName consumes org.suspension_changed.
const NotifySuspensionTaskName = "orgs.notify_suspension"

// Notice templates (internal/notify/templates/orgs): the org's admins, in-app
// and e-mail.
const (
	tmplOrgSuspended   = "orgs.org_suspended"
	tmplOrgReactivated = "orgs.org_reactivated"
)

// Suspension is what a platform admin says when suspending an org. The two
// texts have different readers, so they are named, never positional.
type Suspension struct {
	// Reason is the internal note (3–500 characters): the audit record's,
	// never shown to the org.
	Reason string
	// OrgReason is the reason written for the org (3–500 characters): its
	// admins read it in the e-mail and the panel. "" gives none; the notice
	// then names no reason (Reason is never used in its place).
	OrgReason string
}

// cleanOrgReason checks the optional reason written for the org; "" is none.
func cleanOrgReason(loc, s string) (*string, error) {
	if s == "" {
		return nil, nil
	}
	r, err := cleanReason(loc, s)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// suspend makes o suspended since at; reason is the text for the org (nil:
// none, or the suspension is explained elsewhere, as a tax identifier
// rejection's is).
func (o *Org) suspend(at time.Time, reason *string) {
	o.Status, o.SuspendedAt, o.SuspensionReason = StatusSuspended, &at, reason
}

// endSuspension drops the suspension's time and reason: they live as long as
// the suspension (reactivation, closing).
func (o *Org) endSuspension() { o.SuspendedAt, o.SuspensionReason = nil, nil }

// emitSuspensionChanged writes org.suspension_changed (O) in the caller's
// transaction.
func (s *service) emitSuspensionChanged(ctx context.Context, o Org, outcome string, at time.Time) error {
	return outbox.Emit(ctx, s.d.Outbox, domainevent.OrgSuspensionChanged{
		OrgID: o.ID, OrgKind: string(o.Kind), Outcome: outcome, At: at,
	}, orgAggType, o.ID)
}

// handleSuspensionChanged is orgs.notify_suspension: one in-app notice and
// one e-mail per admin of the org (noticeAdmins), linking its panel. The
// suspension's e-mail carries the reason written for the org, read now. A
// suspension that ended, or gave way to another one, before the task ran is
// not told any more, nor is a reactivation of an org suspended or closed
// since. Idempotent: the dedupe keys hold the event, the user and the channel.
func (s *service) handleSuspensionChanged(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.OrgSuspensionChanged](e)
	if err != nil {
		return queue.Permanent(err)
	}
	o, ok, err := s.reviewedOrg(ctx, p.OrgID)
	if err != nil || !ok {
		return err
	}
	link := notify.OrgLink(o.ID)
	mail := map[string]any{"org_name": o.Name, "link": applink.Page(s.d.LinkBaseURL, link.String())}
	var tmpl string
	switch p.Outcome {
	case domainevent.OrgSuspended:
		if o.Status != StatusSuspended || o.SuspendedAt == nil || !o.SuspendedAt.Equal(p.At) {
			return nil
		}
		tmpl, mail["reason"] = tmplOrgSuspended, str(o.SuspensionReason)
	case domainevent.OrgReactivated:
		if o.Status != StatusActive {
			return nil
		}
		tmpl = tmplOrgReactivated
	default:
		return queue.Permanent(fmt.Errorf("orgs: org.suspension_changed: unknown outcome %q", p.Outcome))
	}
	if s.d.Sender == nil || s.d.Users == nil {
		return errors.New("orgs: the suspension notices are not wired")
	}
	to, err := s.noticeAdmins(ctx, o)
	if err != nil {
		return err
	}
	return s.notifyEach(ctx, e, o, tmpl, to, link, mail)
}

// noticeAdmins returns the org's active admins (activeAdmins) whose account
// is active: a suspended or erased account is told nothing.
func (s *service) noticeAdmins(ctx context.Context, o Org) ([]uuid.UUID, error) {
	ids, err := s.activeAdmins(ctx, o)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	accounts, err := s.d.Users.GetMany(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("orgs: accounts of the admins of %s: %w", o.ID, err)
	}
	return slices.DeleteFunc(ids, func(id uuid.UUID) bool { return accounts[id].Status != identity.StatusActive }), nil
}

// readsSuspension reports whether a may be an editor of the suspended o who
// reads its suspension (readable asks authz then): the org's admins and
// platform admins, so that a public read never takes the deny path.
func readsSuspension(a authz.Actor, o Org) bool {
	return o.Status == StatusSuspended && (a.HasOrgRole(o.ID, adminRoles(o.Kind)...) || a.HasPlatformRole(authz.PlatformAdmin))
}

// suspensionOf is the suspension o's editors read: its time and the reason
// written for the org, only while it lasts.
func suspensionOf(o Org) (at *time.Time, reason string) {
	if o.Status != StatusSuspended {
		return nil, ""
	}
	return utc(o.SuspendedAt), str(o.SuspensionReason)
}
