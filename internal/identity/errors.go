package identity

import (
	"koro/internal/authz"
	"koro/internal/platform/problem"
)

// Errors of the identity module (05 §4.2; 04 §1.10, §2.1). Field errors
// name the offending request member, never its value: passwords, tokens and
// addresses are never echoed.
var (
	// ErrInvalidCredentials: login failed. Unknown e-mail, wrong password,
	// unverified, locked, suspended or erased account all give this one
	// answer, after the same work and time (05 §14.1, ASVS 6.3.8; BE-269).
	ErrInvalidCredentials = problem.New(problem.Unauthenticated, "identity.invalid_credentials", "Invalid e-mail or password")
	// ErrReauthRequired: an R operation without its proof (03 §6.2).
	ErrReauthRequired = problem.New(problem.Forbidden, "identity.reauth_required", "Re-authentication required")
	// ErrReauthFailed: a wrong proof. 403, not 401, so the client keeps
	// its session (03 §6.2).
	ErrReauthFailed = problem.New(problem.Forbidden, "identity.reauth_failed", "Re-authentication failed")
	// ErrInvalidToken: an e-mail token, or the token of an SMS reset grant
	// (BE-240), that is unknown, used or expired (one answer for all three).
	ErrInvalidToken = problem.New(problem.Invalid, "identity.invalid_token", "Invalid or expired token")
	// ErrWeakPassword: the password breaks the length or character rules
	// of the policy (05 §14.1): shorter than PASSWORD_MIN_LENGTH (the field
	// message names the minimum: "must be at least 8 characters"), longer
	// than 128 characters, control characters or invalid UTF-8.
	ErrWeakPassword = problem.New(problem.Invalid, "identity.weak_password", "Password does not meet the policy")
	// ErrPasswordTooCommon: the password, or its root, is on the common and
	// breached list, or it is predictable (a repeat, an alphabet, digit or
	// keyboard run, a PIN- or date-like string; BE-237).
	ErrPasswordTooCommon = problem.New(problem.Invalid, "identity.password_too_common", "Password is too common or easy to guess")
	// ErrPasswordPersonal: the password contains the account's e-mail
	// address, a part of it or the account holder's name (BE-237).
	ErrPasswordPersonal = problem.New(problem.Invalid, "identity.password_contains_personal_info", "Password contains the e-mail address or name")
	// ErrPasswordUnchanged: the new password equals the current one.
	ErrPasswordUnchanged = problem.New(problem.Invalid, "identity.password_unchanged", "New password equals the current one")
	// ErrInvalidEmail: not a plain e-mail address.
	ErrInvalidEmail = problem.New(problem.Invalid, "identity.invalid_email", "Invalid e-mail address")
	// ErrBirthDateRequired: a student registration without birth_date (age
	// gate, 02 §5.1), or a student verification started (.edu.tr address or
	// document) by an account without one that does not send it (Q-52,
	// BE-202).
	ErrBirthDateRequired = problem.New(problem.Invalid, "identity.birth_date_required", "Birth date is required")
	// ErrBirthDateMissing: a student verification would complete (the
	// .edu.tr link, a document approval) for an account without a birth
	// date (Q-52, BE-202). The account holder adds it with updateMe; the
	// link stays usable until it expires.
	ErrBirthDateMissing = problem.New(problem.Conflict, "identity.birth_date_missing", "The account has no birth date")
	// ErrBirthDateLocked: updateMe with a birth date other than the one the
	// account holds. A birth date is set once; a correction goes through
	// support (a data subject request), so nobody leaves the minor
	// protections by editing it (BE-202).
	ErrBirthDateLocked = problem.New(problem.Conflict, "identity.birth_date_locked", "Birth date cannot be changed")
	// ErrPersonaLocked: updateMe with another signup_persona for an account
	// whose details are its owner's. Only the owner who took an account over
	// corrects it, until they confirm the details (getMe
	// signup_details_unconfirmed; BE-269).
	ErrPersonaLocked = problem.New(problem.Conflict, "identity.signup_persona_locked", "Signup persona cannot be changed")
	// ErrInvalidBirthDate: a birth date in the future or before 1900.
	ErrInvalidBirthDate = problem.New(problem.Invalid, "identity.invalid_birth_date", "Invalid birth date")
	// ErrInvalidName: a first or last name that is empty, too long or
	// contains control or bidi characters.
	ErrInvalidName = problem.New(problem.Invalid, "identity.invalid_name", "Invalid name")
	// ErrPrivacyNoticeInvalid: privacy_notice_version_id is not the current
	// privacy notice for the persona (02 §4.2: shown at registration).
	ErrPrivacyNoticeInvalid = problem.New(problem.Invalid, "identity.privacy_notice_invalid", "Privacy notice is not the current one")
	// ErrDuplicateConsent: the same purpose twice in one registration.
	ErrDuplicateConsent = problem.New(problem.Invalid, "identity.duplicate_consent", "Consent purpose listed twice")
	// ErrEmailTaken: an e-mail change confirmed for an address that another
	// account took meanwhile (the confirmer proved control of the address).
	ErrEmailTaken = problem.New(problem.Conflict, "identity.email_taken", "E-mail address is already in use")
	// ErrEmptyPatch: updateMe without a field to change.
	ErrEmptyPatch = problem.New(problem.Invalid, "identity.empty_patch", "Nothing to update")
	// ErrMFAUnavailable: an MFA operation runs where the TOTP secret
	// envelope or the challenge store is not wired (the worker). Fail closed.
	ErrMFAUnavailable = problem.New(problem.Unavailable, "identity.mfa_unavailable", "Multi-factor authentication is not available")
	// ErrMFARequiredByRole: the caller holds an MFA role and tries to turn
	// TOTP off (03 §5.1 k1: a state conflict on the own account, not 403).
	ErrMFARequiredByRole = problem.New(problem.Conflict, "identity.mfa_required_by_role", "Multi-factor authentication is required by your role")
	// ErrMFAAlreadyEnabled: enrollTotp on an account whose TOTP is on.
	ErrMFAAlreadyEnabled = problem.New(problem.Conflict, "identity.mfa_already_enabled", "Multi-factor authentication is already enabled")
	// ErrMFANotEnrolled: confirmTotp without an open enrollment,
	// confirmTotpChange without a change it can complete (openTOTPChange).
	ErrMFANotEnrolled = problem.New(problem.Conflict, "identity.mfa_not_enrolled", "No TOTP enrollment to confirm")
	// ErrMFANotEnabled: verifyMfa, disableTotp, regenerateRecoveryCodes or a
	// change of the authenticator app on an account without TOTP.
	ErrMFANotEnabled = problem.New(problem.Conflict, "identity.mfa_not_enabled", "Multi-factor authentication is not enabled")
	// ErrInvalidMFACode: a wrong, expired or replayed TOTP code on
	// confirmTotp or verifyMfa (the session is not touched).
	ErrInvalidMFACode = problem.New(problem.Invalid, "identity.invalid_mfa_code", "Invalid or already used code")
	// ErrMFALoginFailed: completeMfaLogin with an unknown, expired or used
	// challenge, or a wrong code. One answer for all (no oracle).
	ErrMFALoginFailed = problem.New(problem.Unauthenticated, "identity.mfa_login_failed", "Multi-factor sign-in failed")
	// ErrRoleAssignmentOpen: the user already has an open (pending, active
	// or revoke_pending) assignment of the role (platform_role_assignments_open_uq).
	ErrRoleAssignmentOpen = problem.New(problem.Conflict, "identity.platform_role_open", "The user already has this role or a pending request for it")
	// ErrRoleInvalidState: approve/revoke on an assignment whose status
	// does not allow it.
	ErrRoleInvalidState = problem.New(problem.Conflict, "identity.invalid_state", "The role assignment is not in a state that allows this")
	// ErrLastPlatformAdmin: revoking would leave no platform_admin in effect
	// (03 §5.1 k3).
	ErrLastPlatformAdmin = problem.New(problem.Conflict, "identity.last_platform_admin", "The last platform admin cannot be revoked")
	// ErrTalentAuditorLimit: talent_auditor is held (or requested) by two
	// users already (03 §1.1, k3: at most 2).
	ErrTalentAuditorLimit = problem.New(problem.Conflict, "identity.talent_auditor_limit", "At most two talent auditors are allowed")
	// ErrUserInvalidState: suspend/unsuspend on an account whose status does
	// not allow it.
	ErrUserInvalidState = problem.New(problem.Conflict, "identity.user_invalid_state", "The account is not in a state that allows this")
	// ErrLastPrivilegedHolder: suspending the account would leave a
	// privileged role (platform_admin, finance_admin, talent_auditor) with
	// no active holder (06 H-47).
	ErrLastPrivilegedHolder = problem.New(problem.Conflict, "identity.last_privileged_holder", "The last active holder of a privileged role cannot be suspended")
	// ErrAccountActionOpen: a second pending four-eyes request of the same
	// action against the same account (privileged_account_actions_open_uq).
	ErrAccountActionOpen = problem.New(problem.Conflict, "identity.account_action_open", "A request for this action is already pending")
	// ErrInvalidReason: a reason outside 5–500 characters of plain text.
	ErrInvalidReason = problem.New(problem.Invalid, "identity.invalid_reason", "Invalid reason")
	// ErrEduDomainUnknown: the address's domain is not one the directory
	// lists as a student domain of a university (hooks.domainResolver; nil
	// until directory is wired; .edu.tr or, BE-220, another listed official
	// domain; BE-228: exactly the listed domain, never an alumni or staff
	// one). The student document path is the alternative (04 §2.1
	// startEduVerification).
	ErrEduDomainUnknown = problem.New(problem.Invalid, "identity.edu_domain_unknown",
		"E-mail domain is not a known university; submit a student document instead")
	// ErrEduEmailTaken: the university address verifies another account
	// (edu_verifications_email_uq). Only the holder of the address learns
	// it, at confirmation: the start answers 202 either way.
	ErrEduEmailTaken = problem.New(problem.Conflict, "identity.edu_email_taken", "This university address already verifies another account")
	// ErrEduPending: a student document of the caller is already in the
	// review queue (edu_verifications_one_pending_uq).
	ErrEduPending = problem.New(problem.Conflict, "identity.edu_verification_pending", "A student document is already waiting for review")
	// ErrEduInvalidState: a decision on a verification that is not pending.
	ErrEduInvalidState = problem.New(problem.Conflict, "identity.edu_invalid_state", "The verification is not waiting for review")
	// ErrInvalidEduDocument: document_file_id is not an edu_document upload
	// of the caller that can be used (unknown, another user's, another
	// purpose, not completed, rejected or attached elsewhere): one answer.
	ErrInvalidEduDocument = problem.New(problem.Invalid, "identity.invalid_edu_document", "Invalid student document")
	// ErrUniversityUnknown: university_id is not a university
	// (edu_verifications_university_id_fkey).
	ErrUniversityUnknown = problem.New(problem.Invalid, "identity.university_unknown", "Unknown university")

	// SMS and phone numbers (BE-172).
	//
	// ErrSMSUnavailable: no SMS adapter is configured (SMS_PROVIDER=none):
	// phone verification and the SMS second step are off, or the SMS budget
	// of the platform is spent (BE-181; with Retry-After). Fail closed.
	ErrSMSUnavailable = problem.New(problem.Unavailable, "identity.sms_unavailable", "SMS is not available")
	// ErrInvalidPhone: not a Turkish mobile number (+90 5XX XXX XX XX).
	ErrInvalidPhone = problem.New(problem.Invalid, "identity.invalid_phone", "Invalid mobile phone number")
	// ErrInvalidSMSCode: an SMS code that is wrong, expired, used, or tried
	// too often (one answer for all; no oracle). A password reset by SMS
	// for an unknown address answers the same.
	ErrInvalidSMSCode = problem.New(problem.Invalid, "identity.invalid_sms_code", "Invalid or expired code")
	// ErrPhoneTaken: the number verifies another account
	// (user_phones_phone_uq). Only the holder of the number learns it, at
	// confirmation: the start answers 202 either way.
	ErrPhoneTaken = problem.New(problem.Conflict, "identity.phone_taken", "This phone number already belongs to another account")
	// ErrPhoneNotVerified: the account has no verified number (SMS second
	// step, removing the number).
	ErrPhoneNotVerified = problem.New(problem.Conflict, "identity.phone_not_verified", "No verified phone number")
	// ErrSMSMFANotAllowed: the caller holds a role that requires MFA: its
	// second factor is TOTP alone (SIM swap risk; BE-172, 03 §6.4).
	ErrSMSMFANotAllowed = problem.New(problem.Conflict, "identity.sms_mfa_not_allowed", "Your role requires an authenticator app; SMS is not allowed as a second step")
	// ErrSMSResetNotAllowed: the password reset by SMS cannot be turned on for
	// this account: it holds an org or platform role, or its SMS second step
	// is on (BE-186).
	ErrSMSResetNotAllowed = problem.New(problem.Conflict, "identity.sms_reset_not_allowed", "Password reset by SMS is not available for this account")
	// ErrPhoneCodeRequired: the SMS second step is on and the proof is the
	// password: a security change (the number, the step, a new authenticator
	// app, the password, the e-mail address) also takes the code of
	// sendPhoneChangeCode (BE-186, BE-314, BE-318).
	ErrPhoneCodeRequired = problem.New(problem.Forbidden, "identity.phone_code_required", "A code sent to your current number is required")
	// ErrPhoneCodeNotRequired: sendPhoneChangeCode without a reason: the SMS
	// second step is off or the proof is a TOTP code (BE-186).
	ErrPhoneCodeNotRequired = problem.New(problem.Conflict, "identity.phone_code_not_required", "No code of the current number is needed")

	// ErrBootstrap: `koro seed bootstrap-admin` refuses (wrong admin count,
	// another admin already exists, unusable account).
	ErrBootstrap = problem.New(problem.Conflict, "identity.bootstrap_refused", "Bootstrap refused")

	// ErrFourEyes: the DB four-eyes CHECKs of platform_role_assignments map
	// to the authz answer (03 §6.1: same problem code in both layers).
	ErrFourEyes = authz.ErrFourEyes
	// ErrForbidden: the DB self-assignment CHECK (03 Y6) maps to 403.
	ErrForbidden = problem.ErrForbidden

	// ErrNotFound: the record does not exist or is not the caller's.
	ErrNotFound = problem.ErrNotFound
	// ErrUnauthenticated: every rejected credential (03 §2.2-2).
	ErrUnauthenticated = problem.ErrUnauthenticated
	// ErrUnavailable: a dependency the operation needs is not wired
	// (password hasher outside the API, token keys).
	ErrUnavailable = problem.ErrUnavailable
)
