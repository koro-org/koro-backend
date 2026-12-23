package orders

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/notify"
	"koro/internal/parties"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/queue"
)

// The notices to the buyers who pay a payee directly (model C): its bank
// account is no longer valid (BE-323), its current account is ready (BE-327).
//
// The buyer transfers the money outside Koro, to the account the payment
// instructions showed. The instructions stop showing it at once, but the
// buyer may have copied it before, and Koro cannot stop that transfer. So
// when finance revokes the account (payee_bank_account.revoked), or suspends
// or closes the payee (payee.deactivated), every administrator of a company
// that still has to pay the payee is told not to transfer to it. These are
// the people who could read the account (directVisible).
//
// They are told again when the payee can be paid: finance approved a new
// account (payee_bank_account.approved), whether the previous one was
// revoked or simply replaced, or ended a suspension (payee.reactivated).
//
// A notice names the orders and the seller, never the account, a person
// or the reason. An order that is paid, closed or directly confirmed, or
// whose line of the payee dropped out, has nothing left to transfer and is
// left out.

// handlePayeeAccountRevoked warns the buyers of a payee whose approved bank
// account was revoked. A revocation is final, so whoever may hold the revoked
// account is warned even when another one was approved since. An order placed
// after that approval showed only the new account and is left out. The bound
// is the approval, not the revocation: a clock difference between servers or
// an open transaction around the revocation must not drop a buyer who saw the
// old account. While the payee cannot be paid there is no bound.
func (s *service) handlePayeeAccountRevoked(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.PayeeBankAccountRevoked](e)
	if err != nil {
		return queue.Permanent(err)
	}
	acct, ok, err := s.payableAccount(ctx, p.PayeeID)
	if err != nil {
		return err
	}
	var placedBefore time.Time
	if ok && acct.ApprovedAt != nil {
		placedBefore = *acct.ApprovedAt
	}
	return s.notifyDirectBuyers(ctx, tmplPayeeAccountInvalid, p.PayeeID, e.ID, placedBefore)
}

// handlePayeeDeactivated warns the buyers of a payee that was suspended or
// closed. A payee that is active again when the task runs may be paid, so
// nobody is warned.
func (s *service) handlePayeeDeactivated(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.PayeeDeactivated](e)
	if err != nil {
		return queue.Permanent(err)
	}
	active, err := s.d.Payees.IsActive(ctx, p.PayeeID)
	if err != nil || active {
		return err
	}
	return s.notifyDirectBuyers(ctx, tmplPayeeAccountInvalid, p.PayeeID, e.ID, time.Time{})
}

// handlePayeeAccountApproved tells the buyers of a payee to use its newly
// approved account. An approval that no longer decides where the money goes
// is skipped: the account was revoked since, or replaced by a later approval
// (which has its own event).
func (s *service) handlePayeeAccountApproved(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.PayeeBankAccountApproved](e)
	if err != nil {
		return queue.Permanent(err)
	}
	acct, ok, err := s.payableAccount(ctx, p.PayeeID)
	if err != nil || !ok || acct.ID != p.BankAccountID {
		return err
	}
	return s.notifyDirectBuyers(ctx, tmplPayeeAccountReady, p.PayeeID, e.ID, e.OccurredAt)
}

// handlePayeeReactivated tells the buyers of a payee whose suspension ended
// that they can pay it, unless it has no approved account (its approval
// tells them then).
func (s *service) handlePayeeReactivated(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.PayeeReactivated](e)
	if err != nil {
		return queue.Permanent(err)
	}
	if _, ok, err := s.payableAccount(ctx, p.PayeeID); err != nil || !ok {
		return err
	}
	return s.notifyDirectBuyers(ctx, tmplPayeeAccountReady, p.PayeeID, e.ID, e.OccurredAt)
}

// payableAccount returns the account the payee is paid to now; ok is false
// while it may not be paid (not active, or no approved account).
func (s *service) payableAccount(ctx context.Context, payeeID uuid.UUID) (acct parties.BankAccount, ok bool, err error) {
	active, err := s.d.Payees.IsActive(ctx, payeeID)
	if err != nil || !active {
		return parties.BankAccount{}, false, err
	}
	acct, err = s.d.Payees.ApprovedAccount(ctx, payeeID)
	switch {
	case errors.Is(err, parties.ErrNoApprovedAccount):
		return parties.BankAccount{}, false, nil
	case err != nil:
		return parties.BankAccount{}, false, err
	}
	return acct, true, nil
}

// notifyDirectBuyers sends the notice tmpl (in-app and e-mail) to every
// administrator of the companies with an open direct order to the payee,
// naming all of those orders the person administers. placedBefore, unless
// zero, leaves out the orders placed at or after it. The dedupe keys carry
// the event, so a repeated event sends nothing again.
func (s *service) notifyDirectBuyers(ctx context.Context, tmpl string, payeeID, eventID uuid.UUID, placedBefore time.Time) error {
	open, err := s.d.Store.OpenDirectOrders(ctx, payeeID)
	if err != nil {
		return err
	}
	if !placedBefore.IsZero() {
		open = slices.DeleteFunc(open, func(o Order) bool { return !o.PlacedAt.Before(placedBefore) })
	}
	if len(open) == 0 {
		return nil
	}
	py, err := s.d.Payees.Get(ctx, payeeID)
	if err != nil {
		return err
	}
	seller, err := s.sellerName(ctx, py.OrgID)
	if err != nil {
		return err
	}
	admins := map[uuid.UUID][]uuid.UUID{} // by company
	mine := map[uuid.UUID][]Order{}       // by administrator, in the order of open
	var people []uuid.UUID
	for _, o := range open {
		ids, ok := admins[o.OrgID]
		if !ok {
			if ids, err = s.membersWith(ctx, o.OrgID, authz.MemberCompanyAdmin, authz.MemberCompanyOwner); err != nil {
				return err
			}
			admins[o.OrgID] = ids
		}
		for _, u := range ids {
			if mine[u] == nil {
				people = append(people, u)
			}
			mine[u] = append(mine[u], o)
		}
	}
	var errs []error
	for _, u := range people {
		errs = append(errs, s.notifyDirectBuyer(ctx, tmpl, u, mine[u], seller, eventID.String()))
	}
	return errors.Join(errs...)
}

// notifyDirectBuyer sends user u the notice tmpl about their orders os (at
// least one). The in-app notice is fixed text and opens the oldest order; the
// e-mail names every order.
func (s *service) notifyDirectBuyer(ctx context.Context, tmpl string, u uuid.UUID, os []Order, seller, key string) error {
	first := os[0]
	sent := s.notifyInApp(ctx, first, first.OrgID, tmpl, key, []uuid.UUID{u}, notify.OrgOrderLink(first.OrgID, first.ID))
	c, ok, err := s.contact(ctx, u)
	if err != nil || !ok {
		return errors.Join(sent, err)
	}
	org := first.OrgID
	_, err = s.d.Sender.Send(ctx, notify.Message{
		UserID: &u, ToEmail: c.Email, Channel: notify.ChannelEmail, Category: notify.CategoryTransactional,
		Template: tmpl, Locale: c.Locale, SourceOrgID: &org,
		DedupeKey: tmpl + ":" + key + ":email:" + u.String(),
		Data:      map[string]any{"name": c.FirstName, "seller_name": seller, "reference_codes": strings.Join(orderNos(os), ", ")},
	})
	return errors.Join(sent, s.sendErr(ctx, tmpl, first.ID, u, err))
}

// orderNos are the reference codes of os, in their order.
func orderNos(os []Order) []string {
	out := make([]string, len(os))
	for i, o := range os {
		out[i] = o.OrderNo
	}
	return out
}
