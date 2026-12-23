package main

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"

	"koro/internal/authz"
	"koro/internal/consent"
	"koro/internal/identity"
	"koro/internal/notify"
	"koro/internal/platform/civil"
	"koro/internal/platform/clock"
	"koro/internal/platform/config"
	"koro/internal/platform/crypto"
	"koro/internal/platform/crypto/rewrap"
	"koro/internal/platform/db"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/httpx"
	"koro/internal/platform/obs"
	"koro/internal/platform/outbox"
	"koro/internal/platform/passwd"
	"koro/internal/platform/privacy"
	"koro/internal/platform/problem"
	"koro/internal/platform/queue"
	"koro/internal/platform/sms/smsfake"
	"koro/internal/platform/token"
)

// testPepper is the pepper of the shared test hasher (≥ 32 bytes).
const testPepper = "identity-test-pepper-identity-test-pepper"

// testHasher is one argon2id hasher shared by every test container: its
// constructor hashes a dummy password, so one per container would slow the
// matrix down.
var testHasher = sync.OnceValue(func() *passwd.Hasher {
	h, err := passwd.New([]byte(testPepper), 8)
	if err != nil {
		panic(err)
	}
	return h
})

// testPasswordHash is the stored hash of matrixReauthPassword: every
// matrix user signs in and re-authenticates with it (computed once).
var testPasswordHash = sync.OnceValue(func() string {
	h, err := testHasher().Hash(context.Background(), matrixReauthPassword)
	if err != nil {
		panic(err)
	}
	return h
})

// testDeriver derives the e-mail tokens of tests (fixed key).
var testDeriver = sync.OnceValue(func() *crypto.Deriver {
	d, err := crypto.NewDeriver([]crypto.Key{{ID: "test1", Secret: []byte("identity-test-token-key-identity-test-token-key")}})
	if err != nil {
		panic(err)
	}
	return d
})

// useMemStore installs the in-memory identity store used by service,
// wiring and authz matrix tests (05 §13.2), the shared test hasher and
// token deriver. First owner: BE-014. Only tickets of the identity module
// edit this file (BE-001 R4).
func (w *identityWiring) useMemStore() {
	w.store = identity.NewMemStore(clock.Real().Now) // created_at/updated_at only: no test depends on them
	w.tx = db.NopTx{}
	w.deriver = testDeriver()
	w.hasher = testHasher()
	w.cfg = &config.Identity{LinkBaseURL: "https://app.koro.test"}
	w.secrets = testEnvelope()
	w.memChallenges = true
	w.sms = smsfake.New() // BE-172: SMS in memory (matrix 202s, wiring)
	w.pace = noPace{}     // BE-195, BE-200: the answer floor is measured in TestWire_IdentityAnswerFloor
}

// noPace answers at once (identity.Pacer): the in-memory container skips
// the answer floor of the operations that look an account up by an address.
type noPace struct{}

func (noPace) Start(time.Duration) func(context.Context) { return func(context.Context) {} }

// testEnvelope seals TOTP secrets in tests (fixed local KEK).
var testEnvelope = sync.OnceValue(func() *crypto.Envelope {
	kek, err := crypto.NewLocalKEK([]crypto.Key{{ID: "test1", Secret: []byte("identity-test-kek-32-bytes-long!")}})
	if err != nil {
		panic(err)
	}
	env, err := crypto.NewEnvelope(kek)
	if err != nil {
		panic(err)
	}
	return env
})

// TestWire_IdentityTasksAndPrivacy pins what identity registers (01 §6.2,
// §7): the e-mail token and new sign-in alert (BE-209) subscriptions, the notice tasks (BE-124: the terms
// of use fan-out and notice), the cleanup and student verification jobs
// and the KVKK provider.
func TestWire_IdentityTasksAndPrivacy(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	var jobs []string
	for _, j := range c.infra.jobs.Jobs() {
		if strings.HasPrefix(j.Name, "identity.") {
			jobs = append(jobs, j.Name+" "+j.Cron+" "+j.Queue)
		}
	}
	want := []string{"identity.sessions_cleanup 30 3 * * * low", "identity.email_tokens_cleanup 35 3 * * * low",
		"identity.edu_expire 30 0 * * * default", "identity.edu_renewal_reminders 0 10 * * * default",
		"identity.sms_codes_cleanup 40 3 * * * low", "identity.unverified_accounts_cleanup 45 3 * * * low"}
	if !slices.Equal(jobs, want) {
		t.Fatalf("identity jobs %q, want %q", jobs, want)
	}
	subs := c.infra.subs.For(domainevent.TopicIdentityEmailTokenIssued)
	if len(subs) != 1 || subs[0].Name != identity.SendEmailTokenTaskName {
		t.Fatalf("identity.email_token_issued subscriptions %+v", subs)
	}
	// BE-209: the new sign-in alert, on the critical queue.
	if subs := c.infra.subs.For(domainevent.TopicIdentityNewSignInDetected); len(subs) != 1 ||
		subs[0].Name != identity.SendNewSignInAlertTaskName || subs[0].Queue != queue.Critical {
		t.Fatalf("identity.new_sign_in_detected subscriptions %+v", subs)
	}
	// BE-269: the notice to the holder of an account the operator promoted.
	if subs := c.infra.subs.For(domainevent.TopicIdentityAccountPromoted); len(subs) != 1 ||
		subs[0].Name != identity.SendPromotionNoticeTaskName || subs[0].Queue != queue.Critical {
		t.Fatalf("identity.account_promoted subscriptions %+v", subs)
	}
	if !slices.ContainsFunc(c.infra.subs.For(domainevent.TopicMembershipStarted), func(s outbox.Subscription) bool {
		return s.Name == identity.CloseSMSResetTaskName
	}) {
		t.Fatal("identity.close_sms_reset does not follow membership.started")
	}
	mux, err := c.workerMux(obs.Discard())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{identity.SendEmailTokenTaskName, identity.SendNewSignInAlertTaskName,
		identity.SendSecurityNoticeTaskName, identity.SendRoleAlertTaskName,
		identity.SessionsCleanupJobName, identity.EmailTokensCleanupJobName, identity.SendEduNoticeTaskName,
		identity.EduExpireJobName, identity.EduRenewalRemindersJobName,
		identity.NotifyTermsPublishedTaskName, identity.SendTermsNoticeTaskName,
		identity.SendSMSCodeTaskName, identity.SMSCodesCleanupJobName, identity.CloseSMSResetTaskName,
		identity.UnverifiedAccountsCleanupJobName} {
		if !slices.Contains(mux.Types(), name) {
			t.Errorf("worker does not route %s", name)
		}
	}
	if !slices.ContainsFunc(c.privacy, func(p privacy.Provider) bool { return p.Name() == "identity" }) {
		t.Fatal("identity privacy provider not registered")
	}
}

// TestWire_IdentityBindsActorsAndReauth: build sets the real resolver and
// consent's verifier only when the slots are empty (a preset matrix
// resolver or test verifier stays).
func TestWire_IdentityBindsActorsAndReauth(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	c.consent.reauth = nil
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.actors.(actorResolver); !ok {
		t.Fatalf("c.actors = %T, want the identity actorResolver", c.actors)
	}
	if c.consent.reauth == nil {
		t.Fatal("consent's re-authentication verifier is not bound")
	}
	if c.notify.platformAdmins == nil {
		t.Fatal("notify's platform admin resolver is not bound")
	}
	if admins, err := c.notify.platformAdmins(t.Context()); err != nil || len(admins) != 0 {
		t.Fatalf("platformAdmins = %v, %v", admins, err)
	}
	// The bound verifier is identity's: a user without a password fails it.
	if _, err := c.consent.reauth(t.Context(), authz.Actor{Kind: authz.KindUser, UserID: uuid.NewV7()}, "nope", ""); !errors.Is(err, identity.ErrReauthFailed) {
		t.Fatalf("reauth of an unknown user = %v, want identity.reauth_failed", err)
	}
	if _, err := c.consent.reauth(t.Context(), authz.Actor{Kind: authz.KindUser, UserID: uuid.NewV7()}, "", ""); !errors.Is(err, identity.ErrReauthFailed) {
		t.Fatalf("reauth without proof = %v", err)
	}
}

// actorEnv is a built test container with one active user and helpers to
// open sessions and resolve credentials through the real ActorResolver.
type actorEnv struct {
	c     *container
	store *identity.MemStore
	clk   interface{ Now() time.Time }
}

func newActorEnv(t *testing.T) *actorEnv {
	t.Helper()
	c := newTestContainer(t)
	store := identity.NewMemStore(clock.Real().Now)
	c.identity.store = store
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	return &actorEnv{c: c, store: store, clk: c.infra.clock}
}

func (e *actorEnv) user(t *testing.T, birth *civil.Date) identity.User {
	t.Helper()
	now := e.clk.Now().UTC().Truncate(time.Microsecond)
	id := uuid.NewV7()
	u := identity.User{
		ID: id, Status: identity.StatusActive, Email: id.String() + "@actor.koro.test", EmailNormalized: id.String() + "@actor.koro.test",
		EmailVerifiedAt: &now, PasswordHash: testPasswordHash(), FirstName: "Ada", LastName: "Yılmaz", BirthDate: birth,
		Persona: identity.PersonaStudent, Locale: identity.LocaleTR,
	}
	if birth == nil {
		u.Persona = identity.PersonaCompany
	}
	if err := e.store.InsertUser(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	return u
}

func (e *actorEnv) session(t *testing.T, u identity.User, kind identity.ClientKind) string {
	t.Helper()
	raw, hash, err := token.New()
	if err != nil {
		t.Fatal(err)
	}
	now := e.clk.Now().UTC().Truncate(time.Microsecond)
	s := identity.Session{ID: uuid.NewV7(), UserID: u.ID, TokenHash: hash, ClientKind: kind, CreatedAt: now, LastSeenAt: now,
		IdleExpiresAt: now.Add(48 * time.Hour), AbsoluteExpiresAt: now.Add(72 * time.Hour)}
	if err := e.store.InsertSession(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	return raw
}

func (e *actorEnv) resolve(ctx context.Context, tr httpx.Transport, raw string) (authz.Actor, error) {
	rctx, err := e.c.actors.Resolve(ctx, httpx.Credential{Transport: tr, TokenHash: sha256.Sum256([]byte(raw))})
	if err != nil {
		return authz.Actor{}, err
	}
	return authz.ActorFrom(rctx)
}

// TestActorResolver_MinorComputedEachRequest: IsMinor is computed from the
// birth date at every request (02 §5.1, never stored): the same session
// turns adult on the 18th birthday without any write.
func TestActorResolver_MinorComputedEachRequest(t *testing.T) {
	t.Parallel()
	e := newActorEnv(t)
	now := e.clk.Now()
	istanbulToday := civil.Today(now)
	// 18 years old tomorrow (Europe/Istanbul).
	birth, err := civil.New(istanbulToday.Year-18, istanbulToday.Month, istanbulToday.Day)
	if err != nil {
		t.Fatal(err)
	}
	birth = birth.AddDays(1)
	u := e.user(t, &birth)
	raw := e.session(t, u, identity.ClientMobile)

	a, err := e.resolve(t.Context(), httpx.TransportBearer, raw)
	if err != nil {
		t.Fatal(err)
	}
	if !a.IsMinor || a.UserID != u.ID || a.Kind != authz.KindUser || a.StudentStatus != authz.StudentNone {
		t.Fatalf("actor before the birthday = %+v", a)
	}
	e.c.infra.clock.(interface{ Advance(time.Duration) }).Advance(24 * time.Hour)
	a, err = e.resolve(t.Context(), httpx.TransportBearer, raw)
	if err != nil {
		t.Fatal(err)
	}
	if a.IsMinor {
		t.Fatal("IsMinor still true on the 18th birthday: it must be computed per request")
	}
	// A non-student without a birth date is never a minor.
	adult := e.user(t, nil)
	a, err = e.resolve(t.Context(), httpx.TransportBearer, e.session(t, adult, identity.ClientMobile))
	if err != nil || a.IsMinor {
		t.Fatalf("actor without birth date = %+v, %v", a, err)
	}
}

// TestActorResolver_StudentWithoutBirthDateIsMinor (Q-52, BE-202): a
// student, verified or lapsed, whose birth date is unknown gets the minor
// protections (identity.MinorProtected); an account that never was a
// student does not.
func TestActorResolver_StudentWithoutBirthDateIsMinor(t *testing.T) {
	t.Parallel()
	e := newActorEnv(t)
	u := e.user(t, nil)
	raw := e.session(t, u, identity.ClientMobile)
	e.verified(t, u, "eski@ogr.uni.edu.tr", e.clk.Now().UTC().Truncate(time.Microsecond).Add(time.Hour))
	a, err := e.resolve(t.Context(), httpx.TransportBearer, raw)
	if err != nil || !a.IsMinor || a.StudentStatus != authz.StudentVerified {
		t.Fatalf("verified student without a birth date = minor %v, status %s, %v", a.IsMinor, a.StudentStatus, err)
	}
	e.fake().Advance(time.Hour)
	a, err = e.resolve(t.Context(), httpx.TransportBearer, raw)
	if err != nil || !a.IsMinor || a.StudentStatus != authz.StudentLapsed {
		t.Fatalf("lapsed student without a birth date = minor %v, status %s, %v", a.IsMinor, a.StudentStatus, err)
	}
	a, err = e.resolve(t.Context(), httpx.TransportBearer, e.session(t, e.user(t, nil), identity.ClientMobile))
	if err != nil || a.IsMinor || a.StudentStatus != authz.StudentNone {
		t.Fatalf("never a student, no birth date = minor %v, status %s, %v", a.IsMinor, a.StudentStatus, err)
	}
	// Signed up as a student and taken over by the address's owner
	// (BE-269): the birth date is unknown until the owner gives it.
	born, err := civil.New(1999, time.January, 2)
	if err != nil {
		t.Fatal(err)
	}
	owned := e.user(t, &born)
	owned.Status = identity.StatusPendingEmail
	if err := e.store.UpdateUser(t.Context(), owned); err != nil {
		t.Fatal(err)
	}
	if set, err := e.store.SetOwnerSince(t.Context(), owned.ID, e.clk.Now()); err != nil || !set {
		t.Fatalf("SetOwnerSince = %v, %v", set, err)
	}
	owned.Status = identity.StatusActive
	if err := e.store.UpdateUser(t.Context(), owned); err != nil {
		t.Fatal(err)
	}
	a, err = e.resolve(t.Context(), httpx.TransportBearer, e.session(t, owned, identity.ClientMobile))
	if err != nil || !a.IsMinor || a.StudentStatus != authz.StudentNone {
		t.Fatalf("signed up as a student, no birth date = minor %v, status %s, %v", a.IsMinor, a.StudentStatus, err)
	}
}

// TestSession_CookieTokenAsBearer_401 (03 §2.2-1): a web session's token
// sent as a bearer token (and a mobile token sent as the cookie) is
// rejected; over HTTP, a protected operation answers 401 and a public one
// runs anonymously (06 H-25).
func TestSession_CookieTokenAsBearer_401(t *testing.T) {
	t.Parallel()
	e := newActorEnv(t)
	u := e.user(t, nil)
	web := e.session(t, u, identity.ClientWeb)
	mobile := e.session(t, u, identity.ClientMobile)

	if _, err := e.resolve(t.Context(), httpx.TransportCookie, web); err != nil {
		t.Fatalf("web session as cookie: %v", err)
	}
	if _, err := e.resolve(t.Context(), httpx.TransportBearer, web); !errors.Is(err, problem.ErrUnauthenticated) {
		t.Fatalf("web session as bearer = %v, want unauthenticated", err)
	}
	if _, err := e.resolve(t.Context(), httpx.TransportCookie, mobile); !errors.Is(err, problem.ErrUnauthenticated) {
		t.Fatalf("mobile session as cookie = %v, want unauthenticated", err)
	}

	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: e.c.actors})
	if err != nil {
		t.Fatal(err)
	}
	e.c.registerRoutes(app.V1)
	do := func(method, path string, hdr map[string]string, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := do(http.MethodGet, "/api/v1/me", map[string]string{"Authorization": "Bearer " + web}, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /me with the cookie token as bearer = %d %s, want 401", rec.Code, rec.Body)
	}
	if rec := do(http.MethodGet, "/api/v1/me", map[string]string{"Cookie": httpx.SessionCookieName + "=" + web}, ""); rec.Code != http.StatusOK {
		t.Fatalf("GET /me with the cookie = %d %s, want 200", rec.Code, rec.Body)
	}
	// 06 H-25: a rejected credential on a public operation is anonymous.
	rec := do(http.MethodPost, "/api/v1/auth/password-resets", map[string]string{"Authorization": "Bearer " + web},
		`{"email":"nobody@actor.koro.test"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("public operation with a rejected credential = %d %s, want 202 (anonymous)", rec.Code, rec.Body)
	}
}

// TestSession_AfterLogout_401 (K1.8, BE-298): over the whole HTTP stack, the
// credential of a session that signed out is refused at the next request,
// even when the client keeps it: the web cookie and the mobile bearer
// token, both as createSession issued them. Only that session ends: the
// account's other one keeps working.
func TestSession_AfterLogout_401(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		client string
		// header returns the credential header a client of this kind sends
		// back after its sign-in.
		header func(t *testing.T, rec *httptest.ResponseRecorder) (name, value string)
	}{
		{"web", func(t *testing.T, rec *httptest.ResponseRecorder) (string, string) {
			t.Helper()
			for _, c := range rec.Result().Cookies() {
				if c.Name == httpx.SessionCookieName && c.Value != "" {
					return "Cookie", c.Name + "=" + c.Value
				}
			}
			t.Fatal("the web sign-in set no session cookie")
			return "", ""
		}},
		{"mobile", func(t *testing.T, rec *httptest.ResponseRecorder) (string, string) {
			t.Helper()
			var body struct {
				Token string `json:"token"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Token == "" {
				t.Fatalf("the mobile sign-in returned no token (%v)", err)
			}
			return "Authorization", "Bearer " + body.Token
		}},
	} {
		t.Run(tc.client, func(t *testing.T) {
			t.Parallel()
			e := newActorEnv(t)
			u := e.user(t, nil)
			app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: e.c.actors})
			if err != nil {
				t.Fatal(err)
			}
			e.c.registerRoutes(app.V1)
			do := func(method, path, name, value, body string) *httptest.ResponseRecorder {
				req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
				req.Header.Set("X-Koro-Client", tc.client)
				if name != "" {
					req.Header.Set(name, value)
				}
				if body != "" {
					req.Header.Set("Content-Type", "application/json")
				}
				rec := httptest.NewRecorder()
				app.Handler().ServeHTTP(rec, req)
				return rec
			}
			login := func() (string, string) {
				rec := do(http.MethodPost, "/api/v1/auth/sessions", "", "",
					`{"email":"`+u.Email+`","password":"`+matrixReauthPassword+`"}`)
				if rec.Code != http.StatusOK {
					t.Fatalf("sign-in = %d %s", rec.Code, rec.Body)
				}
				return tc.header(t, rec)
			}
			name, old := login()
			_, other := login()
			for _, cred := range []string{old, other} {
				if rec := do(http.MethodGet, "/api/v1/me", name, cred, ""); rec.Code != http.StatusOK {
					t.Fatalf("GET /me before the logout = %d %s, want 200", rec.Code, rec.Body)
				}
			}
			if rec := do(http.MethodDelete, "/api/v1/auth/sessions/current", name, old, ""); rec.Code != http.StatusNoContent {
				t.Fatalf("logout = %d %s, want 204", rec.Code, rec.Body)
			}
			for _, r := range [][2]string{{http.MethodGet, "/api/v1/me"}, {http.MethodGet, "/api/v1/me/sessions"},
				{http.MethodDelete, "/api/v1/auth/sessions/current"}} {
				rec := do(r[0], r[1], name, old, "")
				var p struct {
					Code string `json:"code"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || rec.Code != http.StatusUnauthorized || p.Code != "unauthenticated" {
					t.Fatalf("%s %s with the signed-out credential = %d %s, want 401 unauthenticated", r[0], r[1], rec.Code, rec.Body)
				}
			}
			if rec := do(http.MethodGet, "/api/v1/me", name, other, ""); rec.Code != http.StatusOK {
				t.Fatalf("the other session after the logout = %d %s, want 200", rec.Code, rec.Body)
			}
		})
	}
}

// lateHasher is the shared test hasher on an overloaded server (BE-070):
// while hash is set, Hash reaches the real hasher only after the request
// context has ended (all computation slots taken until the deadline, or
// a CPU-starved request arriving too late), so the request fails with the
// error platform/passwd itself returns. Use it inside a synctest bubble.
type lateHasher struct {
	identity.PasswordHasher
	hash atomic.Bool
}

func (h *lateHasher) Hash(ctx context.Context, pw string) (string, error) {
	if h.hash.Load() {
		<-ctx.Done()
	}
	return h.PasswordHasher.Hash(ctx, pw)
}

// TestWire_ChangePasswordPastRequestBudget_503 reproduces the BE-064 authz
// matrix failure over HTTP (BE-070): on an overloaded -race run
// changeMyPassword answered 500 internal_error after 18–37 s, because the
// request budget (httpx.DefaultRequestTimeout, as in the matrix harness)
// ran out between verifying current_password and hashing the new one. The
// answer is now 503 unavailable, nothing is written, and the retry is 204.
func TestWire_ChangePasswordPastRequestBudget_503(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	store := identity.NewMemStore(clock.Real().Now)
	late := &lateHasher{PasswordHasher: testHasher()}
	c.identity.store, c.identity.hasher = store, late
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	e := &actorEnv{c: c, store: store, clk: c.infra.clock}
	u := e.user(t, nil)
	tok := e.session(t, u, identity.ClientMobile)
	other := e.session(t, u, identity.ClientWeb)
	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: c.actors}) // default request budget, as the matrix
	if err != nil {
		t.Fatal(err)
	}
	c.registerRoutes(app.V1)
	do := func(ctx context.Context, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		req.Header.Set("X-Koro-Client", "mobile")
		req.Header.Set("Authorization", "Bearer "+tok)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		return rec
	}
	// Warm the stack up outside the bubble (lazy initialisation stays
	// out of it).
	if rec := do(t.Context(), http.MethodGet, "/api/v1/me", ""); rec.Code != http.StatusOK {
		t.Fatalf("GET /me = %d %s", rec.Code, rec.Body)
	}
	change := `{"current_password":"` + matrixReauthPassword + `","new_password":"Yeni-Ve-Uzun-Parola-4821"}`
	synctest.Test(t, func(t *testing.T) {
		late.hash.Store(true)
		defer late.hash.Store(false)
		start := time.Now()
		rec := do(t.Context(), http.MethodPost, "/api/v1/me/password", change)
		var p struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || rec.Code != http.StatusServiceUnavailable || p.Code != "unavailable" {
			t.Fatalf("POST /me/password past the request budget = %d %s, want 503 unavailable", rec.Code, rec.Body)
		}
		if waited := time.Since(start); waited != httpx.DefaultRequestTimeout {
			t.Fatalf("answered after %v, want the whole budget %v", waited, httpx.DefaultRequestTimeout)
		}
	})
	cur, err := store.User(t.Context(), u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cur.PasswordHash != u.PasswordHash || cur.FailedLogins != 0 || cur.LockedUntil != nil {
		t.Fatalf("the failed request wrote: hash changed %v, failed_logins %d", cur.PasswordHash != u.PasswordHash, cur.FailedLogins)
	}
	if _, err := e.resolve(t.Context(), httpx.TransportCookie, other); err != nil {
		t.Fatalf("the other session was closed by a failed request: %v", err)
	}
	if rec := do(t.Context(), http.MethodPost, "/api/v1/me/password", change); rec.Code != http.StatusNoContent {
		t.Fatalf("retry = %d %s, want 204", rec.Code, rec.Body)
	}
	if _, err := e.resolve(t.Context(), httpx.TransportCookie, other); !errors.Is(err, problem.ErrUnauthenticated) {
		t.Fatalf("other session after the retry: %v, want closed", err)
	}
}

// TestWire_IdentityAnswerFloor: with the production pacer (no seam), the
// operations that look an account up by an address answer over HTTP after
// exactly identity.AnswerFloor, for an unknown and a known address alike:
// requestPasswordReset and confirmPasswordResetSms (BE-195),
// verifyPasswordResetSmsCode (BE-240),
// resendEmailVerification, registerAccount and startEduVerification
// (BE-200), and a refused createSession (BE-269). Measured in a synctest bubble: the floor costs no wall-clock
// time (nor does the registration's hash).
func TestWire_IdentityAnswerFloor(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	store := identity.NewMemStore(clock.Real().Now)
	c.identity.store, c.identity.pace = store, nil // the production timer
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	e := &actorEnv{c: c, store: store, clk: c.infra.clock}
	known, other := e.user(t, nil), e.user(t, nil)
	tok := e.session(t, known, identity.ClientMobile)
	e.verified(t, other, "taken@ogr.uni.edu.tr", e.clk.Now().UTC().Truncate(time.Microsecond).AddDate(1, 0, 0))
	c.hooks.domainResolver = func(_ context.Context, domain string) (uuid.UUID, bool, error) {
		return eduUniversity, strings.HasSuffix(domain, "uni.edu.tr"), nil
	}
	privacyNotice := publishNotice(t, c, consent.KindPrivacyNotice, nil, "Aydınlatma metni\n")
	terms := publishNotice(t, c, consent.KindTermsOfUse, nil, "Kullanım koşulları\n")
	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: c.actors})
	if err != nil {
		t.Fatal(err)
	}
	c.registerRoutes(app.V1)
	do := func(ctx context.Context, method, path, tok, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		if tok != "" {
			req.Header.Set("X-Koro-Client", "mobile")
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		return rec
	}
	// Warm the stack up outside the bubble (lazy initialisation stays
	// out of it).
	if rec := do(t.Context(), http.MethodGet, "/api/v1/me", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /me = %d %s", rec.Code, rec.Body)
	}
	const newPW = "Yepyeni-Sifre-Matris-77"
	register := func(address string) string {
		return `{"email":"` + address + `","password":"Uzun-ve-tahmin-edilmez-parola-2026","first_name":"Bea","last_name":"Kaya",` +
			`"signup_persona":"company","locale":"tr-TR","privacy_notice_version_id":"` + privacyNotice.ID.String() +
			`","terms_notice_version_id":"` + terms.ID.String() + `"}`
	}
	cases := []struct {
		name, path, tok, body string
		want                  int
	}{
		{"reset request, unknown address", "/api/v1/auth/password-resets", "", `{"email":"nobody@actor.koro.test"}`, http.StatusAccepted},
		{"reset request, known address", "/api/v1/auth/password-resets", "", `{"email":"` + known.Email + `"}`, http.StatusAccepted},
		{"SMS reset, unknown address", "/api/v1/auth/password-resets/sms/confirm", "",
			`{"email":"nobody@actor.koro.test","code":"000000","new_password":"` + newPW + `"}`, http.StatusUnprocessableEntity},
		{"SMS reset, known address", "/api/v1/auth/password-resets/sms/confirm", "",
			`{"email":"` + known.Email + `","code":"000000","new_password":"` + newPW + `"}`, http.StatusUnprocessableEntity},
		{"SMS reset code, unknown address", "/api/v1/auth/password-resets/sms/verify", "",
			`{"email":"nobody@actor.koro.test","code":"000000"}`, http.StatusUnprocessableEntity},
		{"SMS reset code, known address", "/api/v1/auth/password-resets/sms/verify", "",
			`{"email":"` + known.Email + `","code":"000000"}`, http.StatusUnprocessableEntity},
		{"sign-in, unknown address", "/api/v1/auth/sessions", "", `{"email":"nobody@actor.koro.test","password":"` + newPW + `"}`, http.StatusUnauthorized},
		{"sign-in, known address", "/api/v1/auth/sessions", "", `{"email":"` + known.Email + `","password":"` + newPW + `"}`, http.StatusUnauthorized},
		{"resend, unknown address", "/api/v1/auth/email-verifications/resend", "", `{"email":"nobody@actor.koro.test"}`, http.StatusAccepted},
		{"resend, known address", "/api/v1/auth/email-verifications/resend", "", `{"email":"` + known.Email + `"}`, http.StatusAccepted},
		{"register, new address", "/api/v1/auth/register", "", register("new@actor.koro.test"), http.StatusAccepted},
		{"register, known address", "/api/v1/auth/register", "", register(known.Email), http.StatusAccepted},
		// The account has no birth date: the first start writes it, the second keeps it (BE-202).
		{"edu start, free address", "/api/v1/me/edu-verifications", tok, `{"edu_email":"free@ogr.uni.edu.tr","birth_date":"2003-04-23"}`, http.StatusAccepted},
		{"edu start, address of another account", "/api/v1/me/edu-verifications", tok, `{"edu_email":"taken@ogr.uni.edu.tr","birth_date":"2003-04-23"}`, http.StatusAccepted},
	}
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range cases {
			start := time.Now()
			rec := do(t.Context(), http.MethodPost, tc.path, tc.tok, tc.body)
			if rec.Code != tc.want {
				t.Fatalf("%s = %d %s, want %d", tc.name, rec.Code, rec.Body, tc.want)
			}
			if took := time.Since(start); took != identity.AnswerFloor {
				t.Errorf("%s answered after %v, want %v", tc.name, took, identity.AnswerFloor)
			}
		}
	})
	if _, found, err := c.identity.svc.FindByEmail(t.Context(), "new@actor.koro.test"); err != nil || !found {
		t.Fatalf("the registration made no account: %v", err)
	}
}

// TestWire_IdentityEmailGoesThroughNotify: the worker side of a password
// reset with the wired notify service (BE-015 store, preference
// "security"): the e-mail is rendered, recorded once and sent to the
// account's address, and the token in it is the stored one.
func TestWire_IdentityEmailGoesThroughNotify(t *testing.T) {
	t.Parallel()
	e := newActorEnv(t)
	u := e.user(t, nil)
	now := e.clk.Now().UTC().Truncate(time.Microsecond)
	id := uuid.NewV7()
	b, err := testDeriver().DerivedToken("identity.email_token", "test1", id[:])
	if err != nil {
		t.Fatal(err)
	}
	raw := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
	if err := e.store.InsertEmailToken(t.Context(), identity.EmailToken{ID: id, UserID: u.ID, Purpose: identity.PurposePasswordReset,
		KeyID: "test1", TokenHash: token.Hash(raw), ExpiresAt: now.Add(30 * time.Minute), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	env, err := domainevent.New(domainevent.IdentityEmailTokenIssued{TokenID: id, UserID: u.ID, Purpose: string(identity.PurposePasswordReset)}, "email_token", id)
	if err != nil {
		t.Fatal(err)
	}
	env.ID, env.OccurredAt = uuid.NewV7(), now
	payload, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	sub := e.c.infra.subs.For(domainevent.TopicIdentityEmailTokenIssued)[0]
	for range 2 { // at-least-once delivery: the second run is deduplicated
		if err := sub.HandleTask(workerContext(t), payload); err != nil {
			t.Fatalf("%s: %v", sub.Name, err)
		}
	}
	sent := e.c.notify.transport.(*notify.MemTransport).Sent()
	if len(sent) != 1 || sent[0].To != u.Email || !strings.Contains(sent[0].Text, raw) ||
		!strings.Contains(sent[0].Text, "https://app.koro.test/auth/reset-password#token="+raw) {
		t.Fatalf("sent %d e-mails (to %q)", len(sent), func() string {
			if len(sent) == 0 {
				return ""
			}
			return sent[0].To
		}())
	}
}

// TestWire_AdminMFAOverHTTP runs BE-016 end to end through the real
// ActorResolver: an admin without MFA is refused on the role path
// (authz.mfa_required), enrolls and confirms TOTP (the session steps up),
// sees which accounts have which second step, then signs in again in two
// steps (03 §6.4).
func TestWire_AdminMFAOverHTTP(t *testing.T) {
	t.Parallel()
	e := newActorEnv(t)
	u := e.user(t, nil)
	now := e.clk.Now().UTC().Truncate(time.Microsecond)
	if err := e.store.InsertRoleAssignment(t.Context(), identity.RoleAssignment{ID: uuid.NewV7(), UserID: u.ID, Role: authz.PlatformAdmin,
		Reason: "bootstrap", Status: identity.RoleActive, RequestedAt: now, GrantedAt: &now}); err != nil {
		t.Fatal(err)
	}
	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: e.c.actors})
	if err != nil {
		t.Fatal(err)
	}
	e.c.registerRoutes(app.V1)
	do := func(method, path, tok, body string) (int, map[string]any) {
		req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
		req.Header.Set("X-Koro-Client", "mobile")
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	login := `{"email":"` + u.Email + `","password":"` + matrixReauthPassword + `"}`
	code, body := do(http.MethodPost, "/api/v1/auth/sessions", "", login)
	if code != http.StatusOK || body["token"] == nil {
		t.Fatalf("login = %d %v", code, body)
	}
	tok := body["token"].(string)
	if code, body = do(http.MethodGet, "/api/v1/admin/platform-roles", tok, ""); code != http.StatusForbidden || body["code"] != "authz.mfa_required" {
		t.Fatalf("admin call without MFA = %d %v", code, body)
	}
	pw := `"reauth":{"password":"` + matrixReauthPassword + `"}`
	if code, body = do(http.MethodPost, "/api/v1/me/mfa/totp", tok, "{}"); code != http.StatusForbidden || body["code"] != "identity.reauth_required" {
		t.Fatalf("enroll without the password (06 H-46) = %d %v", code, body)
	}
	code, body = do(http.MethodPost, "/api/v1/me/mfa/totp", tok, "{"+pw+"}")
	if code != http.StatusOK || body["secret_base32"] == nil {
		t.Fatalf("enroll = %d %v", code, body)
	}
	secret := body["secret_base32"].(string)
	gen := func() string {
		c, err := totp.GenerateCodeCustom(secret, e.clk.Now(), totp.ValidateOpts{Period: 30, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	phone := &device{t: t, app: app, mobile: true, cred: tok}
	confirmed := phone.want(http.StatusOK, http.MethodPost, "/api/v1/me/mfa/totp/confirm", `{"code":"`+gen()+`",`+pw+`}`)
	if codes, _ := confirmed.body["recovery_codes"].([]any); len(codes) != 10 {
		t.Fatalf("confirm = %d %v", confirmed.code, confirmed.body)
	}
	tok = phone.cred // the session goes on with a new token (BE-302)
	if code, body = do(http.MethodGet, "/api/v1/admin/platform-roles", tok, ""); code != http.StatusOK {
		t.Fatalf("admin call after the step-up = %d %v", code, body)
	}
	// The account summary tells the two second steps apart, never with the
	// number (BE-311).
	const number = "+905550000311"
	bySMS := e.user(t, nil)
	if err := e.store.PutPhone(t.Context(), identity.Phone{UserID: bySMS.ID, Number: number, VerifiedAt: now, SMSMFAEnabledAt: &now}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[uuid.UUID][2]bool{u.ID: {true, false}, bySMS.ID: {false, true}, e.user(t, nil).ID: {false, false}} {
		code, body = do(http.MethodGet, "/api/v1/admin/users/"+id.String(), tok, "")
		if code != http.StatusOK || body["mfa_enabled"] != want[0] || body["sms_mfa_enabled"] != want[1] {
			t.Fatalf("second steps = %d: %v, %v; want %v", code, body["mfa_enabled"], body["sms_mfa_enabled"], want)
		}
		if strings.Contains(fmt.Sprint(body), number[3:]) {
			t.Fatal("the summary shows the number")
		}
		// The search gives the same two values (BE-315).
		email, _ := body["email"].(string)
		code, body = do(http.MethodPost, "/api/v1/admin/users/search", tok, `{"q":"`+email+`"}`)
		items, _ := body["items"].([]any)
		if code != http.StatusOK || len(items) != 1 {
			t.Fatalf("search = %d %v", code, body)
		}
		if row, _ := items[0].(map[string]any); row["mfa_enabled"] != want[0] || row["sms_mfa_enabled"] != want[1] {
			t.Fatalf("second steps in the search = %v, %v; want %v", row["mfa_enabled"], row["sms_mfa_enabled"], want)
		}
		if strings.Contains(fmt.Sprint(body), number[3:]) {
			t.Fatal("the search shows the number")
		}
	}
	// A new sign-in takes two steps; the password step opens nothing.
	code, body = do(http.MethodPost, "/api/v1/auth/sessions", "", login)
	if code != http.StatusOK || body["mfa_required"] != true || body["token"] != nil || body["challenge_id"] == nil {
		t.Fatalf("password step = %d %v", code, body)
	}
	challenge := body["challenge_id"].(string)
	e.c.infra.clock.(interface{ Advance(time.Duration) }).Advance(30 * time.Second)
	code, body = do(http.MethodPost, "/api/v1/auth/sessions/mfa", "", `{"challenge_id":"`+challenge+`","totp_code":"`+gen()+`"}`)
	if code != http.StatusOK || body["token"] == nil {
		t.Fatalf("second step = %d %v", code, body)
	}
	if code, _ = do(http.MethodGet, "/api/v1/admin/platform-roles", body["token"].(string), ""); code != http.StatusOK {
		t.Fatalf("admin call with the MFA session = %d", code)
	}
	// TOTP cannot be turned off while the role is held (k1), and getMe says so.
	if code, body = do(http.MethodGet, "/api/v1/me", tok, ""); code != http.StatusOK || body["mfa_required_by_role"] != true {
		t.Fatalf("getMe = %d, mfa_required_by_role %v", code, body["mfa_required_by_role"])
	}
	if code, body = do(http.MethodPost, "/api/v1/me/mfa/totp/disable", tok, `{"reauth":{"totp_code":"000000"}}`); code != http.StatusConflict ||
		body["code"] != "identity.mfa_required_by_role" {
		t.Fatalf("disable = %d %v", code, body)
	}
}

// TestIdentityTemplates_MFAAndRoleAlertsRender: every BE-016 notice kind
// renders its own sentence in both locales (no fallback text).
func TestIdentityTemplates_MFAAndRoleAlertsRender(t *testing.T) {
	t.Parallel()
	tpl, err := notify.EmbeddedTemplates()
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string][]string{
		"identity.mfa_notice": {identity.NoticeMFAEnabled, identity.NoticeMFADisabled, identity.NoticeRecoveryCodeUsed,
			identity.NoticeRecoveryCodesRegenerated, identity.NoticeMFAReset, identity.NoticeMFAChanged,
			identity.NoticeMFAChangeRecoveryCode},
		"identity.role_alert": {identity.AlertRoleRequested, identity.AlertRoleGranted, identity.AlertRoleRejected,
			identity.AlertRoleRevokeRequested, identity.AlertRoleRevoked},
		"identity.phone_notice": {identity.NoticePhoneVerified, identity.NoticePhoneRemoved, identity.NoticeSMSMFAEnabled,
			identity.NoticeSMSMFADisabled, identity.NoticeSMSResetLimit, identity.NoticeSMSResetEnabled, identity.NoticeSMSResetDisabled},
	}
	for id, kinds := range cases {
		for _, loc := range []string{"tr", "en"} {
			fallback, err := tpl.Render(id, loc, notify.RenderInput{Data: map[string]any{"name": "Ada", "kind": "?", "role": "moderator", "link": "https://x.test"}})
			if err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			for _, k := range kinds {
				r, err := tpl.Render(id, loc, notify.RenderInput{Data: map[string]any{"name": "Ada", "kind": k, "role": "finance_admin", "link": "https://x.test"}})
				if err != nil {
					t.Fatalf("%s %s %s: %v", id, loc, k, err)
				}
				if r.Text == fallback.Text || seen[r.Text] || !strings.Contains(r.Text, "Ada") {
					t.Fatalf("%s %s %s: no own text: %q", id, loc, k, r.Text)
				}
				seen[r.Text] = true
			}
		}
	}
}

// TestWire_IdentityUsesSharedEnvelope (T-185): with only the local KEK
// configured, identity seals TOTP secrets with the shared envelope of
// platform/crypto and declares mfa_totp.secret_enc for crypto.rewrap.
func TestWire_IdentityUsesSharedEnvelope(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	c.identity.secrets = nil
	c.infra.platform.Crypto = config.Crypto{KEKs: config.NewSecret(testKEKs)}
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	env, err := c.keys.envelope()
	if err != nil {
		t.Fatal(err)
	}
	if c.identity.secrets != identity.SecretBox(env) {
		t.Fatal("identity does not use the shared envelope")
	}
	if !slices.ContainsFunc(c.keys.columns, func(col rewrap.Column) bool {
		return col.Table == "mfa_totp" && col.Column == "secret_enc" && col.Key == "user_id" &&
			col.PurposePrefix == "identity.mfa_secret/" && col.PurposeColumn == "user_id"
	}) {
		t.Fatalf("mfa_totp.secret_enc not declared for rewrap: %+v", c.keys.columns)
	}
	// Without any key the identity build fails (no TOTP secret sealed with nothing).
	none := newTestContainer(t)
	none.identity.secrets = nil
	if err := none.build(); err == nil {
		t.Fatal("identity built without a key-encryption key")
	}
}

// TestWire_TermsAcceptanceOverHTTP (BE-118, Q-17): registerAccount without
// terms_notice_version_id is 422 (a required member), with a retired
// version 422 consent.terms_not_current; with the current one the account
// and its acceptance exist and the KVKK export shows it. A new version makes
// getMe answer terms.acceptance_required until acceptTerms records it.
func TestWire_TermsAcceptanceOverHTTP(t *testing.T) {
	t.Parallel()
	e := newActorEnv(t)
	ctx := t.Context()
	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: e.c.actors})
	if err != nil {
		t.Fatal(err)
	}
	e.c.registerRoutes(app.V1)
	do := func(method, path, tok, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		req.Header.Set("X-Koro-Client", "mobile")
		req.Header.Set(httpx.RequestIDHeader, "req-BE118-wire")
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	privacyNotice := publishNotice(t, e.c, consent.KindPrivacyNotice, nil, "Aydınlatma metni\n")
	terms := func(version, body string, retire *consent.Notice) consent.Notice {
		t.Helper()
		now := e.clk.Now().UTC().Truncate(time.Microsecond)
		if retire != nil {
			if err := e.c.consent.store.Retire(ctx, retire.ID, now); err != nil {
				t.Fatal(err)
			}
		}
		n := consent.Notice{ID: uuid.NewV7(), Kind: consent.KindTermsOfUse, Audience: consent.AudienceAll, Locale: consent.LocaleTR,
			Version: version, Title: "Kullanım koşulları", BodyMD: body, BodySHA256: consent.BodyDigest(body), CreatedAt: now}
		if err := e.c.consent.store.InsertNotice(ctx, n); err != nil {
			t.Fatal(err)
		}
		if err := e.c.consent.store.Publish(ctx, n.ID, now); err != nil {
			t.Fatal(err)
		}
		return n
	}
	old := terms("2026.09.01", "Eski kullanım koşulları\n", nil)
	v1 := terms("2026.10.01", "Kullanım koşulları\n", &old)
	register := func(address, termsField string) (int, map[string]any) {
		return do(http.MethodPost, "/api/v1/auth/register", "", `{"email":"`+address+`","password":"Uzun-ve-tahmin-edilmez-parola-2026",`+
			`"first_name":"Bea","last_name":"Kaya","signup_persona":"company","locale":"tr-TR",`+
			`"privacy_notice_version_id":"`+privacyNotice.ID.String()+`"`+termsField+`}`)
	}
	if code, body := register("no.terms@sirket.example.test", ""); code != http.StatusUnprocessableEntity {
		t.Fatalf("registration without terms = %d %v, want 422", code, body)
	}
	if code, body := register("old.terms@sirket.example.test", `,"terms_notice_version_id":"`+old.ID.String()+`"`); code != http.StatusUnprocessableEntity ||
		body["code"] != "consent.terms_not_current" {
		t.Fatalf("registration with a retired version = %d %v", code, body)
	}
	const address = "bea.terms@sirket.example.test"
	if code, body := register(address, `,"terms_notice_version_id":"`+v1.ID.String()+`"`); code != http.StatusAccepted {
		t.Fatalf("registration = %d %v", code, body)
	}
	id, found, err := e.c.identity.svc.FindByEmail(ctx, address)
	if err != nil || !found {
		t.Fatalf("account missing: %v", err)
	}
	rows, err := e.c.consent.store.TermsAcceptancesOf(ctx, id)
	if err != nil || len(rows) != 1 || rows[0].NoticeVersionID != v1.ID || rows[0].Channel != consent.ChannelMobile ||
		rows[0].RequestID != "req-BE118-wire" {
		t.Fatalf("acceptances = %+v, %v", rows, err)
	}
	for _, a := range []string{"no.terms@sirket.example.test", "old.terms@sirket.example.test"} {
		if _, found, _ := e.c.identity.svc.FindByEmail(ctx, a); found {
			t.Fatalf("%s: an account without accepted terms", a)
		}
	}
	var exported bool
	for _, p := range e.c.privacy {
		if p.Name() != "consent" {
			continue
		}
		sec, err := p.Export(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range sec.Items {
			exported = exported || it["terms_acceptance_id"] == rows[0].ID.String()
		}
	}
	if !exported {
		t.Fatal("the acceptance is not in the KVKK export")
	}

	// A new version: getMe asks for it, acceptTerms records it.
	u, err := e.store.User(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	now := e.clk.Now().UTC().Truncate(time.Microsecond)
	u.Status, u.EmailVerifiedAt = identity.StatusActive, &now
	if err := e.store.UpdateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	tok := e.session(t, u, identity.ClientMobile)
	if code, body := do(http.MethodGet, "/api/v1/me", tok, ""); code != http.StatusOK || body["terms"].(map[string]any)["acceptance_required"] != false {
		t.Fatalf("getMe after registration = %d %v", code, body["terms"])
	}
	v2 := terms("2026.11.01", "Yeni kullanım koşulları\n", &v1)
	code, body := do(http.MethodGet, "/api/v1/me", tok, "")
	st, _ := body["terms"].(map[string]any)
	if code != http.StatusOK || st["acceptance_required"] != true || st["current_notice_version_id"] != v2.ID.String() ||
		st["current_version"] != "2026.11.01" || st["accepted_notice_version_id"] != v1.ID.String() {
		t.Fatalf("getMe after a new version = %d %v", code, st)
	}
	if code, body := do(http.MethodPost, "/api/v1/me/terms-acceptances", tok, `{"notice_version_id":"`+v1.ID.String()+`"}`); code != http.StatusUnprocessableEntity ||
		body["code"] != "consent.terms_not_current" {
		t.Fatalf("acceptTerms with the retired version = %d %v", code, body)
	}
	code, body = do(http.MethodPost, "/api/v1/me/terms-acceptances", tok, `{"notice_version_id":"`+v2.ID.String()+`"}`)
	if code != http.StatusOK || body["acceptance_required"] != false || body["accepted_notice_version_id"] != v2.ID.String() {
		t.Fatalf("acceptTerms = %d %v", code, body)
	}
	if rows, _ := e.c.consent.store.TermsAcceptancesOf(ctx, id); len(rows) != 2 {
		t.Fatalf("acceptances after acceptTerms = %d, want 2", len(rows))
	}
	if code, _ := do(http.MethodPost, "/api/v1/me/terms-acceptances", "", `{"notice_version_id":"`+v2.ID.String()+`"}`); code != http.StatusUnauthorized {
		t.Fatalf("anonymous acceptTerms = %d", code)
	}
}
