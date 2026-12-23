package identity

import (
	"context"
	"encoding/hex"
	"net/http"
	"time"
	"uuid"

	"github.com/danielgtaylor/huma/v2"

	"koro/internal/authz"
	"koro/internal/consent"
	"koro/internal/platform/civil"
	"koro/internal/platform/httpx"
	"koro/internal/platform/httpx/op"
	"koro/internal/platform/page"
	"koro/internal/platform/problem"
)

// resetProofsClose is what every operation that sets a password or changes
// the account's address also does (closeResetProofs, BE-241), for their
// descriptions.
const resetProofsClose = "Every open password reset of the account (e-mail link, SMS code, reset_token) and its " +
	"unconfirmed e-mail change stop working."

// Register adds the identity operations (04 §2.1; BE-014, BE-016, BE-018) to
// api. svc may be nil (`koro openapi`): handlers only touch it when called.
//
// Sign-up and its e-mail verification (registerAccount, confirmEmail,
// resendEmailVerification) carry no per-IP class (BE-263, Q-115): a campus
// network reaches the API from one address, so auth_register (5/h),
// token_confirm (20/h) and auth_email (3/h) per IP stopped a club's stand
// after a handful of students. They take write_default like every other
// anonymous write, under global_ip. What protects a person stays in the
// service, per address and fail closed: registrations (auth_register) and
// verification e-mails (auth_email). Setting RateLimit back to the old
// class brings the per-IP limit back.
func Register(api huma.API, svc Service) {
	h := handler{svc: svc}

	op.Register(api, "identity", huma.Operation{
		OperationID: "registerAccount", Method: http.MethodPost, Path: "/auth/register", DefaultStatus: http.StatusAccepted,
		Summary: "Register an account",
		Description: "Always 202 for a valid request, whether the address is new or already registered (no account " +
			"enumeration); a verification e-mail follows. An address whose account is still unverified gets a new account in " +
			"its place: its e-mail carries a link that sets the password (confirmPasswordReset, 24 hours; the password sent here " +
			"is not used; BE-268). Signing in answers 401 until the link of the e-mail is used (BE-269). birth_date is required for students (age gate). The privacy " +
			"notice shown on the page is recorded as shown, never as consent; terms_notice_version_id is the current terms of " +
			"use the user accepted with the mandatory box (422 consent.terms_not_current otherwise); consents are optional, one " +
			"per purpose. No sign-up limit per network address, only the general ones of every anonymous request (BE-263); " +
			"past the request checks, at most 5 registrations per hour per e-mail address, new or taken alike (429 with " +
			"Retry-After). Past the request checks, every answer takes at least 0.5 s, the 429 included (BE-200, BE-268).",
	}, op.Meta{Action: string(authz.IdentityAccountRegister), Surface: op.SurfacePublic,
		Idempotency: op.IdempotencyOptional}, h.register)

	op.Register(api, "identity", huma.Operation{
		OperationID: "createSession", Method: http.MethodPost, Path: "/auth/sessions",
		Summary: "Sign in",
		Description: "Web clients (X-Koro-Client: web, the default) get the __Host-koro_session cookie and no token; " +
			"mobile clients get the bearer token once in the body. Every refusal is 401 identity.invalid_credentials and takes " +
			"at least 0.5 s: wrong credentials, an unknown, locked or suspended account, and an account whose e-mail address is " +
			"not verified yet, its right password included (BE-269). A client offers resendEmailVerification and " +
			"requestPasswordReset next to the 401; both answer 202 whatever the address. Failed sign-ins count per client network " +
			"and minute, successful ones do not; past the limit every sign-in of that network is 429 with Retry-After, whatever " +
			"the account (BE-272). An account with TOTP or the SMS second step gets mfa_required with a challenge (5 minutes) and its mfa_methods instead " +
			"of a session: completeMfaLogin opens it (sms: sendMfaLoginSms first). " + replacedSessionDoc,
	}, op.Meta{Action: string(authz.IdentitySessionCreate), Surface: op.SurfacePublic, RateLimit: op.RateAuthLogin,
		Idempotency: op.IdempotencyOptional}, h.login)

	op.Register(api, "identity", huma.Operation{
		OperationID: "deleteCurrentSession", Method: http.MethodDelete, Path: "/auth/sessions/current", DefaultStatus: http.StatusNoContent,
		Summary: "Sign out", Description: "Revokes the session of this request and clears the cookie.",
	}, op.Meta{Action: string(authz.IdentitySessionDeleteCurrent), Surface: op.SurfaceSelf}, h.logout)

	op.Register(api, "identity", huma.Operation{
		OperationID: "listMySessions", Method: http.MethodGet, Path: "/me/sessions",
		Summary: "List my sessions", Description: "Live sessions only, newest first. IP addresses and user agents are not returned.",
	}, op.Meta{Action: string(authz.IdentitySessionListOwn), Surface: op.SurfaceSelf}, h.listSessions)

	op.Register(api, "identity", huma.Operation{
		OperationID: "revokeMySession", Method: http.MethodPost, Path: "/me/sessions/{session_id}/revoke", DefaultStatus: http.StatusNoContent,
		Summary: "Revoke one of my sessions",
		Description: "reauth is the proof (password, or totp_code on a TOTP account), checked before the session is looked up. " +
			"Another user's session and an unknown one are 404. The account's other sessions stay open and the current one keeps " +
			"its credential; the ID of the current one ends it without clearing its cookie (deleteCurrentSession signs out and " +
			"takes no proof). A session that has ended already: 204 as well.",
	}, op.Meta{Action: string(authz.IdentitySessionRevokeOwn), Surface: op.SurfaceSelf, Reauth: true, RateLimit: op.RateReauth,
		Idempotency: op.IdempotencyOptional}, h.revokeSession)

	op.Register(api, "identity", huma.Operation{
		OperationID: "revokeMyOtherSessions", Method: http.MethodPost, Path: "/me/sessions/revoke-others", DefaultStatus: http.StatusNoContent,
		Summary: "Revoke all my other sessions",
		Description: "reauth is the proof (password, or totp_code on a TOTP account). Every session of the account but the " +
			"current one closes, whatever client opened it; the current one keeps its credential. Nothing left to close: 204 " +
			"as well.",
	}, op.Meta{Action: string(authz.IdentitySessionRevokeOthers), Surface: op.SurfaceSelf, Reauth: true, RateLimit: op.RateReauth,
		Idempotency: op.IdempotencyOptional}, h.revokeOtherSessions)

	op.Register(api, "identity", huma.Operation{
		OperationID: "confirmEmail", Method: http.MethodPost, Path: "/auth/email-verifications/confirm", DefaultStatus: http.StatusNoContent,
		Summary: "Verify an e-mail address",
		Description: "Single use; an unknown, used or expired token is 422 identity.invalid_token. Only the general limits " +
			"of every anonymous request apply (BE-263): the token's 256 random bits are the guard against guessing. When the " +
			"address was registered again meanwhile, the password of the form is gone: the answer is the same 204 and an e-mail " +
			"with the link that sets the password follows (confirmPasswordReset; BE-269).",
	}, op.Meta{Action: string(authz.IdentityEmailVerify), Surface: op.SurfacePublic,
		Idempotency: op.IdempotencyOptional}, h.confirmEmail)

	op.Register(api, "identity", huma.Operation{
		OperationID: "resendEmailVerification", Method: http.MethodPost, Path: "/auth/email-verifications/resend", DefaultStatus: http.StatusAccepted,
		Summary: "Send the verification e-mail again",
		Description: "Always 202 (no account enumeration). No limit of its own per network address, only the general ones of " +
			"every anonymous request (BE-263); at most 3 per hour per e-mail address, known or not (429 with Retry-After). " +
			"An account that has no password yet (registerAccount, confirmEmail) gets the link that sets it instead (BE-268). Past the address check and the rate limits, every answer takes at least 0.5 s (BE-200).",
	}, op.Meta{Action: string(authz.IdentityEmailResendVerification), Surface: op.SurfacePublic,
		Idempotency: op.IdempotencyOptional}, h.resend)

	op.Register(api, "identity", huma.Operation{
		OperationID: "requestPasswordReset", Method: http.MethodPost, Path: "/auth/password-resets", DefaultStatus: http.StatusAccepted,
		Summary: "Request a password reset",
		Description: "Always 202 (no account enumeration). channel email (default): a link valid for 30 minutes. channel sms " +
			"(BE-172, BE-186): a 6-digit code by SMS (10 minutes; verifyPasswordResetSmsCode, then completePasswordResetSms, " +
			"BE-240) when the account's holder turned this on at least seven days ago (enableSmsPasswordReset; off by " +
			"default), the account has a verified number, " +
			"its SMS second step is off, it holds no org or platform role and the SMS limits, the platform's SMS budget and " +
			"the account's daily ceiling allow it; otherwise the e-mail link, with the same answer. Past the address " +
			"check and the rate limits, every answer takes at least 0.5 s (BE-195).",
	}, op.Meta{Action: string(authz.IdentityPasswordResetRequest), Surface: op.SurfacePublic, RateLimit: op.RateAuthPasswordReset,
		Idempotency: op.IdempotencyOptional}, h.resetRequest)

	op.Register(api, "identity", huma.Operation{
		OperationID: "confirmPasswordReset", Method: http.MethodPost, Path: "/auth/password-resets/confirm", DefaultStatus: http.StatusNoContent,
		Summary: "Set a new password with a reset token",
		Description: "Every session of the account is closed. " + resetProofsClose + " It also finishes a sign-up whose address " +
			"was registered more than once (registerAccount). An account this opens may have been registered by somebody else: " +
			"its optional consents are withdrawn, and getMe asks for the terms of use and a student's birth date again and " +
			"answers signup_details_unconfirmed (BE-269). Single use; an unknown, used or expired token is 422 " +
			"identity.invalid_token. Only the general limits of every anonymous request apply (BE-268): the token's 256 " +
			"random bits are the guard against guessing.",
	}, op.Meta{Action: string(authz.IdentityPasswordReset), Surface: op.SurfacePublic,
		Idempotency: op.IdempotencyOptional}, h.resetConfirm)

	op.Register(api, "identity", huma.Operation{
		OperationID: "changeMyPassword", Method: http.MethodPost, Path: "/me/password", DefaultStatus: http.StatusNoContent,
		Summary: "Change my password",
		Description: "current_password is the re-authentication proof (MFA accounts add reauth.totp_code): missing → 403 " +
			"identity.reauth_required, wrong → 403 identity.reauth_failed. " + phoneCodeRule + " " + renewedSessionDoc + " " +
			resetProofsClose,
	}, op.Meta{Action: string(authz.IdentityPasswordChange), Surface: op.SurfaceSelf, Reauth: true, RateLimit: op.RateReauth,
		Idempotency: op.IdempotencyOptional}, h.changePassword)

	op.Register(api, "identity", huma.Operation{
		OperationID: "requestEmailChange", Method: http.MethodPost, Path: "/me/email-change", DefaultStatus: http.StatusAccepted,
		Summary: "Change my e-mail address",
		Description: "A confirmation link goes to the new address, a notice to the current one. The answer, its time (at " +
			"least 0.5 s past the proof) and the notice are the same when another account has the address; that one gets no " +
			"link. A new request or a new password ends an unconfirmed change, and so does a second step that goes on or " +
			"is replaced (another authenticator, another number under the SMS step): ask for it again. " + phoneCodeRule +
			" confirmEmailChange takes none.",
	}, op.Meta{Action: string(authz.IdentityEmailChangeRequest), Surface: op.SurfaceSelf, Reauth: true, RateLimit: op.RateReauth,
		Idempotency: op.IdempotencyOptional}, h.emailChange)

	op.Register(api, "identity", huma.Operation{
		OperationID: "confirmEmailChange", Method: http.MethodPost, Path: "/auth/email-change/confirm", DefaultStatus: http.StatusNoContent,
		Summary:     "Confirm a new e-mail address",
		Description: "The new address replaces the current one. " + resetProofsClose,
	}, op.Meta{Action: string(authz.IdentityEmailChangeConfirm), Surface: op.SurfacePublic, RateLimit: op.RateTokenConfirm,
		Idempotency: op.IdempotencyOptional}, h.confirmEmailChange)

	op.Register(api, "identity", huma.Operation{
		OperationID: "getMe", Method: http.MethodGet, Path: "/me",
		Summary: "My account", Description: "capabilities and mfa_required_by_role are menu hints, not authorization decisions.",
	}, op.Meta{Action: string(authz.IdentityAccountReadOwn), Surface: op.SurfaceSelf}, h.getMe)

	op.Register(api, "identity", huma.Operation{
		OperationID: "updateMe", Method: http.MethodPatch, Path: "/me",
		Summary: "Update my name, language, birth date or signup persona",
		Description: "birth_date is set once: accepted while the account has none (a student without one sees " +
			"birth_date_required in getMe and is protected as a minor until then); the stored date again changes " +
			"nothing, another one is 409 identity.birth_date_locked (a correction goes through support). signup_persona is " +
			"accepted while getMe answers signup_details_unconfirmed; another one on any other account is 409 " +
			"identity.signup_persona_locked. The terms of use of the new persona then apply (terms.acceptance_required). " +
			"confirm_signup_details ends signup_details_unconfirmed.",
	}, op.Meta{Action: string(authz.IdentityAccountUpdateOwn), Surface: op.SurfaceSelf}, h.updateMe)

	op.Register(api, "identity", huma.Operation{
		OperationID: "acceptTerms", Method: http.MethodPost, Path: "/me/terms-acceptances",
		Summary: "Accept the current terms of use",
		Description: "When getMe answers terms.acceptance_required (a new version was published), the client shows the current " +
			"terms and sends their notice_version_id here. Anything but the current terms of use of the caller's audience is " +
			"422 consent.terms_not_current. Accepting a version again changes nothing (same answer, so a retry is safe).",
	}, op.Meta{Action: string(authz.IdentityAccountUpdateOwn), Surface: op.SurfaceSelf,
		Idempotency: op.IdempotencyOptional}, h.acceptTerms)

	registerMFAAndAdmin(api, h)
	registerEdu(api, h)
	registerPhone(api, h)
}

// replacedSessionDoc describes the sign-in's replacement of the session its
// request carried in the operations that open a session (BE-302).
const replacedSessionDoc = "A request that carries a session (the cookie of a web sign-in, the bearer token of a mobile one) " +
	"closes it when the new session opens, whichever account it belongs to: the client stores the new credential in its " +
	"place. A refused sign-in and the first of two steps close nothing."

type handler struct{ svc Service }

func clientKind(s string) ClientKind {
	if s == string(ClientMobile) {
		return ClientMobile
	}
	return ClientWeb
}

// sessionCookie returns the Set-Cookie value of a web session (04 §1.5).
func sessionCookie(value string, expires time.Time, maxAge int) string {
	c := http.Cookie{ //nolint:gosec // Secure, HttpOnly and SameSite=Lax are set (04 §1.5); Lax keeps e-mail links working
		Name: httpx.SessionCookieName, Value: value, Path: "/", Secure: true, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, MaxAge: maxAge,
	}
	if !expires.IsZero() {
		c.Expires = expires
	}
	return c.String()
}

type acceptedOutput struct {
	Body struct{}
}

// ---- registerAccount

type consentGrantBody struct {
	PurposeCode     string `json:"purpose_code" pattern:"^[a-z][a-z0-9_]{2,40}$"`
	NoticeVersionID string `json:"notice_version_id" format:"uuid" doc:"The consent text shown"`
	TextSHA256      string `json:"text_sha256" pattern:"^[0-9a-f]{64}$" doc:"body_sha256 of that text"`
}

type registerInput struct {
	Client string `header:"X-Koro-Client" enum:"web,mobile" doc:"Client kind (consent channel); default web"`
	Body   struct {
		Email                  emailText          `json:"email"`
		Password               passwordText       `json:"password"`
		FirstName              nameText           `json:"first_name"`
		LastName               nameText           `json:"last_name"`
		BirthDate              string             `json:"birth_date,omitempty" format:"date" doc:"YYYY-MM-DD; required for students (age gate)"`
		SignupPersona          string             `json:"signup_persona" enum:"student,company,university,club"`
		Locale                 string             `json:"locale" enum:"tr-TR,en-US"`
		PrivacyNoticeVersionID string             `json:"privacy_notice_version_id" format:"uuid" doc:"The privacy notice shown on the page"`
		TermsNoticeVersionID   string             `json:"terms_notice_version_id" format:"uuid" doc:"The terms of use accepted (mandatory box)"`
		Consents               []consentGrantBody `json:"consents,omitempty" maxItems:"10" doc:"Optional consents, one per purpose (unticked by default)"`
	}
}

func (h handler) register(ctx context.Context, in *registerInput) (*acceptedOutput, error) {
	r := Registration{
		Email: string(in.Body.Email), Password: string(in.Body.Password), FirstName: string(in.Body.FirstName), LastName: string(in.Body.LastName),
		Persona: Persona(in.Body.SignupPersona), Locale: in.Body.Locale, Client: clientKind(in.Client),
	}
	birth, err := parseBirthDate(in.Body.BirthDate)
	if err != nil {
		return nil, err
	}
	r.BirthDate = birth
	id, err := uuid.Parse(in.Body.PrivacyNoticeVersionID)
	if err != nil {
		return nil, problem.Field("body.privacy_notice_version_id", "must be a UUID")
	}
	r.PrivacyNoticeID = id
	if r.TermsNoticeID, err = uuid.Parse(in.Body.TermsNoticeVersionID); err != nil {
		return nil, problem.Field("body.terms_notice_version_id", "must be a UUID")
	}
	for _, c := range in.Body.Consents {
		nid, err := uuid.Parse(c.NoticeVersionID)
		if err != nil {
			return nil, problem.Field("body.consents.notice_version_id", "must be a UUID")
		}
		sum, err := hex.DecodeString(c.TextSHA256)
		if err != nil {
			return nil, problem.Field("body.consents.text_sha256", "must be hex")
		}
		r.Consents = append(r.Consents, ConsentGrant{Purpose: consent.Purpose(c.PurposeCode), NoticeVersionID: nid, TextSHA256: sum})
	}
	if err := h.svc.Register(ctx, authz.ActorOrAnonymous(ctx), r); err != nil {
		return nil, err
	}
	return &acceptedOutput{}, nil
}

// ---- createSession

type loginInput struct {
	Client string `header:"X-Koro-Client" enum:"web,mobile" doc:"web (default): cookie; mobile: bearer token in the body"`
	Body   struct {
		Email       string `json:"email" maxLength:"320"`
		Password    string `json:"password" minLength:"1" maxLength:"1024"`
		DeviceLabel string `json:"device_label,omitempty" maxLength:"100" doc:"Shown in the session list"`
	}
}

type loginOutput struct {
	SetCookie string `header:"Set-Cookie"`
	Body      SessionDTO
}

func (h handler) login(ctx context.Context, in *loginInput) (*loginOutput, error) {
	res, err := h.svc.CreateSession(ctx, authz.ActorOrAnonymous(ctx), Login{
		Email: in.Body.Email, Password: in.Body.Password, Client: clientKind(in.Client), DeviceLabel: in.Body.DeviceLabel,
	})
	if err != nil {
		return nil, err
	}
	if res.MFARequired {
		ch := res.Challenge
		exp := ch.ExpiresAt
		return &loginOutput{Body: SessionDTO{MFARequired: true, ChallengeID: ch.ID, ExpiresAt: &exp,
			MFAMethods: ch.Methods, PhoneHint: ch.PhoneHint}}, nil
	}
	return sessionOutput(res), nil
}

// ---- deleteCurrentSession

type cookieOutput struct {
	SetCookie string `header:"Set-Cookie"`
}

// HeaderSessionToken carries the new token of a mobile session that an
// operation renewed (SessionRenewal). A web session gets the cookie. The
// token goes in a header, as the cookie does, so the operations keep their
// status and body.
const HeaderSessionToken = "X-Koro-Session-Token" //nolint:gosec // G101: a header name

// RenewedSessionHeaders are the response headers of an operation that may
// renew the caller's session; absent when it did not. Exported for huma,
// which skips embedded fields of unexported types.
type RenewedSessionHeaders struct {
	SetCookie    string `header:"Set-Cookie" doc:"The new cookie of a web session"`
	SessionToken string `header:"X-Koro-Session-Token" doc:"The new bearer token of a mobile session: store it before the next request, the old one stopped working"`
}

type renewedOutput struct {
	RenewedSessionHeaders
}

func renewedHeaders(r SessionRenewal) RenewedSessionHeaders {
	switch {
	case r.Token == "":
		return RenewedSessionHeaders{}
	case r.Client == ClientMobile:
		return RenewedSessionHeaders{SessionToken: r.Token}
	}
	return RenewedSessionHeaders{SetCookie: sessionCookie(r.Token, r.AbsoluteExpiresAt, int(r.AbsoluteExpiresAt.Sub(r.RenewedAt).Seconds()))}
}

// newCredentialDoc describes RenewedSessionHeaders; renewedSessionDoc is the
// text of the operations that close the other sessions too (BE-302).
const (
	newCredentialDoc = "the current one goes on with a new credential: the " +
		"cookie for web clients, the X-Koro-Session-Token response header for mobile ones (store it before the next request; " +
		"the credential of this request stops working)."
	renewedSessionDoc = "Every other session of the account closes, and " + newCredentialDoc
)

// logout ends the session and expires its cookie. It sends no
// Clear-Site-Data (BE-312): the API shares its origin with the web app, so
// "cookies" and "storage" would also drop the theme, the language and the
// service worker, and "cache" can hold the answer back for seconds while
// these answers are no-store anyway. The web app removes its own session
// data, which it must also do when no answer arrives.
func (h handler) logout(ctx context.Context, _ *struct{}) (*cookieOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.svc.DeleteCurrentSession(ctx, a); err != nil {
		return nil, err
	}
	return &cookieOutput{SetCookie: sessionCookie("", time.Time{}, -1)}, nil
}

// ---- listMySessions

type listSessionsInput struct {
	page.Params
}

type listSessionsOutput struct {
	Body MySessionList
}

const sessionSort = "id_desc"

func (h handler) listSessions(ctx context.Context, in *listSessionsInput) (*listSessionsOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	fp := page.Fingerprint("listMySessions")
	c, err := page.Decode(in.Cursor, sessionSort, fp, 1)
	if err != nil {
		return nil, err
	}
	q := SessionQuery{Limit: in.Limit}
	if c != nil {
		id, err := c.UUID(0)
		if err != nil {
			return nil, err
		}
		q.After = &id
	}
	p, err := h.svc.ListMySessions(ctx, a, q)
	if err != nil {
		return nil, err
	}
	out := &listSessionsOutput{Body: MySessionList{Items: make([]MySessionDTO, len(p.Items))}}
	for i, s := range p.Items {
		out.Body.Items[i] = MySessionDTO{
			SessionID: s.ID.String(), ClientKind: string(s.ClientKind), DeviceLabel: s.DeviceLabel,
			CreatedAt: s.CreatedAt, LastSeenAt: s.LastSeenAt, Current: s.ID == p.Current,
		}
	}
	if p.More && len(p.Items) > 0 {
		out.Body.NextCursor = page.Next(sessionSort, fp, page.UUIDVal(p.Items[len(p.Items)-1].ID))
	}
	return out, nil
}

// ---- revokeMySession

type revokeSessionInput struct {
	SessionID string `path:"session_id" doc:"Session ID (an unknown or malformed ID is 404)"`
	Body      ReauthOnlyInputBody
}

func (h handler) revokeSession(ctx context.Context, in *revokeSessionInput) (*struct{}, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	id, err := uuid.Parse(in.SessionID)
	if err != nil {
		return nil, ErrNotFound
	}
	return nil, h.svc.RevokeMySession(ctx, a, id, reauthProof(in.Body.Reauth))
}

// ---- revokeMyOtherSessions

func (h handler) revokeOtherSessions(ctx context.Context, in *reauthOnlyInput) (*struct{}, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	return nil, h.svc.RevokeMyOtherSessions(ctx, a, reauthProof(in.Body.Reauth))
}

// ---- token confirmations

type tokenInput struct {
	Body struct {
		Token string `json:"token" minLength:"1" maxLength:"128" doc:"The token from the e-mail link"`
	}
}

func (h handler) confirmEmail(ctx context.Context, in *tokenInput) (*struct{}, error) {
	return nil, h.svc.ConfirmEmail(ctx, authz.ActorOrAnonymous(ctx), in.Body.Token)
}

func (h handler) confirmEmailChange(ctx context.Context, in *tokenInput) (*struct{}, error) {
	return nil, h.svc.ConfirmEmailChange(ctx, authz.ActorOrAnonymous(ctx), in.Body.Token)
}

type emailInput struct {
	Body struct {
		Email emailText `json:"email"`
	}
}

func (h handler) resend(ctx context.Context, in *emailInput) (*acceptedOutput, error) {
	if err := h.svc.ResendVerification(ctx, authz.ActorOrAnonymous(ctx), string(in.Body.Email)); err != nil {
		return nil, err
	}
	return &acceptedOutput{}, nil
}

type resetRequestInput struct {
	Body struct {
		Email   emailText `json:"email"`
		Channel string    `json:"channel,omitempty" enum:"email,sms" default:"email" doc:"sms: a code by SMS when the account's holder turned this on and the account may reset by SMS; otherwise the e-mail link"`
	}
}

func (h handler) resetRequest(ctx context.Context, in *resetRequestInput) (*acceptedOutput, error) {
	a := authz.ActorOrAnonymous(ctx)
	var err error
	if in.Body.Channel == "sms" {
		err = h.svc.RequestPasswordResetSMS(ctx, a, string(in.Body.Email))
	} else {
		err = h.svc.RequestPasswordReset(ctx, a, string(in.Body.Email))
	}
	if err != nil {
		return nil, err
	}
	return &acceptedOutput{}, nil
}

type resetConfirmInput struct {
	Body struct {
		Token       string       `json:"token" minLength:"1" maxLength:"128"`
		NewPassword passwordText `json:"new_password"`
	}
}

func (h handler) resetConfirm(ctx context.Context, in *resetConfirmInput) (*struct{}, error) {
	return nil, h.svc.ConfirmPasswordReset(ctx, authz.ActorOrAnonymous(ctx), in.Body.Token, string(in.Body.NewPassword))
}

// ---- changeMyPassword

type changePasswordInput struct {
	Body struct {
		CurrentPassword string             `json:"current_password,omitempty" maxLength:"1024" doc:"Re-authentication proof (03 §6.2)"`
		NewPassword     passwordText       `json:"new_password"`
		Reauth          *consent.ReauthDTO `json:"reauth,omitempty" doc:"MFA accounts: reauth.totp_code"`
		PhoneCode       string             `json:"phone_code,omitempty" maxLength:"16" doc:"The code of sendPhoneChangeCode, while the SMS second step is on and the proof is the password"`
	}
}

func (h handler) changePassword(ctx context.Context, in *changePasswordInput) (*renewedOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	renewed, err := h.svc.ChangePassword(ctx, a, PasswordChange{
		CurrentPassword: in.Body.CurrentPassword, NewPassword: string(in.Body.NewPassword), TOTPCode: reauthProof(in.Body.Reauth).TOTPCode,
		PhoneCode: in.Body.PhoneCode,
	})
	if err != nil {
		return nil, err
	}
	return &renewedOutput{renewedHeaders(renewed)}, nil
}

// ---- requestEmailChange

type emailChangeInput struct {
	Body struct {
		NewEmail  emailText          `json:"new_email"`
		Reauth    *consent.ReauthDTO `json:"reauth,omitempty" doc:"Re-authentication proof (03 §6.2)"`
		PhoneCode string             `json:"phone_code,omitempty" maxLength:"16" doc:"The code of sendPhoneChangeCode, while the SMS second step is on and the proof is the password"`
	}
}

func (h handler) emailChange(ctx context.Context, in *emailChangeInput) (*acceptedOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.svc.RequestEmailChange(ctx, a, string(in.Body.NewEmail), reauthProof(in.Body.Reauth), in.Body.PhoneCode); err != nil {
		return nil, err
	}
	return &acceptedOutput{}, nil
}

// parseBirthDate reads an optional body.birth_date ("" = absent).
func parseBirthDate(raw string) (*civil.Date, error) {
	if raw == "" {
		return nil, nil
	}
	d, err := civil.Parse(raw)
	if err != nil {
		return nil, problem.Field("body.birth_date", "must be YYYY-MM-DD")
	}
	return &d, nil
}

// ---- getMe / updateMe

type meOutput struct {
	Body MeDTO
}

func (h handler) getMe(ctx context.Context, _ *struct{}) (*meOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	m, err := h.svc.Me(ctx, a)
	if err != nil {
		return nil, err
	}
	return &meOutput{Body: toMeDTO(m)}, nil
}

type updateMeInput struct {
	Body struct {
		FirstName *nameText `json:"first_name,omitempty"`
		LastName  *nameText `json:"last_name,omitempty"`
		Locale    *string   `json:"locale,omitempty" enum:"tr-TR,en-US"`
		BirthDate string    `json:"birth_date,omitempty" format:"date" doc:"YYYY-MM-DD; set once: only while the account has none (getMe birth_date_required), another date than the stored one is 409 identity.birth_date_locked"`

		SignupPersona  *string `json:"signup_persona,omitempty" enum:"student,company,university,club" doc:"Only while getMe answers signup_details_unconfirmed; another one than the stored one is 409 identity.signup_persona_locked otherwise"`
		ConfirmDetails bool    `json:"confirm_signup_details,omitempty" doc:"true: the caller confirms the names and the signup_persona as they are after this update; it ends getMe signup_details_unconfirmed and fixes signup_persona (no effect on any other account)"`
	}
}

func (h handler) updateMe(ctx context.Context, in *updateMeInput) (*meOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	birth, err := parseBirthDate(in.Body.BirthDate)
	if err != nil {
		return nil, err
	}
	m, err := h.svc.UpdateMe(ctx, a, MePatch{FirstName: (*string)(in.Body.FirstName), LastName: (*string)(in.Body.LastName),
		Locale: in.Body.Locale, BirthDate: birth, Persona: (*Persona)(in.Body.SignupPersona), ConfirmDetails: in.Body.ConfirmDetails})
	if err != nil {
		return nil, err
	}
	return &meOutput{Body: toMeDTO(m)}, nil
}

// ---- acceptTerms

type acceptTermsInput struct {
	Client string `header:"X-Koro-Client" enum:"web,mobile" doc:"Client kind (acceptance channel); default web"`
	Body   struct {
		NoticeVersionID string `json:"notice_version_id" format:"uuid" doc:"The terms of use version shown and accepted"`
	}
}

type termsOutput struct {
	Body TermsDTO
}

func (h handler) acceptTerms(ctx context.Context, in *acceptTermsInput) (*termsOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	id, err := uuid.Parse(in.Body.NoticeVersionID)
	if err != nil {
		return nil, problem.Field("body.notice_version_id", "must be a UUID")
	}
	st, err := h.svc.AcceptTerms(ctx, a, TermsAcceptanceInput{NoticeVersionID: id, Client: clientKind(in.Client)})
	if err != nil {
		return nil, err
	}
	return &termsOutput{Body: toTermsDTO(st)}, nil
}
