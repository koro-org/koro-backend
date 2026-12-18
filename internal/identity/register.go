package identity

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"strconv"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/consent"
	"koro/internal/platform/civil"
	"koro/internal/platform/problem"
)

// Registration is the body of registerAccount (04 §2.1).
type Registration struct {
	Email     string
	Password  string
	FirstName string
	LastName  string
	BirthDate *civil.Date // mandatory for students (age gate, 02 §5.1)
	Persona   Persona     // student | company | university | club
	Locale    string
	// PrivacyNoticeID is the privacy notice the client showed. It is
	// recorded as notice.shown in the audit log; it is never "accepted"
	// (02 §4.2: aydınlatma is shown, not consented to).
	PrivacyNoticeID uuid.UUID
	// TermsNoticeID is the terms of use version the user accepted with the
	// mandatory box (BE-118, Q-17): the current terms of use of the
	// persona's audience, recorded in consent's terms ledger in the
	// registration transaction. Accepting the terms forms the contract; it
	// is not a consent.
	TermsNoticeID uuid.UUID
	// Consents are the optional, unticked-by-default consents the user
	// gave on the registration page: one row per purpose, never bundled
	// with the account and never part of the e-mail verification
	// (BE-012, 06 H-42).
	Consents []ConsentGrant
	// Client is the X-Koro-Client of the request (the consent channel).
	Client ClientKind
}

// ConsentGrant is one consent given at registration.
type ConsentGrant struct {
	Purpose         consent.Purpose
	NoticeVersionID uuid.UUID
	TextSHA256      []byte
}

// String keeps the password out of %v.
func (r Registration) String() string { return "identity.Registration{" + string(r.Persona) + "}" }

// personaAudience maps a signup persona to its privacy notice audience.
var personaAudience = map[Persona]consent.Audience{
	PersonaStudent: consent.AudienceStudent, PersonaCompany: consent.AudienceCompany,
	PersonaUniversity: consent.AudienceUniversity, PersonaClub: consent.AudienceClub,
}

// errRegistrationRace ends the transaction of a registration whose address
// changed under it: a concurrent request took it (users_email_uq) or ended
// the account it named. openAccount starts over once.
var errRegistrationRace = errors.New("identity: address taken concurrently")

const (
	// registrationAttempts of one registration: the first and one more
	// after errRegistrationRace.
	registrationAttempts = 2
	// registrationTimeout bounds a registration from the spend of its
	// address's limit on, whatever is left of the request.
	registrationTimeout = 10 * time.Second
	// voidPasswordTimeout bounds voidPendingPassword.
	voidPasswordTimeout = 5 * time.Second
)

// registration is a checked registerAccount request: address and names in
// their stored form.
type registration struct {
	Registration
	normalized string
	audience   consent.Audience
	hash       string // of Password
}

// Register implements Service (registerAccount). A well-formed request
// returns nil whether the address is new or taken: the response and its
// cost are the same (one argon2id hash in both paths; ASVS 6.3.8). A taken
// address gets a security notice instead of a second account; an address
// whose account is still unverified gets a new account in its place, set
// up by e-mail (registerTaken, BE-268). From the lookup on, the answer
// waits for AnswerFloor (pace.go; BE-200); the hash comes before it, so the
// floor covers the writes alone.
//
// Only the one registration of an address that no other followed keeps the
// password of its form. So a registration that spends the address's limit
// is carried through: it does not end with the client's connection, it
// starts over when a concurrent request changed the address, and when it
// opens no account after all (the limit is spent, the server is out of
// capacity), the password of an unverified account of the address is
// voided (voidPendingPassword).
func (s *service) Register(ctx context.Context, a authz.Actor, in Registration) error {
	if err := authz.Can(ctx, a, authz.IdentityAccountRegister, publicUser); err != nil {
		return err
	}
	now := s.now()
	email, normalized, err := parseEmail(in.Email, "body.email")
	if err != nil {
		return err
	}
	first, err := cleanName(in.FirstName, "body.first_name")
	if err != nil {
		return err
	}
	last, err := cleanName(in.LastName, "body.last_name")
	if err != nil {
		return err
	}
	audience, ok := personaAudience[in.Persona]
	if !ok {
		return invalid(problem.ErrValidation, "body.signup_persona", "must be student, company, university or club")
	}
	if err := checkLocale(in.Locale, "body.locale"); err != nil {
		return err
	}
	switch {
	case in.BirthDate == nil && in.Persona == PersonaStudent:
		return invalid(ErrBirthDateRequired, "body.birth_date", "is required for students")
	case in.BirthDate != nil:
		if err := checkBirthDate(*in.BirthDate, now); err != nil {
			return err
		}
	}
	if err := s.checkPrivacyNotice(ctx, in.PrivacyNoticeID, audience); err != nil {
		return err
	}
	// BE-118: the accepted terms of use are checked before the address is
	// looked up too (a taken address and a new one fail alike).
	err = s.d.Terms.CheckTerms(ctx, in.TermsNoticeID, audience)
	if errors.Is(err, consent.ErrTermsNotCurrent) {
		return termsNotCurrent("body.terms_notice_version_id")
	}
	if err != nil {
		return err
	}
	if err := s.checkConsents(ctx, in.Consents); err != nil {
		return err
	}
	if err := s.checkNewPassword(in.Password, passwordContext{Email: email, FirstName: first, LastName: last}, "body.password"); err != nil {
		return err
	}
	if s.d.Hasher == nil {
		return ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return err // the request is over: nothing is spent
	}
	r := registration{Registration: in, normalized: normalized, audience: audience}
	r.Email, r.FirstName, r.LastName = email, first, last
	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), registrationTimeout)
	defer cancel()
	r.hash, err = s.admitRegistration(work, r)
	wait := s.answerFloor()
	defer wait(ctx)
	var created, superseded *User
	if err == nil {
		created, superseded, err = s.openAccount(work, r)
	}
	if err != nil {
		s.voidPendingPassword(ctx, normalized)
	}
	if err != nil && !errors.Is(err, errRegistrationRace) { // a lost race: the same 202
		return err
	}
	// BE-265: koro_signups_total, the sign-up rate of the alerts.
	result := SignupExisting
	if created != nil {
		result = SignupCreated
		s.d.Log.LogAttrs(ctx, slog.LevelInfo, "account registered", slog.String("user_id", created.ID.String()),
			slog.String("signup_persona", string(created.Persona)))
	}
	if created != nil && superseded != nil {
		s.d.Log.LogAttrs(ctx, slog.LevelInfo, "unverified account superseded by a new registration",
			slog.String("user_id", superseded.ID.String()), slog.String("superseded_by", created.ID.String()))
	}
	s.signups.inc(string(in.Persona), result)
	return nil
}

// admitRegistration spends the address's registration limit and hashes the
// password of the form.
func (s *service) admitRegistration(ctx context.Context, r registration) (hash string, err error) {
	// BE-263: counted per address, never per network (a campus shares one
	// IP): every accepted request mails the address's owner (a fresh
	// link or a sign-up attempt notice), so a burst against one address
	// stops here, from however many IPs. Before the lookup and the hash: a
	// new and a taken address answer alike, and a refusal costs no
	// argon2id. Fails closed without the limiter (503).
	if err := s.limitEmail(ctx, ruleAuthRegister, r.normalized); err != nil {
		return "", err
	}
	// Hash before looking the address up: both paths pay for one argon2id,
	// before the answer floor starts (its time, queue for the hasher
	// included, does not eat into the floor).
	return s.d.Hasher.Hash(ctx, r.Password)
}

// openAccount runs the registration's transaction, once more when the
// address changed under it (errRegistrationRace): the second run finds the
// account the concurrent request left and treats it like any other.
func (s *service) openAccount(ctx context.Context, r registration) (created, superseded *User, err error) {
	for range registrationAttempts {
		err = s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
			var err error
			created, superseded, err = s.openAccountTx(ctx, r)
			return err
		})
		if !errors.Is(err, errRegistrationRace) {
			break
		}
	}
	if err != nil {
		return nil, nil, err
	}
	return created, superseded, nil
}

// openAccountTx looks the address up and opens the account of r with its
// acceptance of the terms, its consents and its link, in the transaction
// carried by ctx. created is nil when the address keeps the account it has
// (registerTaken); superseded is the unverified account created replaces.
func (s *service) openAccountTx(ctx context.Context, r registration) (created, superseded *User, err error) {
	existing, found, err := s.users().UserByEmail(ctx, r.normalized)
	if err != nil {
		return nil, nil, err
	}
	u := User{
		ID: uuid.NewV7(), Status: StatusPendingEmail, Email: r.Email, EmailNormalized: r.normalized,
		PasswordHash: r.hash, FirstName: r.FirstName, LastName: r.LastName, BirthDate: r.BirthDate,
		Persona: r.Persona, Locale: r.Locale,
	}
	meta := map[string]any{"signup_persona": string(u.Persona), "consents": len(r.Consents)}
	// BE-097: a student's address is proven for the student
	// verification by the first token too (edu_signup.go).
	grants, purpose, target := r.Consents, PurposeAccountEmail, signupEduTarget(u)
	if found {
		replace, err := s.registerTaken(ctx, existing, u.ID)
		if err != nil || !replace {
			return nil, nil, err
		}
		// BE-268: an unverified account gave way to this registration.
		// A form does not prove the address, so the new account has no
		// password until the e-mailed link sets one (a password reset
		// link, which also proves the address), and it records none of
		// the optional consents (not recording is the safe direction;
		// the owner can grant them later).
		u.PasswordHash, grants, purpose, target = "", nil, PurposePasswordReset, ""
		meta["supersedes"], meta["consents_not_recorded"] = existing.ID.String(), len(r.Consents)
		superseded = &existing
	}
	if err := s.users().InsertUser(ctx, u); err != nil {
		if errors.Is(err, ErrEmailTaken) {
			return nil, nil, errRegistrationRace
		}
		return nil, nil, err
	}
	if err := s.d.Audit.Log(ctx, byUser(event(authz.IdentityAccountRegister, audit.Success, resourceUser, u.ID, meta), u.ID)); err != nil {
		return nil, nil, err
	}
	// 02 §4.2 / 06 H-42: the privacy notice shown on the registration
	// page, in the registration transaction.
	shown := event(auditNoticeShown, audit.Success, resourceNotice, r.PrivacyNoticeID,
		map[string]any{"kind": string(consent.KindPrivacyNotice), "context": "registration"})
	if err := s.d.Audit.Log(ctx, byUser(shown, u.ID)); err != nil {
		return nil, nil, err
	}
	channel := channelOf(r.Client)
	// BE-118: the accepted terms of use, in the registration
	// transaction (an account never exists without its acceptance).
	_, err = s.d.Terms.RecordTerms(ctx, consent.TermsInput{
		UserID: u.ID, NoticeVersionID: r.TermsNoticeID, Audience: r.audience, Channel: channel,
	})
	if errors.Is(err, consent.ErrTermsNotCurrent) {
		return nil, nil, termsNotCurrent("body.terms_notice_version_id") // retired since Register's check
	}
	if err != nil {
		return nil, nil, err
	}
	if err := s.recordSignupConsents(ctx, u, grants, channel); err != nil {
		return nil, nil, err
	}
	// BE-265: the link spends the source's share; past it there is none (a
	// resend later issues one). registerTaken asked for a replacement's.
	if superseded != nil || s.signupSourceAllows(ctx, SignupEmailVerify) {
		if _, err := s.issueToken(ctx, u, purpose, target); err != nil {
			return nil, nil, err
		}
	}
	return &u, superseded, nil
}

// recordSignupConsents records the optional consents of a registration for
// its new account u.
func (s *service) recordSignupConsents(ctx context.Context, u User, grants []ConsentGrant, channel consent.Channel) error {
	for _, c := range grants {
		nid := c.NoticeVersionID
		_, err := s.d.Consent.Record(ctx, consent.RecordInput{
			UserID: u.ID, Purpose: c.Purpose, Action: consent.Granted, NoticeVersionID: &nid,
			TextSHA256: c.TextSHA256, Channel: channel, Minor: MinorProtected(u.BirthDate, false, s.now()), // a new account is no student yet
		})
		if pe, ok := errors.AsType[*problem.Error](err); ok && (pe.Kind() == problem.Invalid || pe.Kind() == problem.Conflict) {
			// A consent rule the request could not see (inactive
			// purpose, 03 k12 for a minor, scope): the account is
			// created without this consent. Failing would answer
			// differently for a taken address (enumeration); not
			// recording is the safe direction (no consent = no
			// commercial message). The user can grant it later.
			s.d.Log.LogAttrs(ctx, slog.LevelWarn, "registration consent not recorded",
				slog.String("user_id", u.ID.String()), slog.String("purpose", string(c.Purpose)), slog.String("code", pe.Code()))
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// registerTaken handles a registration for an address that has the account
// u, in the registration transaction: no answer that differs from a new
// address. An active owner learns about it by e-mail (04 §2.1), a
// suspended one gets nothing, and neither gets a second account.
//
// An unverified account gives way to the registration (BE-268), every time
// (BE-269: the details of an earlier registration never stand in the way of
// a later one's): supersedePending ends it and replace=true asks the caller
// to open the account of next, the new registration's ID, in its place and
// to mail its link. No link that was sent before is touched unless the new
// one goes out: past the source's share of the sign-up e-mails (BE-265) the
// waiting account and its link stay, and the account only loses the
// password of its form.
func (s *service) registerTaken(ctx context.Context, u User, next uuid.UUID) (replace bool, err error) {
	if u.Status == StatusPendingEmail {
		// Locked and read again: a confirmation or another registration
		// may have changed it since the lookup.
		cur, err := s.users().LockUser(ctx, u.ID)
		if err != nil {
			return false, err
		}
		if cur.EmailNormalized != u.EmailNormalized {
			return false, errRegistrationRace // superseded (the address has a new account) or cleaned up meanwhile
		}
		u = cur
	}
	switch u.Status {
	case StatusPendingEmail:
		switch {
		case s.signupSourceAllows(ctx, SignupEmailVerify):
			return true, s.supersedePending(ctx, u, next)
		case !u.setsPasswordByLink():
			return false, s.voidPassword(ctx, u)
		}
	case StatusActive:
		if s.signupSourceAllows(ctx, SignupEmailAttempt) { // BE-265: the source's share of the budget
			s.notifyUser(ctx, u.ID, NoticeSignupAttempt)
		}
	default: // suspended: nothing is sent
	}
	return false, s.d.Audit.Log(ctx, event(authz.IdentityAccountRegister, audit.Denied, resourceUser, u.ID,
		map[string]any{"result": "email_taken"}))
}

// voidPassword takes the password of its registration form off u, an
// unverified account its caller locked, because another registration of
// the address arrived that does not replace it (BE-268): from then on only
// a link sent to the address sets one (setsPasswordByLink). The account and
// the links it was sent stay.
func (s *service) voidPassword(ctx context.Context, u User) error {
	u.PasswordHash = ""
	if err := s.users().UpdateUser(ctx, u); err != nil {
		return err
	}
	return s.d.Audit.Log(ctx, event(authz.IdentityAccountRegister, audit.Denied, resourceUser, u.ID,
		map[string]any{"result": "password_voided"}))
}

// voidPendingPassword is voidPassword for a registration that failed or was
// refused, in a transaction of its own that neither the request's end nor
// its error stops. Its caller answers the same whatever it finds, after
// the answer floor; a failure is logged.
func (s *service) voidPendingPassword(ctx context.Context, normalized string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), voidPasswordTimeout)
	defer cancel()
	err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		u, found, err := s.users().UserByEmail(ctx, normalized)
		if err != nil || !found || u.Status != StatusPendingEmail || u.setsPasswordByLink() {
			return err
		}
		cur, err := s.users().LockUser(ctx, u.ID)
		if err != nil || cur.Status != StatusPendingEmail || cur.setsPasswordByLink() {
			return err // verified, superseded or cleaned up meanwhile
		}
		return s.voidPassword(ctx, cur)
	})
	if err != nil {
		s.d.Log.LogAttrs(ctx, slog.LevelError, "password of an unverified account not voided after a failed registration",
			slog.String("err", err.Error()))
	}
}

// supersedePending ends old, an unverified account its caller locked,
// because a new registration of its address arrived (BE-268). Nobody has
// proven the address yet, so the newer registration replaces the older
// one rather than being merged into it: the e-mail tokens of old are
// deleted (every link old was sent dies) and old becomes the tombstone of
// an erasure (02 §5.1), its password, names and birth date gone. What
// other modules hold under old's ID (its consents, its terms acceptance,
// its audit trail) stays with the tombstone and never reaches next, the
// account that replaces it; an İYS submission that waited for the address
// is cancelled in the same transaction (cancelHeldIYS, BE-267). An
// unverified account never signed in (sessions.go): it has no session,
// second factor, phone or student verification to carry over.
func (s *service) supersedePending(ctx context.Context, old User, next uuid.UUID) error {
	if err := endPending(ctx, s.subjects(), old.ID, s.now()); err != nil {
		return err
	}
	if err := s.cancelHeldIYS(ctx, old.ID); err != nil {
		return err
	}
	return s.d.Audit.Log(ctx, event(authz.IdentityAccountRegister, audit.Success, resourceUser, old.ID, supersededMeta(next)))
}

// endPending turns the unverified account id, locked by its caller, into
// the tombstone of an erasure and deletes the links it was sent
// (supersedePending; the operator's bootstrap).
func endPending(ctx context.Context, st subjectStore, id uuid.UUID, at time.Time) error {
	if _, err := st.DeleteUserEmailTokens(ctx, id); err != nil {
		return err
	}
	_, err := st.EraseUser(ctx, id, at)
	return err
}

// supersededMeta is the audit metadata of an unverified account that gave
// way to the account next.
func supersededMeta(next uuid.UUID) map[string]any {
	return map[string]any{"result": "superseded", "superseded_by": next.String()}
}

// setsPasswordByLink reports whether u is an unverified account without a
// password (BE-268): its address was registered more than once, so it waits
// for the link that sets its password (a password reset link, which also
// proves the address; signupPasswordTemplate).
func (u User) setsPasswordByLink() bool {
	return u.Status == StatusPendingEmail && u.PasswordHash == ""
}

// finishesSignUp reports whether a mailed link that sets the password of u
// finishes a sign-up: u waits for its first one (setsPasswordByLink), or a
// verification link sent before the form's password was voided opened it
// without one (BE-269, owner_change.go). An account that holds a platform
// role has left the sign-up: its password reset is an ordinary one, never
// held back by the sign-up e-mail budget (the operator's bootstrap removes
// the password of the account it promotes).
func (s *service) finishesSignUp(ctx context.Context, u User) (bool, error) {
	if u.setsPasswordByLink() {
		return true, nil
	}
	if u.PasswordHash != "" || u.Status != StatusActive || u.OwnerSince == nil {
		return false, nil
	}
	roles, err := s.roles().PlatformRoles(ctx, u.ID)
	return len(roles) == 0, err
}

// checkConsents validates the registration consents against the consent
// texts before the address is looked up, so that a taken address and a new
// one fail (or pass) alike: no purpose twice, and every proof names the
// current consent text of its purpose with the digest of its body.
func (s *service) checkConsents(ctx context.Context, cs []ConsentGrant) error {
	seen := map[consent.Purpose]bool{}
	for i, c := range cs {
		loc := "body.consents[" + strconv.Itoa(i) + "]"
		switch {
		case seen[c.Purpose]:
			return invalid(ErrDuplicateConsent, loc+".purpose_code", "is listed twice")
		case c.NoticeVersionID == uuid.Nil() || len(c.TextSHA256) == 0:
			return invalid(consent.ErrProofRequired, loc, "notice_version_id and text_sha256 are required")
		}
		seen[c.Purpose] = true
		n, err := s.d.Notices.NoticeByID(ctx, c.NoticeVersionID)
		switch {
		case isNotFound(err):
			return invalid(consent.ErrNoticeNotCurrent, loc+".notice_version_id", "is not a current consent text")
		case err != nil:
			return err
		case n.Kind != consent.KindConsentText || n.Purpose != c.Purpose:
			return invalid(consent.ErrNoticeMismatch, loc+".notice_version_id", "is not the consent text of this purpose")
		case !n.Published:
			return invalid(consent.ErrNoticeNotCurrent, loc+".notice_version_id", "is not a current consent text")
		case subtle.ConstantTimeCompare(n.BodySHA256, c.TextSHA256) != 1:
			return invalid(consent.ErrTextMismatch, loc+".text_sha256", "does not match the consent text")
		}
	}
	return nil
}

// checkPrivacyNotice requires the current privacy notice of the persona's
// audience (or of audience all).
func (s *service) checkPrivacyNotice(ctx context.Context, id uuid.UUID, audience consent.Audience) error {
	bad := invalid(ErrPrivacyNoticeInvalid, "body.privacy_notice_version_id", "must be the current privacy notice")
	if id == uuid.Nil() {
		return bad
	}
	n, err := s.d.Notices.NoticeByID(ctx, id)
	switch {
	case isNotFound(err):
		return bad
	case err != nil:
		return err
	}
	if n.Kind != consent.KindPrivacyNotice || !n.Published || (n.Audience != audience && n.Audience != consent.AudienceAll) {
		return bad
	}
	return nil
}
