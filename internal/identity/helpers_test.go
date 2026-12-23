package identity_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/consent"
	"koro/internal/identity"
	"koro/internal/notify"
	"koro/internal/platform/civil"
	"koro/internal/platform/clock"
	"koro/internal/platform/crypto"
	"koro/internal/platform/db"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/obs"
	"koro/internal/platform/outbox"
	"koro/internal/platform/passwd"
	"koro/internal/platform/problem"
	"koro/internal/platform/queue"
	"koro/internal/platform/ratelimit"
)

// goodPassword passes the policy (15+ characters, not common).
const goodPassword = "Mavi-Kayik-Bogazda-1923"

var sharedHasher = sync.OnceValue(func() *passwd.Hasher {
	h, err := passwd.New([]byte("identity-unit-test-pepper-identity-unit"), 8)
	if err != nil {
		panic(err)
	}
	return h
})

// countingHasher counts the argon2id work of each path (05 §14.1: unknown
// and known accounts cost the same).
type countingHasher struct {
	h                   *passwd.Hasher
	hash, verify, dummy atomic.Int64
}

func (c *countingHasher) Hash(ctx context.Context, pw string) (string, error) {
	c.hash.Add(1)
	return c.h.Hash(ctx, pw)
}

func (c *countingHasher) Verify(ctx context.Context, pw, enc string) (bool, bool, error) {
	c.verify.Add(1)
	return c.h.Verify(ctx, pw, enc)
}

func (c *countingHasher) VerifyDummy(ctx context.Context, pw string) error {
	c.dummy.Add(1)
	return c.h.VerifyDummy(ctx, pw)
}

// argon2 returns the number of argon2id verifications so far.
func (c *countingHasher) argon2() int64 { return c.verify.Load() + c.dummy.Load() }

// auditRec is the real audit service over its memory store that also
// remembers the accepted events.
type auditRec struct {
	svc    audit.Logger
	mu     sync.Mutex
	events []audit.Event
}

func (a *auditRec) Log(ctx context.Context, e audit.Event) error {
	if err := a.svc.Log(ctx, e); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, e)
	return nil
}

func (a *auditRec) of(action string) []audit.Event {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []audit.Event
	for _, e := range a.events {
		if e.Action == action {
			out = append(out, e)
		}
	}
	return out
}

// count returns how many events were accepted.
func (a *auditRec) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.events)
}

// fakeRecorder records consents (and the transaction they ran in).
type fakeRecorder struct {
	mu    sync.Mutex
	calls []consent.RecordInput
	txs   []any
	err   error

	withdrawn   []uuid.UUID // the accounts whose consents were withdrawn (BE-269)
	withdrawTxs []any
	withdrawErr error
}

func (f *fakeRecorder) Record(ctx context.Context, in consent.RecordInput) (uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, in)
	f.txs = append(f.txs, ctx.Value(txKey{}))
	return uuid.NewV7(), f.err
}

// WithdrawUnproven counts the grants recorded for userID.
func (f *fakeRecorder) WithdrawUnproven(ctx context.Context, userID uuid.UUID) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.withdrawn = append(f.withdrawn, userID)
	f.withdrawTxs = append(f.withdrawTxs, ctx.Value(txKey{}))
	n := 0
	for _, c := range f.calls {
		if c.UserID == userID && c.Action == consent.Granted {
			n++
		}
	}
	return n, f.withdrawErr
}

// notices is the fake consent notice lookup: one current privacy notice
// for students, one consent text of commercial_email, the current terms of
// use (audience all) and a retired version of the terms.
type notices struct {
	privacy, ccEmail, terms, oldTerms identity.NoticeInfo
}

const ccText = "Ticari ileti onayı metni"

func newNotices() notices {
	sum := consent.BodyDigest(ccText)
	return notices{
		privacy: identity.NoticeInfo{ID: uuid.NewV7(), Kind: consent.KindPrivacyNotice, Audience: consent.AudienceStudent, Published: true},
		ccEmail: identity.NoticeInfo{ID: uuid.NewV7(), Kind: consent.KindConsentText, Purpose: consent.PurposeCommercialEmail,
			Audience: consent.AudienceAll, BodySHA256: sum, Published: true},
		terms: identity.NoticeInfo{ID: uuid.NewV7(), Kind: consent.KindTermsOfUse, Audience: consent.AudienceAll, Version: "2026.10.01",
			BodySHA256: consent.BodyDigest("Kullanım koşulları"), Published: true},
		oldTerms: identity.NoticeInfo{ID: uuid.NewV7(), Kind: consent.KindTermsOfUse, Audience: consent.AudienceAll, Version: "2026.09.01",
			BodySHA256: consent.BodyDigest("Eski kullanım koşulları")},
	}
}

func (n notices) NoticeByID(_ context.Context, id uuid.UUID) (identity.NoticeInfo, error) {
	for _, x := range []identity.NoticeInfo{n.privacy, n.ccEmail, n.terms, n.oldTerms} {
		if x.ID == id {
			return x, nil
		}
	}
	return identity.NoticeInfo{}, problem.ErrNotFound
}

// fakeTerms is consent's terms ledger over the fake notices: the current
// terms of use are current (any audience); acceptances in memory, one per
// (user, version), with the transaction each call ran in.
type fakeTerms struct {
	mu       sync.Mutex
	current  identity.NoticeInfo
	calls    []consent.TermsInput
	txs      []any
	accepted []consent.TermsAcceptance
	err      error

	statusReads, currentReads int
	// inForceFor, when set, limits the readers the current terms are in
	// force for (Current answers consent.ErrNoNotice to the others).
	inForceFor func(consent.NoticeKey) bool
}

func (f *fakeTerms) CheckTerms(_ context.Context, id uuid.UUID, _ consent.Audience) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id != f.current.ID || !f.current.Published {
		return consent.ErrTermsNotCurrent
	}
	return nil
}

func (f *fakeTerms) RecordTerms(ctx context.Context, in consent.TermsInput) (consent.TermsAcceptance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, in)
	f.txs = append(f.txs, ctx.Value(txKey{}))
	switch {
	case f.err != nil:
		return consent.TermsAcceptance{}, f.err
	case in.NoticeVersionID != f.current.ID || !f.current.Published:
		return consent.TermsAcceptance{}, consent.ErrTermsNotCurrent
	}
	for _, a := range f.accepted {
		if a.UserID == in.UserID && a.NoticeVersionID == in.NoticeVersionID && a.AfterOwnerChange == in.AfterOwnerChange {
			return a, nil
		}
	}
	a := consent.TermsAcceptance{ID: uuid.NewV7(), UserID: in.UserID, NoticeVersionID: in.NoticeVersionID,
		TextSHA256: f.current.BodySHA256, Channel: in.Channel, AfterOwnerChange: in.AfterOwnerChange, AcceptedAt: time.Date(2026, 10, 3, 9, 0, 0, 0, time.UTC)}
	f.accepted = append(f.accepted, a)
	return a, nil
}

func (f *fakeTerms) TermsStatus(_ context.Context, userID uuid.UUID, _ consent.Audience, _ string) (consent.TermsStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statusReads++
	var st consent.TermsStatus
	if f.current.Published {
		st.Current = &consent.Notice{ID: f.current.ID, Kind: f.current.Kind, Audience: f.current.Audience, Version: f.current.Version}
	}
	for i := len(f.accepted) - 1; i >= 0; i-- {
		a := f.accepted[i]
		if a.UserID != userID {
			continue
		}
		if st.Current != nil && a.NoticeVersionID == st.Current.ID {
			st.Accepted = &a
			break
		}
		if st.Accepted == nil {
			st.Accepted = &a
		}
	}
	st.Required = st.Current != nil && (st.Accepted == nil || st.Accepted.NoticeVersionID != st.Current.ID)
	return st, nil
}

// Current returns the current terms of use for every audience and locale
// (BE-124: the gate's version in force) and counts the reads.
func (f *fakeTerms) Current(_ context.Context, key consent.NoticeKey) (consent.Notice, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.currentReads++
	if key.Kind != consent.KindTermsOfUse || !f.current.Published || f.inForceFor != nil && !f.inForceFor(key) {
		return consent.Notice{}, consent.ErrNoNotice
	}
	return consent.Notice{ID: f.current.ID, Kind: f.current.Kind, Audience: f.current.Audience, Version: f.current.Version}, nil
}

// reads returns how many TermsStatus and Current calls the fake answered.
func (f *fakeTerms) reads() (status, current int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.statusReads, f.currentReads
}

// publish makes n the current terms of use (a new version).
func (f *fakeTerms) publish(n identity.NoticeInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n.Published = true
	f.current = n
}

// retire leaves no terms of use published.
func (f *fakeTerms) retire() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.current.Published = false
}

// mailer records the messages notify would send.
type mailer struct {
	mu   sync.Mutex
	msgs []notify.Message
}

func (m *mailer) Send(_ context.Context, msg notify.Message) (uuid.UUID, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.msgs = append(m.msgs, msg)
	return uuid.NewV7(), nil
}

func (m *mailer) sent() []notify.Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.msgs)
}

// txKey marks the transaction a call ran in (commitSpyTx).
type txKey struct{}

// commitSpyTx is db.NopTx that numbers its outermost transactions and remembers
// whether each one committed.
type commitSpyTx struct {
	n      atomic.Int64
	mu     sync.Mutex
	failed []any
}

func (s *commitSpyTx) WithTx(ctx context.Context, fn func(ctx context.Context) error) error {
	if ctx.Value(txKey{}) != nil {
		return fn(ctx)
	}
	id := s.n.Add(1)
	err := db.NopTx{}.WithTx(context.WithValue(ctx, txKey{}, id), fn)
	if err != nil {
		s.mu.Lock()
		s.failed = append(s.failed, id)
		s.mu.Unlock()
	}
	return err
}

func (s *commitSpyTx) WithSerializableTx(ctx context.Context, fn func(ctx context.Context) error) error {
	return s.WithTx(ctx, fn)
}

// spyStore remembers the transaction InsertUser ran in.
type spyStore struct {
	*identity.MemStore
	mu       sync.Mutex
	insertTx []any
}

func (s *spyStore) InsertUser(ctx context.Context, u identity.User) error {
	s.mu.Lock()
	s.insertTx = append(s.insertTx, ctx.Value(txKey{}))
	s.mu.Unlock()
	return s.MemStore.InsertUser(ctx, u)
}

// noPace answers at once: the answer floor (identity.AnswerFloor) is
// measured with the production timer in a synctest bubble
// (answer_floor_test.go), every other test skips it.
type noPace struct{}

func (noPace) Start(time.Duration) func(context.Context) { return func(context.Context) {} }

// env is an identity module over in-memory stores (05 §13.2).
type env struct {
	clk       *clock.Fake
	store     *spyStore
	tx        *commitSpyTx
	out       *outbox.Mem
	q         *queue.Mem
	lim       *ratelimit.Mem
	audit     *auditRec
	consent   *fakeRecorder
	terms     *fakeTerms
	notices   notices
	mail      *mailer
	hasher    *countingHasher
	members   map[uuid.UUID][]authz.Membership
	mod       identity.Module
	svc       identity.Service
	subs      *outbox.Registry
	delivered int
	chal      *identity.MemChallenges
}

// testEnvelope seals TOTP secrets (fixed local KEK).
var testEnvelope = sync.OnceValue(func() *crypto.Envelope {
	kek, err := crypto.NewLocalKEK([]crypto.Key{{ID: "k1", Secret: []byte("identity-unit-kek-32-bytes-long!")}})
	if err != nil {
		panic(err)
	}
	env, err := crypto.NewEnvelope(kek)
	if err != nil {
		panic(err)
	}
	return env
})

func newEnv(t *testing.T, opts ...func(*identity.Deps)) *env {
	t.Helper()
	clk := clock.NewFake(time.Date(2026, 10, 3, 9, 0, 0, 0, time.UTC))
	der, err := crypto.NewDeriver([]crypto.Key{{ID: "k1", Secret: []byte("identity-unit-token-key-identity-unit-token")}})
	if err != nil {
		t.Fatal(err)
	}
	e := &env{
		clk: clk, store: &spyStore{MemStore: identity.NewMemStore(clk.Now)}, tx: &commitSpyTx{}, out: outbox.NewMem(clk), q: queue.NewMem(),
		lim: ratelimit.NewMem(clk), consent: &fakeRecorder{}, notices: newNotices(), mail: &mailer{},
		hasher: &countingHasher{h: sharedHasher()}, members: map[uuid.UUID][]authz.Membership{}, subs: outbox.NewRegistry(),
		chal: identity.NewMemChallenges(clk),
	}
	e.terms = &fakeTerms{current: e.notices.terms}
	e.audit = &auditRec{svc: audit.New(audit.Deps{Store: audit.NewMemStore(), Tx: db.NopTx{}, Clock: clk, Log: obs.Discard()}).Service}
	d := identity.Deps{
		Store: e.store, Tx: e.tx, Outbox: e.out, Queue: e.q, Audit: e.audit, Clock: clk, Log: obs.Discard(),
		Limiter: e.lim, Deriver: der, Consent: e.consent, Terms: e.terms, Notices: e.notices, Mailer: e.mail,
		LinkBaseURL: "https://app.koro.test", Hasher: e.hasher, Secrets: testEnvelope(), Challenges: e.chal,
		Memberships: func(_ context.Context, id uuid.UUID) ([]authz.Membership, error) { return e.members[id], nil },
		Pace:        noPace{},
	}
	for _, o := range opts {
		o(&d)
	}
	mod, err := identity.New(d)
	if err != nil {
		t.Fatal(err)
	}
	e.mod, e.svc = mod, holder{mod.Service, d.Store}
	mod.Subscribe(e.subs)
	return e
}

// holder is the service as the holder of a session meets it. A real client
// stores the new credential of every answer and sends it next time (BE-302);
// the tests keep one actor instead, so holder gives an actor without a
// credential the one its session has when the operation starts. withCredential
// is a request that came with another one.
type holder struct {
	identity.Service
	store identity.Store
}

type credentialKey struct{}

// withCredential makes the operations of ctx requests that came with the
// credential of s, as it was read.
func withCredential(ctx context.Context, s identity.Session) context.Context {
	return context.WithValue(ctx, credentialKey{}, digestOf(s))
}

func (h holder) actor(ctx context.Context, a authz.Actor) authz.Actor {
	if d, ok := ctx.Value(credentialKey{}).(authz.CredentialDigest); ok {
		a.Credential = d
		return a
	}
	if s, err := h.store.Session(ctx, a.SessionID); err == nil {
		a.Credential = digestOf(s)
	}
	return a
}

// digestOf is what a request with the credential of s carries.
func digestOf(s identity.Session) authz.CredentialDigest {
	return authz.NewCredentialDigest([32]byte(s.TokenHash))
}

func (h holder) ChangePassword(ctx context.Context, a authz.Actor, in identity.PasswordChange) (identity.SessionRenewal, error) {
	return h.Service.ChangePassword(ctx, h.actor(ctx, a), in)
}

func (h holder) VerifyMFA(ctx context.Context, a authz.Actor, code string) (identity.SessionRenewal, error) {
	return h.Service.VerifyMFA(ctx, h.actor(ctx, a), code)
}

func (h holder) ConfirmTOTP(ctx context.Context, a authz.Actor, code string, p identity.ReauthProof, phoneCode string) (identity.RecoveryCodes, identity.SessionRenewal, error) {
	return h.Service.ConfirmTOTP(ctx, h.actor(ctx, a), code, p, phoneCode)
}

func (h holder) DisableTOTP(ctx context.Context, a authz.Actor, p identity.ReauthProof) (identity.SessionRenewal, error) {
	return h.Service.DisableTOTP(ctx, h.actor(ctx, a), p)
}

func (h holder) ConfirmTOTPChange(ctx context.Context, a authz.Actor, code string, p identity.ReauthProof) (identity.RecoveryCodes, identity.SessionRenewal, error) {
	return h.Service.ConfirmTOTPChange(ctx, h.actor(ctx, a), code, p)
}

func (h holder) RegenerateRecoveryCodes(ctx context.Context, a authz.Actor, p identity.ReauthProof) (identity.RecoveryCodes, identity.SessionRenewal, error) {
	return h.Service.RegenerateRecoveryCodes(ctx, h.actor(ctx, a), p)
}

func (h holder) ConfirmPhoneVerification(ctx context.Context, a authz.Actor, code string) (identity.PhoneView, identity.SessionRenewal, error) {
	return h.Service.ConfirmPhoneVerification(ctx, h.actor(ctx, a), code)
}

func (h holder) RemovePhone(ctx context.Context, a authz.Actor, p identity.ReauthProof, phoneCode string) (identity.SessionRenewal, error) {
	return h.Service.RemovePhone(ctx, h.actor(ctx, a), p, phoneCode)
}

func (h holder) EnableSMSMFA(ctx context.Context, a authz.Actor, p identity.ReauthProof) (identity.SessionRenewal, error) {
	return h.Service.EnableSMSMFA(ctx, h.actor(ctx, a), p)
}

func (h holder) DisableSMSMFA(ctx context.Context, a authz.Actor, p identity.ReauthProof, phoneCode string) (identity.SessionRenewal, error) {
	return h.Service.DisableSMSMFA(ctx, h.actor(ctx, a), p, phoneCode)
}

func (h holder) RevokeMySession(ctx context.Context, a authz.Actor, id uuid.UUID, p identity.ReauthProof) error {
	return h.Service.RevokeMySession(ctx, h.actor(ctx, a), id, p)
}

func (h holder) RevokeMyOtherSessions(ctx context.Context, a authz.Actor, p identity.ReauthProof) error {
	return h.Service.RevokeMyOtherSessions(ctx, h.actor(ctx, a), p)
}

// workerCtx is a task context (notify refuses request contexts).
func workerCtx(t *testing.T) context.Context { return obs.WithTaskID(t.Context(), "task-1") }

// deliver runs the not yet delivered outbox events through identity's
// subscriptions (the worker) and returns how many it ran.
func (e *env) deliver(t *testing.T) {
	t.Helper()
	evs := e.out.Events()
	for _, ev := range evs[e.delivered:] {
		for _, s := range e.subs.For(ev.Topic) {
			b, err := json.Marshal(ev)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.HandleTask(workerCtx(t), b); err != nil {
				t.Fatalf("%s: %v", s.Name, err)
			}
		}
	}
	e.delivered = len(evs)
}

// runNotices runs the queued security notice tasks.
func (e *env) runNotices(t *testing.T) {
	t.Helper()
	task := e.mod.Tasks()[0]
	for _, x := range e.q.Tasks() {
		if x.Type == identity.SendSecurityNoticeTaskName {
			if err := task.Handle(workerCtx(t), x.Payload); err != nil {
				t.Fatal(err)
			}
		}
	}
	e.q.Reset()
}

// lastToken returns the token of the last e-mail of template.
func (e *env) lastToken(t *testing.T, template string) string {
	t.Helper()
	e.deliver(t)
	msgs := e.mail.sent()
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Template == template {
			return msgs[i].Data["token"].(string)
		}
	}
	t.Fatalf("no %s e-mail among %d", template, len(msgs))
	return ""
}

func (e *env) registration(email string) identity.Registration {
	b, _ := civil.New(2003, time.April, 23)
	return identity.Registration{
		Email: email, Password: goodPassword, FirstName: "Ada", LastName: "Yılmaz", BirthDate: &b,
		Persona: identity.PersonaStudent, Locale: identity.LocaleTR, PrivacyNoticeID: e.notices.privacy.ID,
		TermsNoticeID: e.notices.terms.ID, Client: identity.ClientWeb,
	}
}

// activeUser registers and verifies an account and returns it.
func (e *env) activeUser(t *testing.T, email string) identity.User {
	t.Helper()
	if err := e.svc.Register(t.Context(), authz.Anonymous(), e.registration(email)); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.ConfirmEmail(t.Context(), authz.Anonymous(), e.lastToken(t, "identity.verify_email")); err != nil {
		t.Fatal(err)
	}
	id, ok, err := e.svc.FindByEmail(t.Context(), email)
	if err != nil || !ok {
		t.Fatalf("FindByEmail: %v %v", ok, err)
	}
	u, err := e.store.User(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// login opens a session and returns it with the actor the resolver would
// build.
func (e *env) login(t *testing.T, email string, client identity.ClientKind) (identity.LoginResult, authz.Actor) {
	t.Helper()
	res, err := e.svc.CreateSession(t.Context(), authz.Anonymous(), identity.Login{Email: email, Password: goodPassword, Client: client})
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	return res, authz.Actor{Kind: authz.KindUser, UserID: res.Session.UserID, SessionID: res.Session.ID, StudentStatus: authz.StudentNone}
}

// renewErr is the error of an operation that answers the caller's renewed
// session (BE-302), for tests about the refusal.
func renewErr(_ identity.SessionRenewal, err error) error { return err }

func wantStatus(t *testing.T, err error, status int) {
	t.Helper()
	pe, ok := errors.AsType[*problem.Error](err)
	if !ok || pe.Status() != status {
		t.Fatalf("error = %v, want status %d", err, status)
	}
}

func hasNoSecret(t *testing.T, where, s string, secrets ...string) {
	t.Helper()
	for _, x := range secrets {
		if x != "" && strings.Contains(s, x) {
			t.Fatalf("%s contains a secret", where)
		}
	}
}

var _ = domainevent.TopicIdentityEmailTokenIssued
