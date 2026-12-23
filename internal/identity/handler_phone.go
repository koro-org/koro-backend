package identity

import (
	"context"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"koro/internal/authz"
	"koro/internal/consent"
	"koro/internal/platform/httpx/op"
)

// phoneCodeDoc is the rule of phone_code (checkChangeCode) in the
// descriptions of the operations that take it; phoneCodeRule is the one of an
// operation whose proof may be a TOTP code.
const (
	phoneCodeDoc = "While the SMS second step is on and the proof is the password, phone_code must carry the code of " +
		"sendPhoneChangeCode (403 identity.phone_code_required without it; 422 identity.invalid_sms_code for a wrong, used " +
		"or expired one, counted towards the account lockout). The code stays usable when the call fails for another reason."
	phoneCodeRule = phoneCodeDoc + " A totp_code proof needs no phone_code."
)

// registerPhone adds the BE-172, BE-186 and BE-240 operations: the caller's
// phone number, the SMS second step of sign-in and the password reset by SMS.
func registerPhone(api huma.API, h handler) {
	op.Register(api, "identity", huma.Operation{
		OperationID: "sendPhoneChangeCode", Method: http.MethodPost, Path: "/me/phone/change-code", DefaultStatus: http.StatusAccepted,
		Summary: "Send a code to my current number",
		Description: "reauth is the proof. A 6-digit code goes by SMS to the account's number (valid 10 minutes); " +
			"startPhoneVerification, removeMyPhone, disableSmsMfa, confirmTotp, changeMyPassword and requestEmailChange take " +
			"it as phone_code while the SMS second step is on, once and from the session that asked for it. " +
			"409 identity.phone_not_verified without a number; 409 identity.phone_code_not_required when the step is off or " +
			"the proof is a totp_code. Without the phone, an admin's MFA reset turns the step off. Sends are limited (429); " +
			"503 identity.sms_unavailable without an SMS provider or while the platform's SMS budget is spent (with Retry-After).",
	}, op.Meta{Action: string(authz.IdentityPhoneChange), Surface: op.SurfaceSelf, Reauth: true, RateLimit: op.RateReauth,
		Idempotency: op.IdempotencyOptional}, h.sendPhoneChangeCode)

	op.Register(api, "identity", huma.Operation{
		OperationID: "startPhoneVerification", Method: http.MethodPost, Path: "/me/phone", DefaultStatus: http.StatusAccepted,
		Summary: "Add or change my mobile number",
		Description: "reauth is the proof (password, or totp_code on a TOTP account). A 6-digit code goes by SMS to the " +
			"Turkish mobile number (valid 10 minutes); confirmPhoneVerification makes it the account's. The answer is the " +
			"same whether or not another account holds the number (only its holder learns that, at confirmation). " +
			"422 identity.invalid_phone for anything but +90 5XX XXX XX XX; 503 identity.sms_unavailable without an SMS " +
			"provider or while the platform's SMS budget is spent (with Retry-After). Sends are limited per number and " +
			"purpose, account and address, and per day to a number the account does not hold (429). " + phoneCodeRule,
	}, op.Meta{Action: string(authz.IdentityPhoneChange), Surface: op.SurfaceSelf, Reauth: true, RateLimit: op.RateReauth,
		Idempotency: op.IdempotencyOptional}, h.startPhone)

	op.Register(api, "identity", huma.Operation{
		OperationID: "confirmPhoneVerification", Method: http.MethodPost, Path: "/me/phone/confirm",
		Summary: "Confirm my mobile number with the SMS code",
		Description: "The code of startPhoneVerification (single use, five tries). A wrong, used or expired code is 422 " +
			"identity.invalid_sms_code; a number another account verified meanwhile is 409 identity.phone_taken. The " +
			"number replaces an earlier one; the SMS second step stays as it was, the open codes of the earlier number " +
			"close and the password reset by SMS turns off. A security notice goes by e-mail. When the number replaces another " +
			"one while the SMS second step is on: " + renewedSessionDoc,
	}, op.Meta{Action: string(authz.IdentityPhoneVerify), Surface: op.SurfaceSelf, RateLimit: op.RateReauth,
		Idempotency: op.IdempotencyOptional}, h.confirmPhone)

	op.Register(api, "identity", huma.Operation{
		OperationID: "removeMyPhone", Method: http.MethodPost, Path: "/me/phone/remove", DefaultStatus: http.StatusNoContent,
		Summary: "Remove my mobile number",
		Description: "reauth is the proof. The number goes, and with it the SMS second step and the password reset by SMS. " +
			"409 identity.phone_not_verified without a number. " + phoneCodeRule + " When the SMS second step was on: " + renewedSessionDoc,
	}, op.Meta{Action: string(authz.IdentityPhoneChange), Surface: op.SurfaceSelf, Reauth: true, RateLimit: op.RateReauth,
		Idempotency: op.IdempotencyOptional}, h.removePhone)

	op.Register(api, "identity", huma.Operation{
		OperationID: "enableSmsMfa", Method: http.MethodPost, Path: "/me/mfa/sms", DefaultStatus: http.StatusNoContent,
		Summary: "Turn the SMS second step on",
		Description: "reauth is the proof. Sign-ins then ask for a code sent by SMS to the verified number (next to TOTP " +
			"when that is on too). An SMS sign-in never makes the session MFA-verified. Holders of a role that requires " +
			"MFA (platform roles, university_rep, company_admin/owner) get 409 identity.sms_mfa_not_allowed: TOTP only. " +
			"409 identity.phone_not_verified without a number. Turning it on turns the password reset by SMS off. Already " +
			"on: 204, nothing changes. " + renewedSessionDoc,
	}, op.Meta{Action: string(authz.IdentitySmsMfaEnable), Surface: op.SurfaceSelf, Reauth: true, RateLimit: op.RateReauth,
		Idempotency: op.IdempotencyOptional}, h.enableSMSMFA)

	op.Register(api, "identity", huma.Operation{
		OperationID: "disableSmsMfa", Method: http.MethodPost, Path: "/me/mfa/sms/disable", DefaultStatus: http.StatusNoContent,
		Summary:     "Turn the SMS second step off",
		Description: "reauth is the proof. The number stays. Already off: 204, nothing changes. " + phoneCodeRule + " " + renewedSessionDoc,
	}, op.Meta{Action: string(authz.IdentitySmsMfaDisable), Surface: op.SurfaceSelf, Reauth: true, RateLimit: op.RateReauth,
		Idempotency: op.IdempotencyOptional}, h.disableSMSMFA)

	op.Register(api, "identity", huma.Operation{
		OperationID: "enableSmsPasswordReset", Method: http.MethodPost, Path: "/me/phone/sms-reset", DefaultStatus: http.StatusNoContent,
		Summary: "Turn the password reset by SMS on",
		Description: "reauth is the proof. Off by default; e-mail stays the standard way. From seven days later " +
			"requestPasswordReset with channel sms may send a code to the verified number. 409 identity.phone_not_verified " +
			"without a number; 409 identity.sms_reset_not_allowed for a holder of an org or platform role or with the SMS " +
			"second step on (both before the proof). It turns off by itself when the number changes, the SMS second step goes " +
			"on, a role arrives or an admin resets the account's MFA. A security notice goes by e-mail. Already on: 204, " +
			"nothing changes (the wait does not restart). 503 identity.sms_unavailable without an SMS provider.",
	}, op.Meta{Action: string(authz.IdentitySmsResetEnable), Surface: op.SurfaceSelf, Reauth: true, RateLimit: op.RateReauth,
		Idempotency: op.IdempotencyOptional}, h.enableSMSReset)

	op.Register(api, "identity", huma.Operation{
		OperationID: "disableSmsPasswordReset", Method: http.MethodPost, Path: "/me/phone/sms-reset/disable", DefaultStatus: http.StatusNoContent,
		Summary: "Turn the password reset by SMS off",
		Description: "reauth is the proof. The reset goes by e-mail again and an open reset code closes; the number stays. A " +
			"security notice goes by e-mail. Already off: 204, nothing changes.",
	}, op.Meta{Action: string(authz.IdentitySmsResetDisable), Surface: op.SurfaceSelf, Reauth: true, RateLimit: op.RateReauth,
		Idempotency: op.IdempotencyOptional}, h.disableSMSReset)

	op.Register(api, "identity", huma.Operation{
		OperationID: "sendMfaLoginSms", Method: http.MethodPost, Path: "/auth/sessions/mfa/sms", DefaultStatus: http.StatusAccepted,
		Summary: "Send the SMS code of an MFA sign-in",
		Description: "For a challenge of createSession whose mfa_methods include sms: a 6-digit code goes to the " +
			"account's number (valid 5 minutes, never past the challenge); completeMfaLogin takes it as sms_code. An " +
			"unknown or expired challenge, or an account without the SMS second step, is 401 identity.mfa_login_failed " +
			"(the challenge stays usable). At most three codes per challenge, within the SMS send limits (429). 503 " +
			"identity.sms_unavailable without an SMS provider or while the platform's SMS budget is spent (with Retry-After).",
	}, op.Meta{Action: string(authz.IdentitySessionCreate), Surface: op.SurfacePublic, RateLimit: op.RateAuthLogin,
		Idempotency: op.IdempotencyOptional}, h.sendMFALoginSMS)

	const smsCodeRefusals = "A wrong, used or expired code, an unknown address, an account that may no longer reset by SMS " +
		"(the holder's choice turned off, the number changed, a role arrived) and one above the daily ceiling of tries all " +
		"answer 422 identity.invalid_sms_code."

	op.Register(api, "identity", huma.Operation{
		OperationID: "confirmPasswordResetSms", Method: http.MethodPost, Path: "/auth/password-resets/sms/confirm",
		DefaultStatus: http.StatusNoContent, Deprecated: true,
		Summary: "Set a new password with an SMS code (deprecated: verifyPasswordResetSmsCode, completePasswordResetSms)",
		Description: "Deprecated (BE-240): the reset by SMS goes in two steps, verifyPasswordResetSmsCode (address and " +
			"code → reset_token) then completePasswordResetSms (reset_token and new password); this single step stays " +
			"for the clients that use it, with the same code, tries and limits. The code of requestPasswordReset with " +
			"channel sms. " + smsCodeRefusals + " Every session of the account is closed. " + resetProofsClose + " Past the " +
			"address check, every answer takes at least 0.5 s (BE-195).",
	}, op.Meta{Action: string(authz.IdentityPasswordReset), Surface: op.SurfacePublic, RateLimit: op.RateAuthPasswordReset,
		Idempotency: op.IdempotencyOptional}, h.resetConfirmSMS)

	op.Register(api, "identity", huma.Operation{
		OperationID: "verifyPasswordResetSmsCode", Method: http.MethodPost, Path: "/auth/password-resets/sms/verify",
		Summary: "Verify the SMS code of a password reset",
		Description: "The first step of the password reset by SMS (BE-240): the code of requestPasswordReset with " +
			"channel sms. The right code is spent and the answer carries reset_token, which sets the new password once " +
			"with completePasswordResetSms until expires_at (10 minutes); a newer token replaces it. " + smsCodeRefusals +
			" A wrong code counts towards the code's five tries, the account's daily ceiling and the rate limit of " +
			"the password resets, as with confirmPasswordResetSms. Past the address check, every answer takes at least " +
			"0.5 s (BE-195).",
	}, op.Meta{Action: string(authz.IdentityPasswordReset), Surface: op.SurfacePublic, RateLimit: op.RateAuthPasswordReset,
		Idempotency: op.IdempotencyOptional}, h.resetVerifySMS)

	op.Register(api, "identity", huma.Operation{
		OperationID: "completePasswordResetSms", Method: http.MethodPost, Path: "/auth/password-resets/sms/complete",
		DefaultStatus: http.StatusNoContent,
		Summary:       "Set a new password with a verified SMS code",
		Description: "The second step of the password reset by SMS (BE-240): reset_token of verifyPasswordResetSmsCode " +
			"and the new password. An unknown, used or expired token, and one whose account may no longer reset by SMS " +
			"(the holder's choice turned off, the number changed, a role arrived) or whose password changed meanwhile, " +
			"are 422 identity.invalid_token. A password the policy refuses (422) leaves the token usable until it " +
			"expires. Every session of the account is closed. " + resetProofsClose,
	}, op.Meta{Action: string(authz.IdentityPasswordReset), Surface: op.SurfacePublic, RateLimit: op.RateTokenConfirm,
		Idempotency: op.IdempotencyOptional}, h.resetCompleteSMS)
}

// SMSCodeSentDTO answers an operation that sent a code by SMS.
type SMSCodeSentDTO struct {
	ExpiresAt time.Time `json:"expires_at" doc:"When the code stops working"`
	PhoneHint string    `json:"phone_hint" doc:"The number the code went to, masked (last two digits)"`
}

// PhoneDTO is the caller's verified number, masked (BE-172).
type PhoneDTO struct {
	NumberHint         string     `json:"number_hint" doc:"The number, masked (last two digits); the full number is never returned"`
	VerifiedAt         time.Time  `json:"verified_at"`
	SMSMFAEnabled      bool       `json:"sms_mfa_enabled" doc:"The SMS second step of sign-in is on"`
	SMSResetAllowed    bool       `json:"sms_reset_allowed" doc:"The caller may turn the password reset by SMS on: no org or platform role, SMS second step off"`
	SMSResetEnabled    bool       `json:"sms_reset_enabled" doc:"The caller turned the password reset by SMS on"`
	SMSResetActiveFrom *time.Time `json:"sms_reset_active_from,omitempty" doc:"When the password reset by SMS starts working; absent while it is off"`
}

func toPhoneDTO(v PhoneView) PhoneDTO {
	return PhoneDTO{NumberHint: v.Hint, VerifiedAt: v.VerifiedAt, SMSMFAEnabled: v.SMSMFAEnabled, SMSResetAllowed: v.SMSResetAllowed,
		SMSResetEnabled: v.SMSResetEnabled, SMSResetActiveFrom: v.SMSResetActiveFrom}
}

type smsSentOutput struct {
	Body SMSCodeSentDTO
}

func sentOutput(s SMSCodeSent) *smsSentOutput {
	return &smsSentOutput{Body: SMSCodeSentDTO(s)}
}

type startPhoneInput struct {
	Body struct {
		Phone     string             `json:"phone" minLength:"10" maxLength:"30" doc:"A Turkish mobile number, e.g. +90 5XX XXX XX XX or 05XX XXX XX XX"`
		Reauth    *consent.ReauthDTO `json:"reauth,omitempty" doc:"Re-authentication proof (03 §6.2): password, or totp_code on a TOTP account"`
		PhoneCode string             `json:"phone_code,omitempty" maxLength:"16" doc:"The code of sendPhoneChangeCode, while the SMS second step is on and the proof is the password"`
	}
}

// phoneFactorInput is the body of a change of the phone factor.
type phoneFactorInput struct {
	Body struct {
		Reauth    *consent.ReauthDTO `json:"reauth,omitempty" doc:"Re-authentication proof (03 §6.2): password, or totp_code on a TOTP account"`
		PhoneCode string             `json:"phone_code,omitempty" maxLength:"16" doc:"The code of sendPhoneChangeCode, while the SMS second step is on and the proof is the password"`
	}
}

func (h handler) sendPhoneChangeCode(ctx context.Context, in *reauthOnlyInput) (*smsSentOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	sent, err := h.svc.SendPhoneChangeCode(ctx, a, reauthProof(in.Body.Reauth))
	if err != nil {
		return nil, err
	}
	return sentOutput(sent), nil
}

func (h handler) startPhone(ctx context.Context, in *startPhoneInput) (*smsSentOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	sent, err := h.svc.StartPhoneVerification(ctx, a, in.Body.Phone, reauthProof(in.Body.Reauth), in.Body.PhoneCode)
	if err != nil {
		return nil, err
	}
	return sentOutput(sent), nil
}

type smsCodeInput struct {
	Body struct {
		Code string `json:"code" minLength:"1" maxLength:"16" doc:"The 6-digit code of the SMS"`
	}
}

type phoneOutput struct {
	RenewedSessionHeaders
	Body PhoneDTO
}

func (h handler) confirmPhone(ctx context.Context, in *smsCodeInput) (*phoneOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	v, renewed, err := h.svc.ConfirmPhoneVerification(ctx, a, in.Body.Code)
	if err != nil {
		return nil, err
	}
	return &phoneOutput{RenewedSessionHeaders: renewedHeaders(renewed), Body: toPhoneDTO(v)}, nil
}

func (h handler) removePhone(ctx context.Context, in *phoneFactorInput) (*renewedOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	renewed, err := h.svc.RemovePhone(ctx, a, reauthProof(in.Body.Reauth), in.Body.PhoneCode)
	if err != nil {
		return nil, err
	}
	return &renewedOutput{renewedHeaders(renewed)}, nil
}

func (h handler) enableSMSMFA(ctx context.Context, in *reauthOnlyInput) (*renewedOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	renewed, err := h.svc.EnableSMSMFA(ctx, a, reauthProof(in.Body.Reauth))
	if err != nil {
		return nil, err
	}
	return &renewedOutput{renewedHeaders(renewed)}, nil
}

func (h handler) disableSMSMFA(ctx context.Context, in *phoneFactorInput) (*renewedOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	renewed, err := h.svc.DisableSMSMFA(ctx, a, reauthProof(in.Body.Reauth), in.Body.PhoneCode)
	if err != nil {
		return nil, err
	}
	return &renewedOutput{renewedHeaders(renewed)}, nil
}

func (h handler) enableSMSReset(ctx context.Context, in *reauthOnlyInput) (*struct{}, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	return nil, h.svc.EnableSMSReset(ctx, a, reauthProof(in.Body.Reauth))
}

func (h handler) disableSMSReset(ctx context.Context, in *reauthOnlyInput) (*struct{}, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	return nil, h.svc.DisableSMSReset(ctx, a, reauthProof(in.Body.Reauth))
}

type challengeInput struct {
	Body struct {
		ChallengeID string `json:"challenge_id" minLength:"1" maxLength:"128" doc:"The challenge_id of createSession"`
	}
}

func (h handler) sendMFALoginSMS(ctx context.Context, in *challengeInput) (*smsSentOutput, error) {
	if !wellFormedChallengeID(in.Body.ChallengeID) {
		return nil, errChallengeID()
	}
	sent, err := h.svc.SendMFALoginSMS(ctx, authz.ActorOrAnonymous(ctx), in.Body.ChallengeID)
	if err != nil {
		return nil, err
	}
	return sentOutput(sent), nil
}

type resetConfirmSMSInput struct {
	Body struct {
		Email       emailText    `json:"email"`
		Code        string       `json:"code" minLength:"1" maxLength:"16" doc:"The 6-digit code of the SMS"`
		NewPassword passwordText `json:"new_password"`
	}
}

func (h handler) resetConfirmSMS(ctx context.Context, in *resetConfirmSMSInput) (*struct{}, error) {
	return nil, h.svc.ConfirmPasswordResetSMS(ctx, authz.ActorOrAnonymous(ctx), PasswordResetSMS{
		Email: string(in.Body.Email), Code: in.Body.Code, NewPassword: string(in.Body.NewPassword),
	})
}

type resetVerifySMSInput struct {
	Body struct {
		Email emailText `json:"email"`
		Code  string    `json:"code" minLength:"1" maxLength:"16" doc:"The 6-digit code of the SMS"`
	}
}

// ResetGrantDTO answers verifyPasswordResetSmsCode (BE-240).
type ResetGrantDTO struct {
	ResetToken string    `json:"reset_token" doc:"Sets the new password once with completePasswordResetSms; keep it in memory only"`
	ExpiresAt  time.Time `json:"expires_at" doc:"When reset_token stops working (10 minutes)"`
}

type resetGrantOutput struct {
	Body ResetGrantDTO
}

func (h handler) resetVerifySMS(ctx context.Context, in *resetVerifySMSInput) (*resetGrantOutput, error) {
	g, err := h.svc.VerifyPasswordResetSMS(ctx, authz.ActorOrAnonymous(ctx), PasswordResetSMSCode{
		Email: string(in.Body.Email), Code: in.Body.Code,
	})
	if err != nil {
		return nil, err
	}
	return &resetGrantOutput{Body: ResetGrantDTO{ResetToken: g.Token, ExpiresAt: g.ExpiresAt}}, nil
}

type resetCompleteSMSInput struct {
	Body struct {
		ResetToken  string       `json:"reset_token" minLength:"1" maxLength:"128" doc:"The token of verifyPasswordResetSmsCode"`
		NewPassword passwordText `json:"new_password"`
	}
}

func (h handler) resetCompleteSMS(ctx context.Context, in *resetCompleteSMSInput) (*struct{}, error) {
	return nil, h.svc.CompletePasswordResetSMS(ctx, authz.ActorOrAnonymous(ctx), PasswordResetSMSGrant{
		Token: in.Body.ResetToken, NewPassword: string(in.Body.NewPassword),
	})
}
