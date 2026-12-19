// Writes of R operations (TestArch_ProofHeldByTheWrite): an accepted proof
// is checked again by the transaction that writes (03 §6.2, BE-277).
// Parsed, never compiled.
package feed

import (
	"context"

	"koro/internal/audit"
	"koro/internal/platform/idempotency"
)

// prove is a module's helper that returns the accepted proof: fine.
func (s *service) prove(ctx context.Context, a actor, proof reauthProof) (audit.Proven, error) {
	p, err := s.d.Reauth.Verify(ctx, a.UserID, proof)
	if err != nil {
		return audit.Proven{}, audit.ReauthFailed(ctx, s.d.Audit, s.d.Log, denied(a), err)
	}
	return p.DeniedAs(s.d.Audit, s.d.Log, denied(a)), nil
}

// Held writes through the proof: fine.
func (s *service) Held(ctx context.Context, a actor, proof reauthProof) error {
	proven, err := s.prove(ctx, a, proof)
	if err != nil {
		return err
	}
	return proven.WithTx(ctx, s.d.Tx, func(ctx context.Context) error { return s.write(ctx, proven.Kind()) })
}

// PassedOn hands the proof to the helper that writes through it: fine.
func (s *service) PassedOn(ctx context.Context, a actor, proof reauthProof) error {
	proven, err := s.prove(ctx, a, proof)
	if err != nil {
		return err
	}
	return s.writeHeld(ctx, proven, a)
}

func (s *service) writeHeld(ctx context.Context, p audit.Proven, a actor) error {
	_, _, err := audit.DoProven(ctx, p, s.d.Idempotency, a.hash, func(ctx context.Context) (int, error) {
		return 0, s.write(ctx, p.Kind())
	})
	return err
}

// KindOnly is the shape before BE-277: it reads the proof's kind and writes
// in a transaction that does not check the proof.
func (s *service) KindOnly(ctx context.Context, a actor, proof reauthProof) error {
	proven, err := s.prove(ctx, a, proof)
	if err != nil {
		return err
	}
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error { return s.write(ctx, proven.Kind()) })
}

// Twice writes once through the proof and once without it.
func (s *service) Twice(ctx context.Context, a actor, proof reauthProof) error {
	proven, err := s.prove(ctx, a, proof)
	if err != nil {
		return err
	}
	if err := proven.WithTx(ctx, s.d.Tx, func(ctx context.Context) error { return s.write(ctx, proven.Kind()) }); err != nil {
		return err
	}
	_, _, err = idempotency.Do(ctx, s.d.Idempotency, a.hash, func(ctx context.Context) (int, error) { return 0, s.write(ctx, "") })
	return err
}

// Dropped checks the proof and forgets it.
func (s *service) Dropped(ctx context.Context, a actor, proof reauthProof) error {
	if _, err := s.prove(ctx, a, proof); err != nil {
		return err
	}
	return s.write(ctx, "")
}

// writeUnheld takes the proof and does not write through it.
func (s *service) writeUnheld(ctx context.Context, p audit.Proven) error {
	return s.inTx(ctx, func(ctx context.Context) error { return s.write(ctx, p.Kind()) })
}

// The rest is TestArch_NoProofIsListed's: writes nobody gave a proof for.

// skip is NoProof under another name.
var skip = audit.NoProof

// Listed is a step without R that shares writeHeld: fine, the test lists it.
func (s *service) Listed(ctx context.Context, a actor) error {
	return s.writeHeld(ctx, audit.NoProof(), a)
}

// Unlisted leaves the proof of its R operation out.
func (s *service) Unlisted(ctx context.Context, a actor) error {
	return s.writeHeld(ctx, audit.NoProof(), a)
}

// Forged accepts a proof itself.
func (s *service) Forged(ctx context.Context, a actor) error {
	return s.writeHeld(ctx, audit.NewProven(a.UserID, "password", func(context.Context) error { return nil }), a)
}
