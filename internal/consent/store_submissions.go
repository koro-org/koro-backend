package consent

import (
	"context"
	"time"
	"uuid"
)

// submissionStore is iys_submissions, the İYS submission of a consent
// (consent.submit_iys, consent.iys_reconcile, the hold of BE-267).
type submissionStore interface {
	// InsertSubmission writes a pending İYS submission; a second one for
	// the same consent is a conflict (iys_submissions_consent_id_uq). The
	// store stamps created_at and updated_at (s's are ignored, BE-069).
	InsertSubmission(ctx context.Context, s Submission) error
	// SubmissionOf returns the submission of a consent or ErrNotFound.
	SubmissionOf(ctx context.Context, consentID uuid.UUID) (Submission, error)
	// LockSubmission returns a submission locked for the transaction.
	LockSubmission(ctx context.Context, id uuid.UUID) (Submission, error)
	// UpdateSubmission writes status, iys_transaction_id, attempts,
	// last_error and sent_at (updated_at is set by the trigger).
	UpdateSubmission(ctx context.Context, s Submission) error
	// DueSubmissions returns up to limit pending or failed submissions last
	// updated before the cutoff, with an ID greater than after, in ID order
	// (consent.iys_reconcile).
	DueSubmissions(ctx context.Context, before time.Time, after uuid.UUID, limit int) ([]Submission, error)
	// HeldSubmissions returns up to q.Limit held submissions with an ID
	// greater than q.After, in ID order, each with the user of its consent;
	// q.UserID keeps that user's only (BE-267: consent.release_iys,
	// consent.iys_reconcile).
	HeldSubmissions(ctx context.Context, q HeldQuery) ([]HeldSubmission, error)
	// CancelHeld cancels every held submission of the consents of userIDs
	// with reason as last_error and returns how many (BE-267).
	CancelHeld(ctx context.Context, userIDs []uuid.UUID, reason string) (int, error)
	// IYSGrants returns those of userIDs whose newest unscoped row of
	// purpose is a grant, once each and in ascending user ID order, with
	// the date of the grant and the status of its submission (BE-271:
	// whether the grant counts for commercial messages).
	IYSGrants(ctx context.Context, purpose Purpose, userIDs []uuid.UUID) ([]IYSGrant, error)
}

// IYSGrant is the grant in the ledger of a user with the status of its İYS
// submission ("" when it has none).
type IYSGrant struct {
	UserID     uuid.UUID
	OccurredAt time.Time
	Status     SubmissionStatus
}

// HeldQuery pages Store.HeldSubmissions.
type HeldQuery struct {
	UserID *uuid.UUID // nil: every user
	After  uuid.UUID
	Limit  int
}

// HeldSubmission is a held submission with the user of its consent.
type HeldSubmission struct {
	Submission
	UserID uuid.UUID
}
