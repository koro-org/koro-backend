package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/ingest"
	"koro/internal/platform/config"
	"koro/internal/platform/httpx"
	"koro/internal/platform/obs"
)

// TestWire_IngestInstagramByConfig (BE-226): Meta's adapter is wired only with
// the app's ID and secret and the web's two pages; without one of them there is
// none (the operations answer 503) and the start says which is missing; the fake
// one needs the page to come back to.
func TestWire_IngestInstagramByConfig(t *testing.T) {
	t.Parallel()
	full := map[string]string{"INGEST_INSTAGRAM_APP_ID": "990000000000001", "INGEST_INSTAGRAM_APP_SECRET": "test-app-key",
		"INGEST_INSTAGRAM_REDIRECT_URL": "https://koro.example.org/donus", "INGEST_INSTAGRAM_DELETION_URL": "https://koro.example.org/silme"}
	load := func(without string, more ...string) config.Ingest {
		t.Helper()
		env := map[string]string{"APP_ENV": "dev"}
		for k, v := range full {
			if k != without {
				env[k] = v
			}
		}
		for i := 0; i+1 < len(more); i += 2 {
			env[more[i]] = more[i+1]
		}
		cfg, err := config.Load[struct {
			config.Common
			Ingest config.Ingest
		}](env)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Ingest
	}
	pick := func(cfg config.Ingest) (ingest.InstagramLogin, string, error) {
		logs := &strings.Builder{}
		l, err := instagramLogins(cfg, obs.NewLogger(logs, obs.LoggerOptions{})).pick("INGEST_INSTAGRAM_PROVIDER", cfg.InstagramProvider)
		return l, logs.String(), err
	}
	if l, _, err := pick(load("")); err != nil {
		t.Fatal(err)
	} else if _, ok := l.(*ingest.MetaInstagramLogin); !ok {
		t.Fatalf("login = %T", l)
	}
	for key := range full {
		l, logs, err := pick(load(key))
		if err != nil || l != nil || !strings.Contains(logs, key) || strings.Contains(logs, "test-app-key") {
			t.Errorf("without %s: %T %v, log %s", key, l, err, logs)
		}
	}
	if l, _, err := pick(load("", "INGEST_INSTAGRAM_PROVIDER", "fake")); err != nil {
		t.Fatal(err)
	} else if _, ok := l.(*ingest.FakeInstagramLogin); !ok {
		t.Fatalf("fake = %T", l)
	}
	if _, _, err := pick(load("INGEST_INSTAGRAM_REDIRECT_URL", "INGEST_INSTAGRAM_PROVIDER", "fake")); err == nil {
		t.Error("fake without a page to come back to was built")
	}
}

// oneActor resolves every credential to one actor.
type oneActor struct{ a authz.Actor }

func (o oneActor) Resolve(ctx context.Context, _ httpx.Credential) (context.Context, error) {
	return authz.WithActor(ctx, o.a), nil
}

// TestWire_IngestInstagramOverHTTP (BE-226): the club panel's flow over the
// API's own operations: status, start, the owner's return, disconnect; Meta's
// callbacks as it sends them (a form, no session). No response carries a token or
// the account's IDs, the started attempt is not cached, and the envelope's key
// column is declared to crypto.rewrap.
func TestWire_IngestInstagramOverHTTP(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	declared := false
	for _, col := range c.keys.columns {
		declared = declared || col.Table == "ingest_instagram_connections" && col.Column == "access_token_enc" &&
			col.PurposePrefix == ingest.InstagramPurposePrefix && col.PurposeColumn == "account_id"
	}
	if !declared {
		t.Error("the sealed tokens are not declared to crypto.rewrap")
	}
	ctx := t.Context()
	if _, err := c.directory.svc.ImportReference(ctx, directory.ReferenceData{Universities: []directory.RefUniversity{
		{YokCode: "ING-I", Name: "Bağlantı Üniversitesi", City: "Ankara", Type: directory.UniversityState}}}); err != nil {
		t.Fatal(err)
	}
	unis, err := c.directory.svc.ListUniversities(ctx, authz.Anonymous(), directory.UniversityQuery{Q: "Bağlantı"})
	if err != nil || len(unis.Items) != 1 {
		t.Fatalf("university = %+v %v", unis, err)
	}
	club, _, err := c.directory.svc.ImportClub(ctx, directory.ImportedClub{UniversityID: unis.Items[0].ID, Name: "Fotoğraf Kulübü",
		Category: directory.CategoryArts, Job: "test"})
	if err != nil {
		t.Fatal(err)
	}
	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Version: apiVersion, Actors: oneActor{authz.Actor{Kind: authz.KindUser,
		UserID: uuid.NewV7(), SessionID: uuid.NewV7(), StudentStatus: authz.StudentVerified,
		Memberships: []authz.Membership{{OrgID: club, OrgKind: authz.OrgClub, Role: authz.MemberClubAdmin}}}}})
	if err != nil {
		t.Fatal(err)
	}
	c.registerRoutes(app.V1)
	call := func(method, path, contentType, body string, want int) (string, http.Header) {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, "/api/v1"+path, strings.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if !strings.HasPrefix(path, "/webhooks/") {
			req.Header.Set("Authorization", "Bearer "+strings.Repeat("A", 43))
		}
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s = %d %s, want %d", method, path, rec.Code, rec.Body, want)
		}
		return rec.Body.String(), rec.Header()
	}
	field := func(body, key string) string {
		t.Helper()
		var m map[string]any
		if err := json.Unmarshal([]byte(body), &m); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		s, _ := m[key].(string)
		return s
	}
	base := "/orgs/" + club.String() + "/instagram-connection"
	if body, _ := call(http.MethodGet, base, "", "", 200); !strings.Contains(body, `"available":true`) || field(body, "status") != "none" {
		t.Fatalf("before = %s", body)
	}
	started, hdr := call(http.MethodPost, base+"/authorize", "", "", 200)
	u, err := url.Parse(field(started, "authorize_url"))
	if err != nil || hdr.Get("Cache-Control") != "no-store" {
		t.Fatalf("start = %s %v", started, hdr)
	}
	back, _ := json.Marshal(map[string]string{"code": u.Query().Get("code"), "state": u.Query().Get("state")})
	connected, _ := call(http.MethodPost, base, "application/json", string(back), 200)
	if field(connected, "status") != "connected" || field(connected, "username") != "ornek.kulup" {
		t.Fatalf("connected = %s", connected)
	}
	again, _ := call(http.MethodPost, base, "application/json", string(back), 422)
	if field(again, "type") != "urn:koro:problem:ingest.instagram_state_invalid" {
		t.Fatalf("the same return again = %s", again)
	}
	got, _ := call(http.MethodGet, base, "", "", 200)
	for _, body := range []string{connected, got} {
		for _, never := range []string{"fake-access", "17841400000000001", "26000000000000001", "token"} {
			if strings.Contains(body, never) {
				t.Errorf("the response shows %q: %s", never, body)
			}
		}
	}

	const form = "application/x-www-form-urlencoded"
	fake, ok := c.ingest.instagram.(*ingest.FakeInstagramLogin)
	if !ok {
		t.Fatalf("login = %T", c.ingest.instagram)
	}
	signed := url.Values{"signed_request": {fake.Sign(ingest.InstagramSigned{AccountID: "26000000000000001",
		IssuedAt: c.infra.clock.Now().Add(time.Second)})}}.Encode()
	for _, path := range []string{"/webhooks/instagram/deauthorize", "/webhooks/instagram/data-deletion"} {
		call(http.MethodPost, path, form, "signed_request=x.y", 401)
		call(http.MethodPost, path, form, "user_id=26000000000000001", 401)
	}
	call(http.MethodPost, "/webhooks/instagram/deauthorize", form, signed, 200)
	if body, _ := call(http.MethodGet, base, "", "", 200); field(body, "status") != "broken" || field(body, "ended_reason") != "deauthorized" {
		t.Fatalf("after Meta's notice = %s", body)
	}
	receipt, _ := call(http.MethodPost, "/webhooks/instagram/data-deletion", form, signed, 200)
	if code := field(receipt, "confirmation_code"); len(code) != 32 || !strings.HasSuffix(field(receipt, "url"), "?code="+code) {
		t.Fatalf("receipt = %s", receipt)
	}
	call(http.MethodDelete, base, "", "", 404)

	started, _ = call(http.MethodPost, base+"/authorize", "", "", 200)
	u, _ = url.Parse(field(started, "authorize_url"))
	back, _ = json.Marshal(map[string]string{"code": u.Query().Get("code"), "state": u.Query().Get("state")})
	call(http.MethodPost, base, "application/json", string(back), 200)
	if body, _ := call(http.MethodDelete, base, "", "", 200); !strings.Contains(body, `"access_revoked":true`) {
		t.Fatalf("disconnect = %s", body)
	}
}
