package consent

import (
	"context"
	"errors"
	"log/slog"
	"uuid"

	"koro/internal/authz"
)

// The consents of an unproven registration (BE-269, T-469). Registration
// records its optional consents before anyone proved the address, so the
// person who gave them need not be the address's owner. Confirming the
// verification link of the one registration of an address settles that;
// when a link alone opened the account (a password reset of an unverified
// account, a verification link after the form's password was voided),
// nothing does, and identity asks for what follows in the transaction that
// opens it: the owner starts without a consent and gives each one anew.
//
// The ledger only grows: every grant in force is followed by a withdrawal of
// channel system, recorded by the system actor WithdrawUnprovenJob with the
// grant it ends and the reason in its audit record. No refusal goes to İYS
// for an approval that never went there: the waiting submission of the
// grant is cancelled and the withdrawal's own is written cancelled
// (cancelUnproven). An approval that may have gone (an address that counted
// as verified) is followed by a refusal as always.

// WithdrawUnprovenJob is the audit actor of WithdrawUnproven's records.
const WithdrawUnprovenJob = "consent.withdraw_unproven"

// withdrawalUnproven is metadata.withdrawal_reason of those records.
const withdrawalUnproven = "unproven_registration"

// WithdrawUnproven implements RegistrationConsents.
func (s *service) WithdrawUnproven(ctx context.Context, userID uuid.UUID) (int, error) {
	if userID == uuid.Nil() {
		return 0, errors.New("consent: withdraw the consents of no user")
	}
	n, cancelled := 0, 0
	err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		n = 0
		var err error
		// Before the withdrawals: one that İYS is owed may itself wait (held)
		// for user.email_verified.
		if cancelled, err = s.submissions().CancelHeld(ctx, []uuid.UUID{userID}, cancelUnproven); err != nil {
			return err
		}
		cur, err := s.consents().CurrentOf(ctx, userID)
		if err != nil {
			return err
		}
		for _, g := range cur {
			if g.Action != Granted {
				continue
			}
			o := recordOptions{meta: map[string]any{"withdrawal_reason": withdrawalUnproven, "grant_consent_id": g.ID.String()}}
			reached, err := s.mayHaveReachedIYS(ctx, g)
			if err != nil {
				return err
			}
			if !reached {
				o.iysNone = cancelUnproven
			}
			_, err = s.recordWith(ctx, RecordInput{
				UserID: userID, Purpose: g.PurposeCode, Action: Withdrawn, ScopeID: g.ScopeID, Channel: ChannelSystem,
			}, authz.SystemActor(WithdrawUnprovenJob), o)
			if err != nil {
				return err
			}
			n++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if n > 0 {
		s.d.Log.LogAttrs(ctx, slog.LevelInfo, "consents of an unproven registration withdrawn",
			slog.String("user_id", userID.String()), slog.Int("withdrawn", n), slog.Int("iys_cancelled", cancelled))
	}
	return n, nil
}

// mayHaveReachedIYS reports whether İYS may hold the approval of g: its
// submission was sent, or is on its way (pending, failed: İYS may have
// taken it although the answer was lost). false for a grant without a
// submission (no İYS purpose), one that waits (held), was cancelled or was
// skipped.
func (s *service) mayHaveReachedIYS(ctx context.Context, g Consent) (bool, error) {
	sub, err := s.submissions().SubmissionOf(ctx, g.ID)
	switch {
	case errors.Is(err, ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	}
	return sub.Status == SubmissionSent || sub.Status.open(), nil
}
