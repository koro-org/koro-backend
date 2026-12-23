package orders

import (
	"context"
	"errors"
	"strings"
	"uuid"

	"koro/internal/authz"
	"koro/internal/notify"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/queue"
)

// The warning to the buyers who pay a payee directly (model C) once its
// bank account is no longer valid (BE-323).
//
// The buyer transfers the money outside Koro, to the account the payment
// instructions showed. The instructions stop showing it at once, but the
// buyer may have copied it before, and Koro cannot stop that transfer. So
// when finance revokes the account (payee_bank_account.revoked), or suspends
// or closes the payee (payee.deactivated), every administrator of a company
// that still has to pay the payee is told not to transfer to it. These are
// the people who could read the account (directVisible).
//
// The notice names the orders and the seller, never the account, a person
// or the reason. An order that is paid, closed or directly confirmed, or
// whose line of the payee dropped out, has nothing left to transfer and is
// left out.

// handlePayeeAccountRevoked warns the buyers of a payee whose approved bank
// account was revoked. A revocation is final: the warning holds even when
// another account was approved since.
func (s *service) handlePayeeAccountRevoked(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.PayeeBankAccountRevoked](e)
	if err != nil {
		return queue.Permanent(err)
	}
	return s.warnDirectBuyers(ctx, p.PayeeID, e.ID)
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
	return s.warnDirectBuyers(ctx, p.PayeeID, e.ID)
}

// warnDirectBuyers sends one notice (in-app and e-mail) to every
// administrator of the companies with an open direct order to the payee,
// naming all of those orders the person administers. The dedupe keys carry
// the event, so a repeated event sends nothing again.
func (s *service) warnDirectBuyers(ctx context.Context, payeeID, eventID uuid.UUID) error {
	open, err := s.d.Store.OpenDirectOrders(ctx, payeeID)
	if err != nil || len(open) == 0 {
		return err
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
		errs = append(errs, s.warnDirectBuyer(ctx, u, mine[u], seller, eventID.String()))
	}
	return errors.Join(errs...)
}

// warnDirectBuyer sends user u the warning about their orders os (at least
// one). The in-app notice is fixed text and opens the oldest order; the
// e-mail names every order.
func (s *service) warnDirectBuyer(ctx context.Context, u uuid.UUID, os []Order, seller, key string) error {
	first := os[0]
	sent := s.notifyInApp(ctx, first, first.OrgID, tmplPayeeAccountInvalid, key, []uuid.UUID{u}, notify.OrgOrderLink(first.OrgID, first.ID))
	c, ok, err := s.contact(ctx, u)
	if err != nil || !ok {
		return errors.Join(sent, err)
	}
	org := first.OrgID
	_, err = s.d.Sender.Send(ctx, notify.Message{
		UserID: &u, ToEmail: c.Email, Channel: notify.ChannelEmail, Category: notify.CategoryTransactional,
		Template: tmplPayeeAccountInvalid, Locale: c.Locale, SourceOrgID: &org,
		DedupeKey: tmplPayeeAccountInvalid + ":" + key + ":email:" + u.String(),
		Data:      map[string]any{"name": c.FirstName, "seller_name": seller, "reference_codes": strings.Join(orderNos(os), ", ")},
	})
	return errors.Join(sent, s.sendErr(ctx, tmplPayeeAccountInvalid, first.ID, u, err))
}

// orderNos are the reference codes of os, in their order.
func orderNos(os []Order) []string {
	out := make([]string, len(os))
	for i, o := range os {
		out[i] = o.OrderNo
	}
	return out
}
