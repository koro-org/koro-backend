package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
	"uuid"

	"github.com/danielgtaylor/huma/v2"
	"github.com/redis/go-redis/v9"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/consent"
	"koro/internal/identity"
	"koro/internal/platform/config"
	"koro/internal/platform/crypto"
	"koro/internal/platform/crypto/rewrap"
	"koro/internal/platform/db"
	"koro/internal/platform/netgsmapi"
	"koro/internal/platform/obs"
	"koro/internal/platform/passwd"
	"koro/internal/platform/privacy"
	"koro/internal/platform/problem"
	smsmailpit "koro/internal/platform/sms/mailpit"
	smsnetgsm "koro/internal/platform/sms/netgsm"
	"koro/internal/platform/sms/smsfake"
)

// identityWiring wires the identity module (L4; 01 §4.6). First owner: BE-014.
// Only tickets of the identity module edit this file (BE-001 R4).
//
// Seams (nil in production unless noted):
//
//	store    nil → identity.NewGormStore over the app_rw pool
//	tx       nil → the app_rw pool's TxManager; tests preset db.NopTx
//	deriver  nil → crypto.Deriver over CRYPTO_TOKEN_KEYS (e-mail tokens)
//	hasher   nil → passwd.Hasher over passwd (passwordHasher). Only `koro
//	         api` sets passwd (cmd_api.go): the worker never hashes, so
//	         there every password operation answers 503
//	passwd   the passwd configuration section of `koro api`; its
//	         PASSWORD_MIN_LENGTH becomes identity's shortest password
//	         (BE-237; nil → identity.DefaultPasswordMinLen), and a value
//	         below that default is logged as a warning at start
//	cfg      tests only; nil → the identity section of the configuration
//	secrets  nil → the shared envelope c.keys.envelope() (TOTP secrets;
//	         BE-055/T-185: OpenBao Transit or the local KEK); the column
//	         mfa_totp.secret_enc is declared for crypto.rewrap
//	challenges nil → Redis (c.infra.redis; 5-minute MFA login challenges,
//	         06 H-16, and the open changes of an authenticator app, BE-311);
//	         without Redis (openapi) MFA answers 503. memChallenges
//	         (tests) → identity.MemChallenges on the container clock
//	domains  nil → hooks.domainResolver, read at call time (directory,
//	         BE-020); both nil → every domain is unknown: 422
//	         identity.edu_domain_unknown, the document path stays open
//	         (BE-018 safe default: nobody becomes a student by e-mail)
//	universityNames set by directory's build, read at call time (T-223,
//	         BE-185); nil → answers carry the university ID only
//	sms      nil → the adapter SMS_PROVIDER names (smsSenders; BE-172):
//	         none leaves it nil (every SMS operation answers 503), mem is
//	         smsfake, mailpit the dev SMS box (BE-178), netgsm Netgsm's
//	         OTP route. Tests preset smsfake.
//	pace     nil → identity's runtime timer: the operations that look an
//	         account up by an address answer after identity.AnswerFloor
//	         (BE-195, BE-200). The in-memory test container presets one
//	         that answers at once.
//
// What identity provides to others, all set in build:
//
//	c.actors        the real ActorResolver (cmd/koro/actor.go), only when
//	                nil (the authz matrix presets its persona resolver)
//	c.consent.reauth the re-authentication verifier of consent's R
//	                operations (06 H-42), only when nil (tests preset a fake)
//	c.terms         the terms gate's check (BE-124; apiMiddleware installs
//	                httpx.TermsGate over it), only when nil
//	c.consent.termsPublished what a published terms of use version
//	                triggers (BE-124: the gate drops its cached versions,
//	                identity.notify_terms_published is queued), only when nil
//	c.notify.platformAdmins the platform_admins in effect (06 H-33) for
//	                notify's admin alerts (06 H-40), only when nil
//	c.privacy       the identity KVKK provider (kvkk calls it last)
//	c.sweepers      the identity retention sweeper (student documents and
//	                verifications, role history, privileged account
//	                requests; BE-057)
//
// Consumed: c.consent.svc (registration consents, privacy notice lookup,
// the terms of use ledger: registration, acceptTerms, getMe; BE-118),
// c.notify.svc (worker e-mails), c.audit.svc, c.files.svc (student
// documents: Get, Attach, PresignGet, Delete — 01 §6.3, T-221),
// hooks.memberships and hooks.domainResolver (read at call time, so orgs
// and directory may fill them later), hooks.retention and hooks.destruction
// (kvkk; the unverified account cleanup records its batches, BE-265).
type identityWiring struct {
	store   identity.Store
	tx      db.TxManager
	deriver *crypto.Deriver
	hasher  identity.PasswordHasher
	passwd  *config.Passwd
	cfg     *config.Identity

	secrets       identity.SecretBox
	challenges    identity.ChallengeStore
	memChallenges bool

	domains         identity.DomainResolver
	universityNames identity.UniversityNames
	sms             identity.SMSSender
	pace            identity.Pacer

	// late is the container, kept for the late-bound reads above and for
	// the matrix fixtures (student documents live in the files store).
	late *container

	mod identity.Module
	svc identity.Service // set by build
}

// passwordHasher is the Hasher over PASSWORD_PEPPER and PASSWORD_PEPPERS
// (`koro api` and `koro seed demo`).
func passwordHasher(cfg config.Passwd) (*passwd.Hasher, error) {
	peppers, err := cfg.PepperList()
	if err != nil {
		return nil, err
	}
	return passwd.NewRotating(peppers, cfg.ActivePepper(), cfg.Concurrency)
}

func (w *identityWiring) build(c *container) error {
	cfg := c.infra.cfg.Identity
	if w.cfg != nil {
		cfg = *w.cfg
	}
	store, tx := w.store, w.tx
	if store == nil {
		if c.infra.db == nil {
			return errors.New("identity: no store (database not opened)")
		}
		store = identity.NewGormStore(c.infra.db.ORM)
	}
	if tx == nil {
		tx = c.infra.db.Tx
	}
	deriver := w.deriver
	if deriver == nil {
		keys, err := crypto.ParseKeyring(c.infra.platform.Crypto.TokenKeys.Reveal())
		if err != nil {
			return fmt.Errorf("identity: CRYPTO_TOKEN_KEYS: %w", err)
		}
		if deriver, err = crypto.NewDeriver(keys); err != nil {
			return fmt.Errorf("identity: CRYPTO_TOKEN_KEYS: %w", err)
		}
	}
	hasher := w.hasher
	if hasher == nil && w.passwd != nil {
		h, err := passwordHasher(*w.passwd)
		if err != nil {
			return fmt.Errorf("identity: %w", err)
		}
		hasher = h
	}
	// TOTP secrets: the shared envelope of platform/crypto (BE-055, T-185;
	// OpenBao Transit or the local KEK), never a LocalKEK of identity's own.
	secrets := w.secrets
	if secrets == nil {
		env, err := c.keys.envelope()
		if err != nil {
			return fmt.Errorf("identity: TOTP secrets: %w", err)
		}
		secrets = env
	}
	if err := c.keys.addRewrap(rewrap.Column{Name: "identity.mfa_totp.secret_enc", Table: "mfa_totp", Key: "user_id",
		Column: "secret_enc", PurposePrefix: identity.TOTPSecretPurposePrefix, PurposeColumn: "user_id"}); err != nil {
		return fmt.Errorf("identity: %w", err)
	}
	sender := w.sms
	if sender == nil {
		name := c.infra.platform.SMS.Provider
		if name == "" { // a container built without the configuration loader
			name = config.SMSProviderNone
		}
		s, err := smsSenders(c, c.infra.platform.SMS).pick("SMS_PROVIDER", name)
		if err != nil {
			return fmt.Errorf("identity: %w", err)
		}
		sender = s
	}
	challenges := w.challenges
	switch {
	case challenges != nil:
	case w.memChallenges:
		challenges = identity.NewMemChallenges(c.infra.clock)
	case c.infra.redis != nil:
		challenges = redisChallenges{rdb: c.infra.redis}
	}
	d := identity.Deps{
		Store: store, Tx: tx, Outbox: c.infra.outbox, Queue: c.infra.queue, Audit: c.audit.svc,
		Clock: c.infra.clock, Log: c.infra.log.With("module", "identity"), Limiter: c.infra.limiter,
		Deriver: deriver, Consent: c.consent.svc, Terms: c.consent.svc, Notices: noticeLookup{svc: c.consent.svc}, Mailer: c.notify.svc,
		LinkBaseURL: cfg.LinkBaseURL,
		Memberships: func(ctx context.Context, userID uuid.UUID) ([]authz.Membership, error) {
			if h := c.hooks.memberships; h != nil {
				return h(ctx, userID)
			}
			return nil, nil
		},
		Hasher: hasher, Secrets: secrets, Challenges: challenges, SMS: sender, Pace: w.pace,
		SMSBudget: identity.SMSBudget{PerHour: c.infra.platform.SMS.BudgetPerHour, PerDay: c.infra.platform.SMS.BudgetPerDay},
		// BE-265: the sign-up e-mail budget and the destruction record of
		// the unverified account cleanup (kvkk, read at call time).
		SignupEmailBudget: identity.Budget{PerHour: cfg.SignupEmailBudgetPerHour, PerDay: cfg.SignupEmailBudgetPerDay},
		Destructions:      identityDestructions{c: c},
		// BE-267: the cleanup cancels the waiting İYS submissions of the
		// accounts it erases, in the batch's transaction (consent is L2,
		// built before identity).
		IYSHolds: c.consent.svc,
		Domains: func(ctx context.Context, domain string) (uuid.UUID, bool, error) {
			if w.domains != nil {
				return w.domains(ctx, domain)
			}
			if h := c.hooks.domainResolver; h != nil {
				return h(ctx, domain)
			}
			return uuid.Nil(), false, nil // directory not wired: unknown (422, document path)
		},
		UniversityNames: func(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
			if w.universityNames != nil {
				return w.universityNames(ctx, ids)
			}
			return nil, nil
		},
	}
	if fs := c.files.svc; fs != nil {
		d.Files = fs
	}
	if w.passwd != nil { // koro api: PASSWORD_MIN_LENGTH (BE-237); elsewhere no password is set
		d.PasswordMinLen = w.passwd.MinLength
		if d.PasswordMinLen < identity.DefaultPasswordMinLen {
			c.infra.log.Warn("identity: PASSWORD_MIN_LENGTH is below the recommended minimum; the list, pattern and personal-data checks carry the rest",
				slog.Int("min_length", d.PasswordMinLen), slog.Int("recommended", identity.DefaultPasswordMinLen))
		}
	}
	mod, err := identity.New(d)
	if err != nil {
		return err
	}
	w.mod, w.svc, w.secrets, w.challenges, w.sms, w.late = mod, mod.Service, secrets, challenges, sender, c
	c.privacy = append(c.privacy, mod.Privacy)
	c.sweepers = append(c.sweepers, mod.Sweeper)
	if c.actors == nil {
		c.actors = actorResolver{auth: mod.Service, students: mod.Students, clock: c.infra.clock}
	}
	if c.terms == nil { // the terms gate (BE-124)
		c.terms = mod.TermsGate
	}
	if c.consent.termsPublished == nil { // a published terms version: gate cache + reader notices (BE-124)
		c.consent.termsPublished = mod.TermsPublished
	}
	if c.notify.platformAdmins == nil { // 06 H-40 admin alerts (BE-015 hook)
		c.notify.platformAdmins = mod.PlatformAdmins
	}
	if c.notify.unrevokedSessions == nil { // the push transport's session gate (BE-182)
		c.notify.unrevokedSessions = mod.UnrevokedSessionIDs
	}
	if c.consent.reauth == nil {
		svc := mod.Service
		c.consent.reauth = func(ctx context.Context, userID uuid.UUID, password, totpCode string) (audit.Proven, error) {
			return svc.Verify(ctx, userID, identity.ReauthProof{Password: password, TOTPCode: totpCode})
		}
	}
	return nil
}

// tasks: identity.email_token_issued → identity.send_email_token,
// identity.new_sign_in_detected → identity.send_new_sign_in_alert (BE-209),
// identity.account_promoted → identity.send_promotion_notice (BE-269),
// identity.send_sms_code and identity.sms_codes_cleanup (BE-172),
// file.rejected → identity.remove_rejected_document (T-176); the
// identity.send_security_notice, identity.send_role_alert and
// identity.send_edu_notice tasks; identity.sessions_cleanup (03:30) and
// identity.email_tokens_cleanup (03:35) on the low queue,
// identity.edu_expire (00:30) and identity.edu_renewal_reminders (10:00)
// (01 §7); identity.unverified_accounts_cleanup (03:45, low; BE-265).
func (w *identityWiring) tasks(c *container) {
	w.mod.Subscribe(c.infra.subs)
	for _, t := range w.mod.Tasks() {
		c.infra.jobs.Handle(t)
	}
	sessions := c.retention("session_expired", 0, identity.DefaultRetention)
	tokens := c.retention("email_token", 0, identity.DefaultRetention)
	for _, j := range w.mod.Jobs(identity.Retention(sessions), identity.Retention(tokens)) {
		c.infra.jobs.Schedule(j)
	}
	// BE-172: identity.sms_codes_cleanup (03:40, low; retention sms_code).
	for _, j := range w.mod.SMSCodeJobs(identity.Retention(c.retention("sms_code", 0, identity.SMSCodeRetention))) {
		c.infra.jobs.Schedule(j)
	}
	// BE-265: identity.unverified_accounts_cleanup (03:45, low; retention
	// unverified_account, which switches the run off).
	unverified := policyRetention(c, identity.PolicyUnverifiedAccount, identity.UnverifiedAccountRetention)
	for _, j := range w.mod.UnverifiedAccountJobs(unverified) {
		c.infra.jobs.Schedule(j)
	}
}

// policyRetention is c.retention for a cleanup whose policy switches it off
// (BE-265): a disabled or missing policy skips the run
// (identity.ErrRetentionOff) instead of falling back to def; without kvkk
// (hooks.retention nil: tests, openapi) def applies.
func policyRetention(c *container, code string, def time.Duration) identity.Retention {
	return func(ctx context.Context) (time.Duration, error) {
		h := c.hooks.retention
		if h == nil {
			return def, nil
		}
		d, found, err := h(ctx, code)
		switch {
		case err != nil:
			return 0, fmt.Errorf("retention %s: %w", code, err)
		case !found:
			return 0, identity.ErrRetentionOff
		}
		return d, nil
	}
}

// identityDestructions adapts hooks.destruction (kvkk, L13; filled after
// identity is built) to the destruction record of the unverified account
// cleanup, read at call time (BE-265). A missing hook is an error: the
// batch rolls back rather than erase unrecorded.
type identityDestructions struct{ c *container }

func (r identityDestructions) Record(ctx context.Context, d privacy.Destruction) error {
	h := r.c.hooks.destruction
	if h == nil {
		return errors.New("identity: kvkk destruction record is not wired")
	}
	return h(ctx, d)
}

// metrics registers identity's counters on the process's registry; nil m →
// metrics off:
//
//	koro_sms_codes_total{purpose, outcome} (BE-181): the API counts the
//	  codes the budget and the reset ceiling refuse, the worker the sends
//	koro_signups_total{persona, result} (BE-265): the API counts the
//	  accepted registrations
//	koro_signup_emails_total{kind, outcome} (BE-265): the worker counts
//	  the sign-up e-mails sent and deferred by the budget
//	koro_signin_failed_total{step, reason} (BE-305): the API counts the
//	  sign-ins refused for their credentials or account
func (w *identityWiring) metrics(m *obs.Metrics) error {
	return errors.Join(
		identityCounter(m, "koro_sms_codes_total",
			"SMS codes by purpose and outcome (sent, rejected, retried: the worker's sends; budget_refused, reset_closed: refused by the API).",
			[2]string{"purpose", "outcome"}, w.mod.SMSCounters),
		identityCounter(m, "koro_signups_total",
			"Accepted registrations by signup persona and result (created: a new unverified account; existing: the address had one).",
			[2]string{"persona", "result"}, w.mod.SignupCounters),
		identityCounter(m, "koro_signup_emails_total",
			"E-mails an anonymous sign-up causes, by kind (verify, signup_attempt) and outcome (sent; deferred: the budget was spent, one more wait in the queue).",
			[2]string{"kind", "outcome"}, w.mod.SignupEmailCounters),
		identityCounter(m, "koro_signin_failed_total",
			"Sign-ins refused with 401 by step (password, second_factor) and reason; an attempt over a rate limit is in koro_ratelimit_rejected_total.",
			[2]string{"step", "reason"}, w.mod.SignInFailureCounters),
	)
}

// identityCounter registers one two-label identity counter read at scrape
// time.
func identityCounter(m *obs.Metrics, name, help string, labels [2]string, read func() []identity.CounterSample) error {
	return m.CounterFunc(name, help, labels[:], func() []obs.Sample {
		cs := read()
		out := make([]obs.Sample, len(cs))
		for i, s := range cs {
			out[i] = obs.Sample{Labels: []string{s.Labels[0], s.Labels[1]}, Value: float64(s.Value)}
		}
		return out
	})
}

// smsSenders is the selection map of the SMS port (SMS_PROVIDER; BE-172,
// config.SMSProviders): none has no adapter (nil: identity's SMS
// operations answer 503 identity.sms_unavailable), mem keeps the messages
// in process memory and mailpit hands every SMS to the local Mailpit as an
// e-mail (development; both refused in staging and prod by the
// configuration, BE-178), netgsm sends by Netgsm's OTP route over the account
// pattern shared with the İYS adapter (netgsmapi). Every adapter passes
// internal/platform/sms/smscontract.
func smsSenders(c *container, cfg config.SMS) adapters[identity.SMSSender] {
	return adapters[identity.SMSSender]{
		config.SMSProviderNone: func() (identity.SMSSender, error) { return nil, nil },
		config.SMSProviderMem:  func() (identity.SMSSender, error) { return smsfake.New(), nil },
		config.SMSProviderMailpit: func() (identity.SMSSender, error) {
			a, err := smsmailpit.New(smsmailpit.Config{Addr: cfg.MailpitAddr, Timeout: cfg.Timeout})
			if err != nil {
				return nil, err
			}
			return a, nil
		},
		config.SMSProviderNetgsm: func() (identity.SMSSender, error) {
			n := cfg.Netgsm
			a, err := smsnetgsm.New(smsnetgsm.Config{
				Account: netgsmapi.Account{BaseURL: n.BaseURL, Username: n.Username, Password: n.Password.Reveal(), Timeout: cfg.Timeout},
				Header:  n.Header, Clock: c.infra.clock, Log: c.infra.log.With("module", "identity", "sms", "netgsm"),
			})
			if err != nil {
				return nil, err
			}
			return a, nil
		},
	}
}

// routes: the identity operations of BE-014, BE-016 and BE-018 (04 §2.1,
// plus adminApprovePlatformRole of 06 H-17); w.svc is nil under `koro
// openapi`, which Register tolerates.
func (w *identityWiring) routes(c *container, api huma.API) { identity.Register(api, w.svc) }

// noticeLookup adapts consent.Service.GetNotice to identity.NoticeLookup:
// published and retired versions are found (anonymous reader), drafts are
// not.
type noticeLookup struct{ svc consent.Service }

func (n noticeLookup) NoticeByID(ctx context.Context, id uuid.UUID) (identity.NoticeInfo, error) {
	if n.svc == nil {
		return identity.NoticeInfo{}, problem.ErrUnavailable
	}
	v, err := n.svc.GetNotice(ctx, authz.Anonymous(), id)
	if err != nil {
		return identity.NoticeInfo{}, err
	}
	info := identity.NoticeInfo{
		ID: v.ID, Kind: v.Kind, Audience: v.Audience, Version: v.Version, BodySHA256: v.BodySHA256,
		Published: v.Status() == consent.StatusPublished,
	}
	if v.PurposeCode != nil {
		info.Purpose = *v.PurposeCode
	}
	return info, nil
}

// redisChallenges is identity.ChallengeStore over the queue's Redis
// (06 H-16: MFA login challenges live 5 minutes in Redis; the open change of
// an authenticator app 15, BE-311). Keys are already digests or account IDs
// (identity never hands over a usable challenge ID); Take is GETDEL, so a
// challenge is used at most once even under concurrency.
type redisChallenges struct{ rdb redis.UniversalClient }

const redisChallengePrefix = "koro:"

func (r redisChallenges) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if ttl <= 0 {
		return fmt.Errorf("identity challenge: ttl %s", ttl)
	}
	return r.rdb.Set(ctx, redisChallengePrefix+key, value, ttl).Err()
}

func (r redisChallenges) Get(ctx context.Context, key string) ([]byte, bool, error) {
	return redisValue(r.rdb.Get(ctx, redisChallengePrefix+key))
}

func (r redisChallenges) Take(ctx context.Context, key string) ([]byte, bool, error) {
	return redisValue(r.rdb.GetDel(ctx, redisChallengePrefix+key))
}

// redisValue is the value a command read; found=false when there is no key.
func redisValue(cmd *redis.StringCmd) (value []byte, found bool, err error) {
	b, err := cmd.Bytes()
	switch {
	case errors.Is(err, redis.Nil):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	return b, true, nil
}
