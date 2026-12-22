package identity

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/platform/clock"
	"koro/internal/platform/problem"
	"koro/internal/platform/token"
)

// Two-step login of an MFA account (03 §6.4-1, 06 H-16): the password step
// opens no session; it stores a challenge (Redis, 5 minutes, single use)
// and answers its ID. completeMfaLogin takes the challenge (GETDEL) and
// opens the session with mfa_verified_at only after a TOTP or recovery
// code. A half-authenticated session never exists.
//
// The ID of a challenge is a token (token.New), the credential of the second
// step. A UUID is the ID of a challenge of the release before BE-310: it
// stays valid until that challenge ends (ChallengeTTL at most).
//
// A challenge stands for the password that passed the first step, so it
// ends with that password (BE-269): it carries a mark of it (credentialMark),
// which completeMfaLogin and sendMfaLoginSms compare with the account's
// password now, and the session opens only if the account is active and the
// password unchanged under the lock of its row (openSession). A change, a
// reset, the operator's bootstrap that removes it and an erasure all hold
// that lock, and all of them close the account's sessions: none opens
// after them on an earlier password. A change of the second step does the
// same to a second step passed before it (openSession, factorState; BE-302).
// The challenge itself ends with the authenticator that was on when it began
// (overtaken, BE-311); any other change leaves it: it asks for a factor the
// account has now.
const (
	// ChallengeTTL is the lifetime of a login challenge.
	ChallengeTTL = 5 * time.Minute
	// maxChallengeAttempts wrong codes end a challenge; the user signs in
	// again (the password step counts towards the lockout as well).
	maxChallengeAttempts = 5
	challengeKeyPrefix   = "identity:mfa_challenge:"
)

// MFALogin is the body of completeMfaLogin: exactly one of TOTPCode,
// RecoveryCode and SMSCode (BE-172).
type MFALogin struct {
	ChallengeID  string
	TOTPCode     string
	RecoveryCode string
	SMSCode      string
}

// String keeps the codes out of %v.
func (MFALogin) String() string { return "identity.MFALogin([REDACTED])" }

// factor is the second factor the body carries (totp, recovery_code, sms).
func (in MFALogin) factor() string {
	switch {
	case in.SMSCode != "":
		return factorSMS
	case in.RecoveryCode != "":
		return factorRecoveryCode
	}
	return proofTOTP
}

// challenge is what the store keeps for a challenge (no secret: the user,
// the client of the password step, the mark of its password and the attempt
// count).
type challenge struct {
	UserID         uuid.UUID  `json:"user_id"`
	Client         ClientKind `json:"client"`
	DeviceLabel    string     `json:"device_label,omitempty"`
	ExpiresAt      time.Time  `json:"expires_at"`
	Attempts       int        `json:"attempts"`
	SMSSent        int        `json:"sms_sent,omitempty"` // codes sent by SMS for this challenge (BE-172)
	CredentialMark string     `json:"credential_mark"`    // credentialMark of the password step
	TOTP           int64      `json:"totp,omitempty"`     // TOTP.since at the password step; 0: none (or a release before BE-311)
}

// overtaken reports whether the authenticator that was on when the challenge
// began is no longer the account's: another one replaced it or it went off.
func (c challenge) overtaken(now loginFactors) bool { return c.TOTP != 0 && c.TOTP != now.state.totp }

// credentialMark binds challenge id to the stored password hash of its
// account: the SHA-256 of both. The store holds neither the hash nor the
// ID, so a mark tells nothing about the password and links no two
// challenges.
func credentialMark(id, passwordHash string) string {
	sum := sha256.Sum256(append(challengeIDBytes(id), passwordHash...))
	return hex.EncodeToString(sum[:])
}

// standsFor reports whether the challenge id still stands for u: an active
// account with the password of the challenge's first step.
func (c challenge) standsFor(id string, u User) bool {
	return u.Status == StatusActive && u.PasswordHash != "" &&
		subtle.ConstantTimeCompare([]byte(c.CredentialMark), []byte(credentialMark(id, u.PasswordHash))) == 1
}

// challengeKey is the store key of a challenge ID: its SHA-256, so the
// store (Redis) never holds a usable challenge ID.
func challengeKey(id string) string {
	sum := sha256.Sum256(challengeIDBytes(id))
	return challengeKeyPrefix + hex.EncodeToString(sum[:])
}

// challengeIDBytes is what the key and the marks of a challenge ID hash: its
// characters, or the 16 bytes of a UUID.
func challengeIDBytes(id string) []byte {
	if u, err := uuid.Parse(id); err == nil {
		return u[:]
	}
	return []byte(id)
}

// wellFormedChallengeID reports whether id can name a challenge.
func wellFormedChallengeID(id string) bool {
	if token.WellFormed(id) {
		return true
	}
	_, err := uuid.Parse(id)
	return err == nil
}

func (s *service) challengesReady() error {
	if s.d.Challenges == nil || s.d.Secrets == nil {
		return ErrMFAUnavailable
	}
	return nil
}

// beginMFA answers the password step of an MFA account: a challenge, no
// session (03 §6.4-1). The lockout counter is NOT reset here: only a
// completed second factor resets it, so a password holder cannot guess
// codes without the account locking up (05 §14.1). lockProven's refusal
// goes back as it is (passwordStep answers it).
func (s *service) beginMFA(ctx context.Context, u User, f loginFactors, client ClientKind, label, newHash string) (LoginResult, error) {
	if err := s.challengesReady(); err != nil {
		return LoginResult{}, err
	}
	password := u.PasswordHash
	err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		cur, err := s.lockProven(ctx, u)
		if err != nil || newHash == "" {
			return err
		}
		cur.PasswordHash, password = newHash, newHash
		return s.users().UpdateUser(ctx, cur)
	})
	if err != nil {
		return LoginResult{}, err
	}
	id, _, err := token.New()
	if err != nil {
		return LoginResult{}, err
	}
	c := challenge{UserID: u.ID, Client: client, DeviceLabel: label, ExpiresAt: s.now().Add(ChallengeTTL), CredentialMark: credentialMark(id, password),
		TOTP: f.state.totp}
	b, err := json.Marshal(c)
	if err != nil {
		return LoginResult{}, fmt.Errorf("identity: challenge: %w", err)
	}
	if err := s.d.Challenges.Put(ctx, challengeKey(id), b, ChallengeTTL); err != nil {
		return LoginResult{}, fmt.Errorf("identity: store challenge: %w", err)
	}
	ch := MFAChallenge{ID: id, ExpiresAt: c.ExpiresAt, Methods: f.methods()}
	if f.SMS {
		ch.PhoneHint = MaskPhone(f.Phone)
	}
	return LoginResult{MFARequired: true, Challenge: ch}, nil
}

// CompleteMFALogin implements Service (completeMfaLogin). An unknown,
// expired or used challenge, one whose password changed since (standsFor)
// and a wrong code give the same 401 identity.mfa_login_failed. A wrong code counts towards the account
// lockout (checked before every verification and never reset by the
// password step, so guessing locks the account with exponential back-off),
// the per-user reauth class and the address's failed sign-ins (limitSignIn,
// BE-272: a 429 there leaves the challenge usable); the challenge survives
// up to maxChallengeAttempts wrong codes within its lifetime.
func (s *service) CompleteMFALogin(ctx context.Context, a authz.Actor, in MFALogin) (LoginResult, error) {
	if err := authz.Can(ctx, a, authz.IdentitySessionCreate, publicUser); err != nil {
		return LoginResult{}, err
	}
	if err := s.challengesReady(); err != nil {
		return LoginResult{}, err
	}
	if given := btoi(in.TOTPCode != "") + btoi(in.RecoveryCode != "") + btoi(in.SMSCode != ""); given != 1 {
		return LoginResult{}, problem.ErrValidation.WithFields(problem.FieldError{
			Location: "body", Message: "exactly one of totp_code, recovery_code and sms_code is required"})
	}
	return s.limitSignIn(ctx, func(try *signInTry) (LoginResult, error) { return s.secondStep(ctx, try, a, in) })
}

// secondStep takes the challenge, checks its code and opens the session.
func (s *service) secondStep(ctx context.Context, try *signInTry, a authz.Actor, in MFALogin) (LoginResult, error) {
	key := challengeKey(in.ChallengeID)
	raw, found, err := s.d.Challenges.Take(ctx, key)
	if err != nil {
		return LoginResult{}, fmt.Errorf("identity: take challenge: %w", err)
	}
	if !found {
		return LoginResult{}, s.refuseSecondStep(reasonUnknownChallenge)
	}
	var c challenge
	if err := json.Unmarshal(raw, &c); err != nil {
		return LoginResult{}, fmt.Errorf("identity: challenge: %w", err)
	}
	now := s.now()
	if !now.Before(c.ExpiresAt) {
		return LoginResult{}, s.refuseSecondStep(reasonUnknownChallenge)
	}
	u, err := s.users().User(ctx, c.UserID)
	switch {
	case isNotFound(err):
		return LoginResult{}, s.refuseSecondStep(reasonChanged)
	case err != nil:
		return LoginResult{}, err
	}
	switch {
	case !c.standsFor(in.ChallengeID, u):
		return LoginResult{}, s.refuseSecondStep(reasonChanged)
	case u.locked(now):
		return LoginResult{}, s.refuseSecondStep(reasonLocked)
	}
	f, err := s.secondFactors(ctx, u)
	if err != nil {
		return LoginResult{}, err
	}
	if !f.any() || c.overtaken(f) {
		return LoginResult{}, s.refuseSecondStep(reasonChanged) // the second step went off, or its app is another one
	}
	kind, ok := in.factor(), false
	var recovery []byte // the recovery code openSession spends
	switch {
	case kind == proofTOTP && f.TOTP:
		ok, err = s.verifyTOTP(ctx, u.ID, in.TOTPCode)
	case kind == factorRecoveryCode && f.TOTP:
		recovery, err = s.findRecoveryCode(ctx, u.ID, in.RecoveryCode)
		ok = recovery != nil
	case kind == factorSMS && f.SMS:
		ok, err = s.useLoginSMSCode(ctx, u.ID, in.ChallengeID, f.Phone, in.SMSCode)
	default: // a factor the account does not have counts as a wrong code
	}
	if err != nil {
		return LoginResult{}, err
	}
	try.judged = true
	wrongCode := func() error {
		return s.mfaLoginFailed(ctx, codeDenied(authz.IdentitySessionCreate, resourceUser, u.ID, a, map[string]any{"mfa": kind}), u, key, c)
	}
	if !ok {
		return LoginResult{}, wrongCode()
	}
	res, err := s.openSession(ctx, u, signIn{caller: a, client: c.Client, label: c.DeviceLabel, factor: kind, recovery: recovery, factors: f.state})
	switch {
	case errors.Is(err, errRecoveryCodeUsed):
		return LoginResult{}, wrongCode()
	case errors.Is(err, errAccountChanged):
		return LoginResult{}, s.refuseSecondStep(reasonChanged)
	case errors.Is(err, errAccountLocked):
		return LoginResult{}, s.refuseSecondStep(reasonLocked)
	case err != nil:
		return LoginResult{}, err
	}
	if kind == factorRecoveryCode {
		left, err := s.mfa().RecoveryCodesLeft(ctx, u.ID)
		if err != nil {
			s.d.Log.LogAttrs(ctx, slog.LevelWarn, "recovery codes not counted", slog.String("err", err.Error()))
		}
		s.d.Log.LogAttrs(ctx, slog.LevelWarn, "recovery code used for sign-in", slog.String("user_id", u.ID.String()),
			slog.Int("recovery_codes_left", left))
	}
	return res, nil
}

// mfaLoginFailed records a wrong second factor — the lockout counter with
// denied, the denied sign-in record — and gives the challenge back (same
// expiry) unless its attempts are used up. Nobody is signed in: the record
// has the request's actor (anonymous, unless the caller is signed in to
// another account), the account as its resource and the reason
// invalid_mfa_code — the owner's security events show it as a sign-in
// attempt (BE-078); the answer is the same 401 as an unknown challenge.
func (s *service) mfaLoginFailed(ctx context.Context, denied audit.Event, u User, key string, c challenge) error {
	s.signInFails.inc(signInSecondFactor, reasonInvalidMFACode) // the verdict stands whatever the writes below do
	ctx, cancel := audit.VerdictContext(ctx)
	defer cancel()
	if err := s.recordFailure(ctx, u.ID, denied); err != nil {
		return err
	}
	if err := s.allow(ctx, ruleReauth, "user:"+u.ID.String()+":mfa_login"); err != nil {
		return err
	}
	c.Attempts++
	if ttl := c.ExpiresAt.Sub(s.now()); c.Attempts < maxChallengeAttempts && ttl > 0 {
		b, err := json.Marshal(c)
		if err == nil {
			err = s.d.Challenges.Put(ctx, key, b, ttl)
		}
		if err != nil {
			s.d.Log.LogAttrs(ctx, slog.LevelWarn, "mfa challenge not restored", slog.String("err", err.Error()))
		}
	}
	return ErrMFALoginFailed // the denied login is audited by recordFailure
}

// SeedChallenge stores a login challenge of u with a chosen ID, as the
// password step would. Only fixtures use it (the authz matrix seeds a challenge it
// can name in request bodies); production challenges come from
// createSession with random IDs.
func SeedChallenge(ctx context.Context, store ChallengeStore, id string, u User, client ClientKind, expiresAt, now time.Time) error {
	b, err := json.Marshal(challenge{UserID: u.ID, Client: client, ExpiresAt: expiresAt, CredentialMark: credentialMark(id, u.PasswordHash)})
	if err != nil {
		return err
	}
	return store.Put(ctx, challengeKey(id), b, expiresAt.Sub(now))
}

// MemChallenges is the in-memory ChallengeStore of tests and wiring tests:
// expiry follows the given clock.
type MemChallenges struct {
	mu    sync.Mutex
	clock clock.Clock
	items map[string]memChallenge
}

type memChallenge struct {
	value   []byte
	expires time.Time
}

// NewMemChallenges returns an empty in-memory challenge store.
func NewMemChallenges(c clock.Clock) *MemChallenges {
	return &MemChallenges{clock: c, items: map[string]memChallenge{}}
}

var _ ChallengeStore = (*MemChallenges)(nil)

// Put implements ChallengeStore.
func (m *MemChallenges) Put(_ context.Context, key string, value []byte, ttl time.Duration) error {
	if ttl <= 0 {
		return fmt.Errorf("identity: challenge ttl %s", ttl)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[key] = memChallenge{value: append([]byte(nil), value...), expires: m.clock.Now().Add(ttl)}
	return nil
}

// Get implements ChallengeStore.
func (m *MemChallenges) Get(_ context.Context, key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	it, ok := m.items[key]
	if !ok || !m.clock.Now().Before(it.expires) {
		delete(m.items, key)
		return nil, false, nil
	}
	return append([]byte(nil), it.value...), true, nil
}

// Take implements ChallengeStore.
func (m *MemChallenges) Take(_ context.Context, key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	it, ok := m.items[key]
	delete(m.items, key)
	if !ok || !m.clock.Now().Before(it.expires) {
		return nil, false, nil
	}
	return it.value, true, nil
}

// Len returns how many challenges the store holds (tests).
func (m *MemChallenges) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.items)
}
