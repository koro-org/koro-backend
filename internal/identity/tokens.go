package identity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"time"
	"uuid"

	"koro/internal/notify"
	"koro/internal/platform/applink"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/queue"
	"koro/internal/platform/token"
)

// Task names (01 §8: <module>.<verb>_<object>).
const (
	// SendEmailTokenTaskName consumes identity.email_token_issued: it
	// re-derives the token and sends the verification, reset or change
	// e-mail.
	SendEmailTokenTaskName = "identity.send_email_token"
	// SendSecurityNoticeTaskName sends a security notice (registration
	// attempt on an existing account, password changed, e-mail change
	// requested or done). Mechanism A without a topic: the payload holds
	// the user ID and the notice kind only.
	SendSecurityNoticeTaskName = "identity.send_security_notice"
	// SendPromotionNoticeTaskName consumes identity.account_promoted: the
	// security notice of an account the operator's bootstrap made an admin
	// (BE-269).
	SendPromotionNoticeTaskName = "identity.send_promotion_notice"
)

// Notice kinds of identity.security_notice.
const (
	NoticeSignupAttempt        = "signup_attempt"
	NoticePasswordChanged      = "password_changed"
	NoticeEmailChangeRequested = "email_change_requested"
	NoticeEmailChanged         = "email_changed"

	// MFA notices (03 §6.4-4; identity.mfa_notice template, BE-016).
	NoticeMFAEnabled               = "mfa_enabled"
	NoticeMFADisabled              = "mfa_disabled"
	NoticeRecoveryCodeUsed         = "recovery_code_used"
	NoticeRecoveryCodesRegenerated = "recovery_codes_regenerated"
	NoticeMFAReset                 = "mfa_reset" // by a platform admin (k2)

	// Another authenticator app (BE-311): done, and begun with a recovery
	// code (every use of one is told, 03 §6.4-4).
	NoticeMFAChanged            = "mfa_changed"
	NoticeMFAChangeRecoveryCode = "mfa_change_recovery_code"

	// NoticeAccountPromoted: the operator's bootstrap made the account a
	// platform admin and removed its password, two-step verification and
	// phone number (BE-269). E-mail only: every session of the app is
	// closed with it.
	NoticeAccountPromoted = "account_promoted"
)

// Templates (internal/notify/templates/identity/, BE-001 R8).
// The link paths are the public client contract of internal/platform/applink
// (BE-096).
var tokenTemplates = map[TokenPurpose]struct {
	template string
	path     applink.TokenPath
}{
	PurposeAccountEmail:  {"identity.verify_email", applink.VerifyEmail},
	PurposePasswordReset: {"identity.password_reset", applink.ResetPassword},
	PurposeEmailChange:   {"identity.email_change", applink.ConfirmEmailChange},
	PurposeEduEmail:      {"identity.edu_verify", applink.VerifyEdu},
}

const (
	// signupPasswordTemplate is the e-mail of a password reset token that
	// finishes a sign-up whose address was registered more than once
	// (finishesSignUp; BE-268, BE-269).
	signupPasswordTemplate = "identity.signup_password"
	securityNoticeTemplate = "identity.security_notice"
	promotionTemplate      = "identity.promotion_notice" // BE-269
	mfaNoticeTemplate      = "identity.mfa_notice"
	phoneNoticeTemplate    = "identity.phone_notice" // BE-172
)

// noticeTemplates maps every security notice kind to its template.
var noticeTemplates = map[string]string{
	NoticeSignupAttempt: securityNoticeTemplate, NoticePasswordChanged: securityNoticeTemplate,
	NoticeEmailChangeRequested: securityNoticeTemplate, NoticeEmailChanged: securityNoticeTemplate,
	NoticeMFAEnabled: mfaNoticeTemplate, NoticeMFADisabled: mfaNoticeTemplate, NoticeRecoveryCodeUsed: mfaNoticeTemplate,
	NoticeRecoveryCodesRegenerated: mfaNoticeTemplate, NoticeMFAReset: mfaNoticeTemplate,
	NoticeMFAChanged: mfaNoticeTemplate, NoticeMFAChangeRecoveryCode: mfaNoticeTemplate,
	NoticePhoneVerified: phoneNoticeTemplate, NoticePhoneRemoved: phoneNoticeTemplate, NoticeSMSMFAEnabled: phoneNoticeTemplate,
	NoticeSMSMFADisabled: phoneNoticeTemplate, NoticeSMSResetLimit: phoneNoticeTemplate,
	NoticeSMSResetEnabled: phoneNoticeTemplate, NoticeSMSResetDisabled: phoneNoticeTemplate,
	NoticeAccountPromoted: promotionTemplate,
}

// alertKinds are the security notice kinds that also go to the app (in-app
// notification and push; BE-205, Q-50): password, e-mail, two-step
// verification and phone changes. A kind an anonymous party can cause
// stays e-mail only, so a stranger cannot make the holder's phone ring:
// signup_attempt (anyone can type the address) and sms_reset_limit
// (anyone can request SMS resets).
var alertKinds = map[string]bool{
	NoticePasswordChanged: true, NoticeEmailChangeRequested: true, NoticeEmailChanged: true,
	NoticeMFAEnabled: true, NoticeMFADisabled: true, NoticeRecoveryCodeUsed: true,
	NoticeRecoveryCodesRegenerated: true, NoticeMFAReset: true,
	NoticeMFAChanged: true, NoticeMFAChangeRecoveryCode: true,
	NoticePhoneVerified: true, NoticePhoneRemoved: true, NoticeSMSMFAEnabled: true,
	NoticeSMSMFADisabled: true, NoticeSMSResetEnabled: true, NoticeSMSResetDisabled: true,
}

// alertTemplate is the in-app and push template of an alert kind
// (internal/notify/templates/identity/security_<kind>.*): their texts are
// fixed, so each kind has its own template, which is also the
// notification's kind for the clients.
func alertTemplate(kind string) string { return "identity.security_" + kind }

// alertChannels are the channels of an alert besides the e-mail.
var alertChannels = []notify.Channel{notify.ChannelInApp, notify.ChannelPush}

// securityLink is the deep link of the alerts: the security settings
// (notify's catalog, BE-205).
var securityLink = notify.MySecurityLink()

// alertMessages are the in-app notification and the push of a security
// alert of template for u: the fixed texts, the security settings link, no
// data and the dedupe key key:<channel> (BE-205; the new sign-in alert,
// BE-209).
func alertMessages(u User, template, key string) []notify.Message {
	msgs := make([]notify.Message, 0, len(alertChannels))
	for _, ch := range alertChannels {
		msgs = append(msgs, notify.Message{
			UserID: &u.ID, Channel: ch, Category: notify.CategoryTransactional, Template: template,
			Locale: u.Locale, LinkPath: securityLink, DedupeKey: key + ":" + string(ch),
		})
	}
	return msgs
}

// issueToken opens a new e-mail token of purpose for u in the transaction
// carried by ctx: the account is locked (the lock order of
// closeResetProofs), the open tokens of the same purpose close, the row
// keeps only the SHA-256 of the derived token, and
// identity.email_token_issued (O) carries the token ID, never the token
// (01 §6.2). BE-265: an account erased meanwhile gets nothing (a zero
// token, no error). The caller of an anonymous sign-up asks for its
// source's share first (signupSourceAllows): past it no token is issued,
// so the open one, the link in the mailbox, stays alive (BE-268).
func (s *service) issueToken(ctx context.Context, u User, purpose TokenPurpose, target string) (EmailToken, error) {
	now := s.now()
	t := EmailToken{
		ID: uuid.NewV7(), UserID: u.ID, Purpose: purpose, TargetEmail: target,
		KeyID: s.d.Deriver.ActiveKeyID(), CreatedAt: now,
	}
	raw, err := s.deriveToken(t.KeyID, t.ID)
	if err != nil {
		return EmailToken{}, err
	}
	t.TokenHash = token.Hash(raw)
	cur, err := s.users().LockUser(ctx, u.ID)
	if err != nil {
		return EmailToken{}, err
	}
	if cur.Status == StatusErased {
		// Erased since the caller read it (the unverified account
		// cleanup, an erasure; BE-265): a tombstone gets no token, and the
		// caller answers as before.
		return EmailToken{}, nil
	}
	signup, err := s.signupLink(ctx, purpose, cur)
	if err != nil {
		return EmailToken{}, err
	}
	t.ExpiresAt = now.Add(linkTTL(purpose, signup))
	if err := s.emailTokens().CloseOpenTokens(ctx, u.ID, purpose, now); err != nil {
		return EmailToken{}, err
	}
	if err := s.emailTokens().InsertEmailToken(ctx, t); err != nil {
		return EmailToken{}, err
	}
	env, err := domainevent.New(domainevent.IdentityEmailTokenIssued{TokenID: t.ID, UserID: u.ID, Purpose: string(purpose)}, emailTokenAggType, t.ID)
	if err != nil {
		return EmailToken{}, err
	}
	if err := s.d.Outbox.Add(ctx, env); err != nil {
		return EmailToken{}, err
	}
	return t, nil
}

// securityNotice is the payload of identity.send_security_notice: IDs and
// a kind only (05 §8.4-1).
type securityNotice struct {
	UserID uuid.UUID `json:"user_id"`
	Kind   string    `json:"kind"`
	Ref    uuid.UUID `json:"ref"` // deduplication key of the e-mail
	// At is when the notice was caused (BE-265: a sign-up attempt notice
	// that waited past signupAttemptNoticeTTL is dropped).
	At time.Time `json:"at,omitzero"`
	// PhoneHint is the masked number of a phone notice (BE-172).
	PhoneHint string `json:"phone_hint,omitempty"`
}

// notifyUser enqueues a security notice after the transaction commits
// (mechanism A: best effort, at most once; a lost notice is not repaired).
func (s *service) notifyUser(ctx context.Context, userID uuid.UUID, kind string) {
	n := securityNotice{UserID: userID, Kind: kind, Ref: uuid.NewV7(), At: s.now()}
	s.d.Queue.AfterCommit(ctx, SendSecurityNoticeTaskName, n, SendSecurityNoticeTaskName+":"+n.Ref.String())
}

// handleEmailTokenIssued is the identity.send_email_token handler. It is
// idempotent: notify deduplicates on the token ID, and a used, expired or
// deleted token is skipped.
func (s *service) handleEmailTokenIssued(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.IdentityEmailTokenIssued](e)
	if err != nil {
		return queue.Permanent(err)
	}
	t, err := s.emailTokens().EmailToken(ctx, p.TokenID)
	switch {
	case isNotFound(err):
		return nil // cleaned up meanwhile
	case err != nil:
		return err
	}
	if t.ConsumedAt != nil || !s.now().Before(t.ExpiresAt) {
		return nil // replaced, used or expired: nothing to send
	}
	tpl, ok := tokenTemplates[t.Purpose]
	if !ok {
		return queue.Permanent(fmt.Errorf("identity: no e-mail for token purpose %q", t.Purpose))
	}
	u, err := s.users().User(ctx, t.UserID)
	switch {
	case isNotFound(err):
		return nil
	case err != nil:
		return err
	}
	if u.Status == StatusErased || u.Status == StatusSuspended {
		return nil
	}
	raw, err := s.deriveToken(t.KeyID, t.ID)
	if err != nil {
		return queue.Permanent(err) // the key was removed from CRYPTO_TOKEN_KEYS
	}
	if !token.Verify(raw, t.TokenHash) {
		return queue.Permanent(errors.New("identity: derived token does not match the stored hash (token keys changed)"))
	}
	signup, err := s.signupLink(ctx, t.Purpose, u)
	if err != nil {
		return err
	}
	template := tpl.template
	if t.Purpose == PurposePasswordReset && signup {
		template = signupPasswordTemplate // BE-268
	}
	to := u.Email
	if t.Purpose == PurposeEmailChange || t.Purpose == PurposeEduEmail {
		to = t.TargetEmail // the address being proven
	}
	// What is left of the link, not its whole lifetime: the budget below may
	// have held the e-mail back (BE-265).
	left := min(t.ExpiresAt.Sub(s.now()), t.ExpiresAt.Sub(t.CreatedAt)) // never more than its lifetime (clock skew)
	minutes := int(math.Ceil(left.Minutes()))
	msg := notify.Message{
		UserID: &u.ID, ToEmail: to, Channel: notify.ChannelEmail, Category: notify.CategoryTransactional,
		Template: template, Locale: u.Locale,
		Data: map[string]any{
			"name":          u.FirstName,
			"link":          applink.Token(s.d.LinkBaseURL, tpl.path, raw),
			"token":         raw,
			"valid_minutes": strconv.Itoa(minutes),
		},
		DedupeKey: "identity.email_token:" + t.ID.String(),
	}
	// BE-265: a sign-up link spends the sign-up e-mail budget; when it is
	// spent, the e-mail waits in the queue (until its token expires).
	if signup {
		if send, err := s.takeSignupBudget(ctx, SignupEmailVerify, t.ID); !send {
			return err // a deferral, a retry, or nil: dropped
		}
	}
	if _, err := s.d.Mailer.Send(ctx, msg); err != nil {
		if notify.IsPermanent(err) {
			return queue.Permanent(err)
		}
		return err
	}
	if signup {
		s.signupMails.inc(SignupEmailVerify, SignupEmailSent)
	}
	s.d.Log.LogAttrs(ctx, slog.LevelInfo, "e-mail token sent", slog.String("token_id", t.ID.String()),
		slog.String("purpose", string(t.Purpose)))
	return nil
}

// handleSecurityNotice is the identity.send_security_notice handler.
func (s *service) handleSecurityNotice(ctx context.Context, payload []byte) error {
	var n securityNotice
	if err := json.Unmarshal(payload, &n); err != nil || n.UserID == uuid.Nil() || n.Ref == uuid.Nil() {
		return queue.Permanent(fmt.Errorf("identity: security notice payload: %w", errors.Join(err, errors.New("missing ids"))))
	}
	return s.sendSecurityNotice(ctx, n)
}

// handleAccountPromoted is the identity.send_promotion_notice handler
// (identity.account_promoted): the operator's bootstrap runs without a
// queue, so its notice leaves through the outbox. Idempotent: notify
// deduplicates on the role assignment.
func (s *service) handleAccountPromoted(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.IdentityAccountPromoted](e)
	if err != nil {
		return queue.Permanent(err)
	}
	return s.sendSecurityNotice(ctx, securityNotice{UserID: p.UserID, Kind: NoticeAccountPromoted, Ref: p.AssignmentID})
}

// sendSecurityNotice sends the messages of n to its account.
func (s *service) sendSecurityNotice(ctx context.Context, n securityNotice) error {
	tpl, ok := noticeTemplates[n.Kind]
	if !ok {
		return queue.Permanent(fmt.Errorf("identity: unknown security notice %q", n.Kind))
	}
	u, err := s.users().User(ctx, n.UserID)
	switch {
	case isNotFound(err):
		return nil
	case err != nil:
		return err
	}
	if u.Status == StatusErased || u.Email == "" {
		return nil
	}
	key := "identity.security:" + n.Ref.String()
	var msgs []notify.Message
	if alertKinds[n.Kind] {
		msgs = alertMessages(u, alertTemplate(n.Kind), key)
	}
	mail := notify.Message{
		UserID: &u.ID, ToEmail: u.Email, Channel: notify.ChannelEmail, Category: notify.CategoryTransactional,
		Template: tpl, Locale: u.Locale,
		Data:      map[string]any{"name": u.FirstName, "kind": n.Kind, "link": applink.Page(s.d.LinkBaseURL, string(applink.ResetPassword))},
		DedupeKey: key,
	}
	if tpl == phoneNoticeTemplate {
		mail.Data["phone_hint"] = n.PhoneHint
	}
	// BE-265: a sign-up attempt notice spends the sign-up e-mail budget;
	// one that waited past signupAttemptNoticeTTL is not sent.
	attempt := n.Kind == NoticeSignupAttempt
	if attempt {
		if !n.At.IsZero() && s.now().Sub(n.At) > signupAttemptNoticeTTL {
			s.signupMails.inc(SignupEmailAttempt, SignupEmailDropped)
			return nil
		}
		if send, err := s.takeSignupBudget(ctx, SignupEmailAttempt, n.Ref); !send {
			return err // a deferral, a retry, or nil: dropped
		}
	}
	if err := s.sendNotice(ctx, n.Kind, append(msgs, mail)); err != nil {
		return err
	}
	if attempt {
		s.signupMails.inc(SignupEmailAttempt, SignupEmailSent)
	}
	return nil
}

// sendNotice sends every message of a security notice. One channel's
// refusal does not hold back the others: a transient failure retries the
// task (notify's dedupe keys drop what already went), a permanent one is
// logged and, once nothing is left to retry, ends the task.
func (s *service) sendNotice(ctx context.Context, kind string, msgs []notify.Message) error {
	var retry, refused []error
	for _, m := range msgs {
		_, err := s.d.Mailer.Send(ctx, m)
		switch {
		case err == nil:
		case notify.IsPermanent(err):
			s.d.Log.LogAttrs(ctx, slog.LevelWarn, "security notice not deliverable", slog.String("kind", kind),
				slog.String("channel", string(m.Channel)), slog.String("user_id", m.UserID.String()), slog.String("err", err.Error()))
			refused = append(refused, err)
		default:
			retry = append(retry, err)
		}
	}
	if err := errors.Join(retry...); err != nil {
		return err
	}
	if err := errors.Join(refused...); err != nil {
		return queue.Permanent(err)
	}
	return nil
}
