package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/orgs"
	"koro/internal/platform/config"
	"koro/internal/platform/httpx"
	"koro/internal/platform/obs"
)

// TestWire_ApplyAuthz (BE-236, BE-290): koro api applies
// AUTHZ_PLATFORM_MFA_REQUIRED and AUTHZ_ORG_MFA_REQUIRED, each on its own,
// and warns of every one that is off; the default is silent.
func TestWire_ApplyAuthz(t *testing.T) { //nolint:paralleltest // toggles the process-wide authz settings; parallel tests resume only after it restores them
	restoreAuthz(t)
	for _, cfg := range []config.Authz{
		{PlatformMFARequired: true, OrgMFARequired: true},
		{PlatformMFARequired: false, OrgMFARequired: true},
		{PlatformMFARequired: true, OrgMFARequired: false},
		{PlatformMFARequired: false, OrgMFARequired: false},
	} {
		var buf bytes.Buffer
		applyAuthz(t.Context(), slog.New(slog.NewJSONHandler(&buf, nil)), config.Common{Env: config.EnvStaging}, cfg)
		if got := (config.Authz{PlatformMFARequired: authz.PlatformMFARequired(), OrgMFARequired: authz.OrgMFARequired()}); got != cfg {
			t.Fatalf("applied %+v, want %+v", got, cfg)
		}
		for name, required := range map[string]bool{
			"AUTHZ_PLATFORM_MFA_REQUIRED=false": cfg.PlatformMFARequired, "AUTHZ_ORG_MFA_REQUIRED=false": cfg.OrgMFARequired,
		} {
			warned := slices.ContainsFunc(strings.Split(buf.String(), "\n"), func(l string) bool {
				return strings.Contains(l, `"level":"WARN"`) && strings.Contains(l, name)
			})
			if warned == required {
				t.Fatalf("%+v: %s warned = %v, log %q", cfg, name, warned, buf.String())
			}
		}
	}
}

// restoreAuthz puts the default authz settings back after a sequential test.
func restoreAuthz(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		authz.SetPlatformMFARequired(true)
		authz.SetOrgMFARequired(true)
	})
}

// TestWire_OrgRolesWithoutMFAOverHTTP (BE-290) is the demo's company owner
// and university representative through the real sign-in, ActorResolver and
// policies: accounts without TOTP sign in with their password. By default
// the company's events (listCompanyCalendar) and team (listOrgMembers)
// pages and the university's events (listOrgEvents), members and club claims
// are 403 authz.mfa_required; with AUTHZ_ORG_MFA_REQUIRED=false no read of
// their org's surface asks for MFA any more, a write is marked in the audit
// (mfa_waived), and re-authentication, the org scope and the platform
// roles' own MFA stay.
func TestWire_OrgRolesWithoutMFAOverHTTP(t *testing.T) { //nolint:paralleltest // toggles the process-wide authz settings; see restoreAuthz
	restoreAuthz(t)
	e := newActorEnv(t)
	ctx := t.Context()
	now := e.clk.Now().UTC().Truncate(time.Microsecond)
	owner, rep, admin := e.user(t, nil), e.user(t, nil), e.user(t, nil)
	if err := e.store.InsertRoleAssignment(ctx, identity.RoleAssignment{ID: uuid.NewV7(), UserID: admin.ID, Role: authz.PlatformAdmin,
		Reason: "bootstrap", Status: identity.RoleActive, RequestedAt: now, GrantedAt: &now}); err != nil {
		t.Fatal(err)
	}
	org := func(kind orgs.Kind, name string) uuid.UUID {
		id, err := e.c.orgs.svc.Create(ctx, orgs.CreateOrg{Kind: kind, Name: name})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	own, other, uni := org(orgs.KindCompany, "Sunum Yazılım"), org(orgs.KindCompany, "Başka Şirket"), org(orgs.KindUniversity, "Sunum Üniversitesi")
	for _, m := range []orgs.Membership{
		{OrgID: own, UserID: owner.ID, Role: authz.MemberCompanyOwner}, {OrgID: uni, UserID: rep.ID, Role: authz.MemberUniversityRep},
	} {
		m.ID, m.Status, m.Source, m.JoinedAt = uuid.NewV7(), orgs.MemberActive, orgs.SourceInvitation, &now
		if _, err := e.c.orgs.store.InsertMember(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: e.c.actors})
	if err != nil {
		t.Fatal(err)
	}
	e.c.registerRoutes(app.V1)
	do := func(method, path, tok, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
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
	login := func(u identity.User) string {
		t.Helper()
		code, body := do(http.MethodPost, "/api/v1/auth/sessions", "", `{"email":"`+u.Email+`","password":"`+matrixReauthPassword+`"}`)
		tok, _ := body["token"].(string)
		if code != http.StatusOK || tok == "" {
			t.Fatalf("login = %d %v", code, body)
		}
		return tok
	}
	tok, adminTok := login(owner), login(admin)
	surface := func(org uuid.UUID, page string) string { return "/api/v1/orgs/" + org.String() + page }
	const team = "/members"
	holders := []struct {
		name, tok string
		org       uuid.UUID
		pages     []string // must be refused by default and 200 with the setting off
	}{
		{"company_owner", tok, own, []string{surface(own, "/pipeline/calendar"), surface(own, team)}},
		{"university_rep", login(rep), uni, []string{surface(uni, "/events"), surface(uni, team), "/api/v1/admin/club-claims"}},
	}
	// Every read of an org's own surface that takes the org alone.
	var reads []string
	for p, item := range app.API.OpenAPI().Paths {
		if rest, ok := strings.CutPrefix(p, "/api/v1/orgs/{org_id}"); ok && item.Get != nil && !strings.Contains(rest, "{") {
			reads = append(reads, rest)
		}
	}
	for _, required := range []bool{true, false} {
		applyAuthz(ctx, obs.Discard(), config.Common{Env: config.EnvStaging}, config.Authz{PlatformMFARequired: true, OrgMFARequired: required})
		for _, h := range holders {
			for _, p := range h.pages {
				code, body := do(http.MethodGet, p, h.tok, "")
				if required && (code != http.StatusForbidden || body["code"] != "authz.mfa_required") || !required && code != http.StatusOK {
					t.Fatalf("%s, required=%v: GET %s = %d %v", h.name, required, p, code, body)
				}
			}
			for _, p := range reads {
				code, body := do(http.MethodGet, surface(h.org, p), h.tok, "")
				if code >= http.StatusInternalServerError || !required && body["code"] == "authz.mfa_required" {
					t.Fatalf("%s, required=%v: GET %s = %d %v", h.name, required, p, code, body)
				}
			}
		}
	}
	if code, body := do(http.MethodGet, surface(other, team), tok, ""); code != http.StatusNotFound {
		t.Fatalf("another company's team = %d %v, want 404", code, body)
	}
	if code, body := do(http.MethodGet, "/api/v1/admin/platform-roles", adminTok, ""); code != http.StatusForbidden || body["code"] != "authz.mfa_required" {
		t.Fatalf("platform admin without MFA = %d %v", code, body)
	}
	if code, body := do(http.MethodPost, surface(own, "/close"), tok, `{"reason":"Sunum bitti"}`); code != http.StatusForbidden ||
		body["code"] != "identity.reauth_required" {
		t.Fatalf("close without a proof = %d %v", code, body)
	}
	if code, body := do(http.MethodPost, surface(own, "/invitations"), tok, `{"email":"yeni@actor.koro.test","role":"recruiter"}`); code != http.StatusCreated {
		t.Fatalf("invite = %d %v", code, body)
	}
	rows, err := e.c.audit.store.List(ctx, audit.Filter{Action: string(authz.OrgsInvitationCreate), Outcome: audit.Success}, nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || !strings.Contains(string(rows[0].Metadata), `"mfa_waived":true`) {
		t.Fatalf("invitation audit = %+v", rows)
	}
}
