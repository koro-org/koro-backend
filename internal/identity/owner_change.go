package identity

import (
	"context"
	"fmt"
	"time"
)

// The owner change (BE-269, T-469). Anyone may type an address on the
// registration form, so what a registration says belongs to the address's
// owner only when the owner is shown to be its author. Confirming the
// verification link of the one registration of an address settles it (the
// account opens with the password of that form). When a mailed link alone
// opens the account, nothing does:
//
//   - confirmPasswordReset of an unverified account, the account of an
//     address registered more than once (register.go) included: the link
//     sets the password;
//   - confirmEmail of an unverified account whose password was voided
//     (voidPassword): the link sent before it still proves the address.
//
// takeOver then hands the account to the owner, in the transaction that
// opens it: users.owner_since is set, and what the registration said is
// kept as history and asked for again, by the steps the clients already
// have.
//
//   - Its optional consents, the commercial one included, are withdrawn
//     (consent.WithdrawUnproven): the owner starts without one. An İYS
//     submission that waited for the address is cancelled, so İYS hears of
//     neither the approval nor the withdrawal.
//   - Its birth date is cleared. A student is asked for it (getMe
//     birth_date_required; set once, as ever) and is protected as a minor
//     until then (MinorProtected).
//   - Its acceptance of the terms of use stays in the ledger and stops
//     counting (termsState): getMe answers terms.acceptance_required and
//     the terms gate (BE-124) waits for the owner's own.
//   - Its names and signup persona stay until the owner corrects them
//     (updateMe). getMe says that they may be somebody else's
//     (signup_details_unconfirmed) until the owner confirms them
//     (updateMe confirm_signup_details; users.owner_confirmed_at): from
//     then on the persona is fixed like any other account's.
//   - It verifies no student (completeSignupEdu): that needs the owner's
//     birth date, so the owner uses the normal path.
//
// The account keeps its ID: the links, the sessions and the audit trail
// that follow are one account's.

// takeOver hands u, an unverified account its caller locked and is about to
// activate, to the owner of its address at now, and returns how many
// consents of the registration were withdrawn. It updates u with what it
// wrote; the caller saves the rest (UpdateUser).
func (s *service) takeOver(ctx context.Context, u *User, now time.Time) (withdrawn int, err error) {
	switch set, err := s.users().SetOwnerSince(ctx, u.ID, now); {
	case err != nil:
		return 0, err
	case !set:
		return 0, fmt.Errorf("identity: account %s is not an unverified one to take over", u.ID)
	}
	u.OwnerSince, u.BirthDate = &now, nil
	return s.d.Consent.WithdrawUnproven(ctx, u.ID)
}

// Audit metadata of an activation that took the account over: the consents
// withdrawn with it (0 included).
const metaOwnerChange = "owner_change_consents_withdrawn"
