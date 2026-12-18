package audit

import (
	"context"

	"koro/internal/authz"
)

// ReasonOrgMember is the Reason of the denied record of a party rule's
// refusal (BE-208, BE-212, BE-214, BE-229): the platform staff member
// belongs to an org the decision is about.
const ReasonOrgMember = "org_member"

// PartyDenied is the denied record of a party rule's refusal of act to a:
// denied (the resource, its ID when one exists, the org its records are
// scoped to and metadata naming the refused operation, never business data)
// with the action, the outcome, the reason org_member and the actor.
func PartyDenied(a authz.Actor, act authz.Action, denied Event) Event {
	denied.Action, denied.Outcome, denied.Reason = string(act), Denied, ReasonOrgMember
	return denied.By(a)
}

// CanDecide is the party rule's question of a staff decision (BE-229,
// Q-77): it authorises act on r, the record decided on as the service read
// it, naming the orgs on both of its sides (authz.PartyOf), and returns
// authz.Can's answer. A refusal the party rule made (authz.PartyRefused:
// the decider belongs to one of those orgs) is written down as denied
// (PartyDenied); any other refusal is not, as every 403 (06 H-28).
//
// Ask it after "403 before reading" on the admin surface and once the record
// is read (404), before any re-authentication proof (a party's password is
// never asked for) and outside the business transaction: a row written in a
// transaction that rolls back with the refused operation is lost. A record
// that cannot be written fails the request: the refusal must stay on record.
//
// A scoped record (denied.OrgID set) is scoped to the org the decider
// belongs to, never to the other side: whose member a staff member is, is
// not the counterpart's to read (audit.event.list_org).
func CanDecide(ctx context.Context, l Logger, a authz.Actor, act authz.Action, r authz.Resource, denied Event) error {
	err := authz.Can(ctx, a, act, r)
	if err == nil || !authz.PartyRefused(ctx, a, act, r, err) {
		return err
	}
	if org, ok := authz.PartyOf(a, r); ok && denied.OrgID != nil {
		denied.OrgID = &org
	}
	if lerr := l.Log(ctx, PartyDenied(a, act, denied)); lerr != nil {
		return lerr
	}
	return err
}

// PartyNote is the party rule in the description of a staff decision's
// operation (OpenAPI): orgs says whose members it refuses.
func PartyNote(orgs string) string {
	return "Platform staff who belong to " + orgs + " (any role; the platform organization aside) hold no staff right " +
		"here: 403 forbidden unless the membership itself allows the operation, before any re-authentication proof and " +
		"recorded in the audit log (another admin does it)."
}
