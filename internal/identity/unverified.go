package identity

import (
	"context"
	"errors"
	"fmt"
	"time"
	"uuid"

	"koro/internal/platform/privacy"
	"koro/internal/platform/queue"
)

// The cleanup of unverified accounts (BE-265, T-462). Since BE-263 a bot
// may register freely from one network; an account whose address was never
// verified (pending_email) cannot sign in, so it is the account of a lost
// link or of nobody. identity.unverified_accounts_cleanup (03:45, low)
// erases such an account once the period of the policy unverified_account
// (7 days by default) has passed since the latest of its registration, its
// last unsuspension by a platform admin and its last verification link
// (anchor last_seen_at). What an anonymous party does without the account's
// own link (a failed sign-in, a password reset request) does not move it.
// The account a registration opened in place of an unverified one has no
// verification link (its links set a password, and anyone may ask for one
// by a password reset request; BE-268): its period runs from its own
// registration or unsuspension. The period
// never goes below a link's lifetime. The policy is a job
// policy like sms_code: data minimisation, never deferred to the legal
// approval; the DPO changes the period in the table, and a disabled (or
// missing) policy skips the run (ErrRetentionOff).
//
// İYS (BE-267): the cleanup neither skips an account with a commercial
// consent nor withdraws it. An unverified address's İYS submission waits
// for the verification (held) and is cancelled with the tombstone: the
// batch hands the erased accounts to consent (Deps.IYSHolds) in its own
// transaction, so no ONAY went and no RET is due; a withdrawal here would
// queue a RET that cannot be delivered once the address is gone (the
// same limit as an erasure request, T-159), and skipping would keep the
// personal data of every bot that ticks the box.
//
// The erasure is the one of an erasure request, as far as identity goes:
// users are never deleted (02 §5.1: the tombstone stays the FK target of
// the consent, terms and audit rows), the account becomes the tombstone
// (status erased, personal columns NULL, erased_at) and its e-mail tokens
// are deleted. A pending account holds nothing else of identity: a
// session, a second factor, a phone and a student verification all need a
// signed-in account. The address is free again. The rows of the other
// modules follow their own policies, now anchored at the erasure: the
// consents given at registration (consent_proof, 3 years) and the terms of
// use acceptance (terms_acceptance, 10 years) are kept as proof, the audit
// rows 10 years (audit_events; the account's UUID, the IP address and the
// User-Agent of the request), the e-mail delivery rows 12 months
// (notification_delivery). Each batch writes one destruction_logs row
// (method anonymize) in its own transaction.

// Names and defaults of the cleanup.
const (
	// UnverifiedAccountsCleanupJobName erases the unverified accounts
	// (retention unverified_account).
	UnverifiedAccountsCleanupJobName = "identity.unverified_accounts_cleanup" // 03:45, low
	// PolicyUnverifiedAccount is the retention policy of the cleanup
	// (000209).
	PolicyUnverifiedAccount = "unverified_account"
	// UnverifiedAccountRetention is the default of unverified_account.
	UnverifiedAccountRetention = 7 * 24 * time.Hour

	// unverifiedCleanupTimeout bounds one run: a backlog after a sign-up
	// flood is worked off in batches, the next run goes on.
	unverifiedCleanupTimeout = 30 * time.Minute
)

// errNoDestructions: an unverified account is not erased without its
// destruction record.
var errNoDestructions = errors.New("identity: the kvkk destruction record is not wired: unverified accounts are not erased")

// UnverifiedAccountJobs returns identity.unverified_accounts_cleanup (03:45,
// low; BE-265): retention gives the period of unverified_account, never
// below the lifetime of a verification link.
func (m Module) UnverifiedAccountJobs(retention Retention) []queue.Job {
	return []queue.Job{{Name: UnverifiedAccountsCleanupJobName, Cron: "45 3 * * *", Queue: queue.Low, Unique: 23 * time.Hour,
		Timeout: unverifiedCleanupTimeout,
		Handle: func(ctx context.Context) error {
			return m.svc.cleanupWith(ctx, UnverifiedAccountsCleanupJobName, retentionAtLeast(retention, ttlAccountEmail),
				UnverifiedAccountRetention, m.svc.eraseUnverified())
		}}}
}

// eraseUnverified returns the batch step of one cleanup run: the accounts
// of a batch become tombstones, consent cancels their waiting İYS
// submissions (BE-267) and the run's destruction record row of the batch is
// written, all in the same transaction.
func (s *service) eraseUnverified() func(ctx context.Context, cutoff time.Time, limit int) (int, error) {
	run := uuid.NewV7()
	return func(ctx context.Context, cutoff time.Time, limit int) (int, error) {
		if s.d.Destructions == nil {
			return 0, errNoDestructions
		}
		started := s.now()
		ids, err := s.subjects().EraseUnverified(ctx, cutoff, started, limit)
		n := len(ids)
		if err != nil || n == 0 {
			return n, err
		}
		if err := s.cancelHeldIYS(ctx, ids...); err != nil {
			return 0, err
		}
		return n, s.d.Destructions.Record(ctx, privacy.Destruction{
			PolicyCode: PolicyUnverifiedAccount, RunID: run, Module: "identity", Method: privacy.MethodAnonymize, Count: n,
			PeriodCutoff: cutoff, StartedAt: started, FinishedAt: s.now(),
			Details: map[string]any{"job": UnverifiedAccountsCleanupJobName},
		})
	}
}

// cancelHeldIYS cancels the waiting İYS submissions of ids, unverified
// accounts that became tombstones in the transaction carried by ctx (the
// cleanup, a registration that superseded one: BE-267, BE-268), in that
// transaction. Without the port consent.iys_reconcile cancels them
// (Deps.IYSHolds).
func (s *service) cancelHeldIYS(ctx context.Context, ids ...uuid.UUID) error {
	if s.d.IYSHolds == nil {
		return nil
	}
	if _, err := s.d.IYSHolds.CancelHeldIYS(ctx, ids); err != nil {
		return fmt.Errorf("identity: cancel the İYS submissions of erased unverified accounts: %w", err)
	}
	return nil
}
