package parties

import (
	"context"
	"fmt"
	"slices"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
)

// The party rule of the staff's decisions (BE-229, Q-77; T-445): a platform
// or finance admin who belongs to an org the record names decides nothing
// about it (403 forbidden, recorded as denied with the reason org_member).
// authz owns the rule (the policy's impartial) and audit the question with
// its record (audit.CanDecide); this file says which orgs a row names:
//
//	a payee, its bank accounts      the seller org, and the org that is its legal side
//	  (StakeholderOrgs)             (a club paid through its university: the money lands there)
//	a legal party, its documents    its own org, and every org paid through it
//	  (partyOrgs)                   (a foundation's clubs)
//
// Every /admin write asks it once the row is read and before any proof, and
// so do the writes staff make on an org's surface, whose own rule (asMember)
// knows the org of the path only. The queues and the details stay readable
// (BE-208); the full IBAN and the evidence that shows it do not.

// StakeholderOrgs returns the orgs with a stake in payee p, whose legal side
// is lp: the seller org whose money it receives and the org whose account
// the money lands in, when the legal side is an org of its own. The ledger
// asks the payouts' party rule with it, payments that of a payee's debt.
func StakeholderOrgs(p Payee, lp LegalParty) []uuid.UUID {
	out := []uuid.UUID{p.OrgID}
	if lp.OrgID != nil && *lp.OrgID != p.OrgID {
		out = append(out, *lp.OrgID)
	}
	return out
}

// Sale is what SaleOrgs reads of something sold, or offered for sale: its
// seller and the payee its money goes to (nil: Koro's own, or none yet).
type Sale struct {
	SellerOrgID uuid.UUID
	PayeeID     *uuid.UUID
}

// SaleOrgs returns the selling side of the money of sales for the party rule
// of the staff's decisions (BE-256), each org once: every seller, and the orgs with a stake
// in the money of its payee (StakeholderOrgs: the one whose account it lands
// in). Payments asks it of an order's money, orders of its lines, catalog of
// an offering. Without payees (p nil: not wired) a sale that has a payee is
// ErrUnavailable: who decides on it cannot be told.
func SaleOrgs(ctx context.Context, p interface {
	StakeholderOrgs(ctx context.Context, payeeID uuid.UUID) ([]uuid.UUID, error)
}, sales ...Sale) ([]uuid.UUID, error) {
	var out, asked []uuid.UUID
	add := func(orgs ...uuid.UUID) {
		for _, id := range orgs {
			if !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
	}
	for _, s := range sales {
		add(s.SellerOrgID)
		if s.PayeeID == nil || slices.Contains(asked, *s.PayeeID) {
			continue
		}
		if p == nil {
			return nil, ErrUnavailable
		}
		stakes, err := p.StakeholderOrgs(ctx, *s.PayeeID)
		if err != nil {
			return nil, fmt.Errorf("orgs with a stake in payee %s: %w", *s.PayeeID, err)
		}
		add(stakes...)
		asked = append(asked, *s.PayeeID)
	}
	return out, nil
}

// payeeOrgs is StakeholderOrgs of the payee id.
func (s *service) payeeOrgs(ctx context.Context, id uuid.UUID) ([]uuid.UUID, error) {
	p, err := s.d.Store.GetPayee(ctx, id, false)
	if err != nil {
		return nil, err
	}
	lp, err := s.d.Store.GetParty(ctx, p.LegalPartyID)
	if err != nil {
		return nil, err
	}
	return StakeholderOrgs(p, lp), nil
}

// partyOrgs returns the orgs with a stake in legal party lp.
func (s *service) partyOrgs(ctx context.Context, lp LegalParty) ([]uuid.UUID, error) {
	out, err := s.d.Store.PayeeOrgs(ctx, lp.ID)
	if err != nil {
		return nil, err
	}
	if lp.OrgID != nil {
		out = append(out, *lp.OrgID)
	}
	return out, nil
}

// canDecide asks the party rule of act on r (audit.CanDecide).
func (s *service) canDecide(ctx context.Context, a authz.Actor, act authz.Action, r authz.Resource, denied audit.Event) error {
	return audit.CanDecide(ctx, s.d.Audit, a, act, r, denied)
}

// decidesAccount asks the party rule of act on bank account b.
func (s *service) decidesAccount(ctx context.Context, a authz.Actor, act authz.Action, b BankAccount) error {
	orgs, err := s.payeeOrgs(ctx, b.PayeeID)
	if err != nil {
		return err
	}
	return s.canDecide(ctx, a, act, authz.DecisionResource(b.ID, orgs...), accountDenied(act, &b.ID, b.PayeeID, b.OrgID))
}

// decidesPayee asks the party rule of act on payee p, whose legal side is lp.
func (s *service) decidesPayee(ctx context.Context, a authz.Actor, act authz.Action, p Payee, lp LegalParty, operation string) error {
	denied := audit.Event{OrgID: &p.OrgID, ResourceType: authz.TypePayee, Metadata: map[string]any{"operation": operation}}
	if p.ID != uuid.Nil() {
		denied.ResourceID = &p.ID
	}
	return s.canDecide(ctx, a, act, authz.DecisionResource(p.ID, StakeholderOrgs(p, lp)...), denied)
}

// decidesPayeeByID reads the payee (404) and its legal side, then asks
// decidesPayee.
func (s *service) decidesPayeeByID(ctx context.Context, a authz.Actor, act authz.Action, id uuid.UUID, operation string) error {
	p, err := s.d.Store.GetPayee(ctx, id, false)
	if err != nil {
		return err
	}
	lp, err := s.d.Store.GetParty(ctx, p.LegalPartyID)
	if err != nil {
		return err
	}
	return s.decidesPayee(ctx, a, act, p, lp, operation)
}

// decidesParty asks the party rule of act on legal party lp.
func (s *service) decidesParty(ctx context.Context, a authz.Actor, act authz.Action, lp LegalParty, operation string) error {
	orgs, err := s.partyOrgs(ctx, lp)
	if err != nil {
		return err
	}
	return s.canDecide(ctx, a, act, authz.DecisionResource(lp.ID, orgs...), partyDenied(lp, operation))
}

// staffOnParty asks the party rule of a staff member who writes party lp on
// the surface of org (act was authorised there: asMember, the org of the
// path); anyone else acts with their membership.
func (s *service) staffOnParty(ctx context.Context, a authz.Actor, act authz.Action, org uuid.UUID, lp LegalParty, operation string) error {
	if !staff(a, org) {
		return nil
	}
	return s.decidesParty(ctx, a, act, lp, operation)
}

// partyDenied is the denied record of a refused operation on legal party lp,
// scoped to the party's own org as its records are (none for a foundation).
func partyDenied(lp LegalParty, operation string) audit.Event {
	return audit.Event{OrgID: lp.OrgID, ResourceType: auditResource, ResourceID: &lp.ID, Metadata: map[string]any{"operation": operation}}
}

// documentDenied is the denied record of a refused verification of document
// d of party lp, scoped like partyDenied.
func documentDenied(lp LegalParty, d Document) audit.Event {
	return audit.Event{OrgID: lp.OrgID, ResourceType: auditDocument, ResourceID: &d.ID,
		Metadata: map[string]any{"legal_party_id": lp.ID.String()}}
}

// The party rule in the operation descriptions.
var (
	payeeNote = audit.PartyNote("the payee's organization, or to the organization that is its legal party,")
	partyNote = audit.PartyNote("the party's organization, or to one that is paid through it,")

	orgPayeeNote = orgSurfaceNote("the organization that is the payee's legal party")
	orgPartyNote = orgSurfaceNote("another organization of the party (its own, or one that is paid through it)")
)

// orgSurfaceNote is the party rule of the writes platform staff make on an
// org's surface: a member of that org is there as a member (asMember; a
// refusal is a plain 403), a member of the record's other orgs is refused
// and recorded (canDecide).
func orgSurfaceNote(others string) string {
	return "Finance and platform admins who belong to this organization act with that membership only; those who belong to " +
		others + " are refused as platform staff: 403 forbidden, before any re-authentication proof and recorded in the " +
		"audit log (another admin does it). The platform organization does not count."
}
