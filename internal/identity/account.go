package identity

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"time"
	"uuid"

	"golang.org/x/text/unicode/norm"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/platform/db"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/outbox"
	"koro/internal/platform/problem"
	"koro/internal/platform/token"
)

// PasswordChange is the body of changeMyPassword: current_password always,
// the TOTP code too on an MFA account (03 §6.2).
type PasswordChange struct {
	CurrentPassword string
	NewPassword     string
	TOTPCode        string
}

// String keeps the passwords out of %v.
func (PasswordChange) String() string { return "identity.PasswordChange([REDACTED])" }

// Proof kinds written to audit metadata.reauth (03 §6.2).
const (
	proofPassword = "password"
	proofTOTP     = "totp"
)

// Verify implements Reauthenticator: the R operations of the other modules
// check their proof here (bound in cmd/koro). It audits nothing: the
// calling module writes the denied record of its own action
// (audit.ReauthFailed, BE-074), so a refused proof is one row, never two.
// Failures still count towards the lockout here. The module writes through
// the returned proof, which is checked again in its transaction like
// identity's own (whileProven; BE-277). It only reads the account, so it
// shares the row's lock (audit.Proven).
func (s *service) Verify(ctx context.Context, userID uuid.UUID, proof ReauthProof) (audit.Proven, error) {
	p, err := s.verify(ctx, userID, proof, false)
	if err != nil {
		return audit.Proven{}, err
	}
	return audit.NewProven(p.account.ID, p.kind, func(ctx context.Context) error {
		_, err := s.stillProven(ctx, p.account, s.users().ShareLockUser)
		return reauthOver(err)
	}), nil
}

// verify checks a re-authentication proof of userID: the TOTP code on an
// MFA account, the password otherwise; withPassword (identity.password.change,
// 03 §6.2) asks for the password always and the TOTP code on top on an MFA
// account. It audits nothing: identity's own R operations hand a failure
// to audit.ReauthFailed (reauth), the other modules do the same with
// Verify's (BE-075).
func (s *service) verify(ctx context.Context, userID uuid.UUID, proof ReauthProof, withPassword bool) (proven, error) {
	u, err := s.users().User(ctx, userID)
	switch {
	case isNotFound(err):
		return proven{}, ErrReauthFailed
	case err != nil:
		return proven{}, err
	}
	if u.Status != StatusActive {
		return proven{}, ErrReauthFailed
	}
	if withPassword || !u.MFAEnabled {
		if proof.Password == "" {
			return proven{}, ErrReauthRequired
		}
		if err := s.checkPassword(ctx, u, proof.Password); err != nil || !u.MFAEnabled {
			return proven{account: u, kind: proofPassword}, err
		}
	}
	return proven{account: u, kind: proofTOTP}, s.checkTOTP(ctx, u, proof.TOTPCode)
}

// proven is an accepted re-authentication proof: the account as it was read
// for the check, the proof's kind (metadata.reauth) and the operation's
// denied record (reauthDenied). It stands for that account only: the
// operation writes through whileProven.
type proven struct {
	account User
	kind    string
	denied  audit.Event
}

// reauth checks the proof of one of identity's own R operations after
// authz.Can, before any business data (03 §6.2); the operation then writes
// through whileProven. A refused proof (403 reauth_required / reauth_failed,
// 429) is the operation's denied reauth_failed record by a: denied is the
// resource of its success record, nothing more (reauthDenied). An error
// without a verdict (an overloaded hasher, a store down) writes nothing
// and goes back unchanged (audit.ReauthFailed; BE-070, BE-072, BE-075).
func (s *service) reauth(ctx context.Context, a authz.Actor, proof ReauthProof, denied audit.Event) (proven, error) {
	return s.reauthWith(ctx, a, proof, false, denied)
}

// reauthWith is reauth with verify's withPassword.
func (s *service) reauthWith(ctx context.Context, a authz.Actor, proof ReauthProof, withPassword bool, denied audit.Event) (proven, error) {
	p, err := s.verify(ctx, a.UserID, proof, withPassword)
	if err != nil {
		return proven{}, audit.ReauthFailed(ctx, s.d.Audit, s.d.Log, denied.By(a), err)
	}
	p.denied = denied.By(a)
	return p, nil
}

// whileProven runs write, the business transaction of the R operation that
// p was accepted for, in tx (WithTx or WithSerializableTx). The proof is
// checked before the transaction (argon2id), so the account is read again
// under the lock of its row first (lockProven, BE-269): when its password
// changed since or it is no longer active, nothing is written and the
// answer is a refused proof's, 403 identity.reauth_failed with the
// operation's denied record; when it was locked out since, a locked
// account's, 429 with the same record. It is no wrong proof: the lockout
// does not count it. write gets the locked account; the account comes first in the
// lock order of every R operation (closeResetProofs).
func (s *service) whileProven(ctx context.Context, p proven, tx func(context.Context, func(context.Context) error) error,
	write func(ctx context.Context, cur User) error) error {
	var cur User
	held := audit.NewProven(p.account.ID, p.kind, func(ctx context.Context) error {
		var err error
		cur, err = s.lockProven(ctx, p.account)
		return reauthOver(err)
	}).DeniedAs(s.d.Audit, s.d.Log, p.denied)
	return held.WithTx(ctx, db.TxFunc(tx), func(ctx context.Context) error { return write(ctx, cur) })
}

// reauthOver is the refusal of an R operation whose proof stillProven found
// over: a refused proof's, or a locked account's. Other errors stay.
func reauthOver(err error) error {
	switch {
	case errors.Is(err, errAccountChanged):
		return ErrReauthFailed
	case errors.Is(err, errAccountLocked):
		return problem.ErrRateLimited
	}
	return err
}

// reauthDenied is the denied record of a refused proof of act on a
// resource of resType (resID nil before it exists). meta names the step of
// a shared action, never business data: nothing happened.
func reauthDenied(act authz.Action, resType string, resID *uuid.UUID, meta map[string]any) audit.Event {
	return audit.Event{Action: string(act), ResourceType: resType, ResourceID: resID, Metadata: meta}
}

// checkPassword verifies the password of a signed-in user (re-authentication,
// current_password). A locked account is refused before any comparison; a
// wrong password counts towards the lockout and the reauth class (failures
// only, 04 §1.9) and becomes 429 once either is exhausted. An overloaded
// hasher is 503 and no verdict: nothing is counted or reset (BE-070).
func (s *service) checkPassword(ctx context.Context, u User, pw string) error {
	if s.d.Hasher == nil {
		return ErrUnavailable
	}
	if u.locked(s.now()) {
		if err := s.d.Hasher.VerifyDummy(ctx, pw); err != nil {
			return err
		}
		return problem.ErrRateLimited
	}
	ok := false
	if u.PasswordHash != "" {
		var err error
		ok, _, err = s.d.Hasher.Verify(ctx, pw, u.PasswordHash)
		switch {
		case hasherBusy(err):
			return err
		case err != nil:
			s.d.Log.LogAttrs(ctx, slog.LevelError, "stored password hash is unusable", slog.String("user_id", u.ID.String()),
				slog.String("err", err.Error()))
			ok = false
		}
	} else if err := s.d.Hasher.VerifyDummy(ctx, pw); err != nil {
		return err
	}
	if ok {
		return s.resetFailures(ctx, u)
	}
	return s.reauthFailed(ctx, u)
}

// checkTOTP verifies the TOTP code of an MFA account (03 §6.2: recovery
// codes are not accepted for re-authentication). A code is accepted once
// (replay guard); a wrong one counts like a wrong password.
func (s *service) checkTOTP(ctx context.Context, u User, code string) error {
	if code == "" {
		return ErrReauthRequired
	}
	if err := s.mfaReady(); err != nil {
		return err
	}
	if u.locked(s.now()) {
		return problem.ErrRateLimited
	}
	ok, err := s.verifyTOTP(ctx, u.ID, code)
	if err != nil {
		return err
	}
	if ok {
		return s.resetFailures(ctx, u)
	}
	return s.reauthFailed(ctx, u)
}

// reauthFailed records a wrong proof: the lockout counter and the reauth
// class keyed on failures of this user. The denied record is the caller's
// (audit.ReauthFailed with the refusal this returns).
func (s *service) reauthFailed(ctx context.Context, u User) error {
	ctx, cancel := audit.VerdictContext(ctx)
	defer cancel()
	if err := s.recordFailure(ctx, u.ID, audit.Event{}); err != nil {
		return err
	}
	if err := s.allow(ctx, ruleReauth, "user:"+u.ID.String()+":failed"); err != nil {
		return err
	}
	return ErrReauthFailed
}

// ChangePassword implements Service (changeMyPassword, R): every other
// session closes (password_change) and the owner gets a security notice.
// The proof is current_password, plus the TOTP code on an MFA account
// (03 §6.2); a refused one, or one of a password that is no longer the
// account's when the new one is written (whileProven), is the denied record
// of the action, like every R operation (audit.ReauthFailed, BE-075).
func (s *service) ChangePassword(ctx context.Context, a authz.Actor, in PasswordChange) error {
	if err := authz.Can(ctx, a, authz.IdentityPasswordChange, ownUser(a)); err != nil {
		return err
	}
	if s.d.Hasher == nil {
		return ErrUnavailable
	}
	p, err := s.reauthWith(ctx, a, ReauthProof{Password: in.CurrentPassword, TOTPCode: in.TOTPCode}, true,
		reauthDenied(authz.IdentityPasswordChange, resourceUser, &a.UserID, nil))
	if err != nil {
		return err
	}
	if err := s.checkNewPassword(in.NewPassword, userPasswordContext(p.account), "body.new_password"); err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(norm.NFKC.String(in.NewPassword)), []byte(norm.NFKC.String(in.CurrentPassword))) == 1 {
		return invalid(ErrPasswordUnchanged, "body.new_password", "must differ from the current password")
	}
	hash, err := s.d.Hasher.Hash(ctx, in.NewPassword)
	if err != nil {
		return err // before the transaction: nothing is written
	}
	keep := a.SessionID
	err = s.whileProven(ctx, p, s.d.Tx.WithTx, func(ctx context.Context, cur User) error {
		n, err := s.setPassword(ctx, cur, hash, &keep, s.now())
		if err != nil {
			return err
		}
		return s.d.Audit.Log(ctx, event(authz.IdentityPasswordChange, audit.Success, resourceUser, cur.ID,
			map[string]any{audit.MetaReauth: p.kind, "sessions_revoked": n}).By(a))
	})
	if err != nil {
		return err
	}
	s.d.Log.LogAttrs(ctx, slog.LevelInfo, "password changed", slog.String("user_id", a.UserID.String()))
	return nil
}

// setPassword sets hash as the password of cur, an account its caller locked
// (LockUser), in the transaction carried by ctx, and returns how many
// sessions closed. Every way to set a password ends here (changeMyPassword,
// the e-mail link, the reset by SMS in one step or two; BE-241): the failed
// sign-ins and the lock end, every open proof of a password reset and the
// open change of the address close (closeResetProofs: a link or a code
// someone asked for before the change must not undo it), every session but keep (nil: every one) closes with
// password_change and the holder is told.
func (s *service) setPassword(ctx context.Context, cur User, hash string, keep *uuid.UUID, now time.Time) (int, error) {
	cur.PasswordHash, cur.FailedLogins, cur.LockedUntil = hash, 0, nil
	if err := s.users().UpdateUser(ctx, cur); err != nil {
		return 0, err
	}
	if err := s.closeResetProofs(ctx, cur.ID, now); err != nil {
		return 0, err
	}
	n, err := s.sessions().RevokeUserSessions(ctx, cur.ID, keep, now, RevokePasswordChange)
	if err != nil {
		return 0, err
	}
	s.notifyUser(ctx, cur.ID, NoticePasswordChanged)
	return n, nil
}

// closeResetProofs closes everything that could still set a new password of
// userID without the old one, or move the account to the address that could,
// in the transaction carried by ctx: the open e-mail reset link, the open
// link of an address change (T-475; BE-269), the open SMS reset code and the
// open reset grant (BE-240, BE-241). It runs when the password changes
// (setPassword) and when the account's address does (ConfirmEmailChange).
// Links of the other purposes stay open: they prove an address, no more.
//
// Lock order of the reset proofs: the account's row first (LockUser), then
// its e-mail tokens, then its SMS codes. Every transaction that opens,
// spends or deletes a reset proof follows it (issueToken, consumeToken,
// RequestPasswordResetSMS, VerifyPasswordResetSMS, setPasswordBySMS, the
// erasure, a superseded registration: supersedePending), so a reset and a
// password change of one account wait for each other instead of
// deadlocking, and a proof opened while the password changes is either
// closed by the change or newer than it.
func (s *service) closeResetProofs(ctx context.Context, userID uuid.UUID, at time.Time) error {
	for _, purpose := range []TokenPurpose{PurposePasswordReset, PurposeEmailChange} {
		if err := s.emailTokens().CloseOpenTokens(ctx, userID, purpose, at); err != nil {
			return err
		}
	}
	return s.closeSMSResetProofs(ctx, userID, at)
}

// RequestPasswordReset implements Service (requestPasswordReset): 202 for
// any well-formed address; a token goes only to an active or unverified
// account (02 §5.3: 30 minutes; linkTTL for one that has no password yet).
// It spends no share of the sign-up e-mails (signupLink). From the lookup
// on, the answer waits for AnswerFloor (pace.go).
func (s *service) RequestPasswordReset(ctx context.Context, a authz.Actor, email string) error {
	if err := authz.Can(ctx, a, authz.IdentityPasswordResetRequest, publicUser); err != nil {
		return err
	}
	_, normalized, err := parseEmail(email, "body.email")
	if err != nil {
		return err
	}
	if err := s.limitEmail(ctx, rulePasswordReset, normalized); err != nil {
		return err
	}
	wait := s.answerFloor()
	defer wait(ctx)
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		u, found, err := s.users().UserByEmail(ctx, normalized)
		if err != nil || !found || (u.Status != StatusActive && u.Status != StatusPendingEmail) {
			return err
		}
		if _, err := s.issueToken(ctx, u, PurposePasswordReset, ""); err != nil {
			return err
		}
		return s.d.Audit.Log(ctx, event(authz.IdentityPasswordResetRequest, audit.Success, resourceUser, u.ID, nil))
	})
}

// ConfirmPasswordReset implements Service (confirmPasswordReset): the
// token is single use; every session closes (password_change); a reset
// also proves the address, so an unverified account becomes active, handed
// to the owner of the address (takeOver, BE-269).
func (s *service) ConfirmPasswordReset(ctx context.Context, a authz.Actor, raw, newPassword string) error {
	if err := authz.Can(ctx, a, authz.IdentityPasswordReset, publicUser); err != nil {
		return err
	}
	if s.d.Hasher == nil {
		return ErrUnavailable
	}
	t, u, err := s.findToken(ctx, raw, PurposePasswordReset)
	if err != nil {
		return err
	}
	if err := s.checkNewPassword(newPassword, userPasswordContext(u), "body.new_password"); err != nil {
		return err
	}
	hash, err := s.d.Hasher.Hash(ctx, newPassword)
	if err != nil {
		return err // before the transaction: the token stays unused
	}
	err = s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		cur, err := s.consumeToken(ctx, t, PurposePasswordReset)
		if err != nil {
			return err
		}
		now := s.now()
		meta := map[string]any{"token_id": t.ID.String()}
		if cur.Status == StatusPendingEmail {
			if meta[metaOwnerChange], err = s.takeOver(ctx, &cur, now); err != nil {
				return err
			}
			if err := s.verifyAddress(ctx, &cur, now); err != nil {
				return err
			}
		}
		if meta["sessions_revoked"], err = s.setPassword(ctx, cur, hash, nil, now); err != nil {
			return err
		}
		return s.d.Audit.Log(ctx, byUser(event(authz.IdentityPasswordReset, audit.Success, resourceUser, cur.ID, meta), cur.ID))
	})
	if err != nil {
		return err
	}
	s.d.Log.LogAttrs(ctx, slog.LevelInfo, "password reset", slog.String("user_id", u.ID.String()))
	return nil
}

// ConfirmEmail implements Service (confirmEmail): the account_email token
// activates a pending_email account (a verified one just consumes it). The
// first token of a student's registration also verifies the student in the
// same transaction (BE-097, edu_signup.go). An account whose password was
// voided meanwhile (voidPassword, BE-268) is handed to the owner of the
// address (takeOver, BE-269) and the link that sets its password is mailed
// in the same transaction, within the source's share of the sign-up
// e-mails; past it, or until then, a password reset request or a resend
// sends one.
func (s *service) ConfirmEmail(ctx context.Context, a authz.Actor, raw string) error {
	if err := authz.Can(ctx, a, authz.IdentityEmailVerify, publicUser); err != nil {
		return err
	}
	t, found, err := s.findToken(ctx, raw, PurposeAccountEmail)
	if err != nil {
		return err
	}
	edu, err := s.signupEduOf(ctx, a, t, found)
	if err != nil {
		return err
	}
	verified, err := s.confirmEmailTx(ctx, t, edu)
	if errors.Is(err, ErrEduEmailTaken) && edu.addr != nil {
		// Another account verified the address between the check and the
		// insert (edu_verifications_email_uq ended the transaction): the
		// token is still open, the account alone is verified.
		verified, err = s.confirmEmailTx(ctx, t, signupEdu{skip: signupEduAddressTaken})
	}
	if err != nil {
		return err
	}
	if verified != nil {
		s.logVerified(ctx, *verified)
	}
	return nil
}

// verifyAddress activates the pending_email account u at now: its address
// is proven (email_verified_at) and user.email_verified is written in the
// caller's transaction (BE-267: consent then sends the İYS submissions that
// waited for a verified address). The caller saves u.
func (s *service) verifyAddress(ctx context.Context, u *User, now time.Time) error {
	u.Status, u.EmailVerifiedAt = StatusActive, &now
	return outbox.Emit(ctx, s.d.Outbox, domainevent.UserEmailVerified{UserID: u.ID}, resourceUser, u.ID)
}

// confirmEmailTx consumes the account_email token t and activates its
// account with the student verification edu, in one transaction.
func (s *service) confirmEmailTx(ctx context.Context, t EmailToken, edu signupEdu) (*EduRecord, error) {
	var verified *EduRecord
	err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		u, err := s.consumeToken(ctx, t, PurposeAccountEmail)
		if err != nil {
			return err
		}
		meta := map[string]any{"token_id": t.ID.String()}
		if u.Status == StatusPendingEmail {
			now := s.now()
			byLinkAlone := u.setsPasswordByLink()
			if byLinkAlone {
				if meta[metaOwnerChange], err = s.takeOver(ctx, &u, now); err != nil {
					return err
				}
			}
			if err := s.verifyAddress(ctx, &u, now); err != nil {
				return err
			}
			if err := s.users().UpdateUser(ctx, u); err != nil {
				return err
			}
			if byLinkAlone && s.signupSourceAllows(ctx, SignupEmailVerify) {
				if _, err := s.issueToken(ctx, u, PurposePasswordReset, ""); err != nil {
					return err
				}
			}
			result, v, err := s.completeSignupEdu(ctx, u, t.ID, edu)
			if err != nil {
				return err
			}
			if result != "" {
				meta["edu"] = result
			}
			verified = v
		}
		return s.d.Audit.Log(ctx, byUser(event(authz.IdentityEmailVerify, audit.Success, resourceUser, u.ID, meta), u.ID))
	})
	if err != nil {
		return nil, err
	}
	return verified, nil
}

// ResendVerification implements Service (resendEmailVerification): 202
// for any well-formed address. An unverified account gets a new token (the
// previous one closes): the link that sets the password when it has none
// (BE-268), the verification link otherwise; so does an account that a
// verification link opened without a password (finishesSignUp, BE-269).
// Past the source's share of the sign-up e-mails (BE-265)
// there is none, and the link sent before stays alive. From the lookup on,
// the answer waits for AnswerFloor (pace.go; BE-200).
func (s *service) ResendVerification(ctx context.Context, a authz.Actor, email string) error {
	if err := authz.Can(ctx, a, authz.IdentityEmailResendVerification, publicUser); err != nil {
		return err
	}
	_, normalized, err := parseEmail(email, "body.email")
	if err != nil {
		return err
	}
	if err := s.limitEmail(ctx, ruleAuthEmail, normalized); err != nil {
		return err
	}
	wait := s.answerFloor()
	defer wait(ctx)
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		u, found, err := s.users().UserByEmail(ctx, normalized)
		if err != nil || !found {
			return err
		}
		first, err := s.finishesSignUp(ctx, u)
		if err != nil || !first && u.Status != StatusPendingEmail {
			return err
		}
		if !s.signupSourceAllows(ctx, SignupEmailVerify) {
			return nil
		}
		purpose := PurposeAccountEmail
		if first {
			purpose = PurposePasswordReset
		}
		_, err = s.issueToken(ctx, u, purpose, "")
		return err
	})
}

// RequestEmailChange implements Service (requestEmailChange, R): a token
// to the new address (24 h), a notice to the current one. A taken address
// is answered like a free one (202) and gets nothing.
func (s *service) RequestEmailChange(ctx context.Context, a authz.Actor, newEmail string, proof ReauthProof) error {
	if err := authz.Can(ctx, a, authz.IdentityEmailChangeRequest, ownUser(a)); err != nil {
		return err
	}
	target, normalized, err := parseEmail(newEmail, "body.new_email")
	if err != nil {
		return err
	}
	p, err := s.reauth(ctx, a, proof, reauthDenied(authz.IdentityEmailChangeRequest, resourceUser, &a.UserID, nil))
	if err != nil {
		return err
	}
	if err := s.limitAddress(ctx, ruleAuthEmail, scopeEmailChange, normalized); err != nil { // BE-264: its own address buckets
		return err
	}
	return s.whileProven(ctx, p, s.d.Tx.WithTx, func(ctx context.Context, u User) error {
		if u.EmailNormalized == normalized {
			return invalid(ErrInvalidEmail, "body.new_email", "is the current address")
		}
		meta := map[string]any{audit.MetaReauth: p.kind}
		other, taken, err := s.users().UserByEmail(ctx, normalized)
		if err != nil {
			return err
		}
		if taken && other.ID != u.ID {
			meta["result"] = "address_taken"
		} else {
			t, err := s.issueToken(ctx, u, PurposeEmailChange, target)
			if err != nil {
				return err
			}
			meta["token_id"] = t.ID.String()
			s.notifyUser(ctx, u.ID, NoticeEmailChangeRequested)
		}
		return s.d.Audit.Log(ctx, event(authz.IdentityEmailChangeRequest, audit.Success, resourceUser, u.ID, meta).By(a))
	})
}

// ConfirmEmailChange implements Service (confirmEmailChange): the new address
// replaces the old one, the open e-mail change tokens and every open proof of
// a password reset close in the same transaction (closeResetProofs), and the
// holder is told. It is the only way an account's address changes: the
// erasure (privacy.go) deletes the tokens and the codes with it.
func (s *service) ConfirmEmailChange(ctx context.Context, a authz.Actor, raw string) error {
	if err := authz.Can(ctx, a, authz.IdentityEmailChangeConfirm, publicUser); err != nil {
		return err
	}
	t, _, err := s.findToken(ctx, raw, PurposeEmailChange)
	if err != nil {
		return err
	}
	_, normalized, err := parseEmail(t.TargetEmail, "body.token")
	if err != nil {
		return ErrInvalidToken
	}
	err = s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		u, err := s.consumeToken(ctx, t, PurposeEmailChange)
		if err != nil {
			return err
		}
		if other, taken, err := s.users().UserByEmail(ctx, normalized); err != nil {
			return err
		} else if taken && other.ID != u.ID {
			return ErrEmailTaken
		}
		now := s.now()
		u.Email, u.EmailNormalized, u.EmailVerifiedAt = t.TargetEmail, normalized, &now
		if err := s.users().UpdateUser(ctx, u); err != nil {
			return err
		}
		// A reset link sent to the address the account just left must not
		// set its password.
		if err := s.closeResetProofs(ctx, u.ID, now); err != nil {
			return err
		}
		s.notifyUser(ctx, u.ID, NoticeEmailChanged)
		return s.d.Audit.Log(ctx, byUser(event(authz.IdentityEmailChangeConfirm, audit.Success, resourceUser, u.ID,
			map[string]any{"token_id": t.ID.String()}), u.ID))
	})
	if err != nil {
		return err
	}
	s.d.Log.LogAttrs(ctx, slog.LevelInfo, "e-mail address changed", slog.String("user_id", t.UserID.String()))
	return nil
}

// findToken resolves a raw token of purpose to its open row and its live
// account. Unknown, used, expired, wrong-purpose tokens and tokens of a
// suspended or erased account are all ErrInvalidToken.
func (s *service) findToken(ctx context.Context, raw string, purpose TokenPurpose) (EmailToken, User, error) {
	hash, ok := tokenHash(raw)
	if !ok {
		return EmailToken{}, User{}, ErrInvalidToken
	}
	t, found, err := s.emailTokens().EmailTokenByHash(ctx, hash)
	switch {
	case err != nil:
		return EmailToken{}, User{}, err
	case !found || !token.Equal(t.TokenHash, hash) || t.Purpose != purpose || t.ConsumedAt != nil || !s.now().Before(t.ExpiresAt):
		return EmailToken{}, User{}, ErrInvalidToken
	}
	u, err := s.users().User(ctx, t.UserID)
	switch {
	case isNotFound(err):
		return EmailToken{}, User{}, ErrInvalidToken
	case err != nil:
		return EmailToken{}, User{}, err
	}
	if u.Status != StatusActive && u.Status != StatusPendingEmail {
		return EmailToken{}, User{}, ErrInvalidToken
	}
	return t, u, nil
}

// consumeToken locks the account of found, a token findToken returned, and
// then the token itself (the lock order of closeResetProofs) in the
// transaction carried by ctx, re-checks them and marks the token used
// (single use: a concurrent second confirmation finds it consumed).
func (s *service) consumeToken(ctx context.Context, found EmailToken, purpose TokenPurpose) (User, error) {
	u, err := s.users().LockUser(ctx, found.UserID)
	if err != nil {
		return User{}, err
	}
	t, err := s.emailTokens().LockEmailToken(ctx, found.ID)
	switch {
	case isNotFound(err):
		return User{}, ErrInvalidToken
	case err != nil:
		return User{}, err
	}
	now := s.now()
	if t.UserID != u.ID || t.Purpose != purpose || t.ConsumedAt != nil || !now.Before(t.ExpiresAt) {
		return User{}, ErrInvalidToken
	}
	consumed, err := s.emailTokens().ConsumeEmailToken(ctx, t.ID, now)
	if err != nil {
		return User{}, err
	}
	if !consumed {
		return User{}, ErrInvalidToken
	}
	if u.Status != StatusActive && u.Status != StatusPendingEmail {
		return User{}, ErrInvalidToken
	}
	return u, nil
}
