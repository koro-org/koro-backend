package consent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"uuid"

	"koro/internal/platform/domainevent"
	"koro/internal/platform/outbox"
	"koro/internal/platform/queue"
)

// The İYS hold (BE-267, T-465). A commercial consent ticked on the
// registration page is recorded before anyone proved the address: a bot
// could register a stranger's address with the box ticked, and İYS would
// record an approval for that address. The consent row is recorded as
// always (proof of the act); only its İYS delivery waits:
//
//  1. The recording transaction asks identity (IYSRecipients) and writes
//     the submission held when the subject's address is not verified
//     (record.go). consent.submit_iys leaves a held submission alone, and
//     deliver holds a pending one whose recipient turns out unverified.
//  2. identity writes user.email_verified in the transaction that first
//     proves the address (confirmEmail, a password reset);
//     consent.release_iys releases the user's held submissions under the
//     row lock: held → pending with consent.submission_released in the same
//     transaction, and consent.submit_released_iys delivers it once
//     (deliver is idempotent; one release per row). A held submission whose
//     consent is no longer the latest act of its chain (user, purpose,
//     scope) is cancelled instead: İYS gets the subject's current will only,
//     never an approval withdrawn before the address was proven.
//  3. An account erased before it verified the address (BE-265's cleanup,
//     a KVKK erasure) never reaches İYS: CancelHeldIYS cancels its held
//     submissions in the caller's transaction (the port of the erasing
//     side), and consent.iys_reconcile (05:30) settles whatever is still
//     held by its recipient's state (verified → released: a lost or early
//     event; erased → cancelled; unverified → kept). Nothing reached İYS,
//     so no refusal is owed.
//
// İYS registers a consent taken outside İYS within three business days
// only (Yönetmelik m.7/11–12); the consent date stays the act's
// (occurred_at). The approval of an address verified later than that is
// not sent: the release cancels it (BE-271, T-471), the grant counts for no
// commercial message (iys_deadline.go) and the subject is asked to grant
// it again (listMyConsents, renewal_required). A refusal has no such
// limit here: it always goes, İYS's own calendar decides.

// Topics and task names of the hold (01 §6.2).
const (
	// TopicEmailVerified is identity's event of a first verified address.
	TopicEmailVerified = domainevent.TopicUserEmailVerified
	// TopicSubmissionReleased is the event of a released submission.
	TopicSubmissionReleased = domainevent.TopicConsentSubmissionReleased
	// ReleaseIYSTaskName is the subscription of user.email_verified.
	ReleaseIYSTaskName = "consent.release_iys"
	// SubmitReleasedIYSTaskName is the subscription of
	// consent.submission_released.
	SubmitReleasedIYSTaskName = "consent.submit_released_iys"
)

// Why a held submission was cancelled (last_error; codes, no personal data).
const (
	cancelErased     = "cancelled: the account was erased before its address was verified (BE-267)"
	cancelSuperseded = "cancelled: a later act of the consent superseded it before the address was verified (BE-267)"
	cancelTooLate    = "cancelled: the address was verified after the three business days İYS has to register the consent; " +
		"it must be granted again (BE-271)"
	cancelUnproven = "cancelled: the consent came from a registration nobody proved to be the address owner's (BE-269)"
)

// recipientStates returns identity's view of the users' addresses; without
// the port no address counts as verified (every submission waits).
func (s *service) recipientStates(ctx context.Context, userIDs []uuid.UUID) (map[uuid.UUID]RecipientState, error) {
	if s.d.Recipients == nil {
		out := make(map[uuid.UUID]RecipientState, len(userIDs))
		for _, id := range userIDs {
			out[id] = RecipientUnverified
		}
		return out, nil
	}
	st, err := s.d.Recipients.RecipientStates(ctx, userIDs)
	if err != nil {
		return nil, fmt.Errorf("consent: İYS recipient states: %w", err)
	}
	return st, nil
}

// recipientState is recipientStates of one user; a user the port did not
// answer for counts as unverified (nothing is sent on a gap).
func (s *service) recipientState(ctx context.Context, userID uuid.UUID) (RecipientState, error) {
	st, err := s.recipientStates(ctx, []uuid.UUID{userID})
	if err != nil {
		return "", err
	}
	if v, ok := st[userID]; ok {
		return v, nil
	}
	return RecipientUnverified, nil
}

// hold moves the open submission sub of consent c back to held: its
// recipient has not verified the address (deliver's second line).
func (s *service) hold(ctx context.Context, sub Submission, c Consent) error {
	held := false
	err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		cur, err := s.submissions().LockSubmission(ctx, sub.ID)
		if err != nil || !cur.Status.open() {
			return err
		}
		cur.Status, held = SubmissionHeld, true
		return s.submissions().UpdateSubmission(ctx, cur)
	})
	if err == nil && held {
		s.d.Log.LogAttrs(ctx, slog.LevelInfo, "iys submission held: the recipient has not verified the address",
			slog.String("submission_id", sub.ID.String()), slog.String("consent_id", c.ID.String()),
			slog.String("channel", string(sub.Channel)))
	}
	return err
}

// releaseOutcome is what release did to a held submission.
type releaseOutcome int

const (
	releaseNone       releaseOutcome = iota // no longer held (settled meanwhile)
	releaseReleased                         // held → pending, consent.submission_released written
	releaseSuperseded                       // held → cancelled: a later act of the chain decides
	releaseTooLate                          // held → cancelled: an approval İYS would refuse as too late (BE-271)
)

// release settles one held submission of a verified recipient under its
// row lock: the latest act of its consent chain goes on (held → pending
// with consent.submission_released in the same transaction), an earlier one
// and an approval past İYS's registration deadline (BE-271) are cancelled.
// Only the transaction that finds the row held writes, so a submission is
// released (and delivered) once.
func (s *service) release(ctx context.Context, id uuid.UUID) (releaseOutcome, error) {
	out := releaseNone
	err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		cur, err := s.submissions().LockSubmission(ctx, id)
		if err != nil || cur.Status != SubmissionHeld {
			return err
		}
		c, err := s.consentOf(ctx, cur.ConsentID)
		if err != nil {
			return err
		}
		last, found, err := s.consents().Latest(ctx, c.UserID, c.PurposeCode, c.ScopeID)
		if err != nil {
			return err
		}
		if !found || last.ID != c.ID {
			msg := cancelSuperseded
			cur.Status, cur.LastError, out = SubmissionCancelled, &msg, releaseSuperseded
			return s.submissions().UpdateSubmission(ctx, cur)
		}
		if c.Action == Granted && tooLateForIYS(c.OccurredAt, s.now()) {
			msg := cancelTooLate
			cur.Status, cur.LastError, out = SubmissionCancelled, &msg, releaseTooLate
			return s.submissions().UpdateSubmission(ctx, cur)
		}
		cur.Status, out = SubmissionPending, releaseReleased
		if err := s.submissions().UpdateSubmission(ctx, cur); err != nil {
			return err
		}
		return outbox.Emit(ctx, s.d.Outbox, domainevent.ConsentSubmissionReleased{SubmissionID: cur.ID, ConsentID: cur.ConsentID},
			"iys_submission", cur.ID)
	})
	if err != nil {
		return releaseNone, err
	}
	return out, nil
}

// heldTally counts what settleHeld did (logged; never personal data).
type heldTally struct {
	released, cancelled, late, kept int
}

// settleHeld settles the held submissions (of userID only when it is not
// nil) by their recipients' states, in ID order: verified → release (an
// approval past İYS's deadline is cancelled: late), erased → cancelled,
// unverified → kept.
func (s *service) settleHeld(ctx context.Context, userID *uuid.UUID) (heldTally, error) {
	var t heldTally
	for after := uuid.Nil(); ; {
		batch, err := s.submissions().HeldSubmissions(ctx, HeldQuery{UserID: userID, After: after, Limit: batchSize})
		if err != nil {
			return t, err
		}
		users := make([]uuid.UUID, 0, len(batch))
		seen := make(map[uuid.UUID]bool, len(batch))
		for _, h := range batch {
			if !seen[h.UserID] {
				seen[h.UserID] = true
				users = append(users, h.UserID)
			}
		}
		states, err := s.recipientStates(ctx, users)
		if err != nil {
			return t, err
		}
		var gone []uuid.UUID
		cancelling := map[uuid.UUID]bool{}
		for _, h := range batch {
			after = h.ID
			switch states[h.UserID] {
			case RecipientVerified:
				out, err := s.release(ctx, h.ID)
				if err != nil {
					return t, err
				}
				switch out {
				case releaseReleased:
					t.released++
				case releaseSuperseded:
					t.cancelled++
				case releaseTooLate:
					t.late++
				}
			case RecipientGone: // CancelHeldIYS takes every held submission of the user
				if !cancelling[h.UserID] {
					cancelling[h.UserID] = true
					gone = append(gone, h.UserID)
				}
			default: // unverified, or no answer: keep waiting
				t.kept++
			}
		}
		if len(gone) > 0 {
			n, err := s.CancelHeldIYS(ctx, gone)
			if err != nil {
				return t, err
			}
			t.cancelled += n
		}
		if len(batch) < batchSize {
			return t, nil
		}
	}
}

// CancelHeldIYS implements IYSHolds.
func (s *service) CancelHeldIYS(ctx context.Context, userIDs []uuid.UUID) (int, error) {
	if len(userIDs) == 0 {
		return 0, nil
	}
	n, err := s.submissions().CancelHeld(ctx, userIDs, cancelErased)
	if err != nil {
		return 0, err
	}
	if n > 0 {
		s.d.Log.LogAttrs(ctx, slog.LevelInfo, "iys submissions cancelled: accounts erased before verifying the address",
			slog.Int("accounts", len(userIDs)), slog.Int("cancelled", n))
	}
	return n, nil
}

// handleEmailVerified is consent.release_iys (user.email_verified): the
// held submissions of the user are released (or cancelled when superseded
// or too late for İYS).
// Idempotent: a second run finds nothing held.
func (s *service) handleEmailVerified(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.UserEmailVerified](e)
	if err != nil {
		return queue.Permanent(err)
	}
	t, err := s.settleHeld(ctx, &p.UserID)
	if err != nil {
		return err
	}
	if t.released+t.cancelled+t.late > 0 {
		s.d.Log.LogAttrs(ctx, slog.LevelInfo, "iys submissions released: the recipient verified the address",
			slog.String("user_id", p.UserID.String()), slog.Int("released", t.released), slog.Int("cancelled", t.cancelled),
			slog.Int("late", t.late))
	}
	return nil
}

// handleReleased is consent.submit_released_iys (consent.submission_released):
// the delivery of a released submission, as consent.submit_iys delivers a
// new one (retried with back-off; consent.iys_reconcile takes what stays
// open).
func (s *service) handleReleased(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.ConsentSubmissionReleased](e)
	if err != nil {
		return queue.Permanent(err)
	}
	sub, err := s.submissions().SubmissionOf(ctx, p.ConsentID)
	switch {
	case errors.Is(err, ErrNotFound):
		return queue.Permanent(fmt.Errorf("consent: released İYS submission %s is missing", p.SubmissionID))
	case err != nil:
		return err
	case sub.ID != p.SubmissionID:
		return queue.Permanent(fmt.Errorf("consent: released İYS submission %s is not the submission of consent %s",
			p.SubmissionID, p.ConsentID))
	}
	return s.deliver(ctx, sub)
}
