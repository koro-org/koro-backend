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
	"koro/internal/platform/passwd"
	"koro/internal/platform/problem"
	"koro/internal/platform/token"
)

// PasswordChange is the body of changeMyPassword: current_password always,
// the TOTP code too on an MFA account (03 §6.2), and without TOTP the code of
// the current number while the SMS second step is on (checkChangeCode).
type PasswordChange struct {
	CurrentPassword string
	NewPassword     string
	TOTPCode        string
	PhoneCode       string
}

// String keeps the passwords out of %v.
func (PasswordChange) String() string { return "identity.PasswordChange([REDACTED])" }

// Proof kinds written to audit metadata.reauth (03 §6.2), next to
// factorRecoveryCode.
const (
	proofPassword = "password"
	proofTOTP     = "totp"
)

// proofRule is the proof an R operation asks for (03 §6.2). On an account
// without TOTP every rule is the password alone.
type proofRule uint8

const (
	// proofOfAccount: the TOTP code on an MFA account.
	proofOfAccount proofRule = iota
	// proofWithPassword: the password and the TOTP code
	// (identity.password.change).
	proofWithPassword
	// proofWithRecovery: the password and the TOTP code or, in its place, a
	// recovery code (identity.mfa_change.request, BE-311): whoever changes the
	// authenticator app may not have the old one any more. The code is only
	// found here; whileProven spends it.
	proofWithRecovery
	// proofPasswordOnly: the password also on an MFA account
	// (identity.mfa_change.confirm): the step before proved the second factor.
	proofPasswordOnly
)

// Verify implements Reauthenticator: the R operations of the other modules
// check their proof here (bound in cmd/koro). It audits nothing: the
// calling module writes the denied record of its own action
// (audit.ReauthFailed, BE-074), so a refused proof is one row, never two.
// Failures still count towards the lockout here. The module writes through
// the returned proof, which is checked again in its transaction like
// identity's own (whileProven; BE-277). It only reads the account, so it
// shares the row's lock (audit.Proven).
func (s *service) Verify(ctx context.Context, a authz.Actor, proof ReauthProof) (audit.Proven, error) {
	p, err := s.verify(ctx, a, proof, proofOfAccount)
	if err != nil {
		return audit.Proven{}, err
	}
	return audit.NewProven(p.account.ID, p.kind, func(ctx context.Context) error {
		_, err := s.holdProven(ctx, p.account, p.totp, p.session, s.users().ShareLockUser)
		return err
	}), nil
}

// verify checks a's re-authentication proof against rule. It audits
// nothing: identity's own R operations hand a failure to audit.ReauthFailed
// (reauth), the other modules do the same with Verify's (BE-075).
//
// A proof of two parts gets one verdict: both must be there, both are
// compared, and a wrong one is the same refusal and the same single failure
// whichever it was. Only a proof that is right as a whole clears the lockout
// counter (clearsFailures), and only then is its TOTP code used up.
func (s *service) verify(ctx context.Context, a authz.Actor, proof ReauthProof, rule proofRule) (proven, error) {
	u, err := s.users().User(ctx, a.UserID)
	switch {
	case isNotFound(err):
		return proven{}, ErrReauthFailed
	case err != nil:
		return proven{}, err
	}
	if u.Status != StatusActive {
		return proven{}, ErrReauthFailed
	}
	byPassword := rule != proofOfAccount || !u.MFAEnabled
	byCode := rule != proofPasswordOnly && u.MFAEnabled
	if rule != proofWithRecovery {
		proof.RecoveryCode = "" // accepted nowhere else (03 §6.2)
	}
	if byPassword && proof.Password == "" || byCode && proof.TOTPCode == "" && proof.RecoveryCode == "" {
		return proven{}, ErrReauthRequired
	}
	if byCode {
		if err := s.mfaReady(); err != nil {
			return proven{}, err
		}
	}
	p, right := proven{account: u, session: a.SessionID, kind: proofPassword}, true
	if byPassword {
		if right, err = s.passwordMatches(ctx, u, proof.Password); err != nil {
			return proven{}, err
		}
	}
	if byCode {
		if u.locked(s.now()) {
			return proven{}, problem.ErrRateLimited
		}
		if right, err = s.codeMatches(ctx, &p, proof, right); err != nil {
			return proven{}, err
		}
	}
	if !right {
		return proven{}, s.reauthFailed(ctx, u)
	}
	if p.clears, err = s.clearsFailures(ctx, u, byCode); err != nil {
		return proven{}, err
	}
	if p.clears {
		if err := s.resetFailures(ctx, u); err != nil {
			return proven{}, err
		}
	}
	return p, nil
}

// clearsFailures reports whether a right proof of u clears the lockout
// counter. One rule for every operation: on an account with a second step
// (TOTP or the SMS step) the password alone clears nothing, because the
// counter also stands for wrong codes and only a right one answers for those
// (BE-311, BE-314). There a code clears it: a TOTP code or a recovery code as
// part of the proof (byCode), the code of the current number (takeChangeCode),
// a completed sign-in (openSession).
func (s *service) clearsFailures(ctx context.Context, u User, byCode bool) (bool, error) {
	if byCode || u.MFAEnabled {
		return byCode, nil
	}
	p, _, err := s.phones().Phone(ctx, u.ID)
	return err == nil && p.SMSMFAEnabledAt == nil, err
}

// proven is an accepted re-authentication proof: the account as it was read
// for the check, the session the request came with, the proof's kind
// (metadata.reauth) and the operation's denied record (reauthDenied). It
// stands for that account and that session only: the operation writes through
// whileProven.
type proven struct {
	account  User
	session  uuid.UUID
	kind     string
	denied   audit.Event
	clears   bool   // the proof clears the lockout counter (clearsFailures)
	totp     int64  // the TOTP the code was checked with (TOTP.since); 0: the password alone
	recovery []byte // hash of the recovery code to spend; nil: none
}

// reauth checks the proof of one of identity's own R operations after
// authz.Can, before any business data (03 §6.2); the operation then writes
// through whileProven. A refused proof (403 reauth_required / reauth_failed,
// 429) is the operation's denied reauth_failed record by a: denied is the
// resource of its success record, nothing more (reauthDenied). An error
// without a verdict (an overloaded hasher, a store down) writes nothing
// and goes back unchanged (audit.ReauthFailed; BE-070, BE-072, BE-075).
func (s *service) reauth(ctx context.Context, a authz.Actor, proof ReauthProof, denied audit.Event) (proven, error) {
	return s.reauthWith(ctx, a, proof, proofOfAccount, denied)
}

// reauthWith is reauth of another rule.
func (s *service) reauthWith(ctx context.Context, a authz.Actor, proof ReauthProof, rule proofRule, denied audit.Event) (proven, error) {
	p, err := s.verify(ctx, a, proof, rule)
	if err != nil {
		return proven{}, audit.ReauthFailed(ctx, s.d.Audit, s.d.Log, denied.By(a), err)
	}
	p.denied = denied.By(a)
	return p, nil
}

// whileProven runs write, the business transaction of the R operation that
// p was accepted for, in tx (WithTx or WithSerializableTx). The proof is
// checked before the transaction (argon2id), so the account is read again
// under the lock of its row first (holdProven, BE-269): when its password
// changed since or it is no longer active, nothing is written and the
// answer is a refused proof's, 403 identity.reauth_failed with the
// operation's denied record; when it was locked out since, a locked
// account's, 429 with the same record. It is no wrong proof: the lockout
// does not count it. When the session of the request ended since, the answer
// is 401 without a record (holdSession; BE-322). The recovery code of p is
// spent here, so of two requests with one code the second is refused the same
// way, and a write that fails leaves the code unused. write gets the locked
// account; the account comes first in the lock order of every R operation
// (closeResetProofs).
func (s *service) whileProven(ctx context.Context, p proven, tx func(context.Context, func(context.Context) error) error,
	write func(ctx context.Context, cur User) error) error {
	var cur User
	held := audit.NewProven(p.account.ID, p.kind, func(ctx context.Context) error {
		var err error
		if cur, err = s.holdProven(ctx, p.account, p.totp, p.session, s.users().LockUser); err != nil || p.recovery == nil {
			return err
		}
		spent, err := s.mfa().UseRecoveryCode(ctx, cur.ID, p.recovery, s.now())
		if err == nil && !spent {
			err = ErrReauthFailed
		}
		return err
	}).DeniedAs(s.d.Audit, s.d.Log, p.denied)
	return held.WithTx(ctx, db.TxFunc(tx), func(ctx context.Context) error { return write(ctx, cur) })
}

// holdProven locks the account read, as it was when its proof was accepted,
// (lock: LockUser or ShareLockUser) in the transaction carried by ctx and
// returns it as it is now. A proof that is over is refused like a wrong one,
// or like any proof of a locked account (stillProven). So is a code of a TOTP
// (since: proven.totp; 0: no code was given) that is not the account's any
// more: another authenticator took its place meanwhile (BE-311). A proof that
// still holds needs the session it came with as well (proven.session;
// holdSession, BE-322). This is the one second check of every R operation,
// identity's own and the other modules'.
func (s *service) holdProven(ctx context.Context, read User, since int64, session uuid.UUID,
	lock func(context.Context, uuid.UUID) (User, error)) (User, error) {
	cur, err := s.stillProven(ctx, read, lock)
	switch {
	case errors.Is(err, errAccountChanged):
		return User{}, ErrReauthFailed
	case errors.Is(err, errAccountLocked):
		return User{}, problem.ErrRateLimited
	case err != nil:
		return User{}, err
	}
	if since != 0 {
		t, _, err := s.mfa().TOTP(ctx, cur.ID)
		if err != nil {
			return User{}, err
		}
		if t.since() != since {
			return User{}, ErrReauthFailed
		}
	}
	if err := s.holdSession(ctx, cur.ID, session); err != nil {
		return User{}, err
	}
	return cur, nil
}

// reauthDenied is the denied record of a refused proof of act on a
// resource of resType (resID nil before it exists). meta names the step of
// a shared action, never business data: nothing happened.
func reauthDenied(act authz.Action, resType string, resID *uuid.UUID, meta map[string]any) audit.Event {
	return audit.Event{Action: string(act), ResourceType: resType, ResourceID: resID, Metadata: meta}
}

// passwordMatches compares the password of a signed-in user
// (re-authentication, current_password). A locked account is refused before
// any comparison (429). An overloaded hasher is 503 and no verdict: nothing
// is counted or reset (BE-070).
func (s *service) passwordMatches(ctx context.Context, u User, pw string) (bool, error) {
	if s.d.Hasher == nil {
		return false, ErrUnavailable
	}
	if u.locked(s.now()) {
		if err := s.d.Hasher.VerifyDummy(ctx, pw); err != nil {
			return false, err
		}
		return false, problem.ErrRateLimited
	}
	if u.PasswordHash == "" {
		return false, s.d.Hasher.VerifyDummy(ctx, pw)
	}
	ok, _, err := s.d.Hasher.Verify(ctx, pw, u.PasswordHash)
	switch {
	case hasherBusy(err):
		return false, err
	case errors.Is(err, passwd.ErrUnknownPepper):
		s.pepperGone(ctx, u)
		return false, nil
	case err != nil:
		s.d.Log.LogAttrs(ctx, slog.LevelError, "stored password hash is unusable", slog.String("user_id", u.ID.String()),
			slog.String("err", err.Error()))
		return false, nil
	}
	return ok, nil
}

// codeMatches compares the second-factor code of proof with the TOTP of p's
// account or, without a TOTP code, with its unused recovery codes, and notes
// in p what it was checked with. right is the verdict on the rest of the
// proof: the step of a TOTP code is used up (replay guard) only when the
// whole proof is right; a recovery code is never used up here (whileProven).
func (s *service) codeMatches(ctx context.Context, p *proven, proof ReauthProof, right bool) (bool, error) {
	id := p.account.ID
	t, _, err := s.mfa().TOTP(ctx, id)
	if err != nil {
		return false, err
	}
	p.totp = t.since()
	if p.totp == 0 {
		return false, nil // no confirmed TOTP: no code of it is right
	}
	if proof.TOTPCode == "" {
		p.kind = factorRecoveryCode
		p.recovery, err = s.findRecoveryCode(ctx, id, proof.RecoveryCode)
		return right && p.recovery != nil, err
	}
	p.kind = proofTOTP
	step, ok, err := s.matchTOTP(ctx, t, proof.TOTPCode)
	if err != nil || !ok || !right {
		return false, err
	}
	return s.useTOTPStep(ctx, id, step)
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
// session closes (password_change), the current one goes on with a new token
// (rotateSession; BE-320) and the owner gets a security notice.
// The proof is current_password, plus the TOTP code on an MFA account
// (03 §6.2); a refused one, or one of a password that is no longer the
// account's when the new one is written (whileProven), is the denied record
// of the action, like every R operation (audit.ReauthFailed, BE-075). While
// the SMS second step is on and TOTP is not, the change takes the code of the
// current number too (in.PhoneCode, as in StartPhoneVerification; BE-318):
// used with the change, left for the next try by a refused new password.
func (s *service) ChangePassword(ctx context.Context, a authz.Actor, in PasswordChange) (SessionRenewal, error) {
	fail := func(err error) (SessionRenewal, error) { return SessionRenewal{}, err }
	if err := authz.Can(ctx, a, authz.IdentityPasswordChange, ownUser(a)); err != nil {
		return fail(err)
	}
	if s.d.Hasher == nil {
		return fail(ErrUnavailable)
	}
	mine, err := s.callerSession(ctx, a)
	if err != nil {
		return fail(err)
	}
	p, err := s.reauthWith(ctx, a, ReauthProof{Password: in.CurrentPassword, TOTPCode: in.TOTPCode}, proofWithPassword,
		reauthDenied(authz.IdentityPasswordChange, resourceUser, &a.UserID, nil))
	if err != nil {
		return fail(err)
	}
	changeCode, err := s.checkChangeCode(ctx, a, authz.IdentityPasswordChange, p.kind, in.PhoneCode)
	if err != nil {
		return fail(err)
	}
	if err := s.checkNewPassword(in.NewPassword, userPasswordContext(p.account), "body.new_password"); err != nil {
		return fail(err)
	}
	if subtle.ConstantTimeCompare([]byte(norm.NFKC.String(in.NewPassword)), []byte(norm.NFKC.String(in.CurrentPassword))) == 1 {
		return fail(invalid(ErrPasswordUnchanged, "body.new_password", "must differ from the current password"))
	}
	hash, err := s.d.Hasher.Hash(ctx, in.NewPassword)
	if err != nil {
		return fail(err) // before the transaction: nothing is written
	}
	var renewed SessionRenewal
	err = s.whileProven(ctx, p, s.d.Tx.WithTx, func(ctx context.Context, cur User) error {
		if p.clears {
			cur.FailedLogins, cur.LockedUntil = 0, nil
		}
		if err := s.takeChangeCode(ctx, &cur, p.kind, changeCode); err != nil {
			return err
		}
		now := s.now()
		if renewed, err = s.rotateSession(ctx, mine, now); err != nil {
			return err
		}
		n, err := s.setPassword(ctx, cur, hash, &mine.ID, now)
		if err != nil {
			return err
		}
		return s.d.Audit.Log(ctx, event(authz.IdentityPasswordChange, audit.Success, resourceUser, cur.ID, withChangeCode(
			map[string]any{audit.MetaReauth: p.kind, "sessions_revoked": n}, changeCode)).By(a))
	})
	if err != nil {
		return fail(err)
	}
	s.d.Log.LogAttrs(ctx, slog.LevelInfo, "password changed", slog.String("user_id", a.UserID.String()))
	return renewed, nil
}

// setPassword sets hash as the password of cur, an account its caller locked
// (LockUser), in the transaction carried by ctx, and returns how many
// sessions closed. Every way to set a password ends here (changeMyPassword,
// the e-mail link, the reset by SMS in one step or two; BE-241): every open
// proof of a password reset and the open change of the address close
// (closeResetProofs: a link or a code someone asked for before the change must
// not undo it), every session but keep (nil: every one) closes with
// password_change and the holder is told. Whether the failed sign-ins and the
// lock end is the caller's: with a reset they do, with a change only when its
// proof clears them (clearsFailures).
func (s *service) setPassword(ctx context.Context, cur User, hash string, keep *uuid.UUID, now time.Time) (int, error) {
	cur.PasswordHash = hash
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
	if err := s.emailTokens().CloseOpenTokens(ctx, userID, PurposePasswordReset, at); err != nil {
		return err
	}
	if err := s.closeEmailChange(ctx, userID, at); err != nil {
		return err
	}
	return s.closeSMSResetProofs(ctx, userID, at)
}

// closeEmailChange closes the open link of an address change of userID in the
// transaction carried by ctx, whose caller locked the account. The link stands
// for the whole proof it was asked for with (RequestEmailChange), so it ends
// with that proof: when the password changes (closeResetProofs), and when a
// second step goes on or is replaced: a confirmed authenticator (settleTOTP),
// the SMS step (setSMSMFA), another number under it (ConfirmPhoneVerification;
// BE-319). Turning a step off and new recovery codes leave it. A change of the
// second step closes no password reset link: that one proves the address the
// account has, and the next sign-in asks for the second step.
func (s *service) closeEmailChange(ctx context.Context, userID uuid.UUID, at time.Time) error {
	return s.emailTokens().CloseOpenTokens(ctx, userID, PurposeEmailChange, at)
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
		cur.FailedLogins, cur.LockedUntil = 0, nil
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
// to the new address (24 h), a notice to the current one. The address of
// another account gets nothing, and that is all that differs: the caller
// sees the same answer (202) after the same time (AnswerFloor, from the
// lookup on), the same notice and the same end of an earlier request, whose
// link stops working. Only the audit record tells the two apart
// (metadata.result, for staff).
//
// phoneCode is the code of the current number, when the change asks for one
// (as in StartPhoneVerification; BE-318). It is checked and used before the
// address is looked up, so it says nothing about the address. The link then
// stands for the whole proof: ConfirmEmailChange asks for no code, and the link
// ends with the proof (closeEmailChange).
func (s *service) RequestEmailChange(ctx context.Context, a authz.Actor, newEmail string, proof ReauthProof, phoneCode string) error {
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
	changeCode, err := s.checkChangeCode(ctx, a, authz.IdentityEmailChangeRequest, p.kind, phoneCode)
	if err != nil {
		return err
	}
	if err := s.limitAddress(ctx, ruleAuthEmail, scopeEmailChange, normalized); err != nil { // BE-264: its own address buckets
		return err
	}
	wait := s.answerFloor()
	defer wait(ctx)
	return s.whileProven(ctx, p, s.d.Tx.WithTx, func(ctx context.Context, u User) error {
		if u.EmailNormalized == normalized {
			return invalid(ErrInvalidEmail, "body.new_email", "is the current address")
		}
		if err := s.takeChangeCode(ctx, &u, p.kind, changeCode); err != nil {
			return err
		}
		meta := withChangeCode(map[string]any{audit.MetaReauth: p.kind}, changeCode)
		other, taken, err := s.users().UserByEmail(ctx, normalized)
		if err != nil {
			return err
		}
		if taken && other.ID != u.ID {
			meta["result"] = "address_taken"
			if err := s.closeEmailChange(ctx, u.ID, s.now()); err != nil {
				return err // as issueToken does
			}
		} else {
			t, err := s.issueToken(ctx, u, PurposeEmailChange, target)
			if err != nil {
				return err
			}
			meta["token_id"] = t.ID.String()
		}
		s.notifyUser(ctx, u.ID, NoticeEmailChangeRequested)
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
