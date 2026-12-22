package identity

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/platform/problem"
)

// Another authenticator app for an account that has one (BE-311; 03 §6.4): a
// new phone. startTotpChange proves the holder and shows the new secret,
// confirmTotpChange puts it in the place of the old one with the first code
// of the new app. Turning TOTP off and on again would leave the account
// without its second step in between, and a role that requires it could not.
//
// Until the confirmation nothing about the account changes: the old app, the
// recovery codes and the sessions work. The change under way lives in the
// ChallengeStore, not in mfa_totp, one per account:
//
//   - it ends by itself after TOTPChangeTTL, and another start replaces it;
//   - only the session that started it can complete it;
//   - it stands for the authenticator it was to replace: once that is gone,
//     by a completed change, disableTotp or an administrator's reset, there is
//     nothing to complete.
//
// A recovery code is spent by the start, in the transaction that opens the
// change (whileProven): the second of two starts with one code finds it used,
// and a start that fails leaves it unused. Whoever gives up after that has
// one code less and everything else as before.
const (
	// TOTPChangeTTL is how long a started change can be completed: the time
	// to install an app and scan its code.
	TOTPChangeTTL       = 15 * time.Minute
	totpChangeKeyPrefix = "identity:totp_change:"
)

// TOTPChange is the answer of startTotpChange. Like the one of enrollTotp it
// is the only place the secret is ever shown.
type TOTPChange struct {
	TOTPEnrollment
	ExpiresAt time.Time
}

// String implements fmt.Stringer without revealing the secret.
func (TOTPChange) String() string { return "identity.TOTPChange([REDACTED])" }

// GoString keeps %#v from printing the secret.
func (TOTPChange) GoString() string { return "identity.TOTPChange([REDACTED])" }

// openChange is the change under way of an account, as the ChallengeStore
// keeps it. The secret is sealed for the account like the one of a row
// (TOTPSecretPurpose).
type openChange struct {
	SessionID uuid.UUID `json:"session_id"`
	SecretEnc []byte    `json:"secret_enc"`
	Replaces  int64     `json:"replaces"` // TOTP.since of the authenticator it is to replace
	ExpiresAt time.Time `json:"expires_at"`
}

func totpChangeKey(userID uuid.UUID) string { return totpChangeKeyPrefix + userID.String() }

// StartTOTPChange implements Service (startTotpChange, R; BE-311). The proof
// is the password with the code of the old app or a recovery code: a session
// alone cannot start it, nor can the password or a code alone.
func (s *service) StartTOTPChange(ctx context.Context, a authz.Actor, proof ReauthProof) (TOTPChange, error) {
	if err := authz.Can(ctx, a, authz.IdentityMfaChangeRequest, ownUser(a)); err != nil {
		return TOTPChange{}, err
	}
	if err := s.challengesReady(); err != nil {
		return TOTPChange{}, err
	}
	if proof.TOTPCode != "" && proof.RecoveryCode != "" {
		return TOTPChange{}, problem.ErrValidation.WithFields(problem.FieldError{
			Location: "body.reauth", Message: "at most one of totp_code and recovery_code"})
	}
	u, err := s.users().User(ctx, a.UserID)
	if err != nil {
		return TOTPChange{}, err
	}
	if !u.MFAEnabled {
		return TOTPChange{}, ErrMFANotEnabled
	}
	p, err := s.reauthWith(ctx, a, proof, proofWithRecovery, reauthDenied(authz.IdentityMfaChangeRequest, resourceUser, &a.UserID, nil))
	if err != nil {
		return TOTPChange{}, err
	}
	enr, sealed, err := s.newTOTPKey(ctx, u)
	if err != nil {
		return TOTPChange{}, err
	}
	c := openChange{SessionID: a.SessionID, SecretEnc: sealed, Replaces: p.totp, ExpiresAt: s.now().Add(TOTPChangeTTL)}
	b, err := json.Marshal(c)
	if err != nil {
		return TOTPChange{}, fmt.Errorf("identity: totp change: %w", err)
	}
	err = s.whileProven(ctx, p, s.d.Tx.WithTx, func(ctx context.Context, _ User) error {
		if p.kind == factorRecoveryCode {
			s.notifyUser(ctx, u.ID, NoticeMFAChangeRecoveryCode)
		}
		if err := s.d.Audit.Log(ctx, event(authz.IdentityMfaChangeRequest, audit.Success, resourceUser, u.ID,
			map[string]any{audit.MetaReauth: p.kind}).By(a)); err != nil {
			return err
		}
		// Last, and under the lock of the account: of two starts the later one
		// stays, and a store that is down keeps the recovery code unused. A
		// commit that fails after it leaves a secret nobody was shown.
		if err := s.d.Challenges.Put(ctx, totpChangeKey(u.ID), b, TOTPChangeTTL); err != nil {
			return fmt.Errorf("identity: store totp change: %w", err)
		}
		return nil
	})
	if err != nil {
		return TOTPChange{}, err
	}
	s.d.Log.LogAttrs(ctx, slog.LevelInfo, "authenticator change started", slog.String("user_id", u.ID.String()),
		slog.String("proof", p.kind))
	return TOTPChange{TOTPEnrollment: enr, ExpiresAt: c.ExpiresAt}, nil
}

// openTOTPChange returns the change that a's session may complete now; ok=false
// when there is none: never started, expired, replaced by another start,
// started by another session, or of an authenticator that is gone. The caller
// is not told which.
func (s *service) openTOTPChange(ctx context.Context, a authz.Actor) (c openChange, ok bool, err error) {
	b, found, err := s.d.Challenges.Get(ctx, totpChangeKey(a.UserID))
	if err != nil {
		return openChange{}, false, fmt.Errorf("identity: read totp change: %w", err)
	}
	if !found {
		return openChange{}, false, nil
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return openChange{}, false, fmt.Errorf("identity: totp change: %w", err)
	}
	t, _, err := s.mfa().TOTP(ctx, a.UserID)
	if err != nil {
		return openChange{}, false, err
	}
	ok = c.SessionID == a.SessionID && s.now().Before(c.ExpiresAt) && c.Replaces != 0 && c.Replaces == t.since()
	return c, ok, nil
}

// ConfirmTOTPChange implements Service (confirmTotpChange, R; BE-311). The
// password again, as in confirmTotp (06 H-46): a page left open with the new
// secret on it is not enough. The code shows that the new app works before the
// account depends on it. Then, in one transaction, the new secret takes the
// place of the old one (mfa_enabled never goes off), new recovery codes that
// of the old ones, and the account's other sessions close (settleTOTP);
// sign-ins that began with the old app end (challenge.overtaken,
// factorState). The SMS second step stays as it is.
func (s *service) ConfirmTOTPChange(ctx context.Context, a authz.Actor, raw string, proof ReauthProof) (RecoveryCodes, SessionRenewal, error) {
	fail := func(err error) (RecoveryCodes, SessionRenewal, error) { return nil, SessionRenewal{}, err }
	if err := authz.Can(ctx, a, authz.IdentityMfaChangeConfirm, ownUser(a)); err != nil {
		return fail(err)
	}
	if err := s.challengesReady(); err != nil {
		return fail(err)
	}
	u, err := s.users().User(ctx, a.UserID)
	if err != nil {
		return fail(err)
	}
	if !u.MFAEnabled {
		return fail(ErrMFANotEnabled)
	}
	c, ok, err := s.openTOTPChange(ctx, a)
	if err != nil {
		return fail(err)
	}
	if !ok {
		return fail(ErrMFANotEnrolled)
	}
	mine, err := s.callerSession(ctx, a)
	if err != nil {
		return fail(err)
	}
	p, err := s.reauthWith(ctx, a, proof, proofPasswordOnly, reauthDenied(authz.IdentityMfaChangeConfirm, resourceUser, &a.UserID, nil))
	if err != nil {
		return fail(err)
	}
	t := TOTP{UserID: u.ID, SecretEnc: c.SecretEnc}
	step, err := s.firstCode(ctx, a, authz.IdentityMfaChangeConfirm, u, t, raw)
	if err != nil {
		return fail(err)
	}
	codes, hashes, err := newRecoveryCodes(u.ID)
	if err != nil {
		return fail(err)
	}
	var renewed SessionRenewal
	err = s.whileProven(ctx, p, s.d.Tx.WithTx, func(ctx context.Context, cur User) error {
		// Under the lock of the account: still the change whose code was right.
		open, ok, err := s.openTOTPChange(ctx, a)
		if err != nil {
			return err
		}
		if !ok || !bytes.Equal(open.SecretEnc, c.SecretEnc) {
			return ErrMFANotEnrolled
		}
		now := s.now()
		t.ConfirmedAt, t.LastUsedStep = &now, &step
		if replaced, err := s.mfa().ReplaceTOTP(ctx, t, time.UnixMicro(c.Replaces).UTC()); err != nil {
			return err
		} else if !replaced {
			return ErrMFANotEnrolled
		}
		var n int
		if renewed, n, err = s.settleTOTP(ctx, cur, mine, hashes, now); err != nil {
			return err
		}
		s.notifyUser(ctx, u.ID, NoticeMFAChanged)
		return s.d.Audit.Log(ctx, event(authz.IdentityMfaChangeConfirm, audit.Success, resourceUser, u.ID,
			map[string]any{audit.MetaReauth: p.kind, "recovery_code_count": recoveryCodeCount, "sessions_revoked": n}).By(a))
	})
	if err != nil {
		return fail(err)
	}
	// It could not be completed again (openTOTPChange): only its secret goes
	// now instead of with its TTL.
	if _, _, err := s.d.Challenges.Take(ctx, totpChangeKey(u.ID)); err != nil {
		s.d.Log.LogAttrs(ctx, slog.LevelWarn, "completed authenticator change not removed", slog.String("err", err.Error()))
	}
	s.d.Log.LogAttrs(ctx, slog.LevelInfo, "authenticator changed", slog.String("user_id", u.ID.String()))
	return codes, renewed, nil
}

// SeedTOTPChange opens a change of the authenticator t for the session
// sessionID with a chosen new secret, sealed for t's account, as
// startTotpChange would. Only fixtures use it (the authz matrix completes one
// whose code it knows).
func SeedTOTPChange(ctx context.Context, store ChallengeStore, t TOTP, sessionID uuid.UUID, sealed []byte, expiresAt, now time.Time) error {
	b, err := json.Marshal(openChange{SessionID: sessionID, SecretEnc: sealed, Replaces: t.since(), ExpiresAt: expiresAt})
	if err != nil {
		return err
	}
	return store.Put(ctx, totpChangeKey(t.UserID), b, expiresAt.Sub(now))
}
