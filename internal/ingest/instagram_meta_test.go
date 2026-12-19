package ingest_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"koro/internal/ingest"
)

// The test app's settings are made up.
const (
	testAppID     = "990000000000001"
	testAppKey    = "test-app-key-not-a-real-one"
	testReturnURL = "https://koro.example.org/instagram-baglantisi"
)

// fakeMeta is a local Instagram: the consent's token endpoint, the Graph API's
// token, account, media and permission endpoints (BE-226). Its answers have the
// shapes Instagram's documents show.
type fakeMeta struct {
	*httptest.Server
	mu       sync.Mutex
	accounts map[string]ingest.InstagramAccount // by account ID
	posts    map[string][]ingest.SocialPost
	live     map[string]string // a working token's account ID
	codes    map[string]string // an unused code's account ID
	issued   int
	plain    bool   // the plain object instead of the "data" list
	scope    string // the permissions granted
	fail     int    // the Graph API's error code for every call (0 none)
	status   int    // the HTTP status beside fail (0: 400)
	revokes  bool   // the permission endpoint works (Instagram's does not)
	redirect string // send every Graph call elsewhere
	forms    []url.Values
	requests []string // method and URL
	auths    []string
}

func newFakeMeta(t *testing.T) *fakeMeta {
	t.Helper()
	f := &fakeMeta{accounts: map[string]ingest.InstagramAccount{}, posts: map[string][]ingest.SocialPost{}, live: map[string]string{},
		codes: map[string]string{}, scope: "instagram_business_basic"}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /oauth/access_token", f.code)
	mux.HandleFunc("GET /access_token", f.graph(f.exchange))
	mux.HandleFunc("GET /refresh_access_token", f.graph(f.refresh))
	mux.HandleFunc("GET /v24.0/me", f.graph(f.me))
	mux.HandleFunc("DELETE /v24.0/me/permissions", f.graph(f.permissions))
	mux.HandleFunc("GET /v24.0/{id}/media", f.graph(f.media))
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func (f *fakeMeta) set(a ingest.InstagramAccount, posts ...ingest.SocialPost) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accounts[a.ID], f.posts[a.ID] = a, posts
}

// consent is the owner's: the code Instagram sends the browser back with.
func (f *fakeMeta) consent(accountID string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.issued++
	code := "code-" + strconv.Itoa(f.issued)
	f.codes[code] = accountID
	return code
}

func (f *fakeMeta) removeApp(accountID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for t, id := range f.live {
		if id == accountID {
			delete(f.live, t)
		}
	}
}

func (f *fakeMeta) answer(w http.ResponseWriter, fields map[string]any) {
	var body any = fields
	if !f.plain {
		body = map[string]any{"data": []any{fields}}
	}
	_ = json.NewEncoder(w).Encode(body)
}

func (f *fakeMeta) token(accountID string) string {
	f.issued++
	t := "long-lived-" + strconv.Itoa(f.issued)
	f.live[t] = accountID
	return t
}

func (f *fakeMeta) code(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = r.ParseForm()
	f.forms = append(f.forms, r.PostForm)
	q := r.PostForm
	id, ok := f.codes[q.Get("code")]
	delete(f.codes, q.Get("code"))
	if !ok || q.Get("client_id") != testAppID || q.Get("client_secret") != testAppKey || q.Get("redirect_uri") != testReturnURL ||
		q.Get("grant_type") != "authorization_code" || len(r.URL.RawQuery) > 0 {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error_type":"OAuthException","code":400,"error_message":"Matching code was not found or was already used"}`)
		return
	}
	f.live["short-"+id] = id
	n, _ := strconv.ParseInt(f.accounts[id].ScopedID, 10, 64)
	f.answer(w, map[string]any{"access_token": "short-" + id, "user_id": n, "permissions": f.scope})
}

// graph wraps the Graph API's handlers: the recorded request, the planned error.
func (f *fakeMeta) graph(h func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests = append(f.requests, r.Method+" "+r.URL.String())
		f.auths = append(f.auths, r.Header.Get("Authorization"))
		switch {
		case f.redirect != "":
			http.Redirect(w, r, f.redirect, http.StatusFound)
		case f.fail != 0:
			w.WriteHeader(max(f.status, http.StatusBadRequest))
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "secret text", "code": f.fail}})
		default:
			h(w, r)
		}
	}
}

func (f *fakeMeta) exchange(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id, ok := f.live[q.Get("access_token")]
	if !ok || q.Get("grant_type") != "ig_exchange_token" || q.Get("client_secret") != testAppKey {
		graphErr(w, 190, 0)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": f.token(id), "token_type": "bearer", "expires_in": 5183944})
}

func (f *fakeMeta) refresh(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id, ok := f.live[q.Get("access_token")]
	if !ok || q.Get("grant_type") != "ig_refresh_token" {
		graphErr(w, 190, 0)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": f.token(id), "token_type": "bearer", "expires_in": 5183944})
}

// bearer is the account of the request's token ("" none: an error was sent).
func (f *fakeMeta) bearer(w http.ResponseWriter, r *http.Request) string {
	id := f.live[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	if id == "" {
		graphErr(w, 190, 0)
	}
	return id
}

func (f *fakeMeta) me(w http.ResponseWriter, r *http.Request) {
	if id := f.bearer(w, r); id != "" {
		a := f.accounts[id]
		f.answer(w, map[string]any{"user_id": a.ID, "id": a.ScopedID, "username": a.Username})
	}
}

func (f *fakeMeta) permissions(w http.ResponseWriter, r *http.Request) {
	id := f.bearer(w, r)
	switch {
	case id == "":
	case !f.revokes:
		graphErr(w, 100, 33) // "Unsupported delete request"
	default:
		for t, of := range f.live {
			if of == id {
				delete(f.live, t)
			}
		}
		_, _ = io.WriteString(w, `{"success":true}`)
	}
}

func (f *fakeMeta) media(w http.ResponseWriter, r *http.Request) {
	id := f.bearer(w, r)
	if id == "" {
		return
	}
	if id != r.PathValue("id") {
		graphErr(w, 100, 33)
		return
	}
	posts := slices.Clone(f.posts[id])
	slices.SortFunc(posts, func(a, b ingest.SocialPost) int { return b.PostedAt.Compare(a.PostedAt) })
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	data := []map[string]any{}
	for _, p := range posts[:min(limit, len(posts))] {
		m := map[string]any{"caption": p.Caption, "timestamp": p.PostedAt.UTC().Format("2006-01-02T15:04:05-0700"),
			"permalink": p.Permalink, "shortcode": p.ExternalID, "media_type": "IMAGE",
			"media_url": "https://scontent.cdninstagram.com/" + p.ExternalID + ".jpg"}
		if p.Owner != "" {
			m["username"] = p.Owner // "returned when the app user did not create the media"
		}
		data = append(data, m)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "paging": map[string]any{}})
}

func newMetaLogin(t *testing.T, srv *fakeMeta) *ingest.MetaInstagramLogin {
	t.Helper()
	l, err := ingest.NewMetaInstagramLogin(ingest.MetaInstagramConfig{AppID: testAppID, AppSecret: testAppKey,
		RedirectURL: testReturnURL, APIURL: srv.URL, GraphURL: srv.URL, Backoff: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// clubAccount is an account of the tests with made-up IDs.
func clubAccount(name string) ingest.InstagramAccount {
	n := next()
	pad := strings.Repeat("0", 10-len(n)) + n
	return ingest.InstagramAccount{ID: "1784140" + pad, ScopedID: "2600000" + pad, Username: name}
}

// loginUnderTest is an InstagramLogin with its fixture.
type loginUnderTest struct {
	login   ingest.InstagramLogin
	set     func(a ingest.InstagramAccount, posts ...ingest.SocialPost)
	consent func(a ingest.InstagramAccount) string // a code
	remove  func(accountID string)                 // the owner removes the app
	sign    func(s ingest.InstagramSigned) string
	deny    func() // the owner does not give the permission
}

// instagramLoginContract is what every InstagramLogin does (BE-226): the consent
// page carries the state; a code gives the account with its name in lower case
// and a token that reads it, once; the token reads the account's posts after a
// time, newest first, bounded, naming an owner only for another account's; a
// renewed token works beside the old one; a removed app's token is refused by
// every call; a permission not given is said; only the provider's signature
// passes.
func instagramLoginContract(t *testing.T, mk func(t *testing.T) loginUnderTest) {
	t.Helper()
	ctx := context.Background()
	t.Run("a consent reads the account", func(t *testing.T) {
		t.Parallel()
		l := mk(t)
		acc := clubAccount("Ornek.Kulubu")
		other := igPost("SHARED", t0.Add(-time.Hour), "ortak")
		other.Owner = "baska_kulup"
		l.set(acc, igPost("NEW", t0.Add(-2*time.Hour), "yeni"), igPost("OLD", t0.Add(-48*time.Hour), "eski"), other,
			igPost("MID", t0.Add(-3*time.Hour), "ara"))
		u, err := url.Parse(l.login.AuthorizeURL("the-state"))
		if err != nil || u.Query().Get("state") != "the-state" || u.Scheme != "https" {
			t.Fatalf("authorize URL = %v %v", u, err)
		}
		code := l.consent(acc)
		g, err := l.login.Exchange(ctx, code)
		if err != nil {
			t.Fatal(err)
		}
		want := acc
		want.Username = "ornek.kulubu"
		if g.Account != want || g.Access.Reveal() == "" || g.Access.ExpiresIn < 50*24*time.Hour {
			t.Fatalf("grant = %+v (%v)", g.Account, g.Access.ExpiresIn)
		}
		if _, err := l.login.Exchange(ctx, code); !errors.Is(err, ingest.ErrInstagramCodeForTest) {
			t.Fatalf("the code a second time = %v", err)
		}
		if a, err := l.login.Account(ctx, g.Access); err != nil || a != want {
			t.Fatalf("account = %+v %v", a, err)
		}
		posts, err := l.login.Media(ctx, g.Access, acc.ID, t0.Add(-24*time.Hour), 2)
		if err != nil || len(posts) != 2 || posts[0].ExternalID != "SHARED" || posts[0].Owner != "baska_kulup" ||
			posts[1].ExternalID != "NEW" || posts[1].Owner != "" || posts[1].Caption != "yeni" || posts[0].Handle != "" {
			t.Fatalf("media = %+v %v", posts, err)
		}
		renewed, err := l.login.Renew(ctx, g.Access)
		if err != nil || renewed.Reveal() == g.Access.Reveal() || renewed.ExpiresIn < 50*24*time.Hour {
			t.Fatalf("renewed = %v %v", renewed.ExpiresIn, err)
		}
		for _, a := range []ingest.InstagramAccess{g.Access, renewed} {
			if _, err := l.login.Account(ctx, a); err != nil {
				t.Fatalf("a token after the renewal = %v", err)
			}
		}
		l.remove(acc.ID)
		_, err1 := l.login.Account(ctx, renewed)
		_, err2 := l.login.Media(ctx, renewed, acc.ID, t0, 5)
		_, err3 := l.login.Renew(ctx, renewed)
		for i, err := range []error{err1, err2, err3} {
			if !errors.Is(err, ingest.ErrInstagramRefusedForTest) {
				t.Errorf("call %d after the app was removed = %v", i, err)
			}
		}
	})
	t.Run("refusals", func(t *testing.T) {
		t.Parallel()
		l := mk(t)
		if _, err := l.login.Exchange(ctx, "never-given"); !errors.Is(err, ingest.ErrInstagramCodeForTest) {
			t.Fatalf("an unknown code = %v", err)
		}
		acc := clubAccount("izinsiz")
		l.set(acc)
		l.deny()
		if _, err := l.login.Exchange(ctx, l.consent(acc)); !errors.Is(err, ingest.ErrInstagramScopeForTest) {
			t.Fatalf("a consent without the permission = %v", err)
		}
	})
	t.Run("signed requests", func(t *testing.T) {
		t.Parallel()
		l := mk(t)
		in := ingest.InstagramSigned{AccountID: "17841400000000042", IssuedAt: t0}
		if got, err := l.login.Signed(l.sign(in)); err != nil || got.AccountID != in.AccountID || !got.IssuedAt.Equal(t0) {
			t.Fatalf("signed = %+v %v", got, err)
		}
		for _, bad := range []string{"", "a.b", ingest.SignInstagramForTest("somebody-else", in)} {
			if _, err := l.login.Signed(bad); !errors.Is(err, ingest.ErrInstagramSignatureForTest) {
				t.Errorf("%q = %v, want a refusal", bad, err)
			}
		}
	})
}

func TestInstagramLogin_Contract_Fake(t *testing.T) {
	t.Parallel()
	instagramLoginContract(t, func(*testing.T) loginUnderTest {
		f := ingest.NewFakeInstagramLogin(testReturnURL)
		return loginUnderTest{login: f, set: f.SetAccount,
			consent: func(a ingest.InstagramAccount) string { return "fake-" + a.Username },
			remove:  f.RemoveApp, sign: f.Sign, deny: func() { f.DenyScope(true) }}
	})
}

func TestInstagramLogin_Contract_Meta(t *testing.T) {
	t.Parallel()
	instagramLoginContract(t, func(t *testing.T) loginUnderTest {
		t.Helper()
		srv := newFakeMeta(t)
		return loginUnderTest{login: newMetaLogin(t, srv), set: srv.set,
			consent: func(a ingest.InstagramAccount) string { return srv.consent(a.ID) }, remove: srv.removeApp,
			sign: func(s ingest.InstagramSigned) string { return ingest.SignInstagramForTest(testAppKey, s) },
			deny: func() { srv.scope = "instagram_business_manage_messages" }}
	})
}

// TestMetaInstagram_AsksForLittle (BE-226): the consent page asks for the one
// permission and the account's own credentials, and comes back to the configured
// page; a post's likes, comments, mentions and insights are never asked for, nor
// is the account's follower list; the token goes in the header of every call that
// takes it there.
func TestMetaInstagram_AsksForLittle(t *testing.T) {
	t.Parallel()
	srv := newFakeMeta(t)
	srv.plain = true
	l := newMetaLogin(t, srv)
	u, err := url.Parse(l.AuthorizeURL("s"))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Scheme+"://"+u.Host+u.Path != "https://www.instagram.com/oauth/authorize" || q.Get("scope") != "instagram_business_basic" ||
		q.Get("client_id") != testAppID || q.Get("redirect_uri") != testReturnURL || q.Get("response_type") != "code" ||
		q.Get("force_reauth") != "true" || strings.Contains(u.RawQuery, testAppKey) {
		t.Fatalf("authorize URL = %s", u)
	}
	acc := clubAccount("az_alan")
	srv.set(acc, igPost("P1", t0.Add(-time.Hour), "x"))
	g, err := l.Exchange(t.Context(), srv.consent(acc.ID))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Media(t.Context(), g.Access, acc.ID, t0.Add(-2*time.Hour), 12); err != nil {
		t.Fatal(err)
	}
	// Instagram refuses to take a token back today; should it ever work, the
	// token is dead.
	if err := l.Withdraw(t.Context(), g.Access); err == nil {
		t.Error("Instagram's refusal was not said")
	}
	srv.mu.Lock()
	srv.revokes = true
	srv.mu.Unlock()
	if err := l.Withdraw(t.Context(), g.Access); err != nil {
		t.Errorf("withdraw = %v", err)
	}
	if _, err := l.Account(t.Context(), g.Access); !errors.Is(err, ingest.ErrInstagramRefusedForTest) {
		t.Errorf("the token after it was taken back = %v", err)
	}
	for i, r := range srv.requests {
		for _, never := range []string{"like", "comment", "insight", "follow", "mention", "tag", "stor", "collab", "message", "email"} {
			if strings.Contains(r, never) {
				t.Errorf("%s asks for %s", r, never)
			}
		}
		if strings.Contains(r, "/v24.0/") && (strings.Contains(r, "access_token") || srv.auths[i] != "Bearer "+g.Access.Reveal()) {
			t.Errorf("%s: the token is not in the header alone", strings.SplitN(r, "?", 2)[0])
		}
	}
}

// TestMetaInstagram_ErrorsSayLittle (BE-226): a dead token (190), a rate limit
// (429, code 4) and any other failure are told apart; a permission error is the
// app's as likely as the account's and no dead token; no error names the token,
// the code, the app's secret, the account or Meta's text; a redirect is not
// followed, for the token would go with it.
func TestMetaInstagram_ErrorsSayLittle(t *testing.T) {
	t.Parallel()
	srv := newFakeMeta(t)
	acc := clubAccount("gizli_ad")
	srv.set(acc)
	l := newMetaLogin(t, srv)
	g, err := l.Exchange(t.Context(), srv.consent(acc.ID))
	if err != nil {
		t.Fatal(err)
	}
	var stolen []string
	thief := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		stolen = append(stolen, r.Header.Get("Authorization")+r.URL.String())
	}))
	t.Cleanup(thief.Close)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	down, err := ingest.NewMetaInstagramLogin(ingest.MetaInstagramConfig{AppID: testAppID, AppSecret: testAppKey,
		RedirectURL: testReturnURL, APIURL: closed.URL, GraphURL: closed.URL, Backoff: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	calls := func(l *ingest.MetaInstagramLogin) map[string]error {
		_, grant := l.Exchange(t.Context(), "the-code-of-the-owner")
		_, renew := l.Renew(t.Context(), g.Access)
		_, account := l.Account(t.Context(), g.Access)
		_, media := l.Media(t.Context(), g.Access, acc.ID, t0, 5)
		return map[string]error{"grant": grant, "renew": renew, "account": account, "media": media, "revoke": l.Withdraw(t.Context(), g.Access)}
	}
	for _, tc := range []struct {
		name         string
		login        *ingest.MetaInstagramLogin
		code, status int
		redirect     string
		want         error
	}{
		{"dead token", l, 190, 401, "", ingest.ErrInstagramRefusedForTest},
		{"rate limit by code", l, 4, 400, "", ingest.ErrInstagramRateForTest},
		{"rate limit by status", l, 1, 429, "", ingest.ErrInstagramRateForTest},
		{"permission", l, 10, 403, "", nil},
		{"server error", l, 2, 500, "", nil},
		{"redirect", l, 0, 0, thief.URL + "/steal", nil},
		{"unreachable", down, 0, 0, "", nil},
	} {
		srv.mu.Lock()
		srv.fail, srv.status, srv.redirect = tc.code, tc.status, tc.redirect
		srv.mu.Unlock()
		for name, err := range calls(tc.login) {
			if err == nil {
				t.Errorf("%s: %s succeeded", tc.name, name)
				continue
			}
			for _, secret := range []string{g.Access.Reveal(), testAppKey, "the-code-of-the-owner", "gizli_ad", acc.ID, "secret text",
				"access_token="} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("%s: the error of %s shows %q: %v", tc.name, name, secret, err)
				}
			}
			if name == "grant" {
				continue // the code is refused first
			}
			if tc.want != nil && !errors.Is(err, tc.want) ||
				tc.want == nil && (errors.Is(err, ingest.ErrInstagramRefusedForTest) || errors.Is(err, ingest.ErrInstagramRateForTest)) {
				t.Errorf("%s: %s = %v", tc.name, name, err)
			}
		}
	}
	if len(stolen) > 0 {
		t.Errorf("the redirect was followed: %v", stolen)
	}
}

// TestMetaInstagram_Settings (BE-226): the adapter is not built without the
// app's ID, its secret or a fixed absolute page to come back to.
func TestMetaInstagram_Settings(t *testing.T) {
	t.Parallel()
	good := ingest.MetaInstagramConfig{AppID: testAppID, AppSecret: testAppKey, RedirectURL: testReturnURL}
	if _, err := ingest.NewMetaInstagramLogin(good); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*ingest.MetaInstagramConfig){
		"no app":             func(c *ingest.MetaInstagramConfig) { c.AppID = "" },
		"app is a name":      func(c *ingest.MetaInstagramConfig) { c.AppID = "koro" },
		"no secret":          func(c *ingest.MetaInstagramConfig) { c.AppSecret = " " },
		"no page":            func(c *ingest.MetaInstagramConfig) { c.RedirectURL = "" },
		"relative page":      func(c *ingest.MetaInstagramConfig) { c.RedirectURL = "/donus" },
		"script page":        func(c *ingest.MetaInstagramConfig) { c.RedirectURL = "javascript://koro.example.org/x" },
		"page with a query":  func(c *ingest.MetaInstagramConfig) { c.RedirectURL += "?next=https://x.example.org" },
		"page with a person": func(c *ingest.MetaInstagramConfig) { c.RedirectURL = "https://a:b@koro.example.org/x" },
		"version":            func(c *ingest.MetaInstagramConfig) { c.Version = "../v1" },
	} {
		c := good
		change(&c)
		if _, err := ingest.NewMetaInstagramLogin(c); err == nil {
			t.Errorf("%s: built", name)
		}
	}
}

// countingTransport counts the requests, remembers the latest deadline a request
// may wait to, and answers the calls after the first with status.
type countingTransport struct {
	next     http.RoundTripper
	mu       sync.Mutex
	calls    int
	status   int
	deadline time.Time
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.calls++
	if d, ok := r.Context().Deadline(); ok && d.After(c.deadline) {
		c.deadline = d
	}
	refuse := c.calls > 1 && c.status != 0
	c.mu.Unlock()
	if refuse {
		return &http.Response{StatusCode: c.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}")), Request: r}, nil
	}
	return c.next.RoundTrip(r)
}

// TestMetaInstagram_AnExchangeIsShortAndNeverRepeated (BE-226): the owner waits for
// the exchange, so its calls share one budget under the API's request limit, and
// none is tried twice, whatever it answered: the code works once.
func TestMetaInstagram_AnExchangeIsShortAndNeverRepeated(t *testing.T) {
	t.Parallel()
	srv := newFakeMeta(t)
	acc := clubAccount("hizli")
	srv.set(acc)
	for _, tc := range []struct{ status, calls int }{{0, 3}, {http.StatusInternalServerError, 2}, {http.StatusTooManyRequests, 2}} {
		tr := &countingTransport{next: http.DefaultTransport, status: tc.status}
		l, err := ingest.NewMetaInstagramLogin(ingest.MetaInstagramConfig{AppID: testAppID, AppSecret: testAppKey,
			RedirectURL: testReturnURL, APIURL: srv.URL, GraphURL: srv.URL, HTTPClient: &http.Client{Transport: tr}, Backoff: time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		began := time.Now()
		_, err = l.Exchange(t.Context(), srv.consent(acc.ID))
		if (err == nil) != (tc.status == 0) || tr.calls != tc.calls {
			t.Errorf("second call answers %d: %d calls, %v", tc.status, tr.calls, err)
		}
		if tr.deadline.IsZero() || tr.deadline.Sub(began) > 10*time.Second {
			t.Errorf("second call answers %d: the calls may wait until %v after the start", tc.status, tr.deadline.Sub(began))
		}
	}
}
