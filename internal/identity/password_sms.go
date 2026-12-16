package identity

import (
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/platform/token"
)

// Password reset by SMS (BE-172, BE-186; optional, e-mail stays the default).
// The request answers 202 whatever happens (no enumeration): an account that
// may reset by SMS gets a code to its verified number (10 minutes), any other
// account the e-mail link as before. An account may reset by SMS when:
//
//   - it is active and has a verified number;
//   - its holder turned the reset by SMS on, at least SMSResetWait ago
//     (sms_reset.go; off by default);
//   - its SMS second step is off (the phone is never both the reset channel
//     and the second factor);
//   - it holds no role that refuses it (smsResetBarred);
//   - it is below the daily ceiling of the SMS reset (BE-181: codes and tries
//     per account in a rolling day, sms_limits.go).
//
// The confirmation goes in two steps (BE-240, koro-design#3 A11):
// verifyPasswordResetSmsCode takes the address and the code and returns a
// reset grant, a token valid SMSResetGrantTTL and once; completePasswordResetSms
// takes the token and the new password. The single step of BE-172
// (confirmPasswordResetSms: address, code and new password; deprecated) stays
// for the clients that use it. A wrong code, an unknown address, an account
// that lost its eligibility or one above the ceiling of tries give the same
// 422 identity.invalid_sms_code on both code operations, whose wrong codes
// count alike (the code's tries, the account's daily ceiling, the
// auth_password_reset rate limit). Every session closes, as with the e-mail
// link.
//
// From the account lookup on, the request and both code operations answer
// after AnswerFloor, whatever the account's state (BE-195, pace.go); the
// code leaves from the worker (identity.send_sms_code).

// smsResetNumber returns the number a password reset of u goes to by SMS,
// "" when u must reset by e-mail. A choice found next to a role that refuses
// it closes here (its membership event may have been lost).
func (s *service) smsResetNumber(ctx context.Context, u User) (string, error) {
	if s.d.SMS == nil || u.Status != StatusActive {
		return "", nil
	}
	p, found, err := s.phones().Phone(ctx, u.ID)
	if err != nil || !found || p.SMSResetEnabledAt == nil {
		return "", err
	}
	roles, ms, err := s.heldRoles(ctx, u.ID)
	if err != nil {
		return "", err
	}
	if smsResetBarred(roles, ms) {
		return "", s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
			return s.closeSMSReset(ctx, p, authz.SystemActor(CloseSMSResetTaskName), smsResetClosedRole)
		})
	}
	if !p.smsResetActive(s.now()) {
		return "", nil
	}
	return p.Number, nil
}

// RequestPasswordResetSMS implements Service (requestPasswordReset with
// channel sms): 202 for any well-formed address; a code by SMS when the
// account may reset by SMS and the SMS limits allow, the e-mail link
// otherwise (the same answer).
func (s *service) RequestPasswordResetSMS(ctx context.Context, a authz.Actor, email string) error {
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
	u, found, err := s.users().UserByEmail(ctx, normalized)
	if err != nil || !found || (u.Status != StatusActive && u.Status != StatusPendingEmail) {
		return err
	}
	number, err := s.smsResetNumber(ctx, u)
	if err != nil {
		return err
	}
	if number != "" {
		ok, err := s.mayOpenSMSReset(ctx, u.ID, number)
		if err != nil {
			return err
		}
		if !ok {
			number = "" // the e-mail link instead, same answer
		}
	}
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		meta := map[string]any{"channel": "email"}
		if number == "" {
			if _, err := s.issueToken(ctx, u, PurposePasswordReset, ""); err != nil {
				return err
			}
		} else {
			c, err := s.issueSMSCode(ctx, u.ID, SMSPasswordReset, number, time.Time{})
			if err != nil {
				return err
			}
			meta = map[string]any{"channel": "sms", "phone_hint": MaskPhone(number), "sms_code_id": c.ID.String()}
		}
		return s.d.Audit.Log(ctx, event(authz.IdentityPasswordResetRequest, audit.Success, resourceUser, u.ID, meta))
	})
}

// SMSResetGrantTTL is the lifetime of a reset grant (BE-240): from the
// verification of the code to the new password.
const SMSResetGrantTTL = 10 * time.Minute

const (
	resetGrantPurpo         = "identity.sms_reset_grant" // derivation of a grant's token
	reasonInvalidResetGrant = "invalid_reset_grant"
)

// PasswordResetSMS is the body of confirmPasswordResetSms (deprecated, BE-240).
type PasswordResetSMS struct {
	Email       string
	Code        string
	NewPassword string
}

// String keeps the code and the password out of %v.
func (PasswordResetSMS) String() string { return "identity.PasswordResetSMS([REDACTED])" }

// PasswordResetSMSCode is the body of verifyPasswordResetSmsCode (BE-240).
type PasswordResetSMSCode struct {
	Email string
	Code  string
}

// String keeps the code out of %v.
func (PasswordResetSMSCode) String() string { return "identity.PasswordResetSMSCode([REDACTED])" }

// PasswordResetSMSGrant is the body of completePasswordResetSms (BE-240).
type PasswordResetSMSGrant struct {
	Token       string
	NewPassword string
}

// String keeps the token and the password out of %v.
func (PasswordResetSMSGrant) String() string { return "identity.PasswordResetSMSGrant([REDACTED])" }

// ResetGrant answers verifyPasswordResetSmsCode: the token of the second
// step and when it stops working.
type ResetGrant struct {
	Token     string
	ExpiresAt time.Time
}

// String keeps the token out of %v.
func (g ResetGrant) String() string {
	return "identity.ResetGrant([REDACTED], " + g.ExpiresAt.UTC().Format(time.RFC3339) + ")"
}

// ConfirmPasswordResetSMS implements Service (confirmPasswordResetSms,
// deprecated by BE-240): the SMS code of the address's account sets the new
// password at once; every session closes.
func (s *service) ConfirmPasswordResetSMS(ctx context.Context, a authz.Actor, in PasswordResetSMS) error {
	if err := authz.Can(ctx, a, authz.IdentityPasswordReset, publicUser); err != nil {
		return err
	}
	if s.d.Hasher == nil {
		return ErrUnavailable
	}
	_, normalized, err := parseEmail(in.Email, "body.email")
	if err != nil {
		return err
	}
	wait := s.answerFloor()
	defer wait(ctx)
	u, c, err := s.resetCode(ctx, a, normalized, in.Code)
	if err != nil {
		return err
	}
	hash, err := s.newPasswordHash(ctx, u, in.NewPassword)
	if err != nil {
		return err // before the transaction: the code stays unused
	}
	return s.setPasswordBySMS(ctx, u, c, hash, invalidResetCode(), map[string]any{"sms_code_id": c.ID.String()})
}

// VerifyPasswordResetSMS implements Service (verifyPasswordResetSmsCode,
// BE-240): the SMS code of the address's account is spent for a reset
// grant, a token of SMSResetGrantTTL that sets the new password once
// (CompletePasswordResetSMS). The refusals are those of the single step.
func (s *service) VerifyPasswordResetSMS(ctx context.Context, a authz.Actor, in PasswordResetSMSCode) (ResetGrant, error) {
	if err := authz.Can(ctx, a, authz.IdentityPasswordReset, publicUser); err != nil {
		return ResetGrant{}, err
	}
	if s.d.Hasher == nil {
		return ResetGrant{}, ErrUnavailable // the second step could not end: the code stays unused
	}
	_, normalized, err := parseEmail(in.Email, "body.email")
	if err != nil {
		return ResetGrant{}, err
	}
	wait := s.answerFloor()
	defer wait(ctx)
	u, c, err := s.resetCode(ctx, a, normalized, in.Code)
	if err != nil {
		return ResetGrant{}, err
	}
	var out ResetGrant
	err = s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		now := s.now()
		consumed, err := s.phones().ConsumeSMSCode(ctx, c.ID, now)
		if err != nil {
			return err
		}
		if !consumed {
			return invalidResetCode() // a concurrent verification spent it
		}
		g, raw, err := s.issueResetGrant(ctx, u.ID, c.Number, now)
		if err != nil {
			return err
		}
		out = ResetGrant{Token: raw, ExpiresAt: g.ExpiresAt}
		return s.d.Audit.Log(ctx, event(authz.IdentityPasswordReset, audit.Success, resourceUser, u.ID, map[string]any{
			"channel": "sms", "step": "code_verified", "sms_code_id": c.ID.String(), "reset_grant_id": g.ID.String(),
		}).By(a))
	})
	if err != nil {
		return ResetGrant{}, err
	}
	s.d.Log.LogAttrs(ctx, slog.LevelInfo, "password reset SMS code verified", slog.String("user_id", u.ID.String()))
	return out, nil
}

// CompletePasswordResetSMS implements Service (completePasswordResetSms,
// BE-240): the token of a reset grant sets the new password; every session
// closes. An unknown, used or expired token, and one whose account may no
// longer reset by SMS to the grant's number, are 422 identity.invalid_token;
// a password the policy refuses leaves the grant usable.
func (s *service) CompletePasswordResetSMS(ctx context.Context, a authz.Actor, in PasswordResetSMSGrant) error {
	if err := authz.Can(ctx, a, authz.IdentityPasswordReset, publicUser); err != nil {
		return err
	}
	if s.d.Hasher == nil {
		return ErrUnavailable
	}
	bad := invalid(ErrInvalidToken, "body.reset_token", "is unknown, used or expired")
	g, u, err := s.findResetGrant(ctx, a, in.Token, bad)
	if err != nil {
		return err
	}
	hash, err := s.newPasswordHash(ctx, u, in.NewPassword)
	if err != nil {
		return err // before the transaction: the grant stays unused
	}
	return s.setPasswordBySMS(ctx, u, g, hash, bad, map[string]any{"step": "new_password", "reset_grant_id": g.ID.String()})
}

// invalidResetCode is the one refusal of an SMS reset code: wrong, used,
// expired, of an unknown address, of an account no longer allowed to reset
// by SMS, or above the account's daily ceiling of tries.
func invalidResetCode() error {
	return invalid(ErrInvalidSMSCode, "body.code", "is wrong, used or expired")
}

// resetCode checks the SMS reset code raw of the account of the normalized
// address, for both code operations: the account's daily ceiling of tries,
// the code (its tries counted first, compared in constant time), then the
// account's eligibility to the number the code went to (the SMS second step
// may have gone on, the number changed or a role arrived since it was
// sent). Every refusal is invalidResetCode; a known account's gets a denied
// record. The caller started the answer floor and consumes the code in its
// transaction.
func (s *service) resetCode(ctx context.Context, a authz.Actor, normalized, raw string) (User, SMSCode, error) {
	u, found, err := s.users().UserByEmail(ctx, normalized)
	if err != nil {
		return User{}, SMSCode{}, err
	}
	if !found || u.Status != StatusActive {
		return User{}, SMSCode{}, invalidResetCode()
	}
	use, err := s.smsResetUse(ctx, u.ID)
	if err != nil {
		return User{}, SMSCode{}, err
	}
	if use.Attempts >= maxSMSResetAttempts {
		s.smsCounts.inc(SMSPasswordReset, SMSOutcomeResetClosed)
		s.warnSMSResetLimit(ctx, u.ID)
		if err := s.smsDenied(ctx, authz.IdentityPasswordReset, u.ID, a, SMSPasswordReset, reasonSMSResetLimit); err != nil {
			return User{}, SMSCode{}, err
		}
		return User{}, SMSCode{}, invalidResetCode()
	}
	c, ok, err := s.matchSMSCode(ctx, u.ID, SMSPasswordReset, raw)
	if err != nil {
		return User{}, SMSCode{}, err
	}
	if ok {
		number, err := s.smsResetNumber(ctx, u)
		if err != nil {
			return User{}, SMSCode{}, err
		}
		ok = number != "" && number == c.Number
	}
	if !ok {
		if use.Attempts+1 >= maxSMSResetAttempts {
			s.warnSMSResetLimit(ctx, u.ID)
		}
		if err := s.smsCodeDenied(ctx, authz.IdentityPasswordReset, u.ID, a, SMSPasswordReset); err != nil {
			return User{}, SMSCode{}, err
		}
		return User{}, SMSCode{}, invalidResetCode()
	}
	return u, c, nil
}

// issueResetGrant opens the reset grant of userID for number in the
// transaction carried by ctx (an open grant of the account closes) and
// returns it with its token. The token is derived from the row ID under
// CRYPTO_TOKEN_KEYS (key_id names the key), like the e-mail tokens, but
// never derived again: the answer carries it once, the row keeps its
// SHA-256 (05 §14.2).
func (s *service) issueResetGrant(ctx context.Context, userID uuid.UUID, number string, now time.Time) (SMSCode, string, error) {
	g := SMSCode{ID: uuid.NewV7(), UserID: userID, Purpose: SMSResetGrant, Number: number, KeyID: s.d.Deriver.ActiveKeyID(),
		ExpiresAt: now.Add(SMSResetGrantTTL), CreatedAt: now}
	b, err := s.d.Deriver.DerivedToken(resetGrantPurpo, g.KeyID, g.ID[:])
	if err != nil {
		return SMSCode{}, "", fmt.Errorf("identity: derive reset grant: %w", err)
	}
	raw := base64.RawURLEncoding.EncodeToString(b)
	g.CodeHash = token.Hash(raw)
	if err := s.phones().CloseOpenSMSCodes(ctx, userID, SMSResetGrant, now); err != nil {
		return SMSCode{}, "", err
	}
	if err := s.phones().InsertSMSCode(ctx, g); err != nil {
		return SMSCode{}, "", err
	}
	return g, raw, nil
}

// findResetGrant resolves the token raw to its open grant and its account,
// still active and still allowed to reset by SMS to the grant's number.
// Anything else is bad; a known grant's refusal gets a denied record.
func (s *service) findResetGrant(ctx context.Context, a authz.Actor, raw string, bad error) (SMSCode, User, error) {
	if !token.WellFormed(raw) {
		return SMSCode{}, User{}, bad
	}
	hash := token.Hash(raw)
	g, found, err := s.phones().ResetGrantByHash(ctx, hash)
	if err != nil {
		return SMSCode{}, User{}, err
	}
	if !found || !token.Equal(g.CodeHash, hash) {
		return SMSCode{}, User{}, bad
	}
	refuse := func() (SMSCode, User, error) {
		if err := s.smsDenied(ctx, authz.IdentityPasswordReset, g.UserID, a, SMSResetGrant, reasonInvalidResetGrant); err != nil {
			return SMSCode{}, User{}, err
		}
		return SMSCode{}, User{}, bad
	}
	if g.ConsumedAt != nil || !s.now().Before(g.ExpiresAt) {
		return refuse()
	}
	u, err := s.users().User(ctx, g.UserID)
	switch {
	case isNotFound(err):
		return SMSCode{}, User{}, bad
	case err != nil:
		return SMSCode{}, User{}, err
	}
	if u.Status != StatusActive {
		return refuse()
	}
	number, err := s.smsResetNumber(ctx, u)
	if err != nil {
		return SMSCode{}, User{}, err
	}
	if number == "" || number != g.Number {
		return refuse()
	}
	return g, u, nil
}

// newPasswordHash checks pw against the password policy of u and hashes it.
func (s *service) newPasswordHash(ctx context.Context, u User, pw string) (string, error) {
	if err := s.checkNewPassword(pw, userPasswordContext(u), "body.new_password"); err != nil {
		return "", err
	}
	return s.d.Hasher.Hash(ctx, pw)
}

// setPasswordBySMS sets hash as the password of u in one transaction that
// consumes proof, the SMS code of the single step or the grant of the
// second (one already spent: spent). The account must still be active; the
// failed sign-ins and the lock end, every session and every open reset
// grant close, the holder is told, and the record carries meta.
func (s *service) setPasswordBySMS(ctx context.Context, u User, proof SMSCode, hash string, spent error, meta map[string]any) error {
	err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		now := s.now()
		consumed, err := s.phones().ConsumeSMSCode(ctx, proof.ID, now)
		if err != nil {
			return err
		}
		if !consumed {
			return spent
		}
		cur, err := s.users().LockUser(ctx, u.ID)
		if err != nil {
			return err
		}
		if cur.Status != StatusActive {
			return spent
		}
		cur.PasswordHash, cur.FailedLogins, cur.LockedUntil = hash, 0, nil
		if err := s.users().UpdateUser(ctx, cur); err != nil {
			return err
		}
		if err := s.closeResetGrants(ctx, cur.ID, now); err != nil {
			return err
		}
		n, err := s.sessions().RevokeUserSessions(ctx, cur.ID, nil, now, RevokePasswordChange)
		if err != nil {
			return err
		}
		s.notifyUser(ctx, cur.ID, NoticePasswordChanged)
		meta["channel"], meta["sessions_revoked"] = "sms", n
		return s.d.Audit.Log(ctx, byUser(event(authz.IdentityPasswordReset, audit.Success, resourceUser, cur.ID, meta), cur.ID))
	})
	if err != nil {
		return err
	}
	s.d.Log.LogAttrs(ctx, slog.LevelInfo, "password reset by SMS", slog.String("user_id", u.ID.String()))
	return nil
}

// closeResetGrants ends the open reset grants of userID in the transaction
// carried by ctx: a password set by any way (BE-240), and the end of the
// account's reset by SMS, leave no grant of an earlier verification behind.
func (s *service) closeResetGrants(ctx context.Context, userID uuid.UUID, at time.Time) error {
	return s.phones().CloseOpenSMSCodes(ctx, userID, SMSResetGrant, at)
}
