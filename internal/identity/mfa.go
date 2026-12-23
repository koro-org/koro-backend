package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"uuid"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/platform/problem"
)

// TOTP (RFC 6238; 05 §14.1): SHA1, 6 digits, 30-second steps, one step of
// tolerance either way (Skew 1). pquerna/otp computes the codes; it does
// not stop a code from being used twice, so the last accepted step of each
// user is stored (mfa_totp.last_used_step) and a code of that step or an
// earlier one is refused (UseTOTPStep: one conditional UPDATE).
const (
	totpIssuer     = "Koro"
	totpPeriod     = 30
	totpDigits     = otp.DigitsSix
	totpSkew       = 1
	totpSecretSize = 20 // bytes (160 bits, RFC 4226 §4)

	// secretPurpose is the envelope purpose of TOTP secrets; the user ID is
	// appended, so a sealed secret copied onto another user's row does not
	// open (AAD binding).
	secretPurpose = "identity.mfa_secret/" //nolint:gosec // an envelope purpose (AAD label), not a credential

	// Recovery codes (03 §6.4-4): ten single-use codes of 128 random bits
	// (26 base32 characters, shown as xxxxx-xxxxx-xxxxx-xxxxx-xxxxxx: 30
	// characters, within the 32 of recovery_code in the contract). Only
	// SHA-256(domain ‖ user ID ‖ code) is stored: 128 random bits need no
	// slow hash. The codes of 16 characters that accounts got before BE-310
	// are stored alike and work until their holder renews them.
	recoveryCodeCount      = 10
	recoveryCodeBytes      = 16
	recoveryCodeLen        = 26
	recoveryCodeLenEarlier = 16
	recoveryCodeGroup      = 5 // characters between dashes; the last group takes the rest
	recoveryDomain         = "koro/identity/recovery-code/v1"
)

var (
	totpOpts      = totp.ValidateOpts{Period: totpPeriod, Skew: 0, Digits: totpDigits, Algorithm: otp.AlgorithmSHA1}
	recoveryCoder = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)
)

// TOTPEnrollment is the answer of enrollTotp: the only place the secret is
// ever shown (04 §2.1). String hides it.
type TOTPEnrollment struct {
	Secret string // base32
	URI    string // otpauth://totp/Koro:<e-mail>?secret=…&issuer=Koro…
}

// String implements fmt.Stringer without revealing the secret.
func (TOTPEnrollment) String() string { return "identity.TOTPEnrollment([REDACTED])" }

// GoString keeps %#v from printing the secret.
func (TOTPEnrollment) GoString() string { return "identity.TOTPEnrollment([REDACTED])" }

// RecoveryCodes are freshly generated recovery codes, shown once.
type RecoveryCodes []string

// String implements fmt.Stringer without revealing the codes.
func (RecoveryCodes) String() string { return "identity.RecoveryCodes([REDACTED])" }

// GoString keeps %#v from printing the codes.
func (RecoveryCodes) GoString() string { return "identity.RecoveryCodes([REDACTED])" }

// mfaReady fails closed where the secret envelope is not wired (worker).
func (s *service) mfaReady() error {
	if s.d.Secrets == nil {
		return ErrMFAUnavailable
	}
	return nil
}

func totpStep(t time.Time) int64 { return t.Unix() / totpPeriod }

// normalizeTOTP keeps the digits of a typed code ("123 456" → "123456");
// ok=false when it cannot be a code.
func normalizeTOTP(raw string) (string, bool) {
	c := strings.Join(strings.Fields(raw), "")
	if len(c) != int(totpDigits) {
		return "", false
	}
	for _, r := range c {
		if r < '0' || r > '9' {
			return "", false
		}
	}
	return c, true
}

// matchStep returns the step within ±totpSkew of now whose code equals
// code. Every candidate is computed and compared in constant time.
func matchStep(secret, code string, now time.Time) (int64, bool, error) {
	cur := totpStep(now)
	var match int64
	found := 0
	for d := int64(-totpSkew); d <= totpSkew; d++ {
		step := cur + d
		want, err := totp.GenerateCodeCustom(secret, time.Unix(step*totpPeriod, 0).UTC(), totpOpts)
		if err != nil {
			return 0, false, fmt.Errorf("identity: totp code: %w", err)
		}
		if subtle.ConstantTimeCompare([]byte(want), []byte(code)) == 1 {
			match, found = step, found+1
		}
	}
	return match, found > 0, nil
}

// TOTPSecretPurposePrefix is the envelope purpose of TOTP secrets without
// the user ID: crypto.rewrap rebuilds a row's purpose as this prefix plus
// mfa_totp.user_id (cmd/koro declares the column, BE-055).
const TOTPSecretPurposePrefix = secretPurpose

// TOTPSecretPurpose is the envelope purpose of the TOTP secret of userID
// (seeders that write mfa_totp rows directly seal with it).
func TOTPSecretPurpose(userID uuid.UUID) string { return secretPurpose + userID.String() }

// openSecret decrypts the TOTP secret of a row.
func (s *service) openSecret(ctx context.Context, t TOTP) (string, error) {
	pt, err := s.d.Secrets.Open(ctx, TOTPSecretPurpose(t.UserID), t.SecretEnc)
	if err != nil {
		return "", fmt.Errorf("identity: open totp secret: %w", err)
	}
	return string(pt), nil
}

// verifyTOTP checks code against the confirmed TOTP of userID and, on a
// match, records its step (replay guard). ok=false: wrong, expired or
// replayed code, or no confirmed TOTP.
func (s *service) verifyTOTP(ctx context.Context, userID uuid.UUID, raw string) (bool, error) {
	if err := s.mfaReady(); err != nil {
		return false, err
	}
	t, found, err := s.mfa().TOTP(ctx, userID)
	if err != nil || !found || t.ConfirmedAt == nil {
		return false, err
	}
	step, ok, err := s.matchTOTP(ctx, t, raw)
	if err != nil || !ok {
		return false, err
	}
	return s.useTOTPStep(ctx, userID, step)
}

// matchTOTP returns the step whose code of t's secret is raw, as typed; ok=false
// when it is none of the accepted ones. It uses no step up.
func (s *service) matchTOTP(ctx context.Context, t TOTP, raw string) (step int64, ok bool, err error) {
	code, ok := normalizeTOTP(raw)
	if !ok {
		return 0, false, nil
	}
	secret, err := s.openSecret(ctx, t)
	if err != nil {
		return 0, false, err
	}
	return matchStep(secret, code, s.now())
}

// useTOTPStep records step as used for the confirmed TOTP of userID;
// used=false: it or a later one was used before (replay).
func (s *service) useTOTPStep(ctx context.Context, userID uuid.UUID, step int64) (bool, error) {
	used, err := s.mfa().UseTOTPStep(ctx, userID, step)
	if err == nil && !used {
		s.d.Log.LogAttrs(ctx, slog.LevelWarn, "replayed totp code refused", slog.String("user_id", userID.String()))
	}
	return used, err
}

// reasonInvalidMFACode is the audit reason of a refused second-factor code
// (wrong, expired or replayed TOTP code, unknown or used recovery code) of
// confirmTotp, verifyMfa and completeMfaLogin (BE-076).
const reasonInvalidMFACode = "invalid_mfa_code"

// codeDenied is the denied record of a refused second-factor code of act on
// a resource, by the request's actor (a.Kind anonymous: no actor). The
// reason is invalid_mfa_code; meta names the factor where several are
// accepted, never the code: nothing happened. recordFailure adds the
// lockout count.
func codeDenied(act authz.Action, resType string, resID uuid.UUID, a authz.Actor, meta map[string]any) audit.Event {
	e := event(act, audit.Denied, resType, resID, meta).By(a)
	e.Reason = reasonInvalidMFACode
	return e
}

// mfaCodeFailed records a wrong code of a signed-in user: the lockout
// counter with denied, the operation's record by the user (codeDenied: it
// is among the owner's security events, listMySecurityEvents), and the
// reauth class on failures (5 / 15 min), so a stolen session cannot guess
// codes.
func (s *service) mfaCodeFailed(ctx context.Context, u User, denied audit.Event) error {
	ctx, cancel := audit.VerdictContext(ctx)
	defer cancel()
	if err := s.recordFailure(ctx, u.ID, denied); err != nil {
		return err
	}
	if err := s.allow(ctx, ruleReauth, "user:"+u.ID.String()+":failed"); err != nil {
		return err
	}
	return ErrInvalidMFACode
}

// newRecoveryCodes returns ten codes and their stored hashes.
func newRecoveryCodes(userID uuid.UUID) (RecoveryCodes, [][]byte, error) {
	codes := make(RecoveryCodes, recoveryCodeCount)
	hashes := make([][]byte, recoveryCodeCount)
	for i := range codes {
		b := make([]byte, recoveryCodeBytes)
		if _, err := rand.Read(b); err != nil {
			return nil, nil, fmt.Errorf("identity: recovery code: %w", err)
		}
		c := recoveryCoder.EncodeToString(b)
		codes[i], hashes[i] = showRecovery(c), recoveryHash(userID, c)
	}
	return codes, hashes, nil
}

// showRecovery splits a code into groups that are easy to read and type.
func showRecovery(c string) string {
	var b strings.Builder
	for len(c) >= 2*recoveryCodeGroup {
		b.WriteString(c[:recoveryCodeGroup] + "-")
		c = c[recoveryCodeGroup:]
	}
	b.WriteString(c)
	return b.String()
}

// normalizeRecovery accepts a code of either length with or without dashes
// and spaces, in any case; ok=false when it cannot be a code. Which length an
// account's codes have never shows: every refusal is the same.
func normalizeRecovery(raw string) (string, bool) {
	c := strings.ToLower(strings.NewReplacer("-", "", " ", "").Replace(strings.TrimSpace(raw)))
	if len(c) != recoveryCodeLen && len(c) != recoveryCodeLenEarlier {
		return "", false
	}
	if _, err := recoveryCoder.DecodeString(c); err != nil {
		return "", false
	}
	return c, true
}

func recoveryHash(userID uuid.UUID, code string) []byte {
	h := sha256.New()
	h.Write([]byte(recoveryDomain))
	h.Write(userID[:])
	h.Write([]byte(code))
	return h.Sum(nil)
}

// findRecoveryCode returns the hash of raw, as typed, when it is an unused
// recovery code of userID; nil when it is none. It uses nothing up: whoever
// accepts the code spends it in the transaction it is spent for
// (openSession, whileProven), so a refusal after this leaves it to its
// holder.
func (s *service) findRecoveryCode(ctx context.Context, userID uuid.UUID, raw string) ([]byte, error) {
	code, ok := normalizeRecovery(raw)
	if !ok {
		return nil, nil
	}
	hash := recoveryHash(userID, code)
	unused, err := s.mfa().RecoveryCodeUnused(ctx, userID, hash)
	if err != nil || !unused {
		return nil, err
	}
	return hash, nil
}

// requiresMFA reports whether the user holds an MFA role (03 §6.4, k1;
// platform roles only while AUTHZ_PLATFORM_MFA_REQUIRED is on, BE-236):
// from the actor (resolved from the database on this request) and, as a
// second look, from the stored roles and the membership source.
func (s *service) requiresMFA(ctx context.Context, a authz.Actor) (bool, error) {
	if mfaRoleHeld(a.PlatformRoles, a.Memberships) {
		return true, nil
	}
	roles, ms, err := s.heldRoles(ctx, a.UserID)
	if err != nil {
		return false, err
	}
	return mfaRoleHeld(roles, ms), nil
}

// heldRoles returns the platform roles in effect and the org memberships of
// userID, from the stored roles and the membership source.
func (s *service) heldRoles(ctx context.Context, userID uuid.UUID) ([]authz.PlatformRole, []authz.Membership, error) {
	roles, err := s.roles().PlatformRoles(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	ms, err := s.memberships(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	return roles, ms, nil
}

// EnrollTOTP implements Service (enrollTotp, R by 06 H-46): a new secret
// replaces an unconfirmed earlier one; the secret leaves the server only
// in this answer and is stored sealed. The account has no TOTP yet, so the
// proof is the password: a stolen session cannot put the owner's second
// factor on the thief's device.
func (s *service) EnrollTOTP(ctx context.Context, a authz.Actor, proof ReauthProof) (TOTPEnrollment, error) {
	if err := authz.Can(ctx, a, authz.IdentityMfaEnroll, ownUser(a)); err != nil {
		return TOTPEnrollment{}, err
	}
	if err := s.mfaReady(); err != nil {
		return TOTPEnrollment{}, err
	}
	u, err := s.users().User(ctx, a.UserID)
	if err != nil {
		return TOTPEnrollment{}, err
	}
	if u.MFAEnabled {
		return TOTPEnrollment{}, ErrMFAAlreadyEnabled
	}
	p, err := s.reauth(ctx, a, proof, reauthDenied(authz.IdentityMfaEnroll, resourceUser, &a.UserID, nil))
	if err != nil {
		return TOTPEnrollment{}, err
	}
	enr, sealed, err := s.newTOTPKey(ctx, u)
	if err != nil {
		return TOTPEnrollment{}, err
	}
	err = s.whileProven(ctx, p, s.d.Tx.WithTx, func(ctx context.Context, _ User) error {
		if err := s.mfa().PutTOTP(ctx, TOTP{UserID: u.ID, SecretEnc: sealed}); err != nil {
			return err
		}
		return s.d.Audit.Log(ctx, event(authz.IdentityMfaEnroll, audit.Success, resourceUser, u.ID,
			map[string]any{audit.MetaReauth: p.kind}).By(a))
	})
	if err != nil {
		return TOTPEnrollment{}, err
	}
	return enr, nil
}

// newTOTPKey returns a new TOTP secret for u: as its holder sees it, once, and
// sealed for the store.
func (s *service) newTOTPKey(ctx context.Context, u User) (TOTPEnrollment, []byte, error) {
	key, err := totp.Generate(totp.GenerateOpts{
		Issuer: totpIssuer, AccountName: u.Email, Period: totpPeriod, SecretSize: totpSecretSize,
		Digits: totpDigits, Algorithm: otp.AlgorithmSHA1, Rand: rand.Reader,
	})
	if err != nil {
		return TOTPEnrollment{}, nil, fmt.Errorf("identity: totp key: %w", err)
	}
	sealed, err := s.d.Secrets.Seal(ctx, TOTPSecretPurpose(u.ID), []byte(key.Secret()))
	if err != nil {
		return TOTPEnrollment{}, nil, fmt.Errorf("identity: seal totp secret: %w", err)
	}
	return TOTPEnrollment{Secret: key.Secret(), URI: key.URL()}, sealed, nil
}

// ConfirmTOTP implements Service (confirmTotp, R by 06 H-46): the password
// proves the owner, the first code proves the authenticator; MFA turns on,
// ten recovery codes are issued and the current session becomes MFA
// verified (04 §2.1). Every other session closes and the current one gets a
// new token (renewSession).
//
// An authenticator is a second step like the SMS one, and its codes prove
// what the code of the current number does (asksChangeCode). So while the SMS
// step is on, setting one up is a change of the second step and takes that
// code too: phoneCode, as in StartPhoneVerification (BE-314). It is asked for
// here and not by enrollTotp: a secret that is not confirmed changes nothing
// about the account, and one SMS covers the whole setup.
func (s *service) ConfirmTOTP(ctx context.Context, a authz.Actor, raw string, proof ReauthProof, phoneCode string) (RecoveryCodes, SessionRenewal, error) {
	fail := func(err error) (RecoveryCodes, SessionRenewal, error) { return nil, SessionRenewal{}, err }
	if err := authz.Can(ctx, a, authz.IdentityMfaConfirm, ownUser(a)); err != nil {
		return fail(err)
	}
	if err := s.mfaReady(); err != nil {
		return fail(err)
	}
	u, err := s.users().User(ctx, a.UserID)
	if err != nil {
		return fail(err)
	}
	if u.MFAEnabled {
		return fail(ErrMFAAlreadyEnabled)
	}
	t, found, err := s.mfa().TOTP(ctx, u.ID)
	if err != nil {
		return fail(err)
	}
	if !found || t.ConfirmedAt != nil {
		return fail(ErrMFANotEnrolled)
	}
	mine, err := s.callerSession(ctx, a)
	if err != nil {
		return fail(err)
	}
	p, err := s.reauth(ctx, a, proof, reauthDenied(authz.IdentityMfaConfirm, resourceUser, &a.UserID, nil))
	if err != nil {
		return fail(err)
	}
	changeCode, err := s.checkChangeCode(ctx, a, authz.IdentityMfaConfirm, p.kind, phoneCode)
	if err != nil {
		return fail(err)
	}
	step, err := s.firstCode(ctx, a, authz.IdentityMfaConfirm, u, t, raw)
	if err != nil {
		return fail(err)
	}
	codes, hashes, err := newRecoveryCodes(u.ID)
	if err != nil {
		return fail(err)
	}
	var renewed SessionRenewal
	err = s.whileProven(ctx, p, s.d.Tx.WithTx, func(ctx context.Context, cur User) error {
		if err := s.takeChangeCode(ctx, &cur, p.kind, changeCode); err != nil {
			return err
		}
		now := s.now()
		confirmed, err := s.mfa().ConfirmTOTP(ctx, u.ID, t.SecretEnc, step, now)
		if err != nil {
			return err
		}
		if !confirmed {
			return ErrMFANotEnrolled // confirmed meanwhile, or enrolled again: the code was of the earlier secret
		}
		var n int
		if renewed, n, err = s.settleTOTP(ctx, cur, mine, hashes, now); err != nil {
			return err
		}
		s.notifyUser(ctx, u.ID, NoticeMFAEnabled)
		return s.d.Audit.Log(ctx, event(authz.IdentityMfaConfirm, audit.Success, resourceUser, u.ID, withChangeCode(
			map[string]any{audit.MetaReauth: p.kind, "recovery_code_count": recoveryCodeCount, "sessions_revoked": n}, changeCode)).By(a))
	})
	if err != nil {
		return fail(err)
	}
	s.d.Log.LogAttrs(ctx, slog.LevelInfo, "mfa enabled", slog.String("user_id", u.ID.String()))
	return codes, renewed, nil
}

// firstCode returns the step of raw, the first code of the authenticator
// whose secret t holds: it shows that the app is set up before the account
// depends on it. A wrong one is the denied record of act and counts like every
// wrong code (mfaCodeFailed).
func (s *service) firstCode(ctx context.Context, a authz.Actor, act authz.Action, u User, t TOTP, raw string) (int64, error) {
	if u.locked(s.now()) {
		return 0, problem.ErrRateLimited
	}
	step, ok, err := s.matchTOTP(ctx, t, raw)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, s.mfaCodeFailed(ctx, u, codeDenied(act, resourceUser, u.ID, a, nil))
	}
	return step, nil
}

// settleTOTP is what a newly confirmed authenticator means for the account
// cur, in the transaction that confirmed it: MFA is on, hashes are its
// recovery codes instead of the earlier ones, an unconfirmed change of the
// address ends (closeEmailChange), the session mine is MFA-verified and goes on
// alone with a new token (renewSession).
func (s *service) settleTOTP(ctx context.Context, cur User, mine Session, hashes [][]byte, now time.Time) (SessionRenewal, int, error) {
	cur.MFAEnabled, cur.FailedLogins, cur.LockedUntil = true, 0, nil
	if err := s.users().UpdateUser(ctx, cur); err != nil {
		return SessionRenewal{}, 0, err
	}
	if err := s.mfa().ReplaceRecoveryCodes(ctx, cur.ID, hashes, now); err != nil {
		return SessionRenewal{}, 0, err
	}
	if err := s.closeEmailChange(ctx, cur.ID, now); err != nil {
		return SessionRenewal{}, 0, err
	}
	if _, err := s.sessions().MarkSessionMFA(ctx, cur.ID, mine.ID, now); err != nil {
		return SessionRenewal{}, 0, err
	}
	return s.renewSession(ctx, mine, now)
}

// VerifyMFA implements Service (verifyMfa): step-up of the current session
// after a role arrived (03 §6.4-2). Recovery codes are not accepted here. An
// accepted code raises the session and gives it a new token in one transaction
// (rotateSession; BE-320): the earlier token never stands for the raised
// session. A session that is MFA-verified already gets a new one too, since the
// code authenticates its holder again. The account's other sessions stay as they
// are.
func (s *service) VerifyMFA(ctx context.Context, a authz.Actor, raw string) (SessionRenewal, error) {
	fail := func(err error) (SessionRenewal, error) { return SessionRenewal{}, err }
	if err := authz.Can(ctx, a, authz.IdentityMfaVerify, ownUser(a)); err != nil {
		return fail(err)
	}
	if err := s.mfaReady(); err != nil {
		return fail(err)
	}
	u, err := s.users().User(ctx, a.UserID)
	if err != nil {
		return fail(err)
	}
	if !u.MFAEnabled {
		return fail(ErrMFANotEnabled)
	}
	mine, err := s.callerSession(ctx, a) // before the code: a request that cannot succeed spends none
	if err != nil {
		return fail(err)
	}
	if u.locked(s.now()) {
		return fail(problem.ErrRateLimited)
	}
	ok, err := s.verifyTOTP(ctx, u.ID, raw)
	if err != nil {
		return fail(err)
	}
	if !ok {
		return fail(s.mfaCodeFailed(ctx, u, codeDenied(authz.IdentityMfaVerify, resourceSession, a.SessionID, a, nil)))
	}
	var renewed SessionRenewal
	err = s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		if err := s.resetFailures(ctx, u); err != nil { // locks the account's row
			return err
		}
		now := s.now()
		marked, err := s.sessions().MarkSessionMFA(ctx, u.ID, mine.ID, now)
		if err != nil {
			return err
		}
		if !marked {
			return ErrUnauthenticated // the session ended meanwhile
		}
		if renewed, err = s.rotateSession(ctx, mine, now); err != nil {
			return err
		}
		return s.d.Audit.Log(ctx, event(authz.IdentityMfaVerify, audit.Success, resourceSession, mine.ID, nil).By(a))
	})
	if err != nil {
		return fail(err)
	}
	return renewed, nil
}

// DisableTOTP implements Service (disableTotp, R): refused for MFA roles
// (k1); the TOTP secret and the recovery codes are deleted, every other
// session closes and the current one gets a new token (renewSession).
func (s *service) DisableTOTP(ctx context.Context, a authz.Actor, proof ReauthProof) (SessionRenewal, error) {
	if err := authz.Can(ctx, a, authz.IdentityMfaDisable, ownUser(a)); err != nil {
		return SessionRenewal{}, err
	}
	u, err := s.users().User(ctx, a.UserID)
	if err != nil {
		return SessionRenewal{}, err
	}
	if !u.MFAEnabled {
		return SessionRenewal{}, ErrMFANotEnabled
	}
	// k1 before the proof: it depends only on the caller's roles, and a
	// TOTP code is not spent on a request that cannot succeed.
	required, err := s.requiresMFA(ctx, a)
	if err != nil {
		return SessionRenewal{}, err
	}
	if required {
		return SessionRenewal{}, ErrMFARequiredByRole
	}
	mine, err := s.callerSession(ctx, a)
	if err != nil {
		return SessionRenewal{}, err
	}
	p, err := s.reauth(ctx, a, proof, reauthDenied(authz.IdentityMfaDisable, resourceUser, &a.UserID, nil))
	if err != nil {
		return SessionRenewal{}, err
	}
	var renewed SessionRenewal
	err = s.whileProven(ctx, p, s.d.Tx.WithTx, func(ctx context.Context, _ User) error {
		if err := s.dropMFA(ctx, u.ID); err != nil {
			return err
		}
		var n int
		if renewed, n, err = s.renewSession(ctx, mine, s.now()); err != nil {
			return err
		}
		s.notifyUser(ctx, u.ID, NoticeMFADisabled)
		return s.d.Audit.Log(ctx, event(authz.IdentityMfaDisable, audit.Success, resourceUser, u.ID,
			map[string]any{audit.MetaReauth: p.kind, "sessions_revoked": n}).By(a))
	})
	if err != nil {
		return SessionRenewal{}, err
	}
	s.d.Log.LogAttrs(ctx, slog.LevelInfo, "mfa disabled", slog.String("user_id", u.ID.String()))
	return renewed, nil
}

// dropMFA deletes the TOTP secret and recovery codes of userID and turns
// mfa_enabled off, in the transaction carried by ctx. No session stays
// MFA-verified: what it was verified with is gone, and a role that asks for
// the second factor asks for a new one (BE-314).
func (s *service) dropMFA(ctx context.Context, userID uuid.UUID) error {
	if _, err := s.mfa().DeleteTOTP(ctx, userID); err != nil {
		return err
	}
	if _, err := s.mfa().DeleteRecoveryCodes(ctx, userID); err != nil {
		return err
	}
	if err := s.sessions().ClearSessionsMFA(ctx, userID); err != nil {
		return err
	}
	cur, err := s.users().LockUser(ctx, userID)
	if err != nil {
		return err
	}
	cur.MFAEnabled = false
	return s.users().UpdateUser(ctx, cur)
}

// RegenerateRecoveryCodes implements Service (regenerateRecoveryCodes, R):
// ten new codes, the old ones stop working; every other session closes (one
// of them may have been opened with an old code) and the current one gets a
// new token (renewSession).
func (s *service) RegenerateRecoveryCodes(ctx context.Context, a authz.Actor, proof ReauthProof) (RecoveryCodes, SessionRenewal, error) {
	fail := func(err error) (RecoveryCodes, SessionRenewal, error) { return nil, SessionRenewal{}, err }
	if err := authz.Can(ctx, a, authz.IdentityMfaRecoveryRegenerate, ownUser(a)); err != nil {
		return fail(err)
	}
	u, err := s.users().User(ctx, a.UserID)
	if err != nil {
		return fail(err)
	}
	if !u.MFAEnabled {
		return fail(ErrMFANotEnabled)
	}
	mine, err := s.callerSession(ctx, a)
	if err != nil {
		return fail(err)
	}
	p, err := s.reauth(ctx, a, proof, reauthDenied(authz.IdentityMfaRecoveryRegenerate, resourceUser, &a.UserID, nil))
	if err != nil {
		return fail(err)
	}
	codes, hashes, err := newRecoveryCodes(u.ID)
	if err != nil {
		return fail(err)
	}
	var renewed SessionRenewal
	err = s.whileProven(ctx, p, s.d.Tx.WithTx, func(ctx context.Context, _ User) error {
		now := s.now()
		if err := s.mfa().ReplaceRecoveryCodes(ctx, u.ID, hashes, now); err != nil {
			return err
		}
		var n int
		if renewed, n, err = s.renewSession(ctx, mine, now); err != nil {
			return err
		}
		s.notifyUser(ctx, u.ID, NoticeRecoveryCodesRegenerated)
		return s.d.Audit.Log(ctx, event(authz.IdentityMfaRecoveryRegenerate, audit.Success, resourceUser, u.ID,
			map[string]any{audit.MetaReauth: p.kind, "recovery_code_count": recoveryCodeCount, "sessions_revoked": n}).By(a))
	})
	if err != nil {
		return fail(err)
	}
	return codes, renewed, nil
}
