package identity

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/platform/httpx"
	"koro/internal/platform/page"
	"koro/internal/platform/textx"
	"koro/internal/platform/token"
)

// Login is the body of createSession.
type Login struct {
	Email       string
	Password    string
	Client      ClientKind // X-Koro-Client (default web)
	DeviceLabel string
}

// String keeps the password out of %v.
func (l Login) String() string { return "identity.Login{" + string(l.Client) + "}" }

// LoginResult is a successful login: either a session (Token is the raw
// opaque token, returned exactly once) or, for an MFA account, a challenge
// (03 §6.4-1; completed by completeMfaLogin, BE-016).
type LoginResult struct {
	Session     Session
	Token       string
	MFARequired bool
	Challenge   MFAChallenge
}

// String keeps the token out of %v.
func (LoginResult) String() string { return "identity.LoginResult([REDACTED])" }

// SessionQuery is one page of listMySessions.
type SessionQuery struct {
	Limit int
	After *uuid.UUID // the last session ID of the previous page
}

// SessionPage is one page of the caller's live sessions, newest first.
type SessionPage struct {
	Items   []Session
	Current uuid.UUID // the caller's session
	More    bool
}

// CreateSession implements Service (createSession). Every refusal costs one
// argon2id verification and gives the same 401: unknown address, wrong
// password, or the right one of a locked, suspended or unverified account
// (05 §14.1, ASVS 6.3.8; BE-269). What a refusal writes differs by account,
// so from the comparison on it waits for AnswerFloor (refuseSignIn).
func (s *service) CreateSession(ctx context.Context, a authz.Actor, in Login) (LoginResult, error) {
	if err := authz.Can(ctx, a, authz.IdentitySessionCreate, publicUser); err != nil {
		return LoginResult{}, err
	}
	if s.d.Hasher == nil {
		return LoginResult{}, ErrUnavailable
	}
	if in.Client != ClientMobile {
		in.Client = ClientWeb
	}
	label, err := deviceLabel(in.DeviceLabel)
	if err != nil {
		return LoginResult{}, err
	}
	now := s.now()
	u, found, err := s.users().UserByEmail(ctx, textx.NormalizeEmail(in.Email))
	if err != nil {
		return LoginResult{}, err
	}
	if !found || u.PasswordHash == "" || u.Status == StatusErased {
		if err := s.d.Hasher.VerifyDummy(ctx, in.Password); err != nil {
			return LoginResult{}, err
		}
		return LoginResult{}, s.refuseSignIn(ctx, u, "")
	}
	if u.locked(now) {
		if err := s.d.Hasher.VerifyDummy(ctx, in.Password); err != nil {
			return LoginResult{}, err
		}
		return LoginResult{}, s.refuseSignIn(ctx, u, reasonLocked)
	}
	ok, rehash, err := s.d.Hasher.Verify(ctx, in.Password, u.PasswordHash)
	switch {
	case hasherBusy(err):
		// Overloaded: 503 and no verdict, so no failed attempt is counted
		// (a correct password must not lock the account; BE-070).
		return LoginResult{}, err
	case err != nil:
		s.d.Log.LogAttrs(ctx, slog.LevelError, "stored password hash is unusable", slog.String("user_id", u.ID.String()),
			slog.String("err", err.Error()))
		ok = false
	}
	switch {
	case !ok:
		return LoginResult{}, s.refuseSignIn(ctx, u, reasonInvalidCredentials)
	case u.Status == StatusPendingEmail: // 03 §2.2-3: no session before the address is verified
		return LoginResult{}, s.refuseSignIn(ctx, u, reasonNotVerified)
	case u.Status != StatusActive: // suspended (03 §2.2-3)
		return LoginResult{}, s.refuseSignIn(ctx, u, "")
	}
	newHash := ""
	if rehash {
		if newHash, err = s.d.Hasher.Hash(ctx, in.Password); err != nil {
			return LoginResult{}, err
		}
	}
	f, err := s.secondFactors(ctx, u)
	if err != nil {
		return LoginResult{}, err
	}
	if f.any() {
		return s.beginMFA(ctx, u, f, in.Client, label, newHash)
	}
	res, err := s.openSession(ctx, u, in.Client, label, newHash, "")
	if errors.Is(err, errAccountChanged) {
		return LoginResult{}, s.refuseSignIn(ctx, u, "")
	}
	return res, err
}

// errAccountChanged: the account is no longer the one whose proof was
// accepted (another password or none, suspended, erased). The sign-in ends
// without a session, an R operation without a write (whileProven).
var errAccountChanged = errors.New("identity: the account changed since its proof was accepted")

// lockProven locks the row of u, an account whose password, code or
// challenge was checked without the lock, in the transaction carried by ctx
// and returns the account as it is now. errAccountChanged when it is not
// active or its password is another one than u's: whoever changed it held
// the lock and ended what the earlier password could do (BE-269).
func (s *service) lockProven(ctx context.Context, u User) (User, error) {
	cur, err := s.users().LockUser(ctx, u.ID)
	if err != nil {
		return User{}, err
	}
	if cur.Status != StatusActive || cur.PasswordHash != u.PasswordHash {
		return User{}, errAccountChanged
	}
	return cur, nil
}

// openSession opens a session of u after the last factor (password, or
// the second factor: factor is totp, recovery_code or sms, audited as
// metadata.mfa) and resets the lockout counter. A sign-in from a device or
// a network the account has not used writes its alert in the same
// transaction (metadata.new_sign_in; sign_in_alert.go, BE-209). Only TOTP and a recovery
// code make the session MFA-verified: an SMS sign-in never does, so it can
// never open a role path that requires MFA (03 §6.4; BE-172, SIM swap).
// newHash replaces the password hash when the parameters changed (05 §14.1
// needsRehash). u is the account whose password was proven: once it changed
// no session opens (lockProven, errAccountChanged; BE-269).
func (s *service) openSession(ctx context.Context, u User, client ClientKind, label, newHash, factor string) (LoginResult, error) {
	now := s.now()
	roles, err := s.roles().PlatformRoles(ctx, u.ID)
	if err != nil {
		return LoginResult{}, err
	}
	ms, err := s.memberships(ctx, u.ID)
	if err != nil {
		return LoginResult{}, err
	}
	pol := policyFor(client, privileged(roles, ms))
	raw, hash, err := token.New()
	if err != nil {
		return LoginResult{}, err
	}
	sess := Session{
		ID: uuid.NewV7(), UserID: u.ID, TokenHash: hash, ClientKind: client, CreatedAt: now, LastSeenAt: now,
		IdleExpiresAt: now.Add(pol.Idle), AbsoluteExpiresAt: now.Add(pol.Absolute),
		IP: canonicalIP(httpx.ClientIPFrom(ctx)), UserAgent: cut(httpx.UserAgentFrom(ctx), maxUserAgent), DeviceLabel: label,
	}
	meta := map[string]any{"client_kind": string(sess.ClientKind)}
	if factor != "" {
		meta["mfa"] = factor
	}
	if factor == proofTOTP || factor == factorRecoveryCode {
		sess.MFAVerifiedAt = &now
	}
	prevLogin := time.Time{}
	err = s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		cur, err := s.lockProven(ctx, u)
		if err != nil {
			return err
		}
		// Before the insert and under the row lock: the session is compared
		// with the account's earlier ones only (BE-209).
		alert, err := s.newSignIn(ctx, cur, sess)
		if err != nil {
			return err
		}
		if cur.LastLoginAt != nil {
			prevLogin = *cur.LastLoginAt
		}
		cur.FailedLogins, cur.LockedUntil, cur.LastLoginAt = 0, nil, &now
		if newHash != "" {
			cur.PasswordHash = newHash // parameters changed (05 §14.1 needsRehash)
		}
		if err := s.users().UpdateUser(ctx, cur); err != nil {
			return err
		}
		if err := s.sessions().InsertSession(ctx, sess); err != nil {
			return err
		}
		m := meta
		if alert {
			// Same transaction: the session and its alert commit together.
			if err := s.emitNewSignIn(ctx, sess); err != nil {
				return err
			}
			m = maps.Clone(meta)
			m["new_sign_in"] = true
		}
		return s.d.Audit.Log(ctx, byUser(event(authz.IdentitySessionCreate, audit.Success, resourceSession, sess.ID, m), u.ID))
	})
	if err != nil {
		return LoginResult{}, err
	}
	s.markActiveDay(ctx, u.ID, prevLogin, now)
	s.d.Log.LogAttrs(ctx, slog.LevelInfo, "session created", slog.String("user_id", u.ID.String()),
		slog.String("client_kind", string(sess.ClientKind)), slog.String("mfa", factor))
	return LoginResult{Session: sess, Token: raw}, nil
}

// deviceLabel normalizes the optional device label (≤ 100 characters).
func deviceLabel(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	l, err := textx.NormalizeText(raw)
	if err != nil || len([]rune(l)) > maxDeviceLabel {
		return "", invalid(ErrInvalidName, "body.device_label", "must be at most 100 characters of plain text")
	}
	return l, nil
}

// recordFailure counts a failed login, second-factor code or
// re-authentication against the account and locks it with exponential
// back-off (05 §14.1), in its own transaction so that it commits although
// the request fails. denied, when it names an action, is the denied record
// of the failure: written in the same transaction (the count and its
// record commit together or not at all), with the count as
// metadata.failed_attempts. Without an action the caller audits: a refused
// re-authentication proof is the R operation's own denied record
// (audit.ReauthFailed).
func (s *service) recordFailure(ctx context.Context, userID uuid.UUID, denied audit.Event) error {
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		u, err := s.users().LockUser(ctx, userID)
		if err != nil {
			return err
		}
		now := s.now()
		u.FailedLogins = min(u.FailedLogins+1, maxFailedLogins)
		if d := lockFor(u.FailedLogins); d > 0 {
			until := now.Add(d)
			u.LockedUntil = &until
		}
		if err := s.users().UpdateUser(ctx, u); err != nil {
			return err
		}
		if u.LockedUntil != nil && u.FailedLogins == lockoutThreshold {
			s.d.Log.LogAttrs(ctx, slog.LevelWarn, "account locked after repeated failures", slog.String("user_id", u.ID.String()))
		}
		if denied.Action == "" {
			return nil
		}
		meta := maps.Clone(denied.Metadata)
		if meta == nil {
			meta = map[string]any{}
		}
		meta["failed_attempts"] = u.FailedLogins
		denied.Outcome, denied.Metadata = audit.Denied, meta
		return s.d.Audit.Log(ctx, denied)
	})
}

// Reasons of a refused password step (createSession).
const (
	reasonInvalidCredentials = "invalid_credentials" //nolint:gosec // G101: an audit reason code, not a credential
	reasonLocked             = "locked"
	// reasonNotVerified: the right password of an unverified account
	// (BE-269). Nobody is told but the audit trail.
	reasonNotVerified = "email_not_verified"
)

// refuseSignIn ends a refused password step after the argon2id comparison:
// it writes the record of reason for u ("" writes nothing: no account, one
// without a password or a suspended one) and answers
// ErrInvalidCredentials once AnswerFloor passed (pace.go), so neither the
// answer nor its time tells the state of the account. A wrong password and
// an attempt on a locked account count towards the lockout; the right
// password of an unverified account does not (its owner may have to try
// again once the link is used).
func (s *service) refuseSignIn(ctx context.Context, u User, reason string) error {
	wait := s.answerFloor()
	defer wait(ctx)
	var err error
	switch reason {
	case "":
	case reasonNotVerified:
		err = s.d.Tx.WithTx(ctx, func(ctx context.Context) error { return s.d.Audit.Log(ctx, signInDenied(u.ID, reason)) })
	default:
		err = s.recordFailure(ctx, u.ID, signInDenied(u.ID, reason))
	}
	if err != nil {
		return err
	}
	return ErrInvalidCredentials
}

// signInDenied is the denied record of a refused password step of the
// account userID (createSession): no actor (nobody signed in), the account
// as the resource and the refusal as the reason, so the account owner's
// security events show it (BE-078; before, metadata.result).
func signInDenied(userID uuid.UUID, reason string) audit.Event {
	e := event(authz.IdentitySessionCreate, audit.Denied, resourceUser, userID, nil)
	e.Reason = reason
	return e
}

// resetFailures clears the lockout counter after a proven password.
func (s *service) resetFailures(ctx context.Context, u User) error {
	if u.FailedLogins == 0 && u.LockedUntil == nil {
		return nil
	}
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		cur, err := s.users().LockUser(ctx, u.ID)
		if err != nil {
			return err
		}
		cur.FailedLogins, cur.LockedUntil = 0, nil
		return s.users().UpdateUser(ctx, cur)
	})
}

// memberships calls the late-bound membership source (none without one).
func (s *service) memberships(ctx context.Context, userID uuid.UUID) ([]authz.Membership, error) {
	if s.d.Memberships == nil {
		return nil, nil
	}
	ms, err := s.d.Memberships(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("identity: memberships: %w", err)
	}
	return ms, nil
}

// Authenticate implements Authenticator (03 §2.2). Rejections are all the
// same ErrUnauthenticated; only server failures differ.
func (s *service) Authenticate(ctx context.Context, cred httpx.Credential) (Principal, error) {
	var zero [32]byte
	if cred.TokenHash == zero || (cred.Transport != httpx.TransportCookie && cred.Transport != httpx.TransportBearer) {
		return Principal{}, ErrUnauthenticated
	}
	sess, found, err := s.sessions().SessionByTokenHash(ctx, cred.TokenHash[:])
	if err != nil {
		return Principal{}, err
	}
	if !found {
		return Principal{}, ErrUnauthenticated
	}
	// 03 §2.2-1: a web session travels only as the cookie, a mobile one
	// only as a bearer token (a stolen cookie is not a bearer token).
	if (sess.ClientKind == ClientWeb) != (cred.Transport == httpx.TransportCookie) {
		s.d.Log.LogAttrs(ctx, slog.LevelWarn, "session presented over the wrong transport", slog.String("user_id", sess.UserID.String()))
		return Principal{}, ErrUnauthenticated
	}
	now := s.now()
	if !sess.live(now) {
		return Principal{}, ErrUnauthenticated
	}
	u, err := s.users().User(ctx, sess.UserID)
	switch {
	case isNotFound(err):
		return Principal{}, ErrUnauthenticated
	case err != nil:
		return Principal{}, err
	}
	if u.Status != StatusActive {
		return Principal{}, ErrUnauthenticated
	}
	roles, err := s.roles().PlatformRoles(ctx, u.ID)
	if err != nil {
		return Principal{}, err
	}
	ms, err := s.memberships(ctx, u.ID)
	if err != nil {
		return Principal{}, err
	}
	// The policy of the user's current roles caps the stored windows: a
	// session opened before an MFA role arrived lives 30 min / 12 h at most
	// even if a role_change revocation was missed (03 §6.4).
	pol := policyFor(sess.ClientKind, privileged(roles, ms))
	if !now.Before(sess.LastSeenAt.Add(pol.Idle)) || !now.Before(sess.CreatedAt.Add(pol.Absolute)) {
		return Principal{}, ErrUnauthenticated
	}
	if now.Sub(sess.LastSeenAt) >= touchEvery {
		idle := now.Add(pol.Idle)
		if abs := sess.AbsoluteExpiresAt; idle.After(abs) {
			idle = abs
		}
		if err := s.sessions().TouchSession(ctx, sess.ID, now, idle); err != nil {
			return Principal{}, err
		}
		s.markActiveDay(ctx, u.ID, sess.LastSeenAt, now)
	}
	return Principal{
		UserID: u.ID, SessionID: sess.ID, ClientKind: sess.ClientKind, MFAVerified: sess.MFAVerifiedAt != nil,
		PlatformRoles: roles, Memberships: ms, BirthDate: u.clone().BirthDate, StudentSignup: u.countsAsStudent(false),
	}, nil
}

// DeleteCurrentSession implements Service (logout).
func (s *service) DeleteCurrentSession(ctx context.Context, a authz.Actor) error {
	me := a.UserID
	res := authz.Resource{Type: authz.TypeSession, ID: a.SessionID, OwnerUserID: &me}
	if err := authz.Can(ctx, a, authz.IdentitySessionDeleteCurrent, res); err != nil {
		return err
	}
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		revoked, err := s.sessions().RevokeSession(ctx, a.UserID, a.SessionID, s.now(), RevokeLogout)
		if err != nil || !revoked {
			return err
		}
		return s.d.Audit.Log(ctx, event(authz.IdentitySessionDeleteCurrent, audit.Success, resourceSession, a.SessionID, nil).By(a))
	})
}

// ListMySessions implements Service (listMySessions): live sessions only;
// IP and user agent stay in the database (04 §2.1).
func (s *service) ListMySessions(ctx context.Context, a authz.Actor, q SessionQuery) (SessionPage, error) {
	me := a.UserID
	if err := authz.Can(ctx, a, authz.IdentitySessionListOwn, authz.Resource{Type: authz.TypeSession, OwnerUserID: &me}); err != nil {
		return SessionPage{}, err
	}
	limit := page.ClampLimit(q.Limit)
	rows, err := s.sessions().ActiveSessions(ctx, a.UserID, s.now(), q.After, limit+1)
	if err != nil {
		return SessionPage{}, err
	}
	items, more := page.Cut(rows, limit)
	return SessionPage{Items: items, Current: a.SessionID, More: more}, nil
}

// RevokeMySession implements Service (revokeMySession). Another user's
// session is 404 (O cell, 03 §5.0); revoking the current one is a logout.
func (s *service) RevokeMySession(ctx context.Context, a authz.Actor, id uuid.UUID) error {
	sess, err := s.sessions().Session(ctx, id)
	switch {
	case isNotFound(err):
		if err := authz.Can(ctx, a, authz.IdentitySessionRevokeOwn, authz.Resource{Type: authz.TypeSession, ID: id}); err != nil {
			return err // anonymous → 401 first; everyone else → 404
		}
		return ErrNotFound
	case err != nil:
		return err
	}
	if err := authz.Can(ctx, a, authz.IdentitySessionRevokeOwn, sessionResource(sess)); err != nil {
		return err
	}
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		revoked, err := s.sessions().RevokeSession(ctx, a.UserID, id, s.now(), RevokeLogout)
		if err != nil || !revoked {
			return err
		}
		return s.d.Audit.Log(ctx, event(authz.IdentitySessionRevokeOwn, audit.Success, resourceSession, id, nil).By(a))
	})
}

// RevokeAll implements Sessions.
func (s *service) RevokeAll(ctx context.Context, userID uuid.UUID, reason RevokeReason) (int, error) {
	if !reason.valid() {
		return 0, fmt.Errorf("identity: revoke reason %q", reason)
	}
	var n int
	err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		var err error
		n, err = s.sessions().RevokeUserSessions(ctx, userID, nil, s.now(), reason)
		return err
	})
	return n, err
}
