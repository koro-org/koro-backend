package audit

import (
	"context"
	"errors"
	"log/slog"
	"uuid"

	"koro/internal/platform/db"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/problem"
)

// Proven is an accepted re-authentication proof of an R operation (03 §6.2):
// what identity's Verify hands to the module that asked for it. The proof is
// checked before the operation's transaction (argon2id must hold no row), so
// it can be over when the operation writes: the password was reset, the
// account suspended or locked out, or the session of the request ended,
// meanwhile (BE-322). Proven therefore carries identity's second check, and an
// operation writes with it only through WithTx or DoProven, which run that
// check first in the writing transaction (BE-277; identity's own operations
// since BE-269). It is opaque to the module: the kind for the audit record is
// all it can read.
//
// Lock order: the check holds the actor's account row and then the session's
// FOR SHARE until the end of the transaction, before any row of the module.
// Whoever ends a proof (a new password, a suspension, the lockout) or the
// session updates one of them and so waits for the write, or the check waits
// for them and sees it. FOR SHARE rather than FOR UPDATE: the operations of
// one actor do not wait for each other, and a foreign key to the account
// (created_by, approved_by) that another transaction checks while it holds a
// row of the module does not wait here.
//
// The zero value is no proof and writes nothing (errUnproven).
type Proven struct {
	userID uuid.UUID
	kind   string
	check  func(ctx context.Context) error
	refuse func(ctx context.Context, err error) error
	none   bool
}

var (
	// errUnproven: an operation writes without a proof that names its denied
	// record. Always a programming error.
	errUnproven = errors.New("audit: the writing transaction has no accepted proof with a denied record (Proven.DeniedAs)")
	// errProvenTx: the denied record of a proof that is over would roll back
	// with the outer transaction. Always a programming error.
	errProvenTx = errors.New("audit: the transaction of an R operation runs inside another one")
	// errProvenActor: the proof is another account's than the operation's
	// actor. The actor proved nothing, so the operation is refused and
	// recorded like one with a refused proof (403, the denied record names who
	// tried) and not answered as a fault (500), which leaves no record. It is
	// always a programming error all the same, so it is logged at ERROR.
	errProvenActor = problem.ErrForbidden.Wrap(errors.New("audit: the proof is another account's than the operation's actor"))
)

// NewProven is the accepted proof of kind (MetaReauth) of the account
// userID. check runs in the writing transaction: it locks the account
// and the session and returns the refusal (a 4xx problem, as a refused
// proof's; 401 of an ended session) when the proof is over. Only identity and
// test verifiers call it (internal/arch).
func NewProven(userID uuid.UUID, kind string, check func(ctx context.Context) error) Proven {
	return Proven{userID: userID, kind: kind, check: check}
}

// NoProof is the Proven of a write that asked for no proof: the steps
// without R that share a writing helper with an R operation. internal/arch
// lists its callers (noProofSteps).
func NoProof() Proven { return Proven{none: true} }

// Kind is the proof's kind for the success record (MetaReauth); "" of
// NoProof.
func (p Proven) Kind() string { return p.kind }

// DeniedAs returns p with denied, the operation's record of a refused proof
// (the one ReauthFailed got for the first check): a proof that is over when
// the operation writes is recorded the same way. The proof stands for the
// record's actor only: another account's writes nothing (errProvenActor).
func (p Proven) DeniedAs(l Logger, log *slog.Logger, denied Event) Proven {
	if p.check != nil && (denied.ActorUserID == nil || *denied.ActorUserID != p.userID) {
		p.check = func(ctx context.Context) error {
			loggerOr(log).LogAttrs(ctx, slog.LevelError, "re-authentication proof of another account refused",
				slog.String("action", denied.Action))
			return errProvenActor
		}
	}
	p.refuse = func(ctx context.Context, err error) error { return ReauthFailed(ctx, l, log, denied, err) }
	return p
}

// WithTx runs fn, the business write of the operation p was accepted for, in
// a transaction of tx, after the proof's check. A proof that is over
// writes nothing: the answer is the refusal of a refused proof (403
// identity.reauth_failed; 429 of a locked account) and, once the transaction
// has rolled back, its one denied record. An error of the check without a
// verdict, and the 401 of an ended session, come back unrecorded
// (ReauthFailed).
func (p Proven) WithTx(ctx context.Context, tx db.Transactor, fn func(ctx context.Context) error) error {
	return p.run(ctx, func(check func(context.Context) error) error {
		return tx.WithTx(ctx, func(ctx context.Context) error {
			if err := check(ctx); err != nil {
				return err
			}
			return fn(ctx)
		})
	})
}

// DoProven is idempotency.Do for an R operation: fn runs once per
// Idempotency-Key, after the proof's check in the same transaction
// (Proven.WithTx). A proof that is over does not consume the key; a replay
// writes nothing and returns the stored answer without the check.
func DoProven[T any](ctx context.Context, p Proven, k *idempotency.Keeper, reqHash []byte,
	fn func(ctx context.Context) (T, error)) (out T, replayed bool, err error) {
	err = p.run(ctx, func(check func(context.Context) error) error {
		var err error
		out, replayed, err = idempotency.Do(ctx, k, reqHash, func(ctx context.Context) (T, error) {
			if err := check(ctx); err != nil {
				var zero T
				return zero, err
			}
			return fn(ctx)
		})
		return err
	})
	return out, replayed, err
}

// run calls write with the check to run first in its transaction, and
// records the refusal of that check after it. A retried (serializable)
// transaction checks again; the last answer counts.
func (p Proven) run(ctx context.Context, write func(check func(context.Context) error) error) error {
	switch {
	case p.none:
		return write(func(context.Context) error { return nil })
	case p.check == nil || p.refuse == nil:
		return errUnproven
	case db.InTx(ctx):
		return errProvenTx
	}
	var over error
	err := write(func(ctx context.Context) error {
		over = p.check(ctx)
		return over
	})
	if err != nil && over != nil {
		return p.refuse(ctx, err)
	}
	return err
}
