package main

import (
	"context"
	"net/http"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/parties"
	"koro/internal/platform/queue"
	"koro/internal/platform/token"
)

// sessionEnv is a reauthBudgetEnv with an R operation of a staff member under
// way: other requests can run between its proof and its write.
type sessionEnv struct {
	*reauthBudgetEnv
	st      *changingStore
	tok     string // the operation's session
	staff   uuid.UUID
	company uuid.UUID
}

// reauthOperation is an R operation of a platform role, by HTTP.
type reauthOperation struct {
	name         string
	role         authz.PlatformRole
	action       authz.Action
	method, path string
	body         string
	ok           int
	own          bool // identity's own operation
}

// reauthOperations are R operations of the modules that bind identity's
// service directly, of those that bind it late (consent, kvkk) and of identity
// itself.
func reauthOperations(company, target uuid.UUID) []reauthOperation {
	return []reauthOperation{
		{"orgs adminSuspendOrg", authz.PlatformAdmin, authz.OrgsOrgSuspend, http.MethodPost,
			"/api/v1/admin/orgs/" + company.String() + "/suspend", `{"reason": "Kullanım koşulları ihlali", ` + pwReauth + `}`, http.StatusOK, false},
		{"billing adminPutIntegration", authz.PlatformFinanceAdmin, authz.BillingIntegrationManage, http.MethodPut,
			"/api/v1/admin/integrations/parasut", `{"credentials": {"access_token": "wire-access-token-not-real"}, ` + pwReauth + `}`, http.StatusOK, false},
		{"catalog adminCreateCommercePolicy", authz.PlatformFinanceAdmin, authz.CatalogPolicyManage, http.MethodPost,
			"/api/v1/admin/commerce-policies", `{"scope": "default", "model_code": "A", "commission_rate_bp": 1200, ` + pwReauth + `}`,
			http.StatusCreated, false},
		{"payments adminCreateCollectionAccount", authz.PlatformFinanceAdmin, authz.PaymentsCollectionAccountCreate, http.MethodPost,
			"/api/v1/admin/collection-accounts", `{"label": "Wire hesap", "legal_party_id": "` + wirePlatformParty.String() + `",
				"iban": "TR330006100519786457841326", "holder_name": "Koro Teknoloji A.Ş.", "bank_name": "Örnek Bank", ` + pwReauth + `}`,
			http.StatusCreated, false},
		{"consent adminUpdateConsentPurpose", authz.PlatformDPO, authz.ConsentPurposeManage, http.MethodPatch,
			"/api/v1/admin/consent-purposes/commercial_push", `{"active": false, ` + pwReauth + `}`, http.StatusOK, false},
		{"kvkk createMyDataRequest erasure", authz.PlatformSupport, authz.KvkkDsrCreate, http.MethodPost,
			"/api/v1/me/data-requests", `{"type": "erasure", ` + pwReauth + `}`, http.StatusCreated, false},
		{"identity adminGrantPlatformRole", authz.PlatformAdmin, authz.IdentityPlatformRoleGrant, http.MethodPost,
			"/api/v1/admin/platform-roles", `{"user_id": "` + target.String() + `", "role": "moderator", "reason": "needs the role for the pilot", ` +
				pwReauth + `}`, http.StatusCreated, true},
	}
}

// start prepares op: its company, its legal party and its staff member.
func (op reauthOperation) start(t *testing.T, company, target uuid.UUID) *sessionEnv {
	t.Helper()
	e := &sessionEnv{st: &changingStore{}, company: company}
	e.reauthBudgetEnv = newReauthBudgetEnv(t, func(m *identity.MemStore) identity.Store { e.st.Store = m; return e.st }, testHasher())
	e.activeCompany(t, company)
	if _, err := e.c.parties.store.InsertParty(t.Context(), parties.LegalParty{ID: wirePlatformParty, Kind: parties.KindPlatform,
		LegalType: parties.LegalType("company"), Title: "Koro Teknoloji A.Ş.", VATStatus: parties.VATUnknown, Status: parties.StatusDraft}); err != nil {
		t.Fatal(err)
	}
	now := e.c.infra.clock.Now().UTC().Truncate(time.Microsecond)
	address := target.String() + "@staff.koro.test"
	if err := e.mem.InsertUser(t.Context(), identity.User{ID: target, Status: identity.StatusActive, Email: address, EmailNormalized: address,
		EmailVerifiedAt: &now, PasswordHash: testPasswordHash(), FirstName: "Ece", LastName: "Ak", Persona: identity.PersonaCompany,
		Locale: identity.LocaleTR}); err != nil {
		t.Fatal(err)
	}
	e.tok, e.staff = e.passwordStaff(t, op.role)
	return e
}

// session is the operation's session.
func (e *sessionEnv) session(ctx context.Context, t *testing.T) identity.Session {
	t.Helper()
	s, found, err := e.mem.SessionByTokenHash(ctx, token.Hash(e.tok))
	if err != nil || !found {
		t.Fatalf("the operation's session: %v, %v", found, err)
	}
	return s
}

// byAdmins repeats a request by two administrators: an action against the
// holder of a privileged role takes both of them (06 H-47).
func (e *sessionEnv) byAdmins(t *testing.T, path, body string, privileged bool) {
	t.Helper()
	for i := range 2 {
		tok, _ := e.passwordStaff(t, authz.PlatformAdmin)
		if status, _, raw := e.do(t.Context(), tok, http.MethodPost, path, body); status >= http.StatusBadRequest {
			t.Errorf("administrator %d: %s = %d %s", i+1, path, status, raw)
		}
		if !privileged {
			return
		}
	}
}

// sessionEnds are the ways the operation's session ends while it is under way.
var sessionEnds = []struct {
	name string
	end  func(t *testing.T, e *sessionEnv, op reauthOperation)
}{
	{"signed out from another device", func(t *testing.T, e *sessionEnv, _ reauthOperation) {
		raw, hash, err := token.New()
		if err != nil {
			t.Error(err)
			return
		}
		s := e.session(t.Context(), t)
		s.ID, s.TokenHash = uuid.NewV7(), hash
		if err := e.mem.InsertSession(t.Context(), s); err != nil {
			t.Error(err)
		}
		if status, _, body := e.do(t.Context(), raw, http.MethodPost, "/api/v1/me/sessions/revoke-others", "{"+pwReauth+"}"); status != http.StatusNoContent {
			t.Errorf("revoke-others = %d %s", status, body)
		}
	}},
	{"closed by an administrator", func(t *testing.T, e *sessionEnv, op reauthOperation) {
		e.byAdmins(t, "/api/v1/admin/users/"+e.staff.String()+"/sessions/revoke", `{"reason": "Kayıp cihaz bildirimi"}`, privilegedRole(op.role))
	}},
	{"platform role revoked", func(t *testing.T, e *sessionEnv, op reauthOperation) {
		roles, err := e.mem.RoleAssignments(t.Context(), identity.RoleQuery{Limit: 50})
		if err != nil || len(roles) != 1 {
			t.Errorf("role assignments = %d, %v", len(roles), err)
			return
		}
		e.byAdmins(t, "/api/v1/admin/platform-roles/"+roles[0].ID.String()+"/revoke", `{"reason": "Görevi sona erdi", `+pwReauth+`}`, privilegedRole(op.role))
		if left, err := e.mem.PlatformRoles(t.Context(), e.staff); err != nil || len(left) != 0 {
			t.Errorf("roles left = %v, %v", left, err)
		}
	}},
	{"expired", func(t *testing.T, e *sessionEnv, _ reauthOperation) {
		now := e.c.infra.clock.Now()
		if err := e.mem.TouchSession(t.Context(), e.session(t.Context(), t).ID, now.Add(-time.Hour), now); err != nil {
			t.Error(err)
		}
	}},
}

func privilegedRole(r authz.PlatformRole) bool {
	return r == authz.PlatformAdmin || r == authz.PlatformFinanceAdmin
}

// TestWire_ReauthOver_SessionEndedBeforeTheWrite (BE-322) over HTTP, with
// identity's real re-authentication: the right proof is accepted, then the
// session the request came with ends before the operation writes. The
// operation answers 401 unauthenticated like any request without a session and
// leaves nothing: no write, no record of its action (the proof was right),
// no task, no failed attempt.
func TestWire_ReauthOver_SessionEndedBeforeTheWrite(t *testing.T) {
	t.Parallel()
	company, target := uuid.NewV7(), uuid.NewV7()
	for _, op := range reauthOperations(company, target) {
		for _, tc := range sessionEnds {
			t.Run(op.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				e := op.start(t, company, target)
				tasks := e.c.infra.queue.(*queue.Mem)
				ended, records := -1, 0
				e.st.armBefore(op.own, func(context.Context, uuid.UUID) {
					tc.end(t, e, op)
					ended, records = len(tasks.Tasks()), len(e.audits.of(op.action))
				})
				status, code, raw := e.do(t.Context(), e.tok, op.method, op.path, op.body)
				if ended < 0 {
					t.Fatalf("the operation held no account (%d %s)", status, raw)
				}
				if status != http.StatusUnauthorized || code != "unauthenticated" {
					t.Errorf("answer = %d %s, want 401 unauthenticated", status, raw)
				}
				if rows := e.audits.of(op.action)[records:]; len(rows) != 0 {
					t.Errorf("records of the operation = %+v, want none", rows)
				}
				if n := len(tasks.Tasks()); n != ended {
					t.Errorf("%d tasks after the session ended, want none", n-ended)
				}
				if u, err := e.mem.User(t.Context(), e.staff); err != nil || u.FailedLogins != 0 {
					t.Errorf("failed_logins = %d (%v), want none: the proof was right", u.FailedLogins, err)
				}
			})
		}
	}
}

// TestWire_ReauthOver_SessionRenewedBeforeTheWrite (BE-322): a session that
// goes on with another credential, as after a step-up of the same client, is
// the same session: the operation under way writes as usual.
func TestWire_ReauthOver_SessionRenewedBeforeTheWrite(t *testing.T) {
	t.Parallel()
	company, target := uuid.NewV7(), uuid.NewV7()
	for _, op := range reauthOperations(company, target) {
		t.Run(op.name, func(t *testing.T) {
			t.Parallel()
			e := op.start(t, company, target)
			renewed := false
			e.st.armBefore(op.own, func(ctx context.Context, _ uuid.UUID) {
				_, hash, err := token.New()
				if err != nil {
					t.Error(err)
					return
				}
				s := e.session(ctx, t)
				if renewed, err = e.mem.RotateSessionToken(ctx, s.UserID, s.ID, s.TokenHash, hash); err != nil {
					t.Error(err)
				}
			})
			status, _, raw := e.do(t.Context(), e.tok, op.method, op.path, op.body)
			if !renewed || status != op.ok {
				t.Fatalf("answer = %d %s (renewed %v), want %d", status, raw, renewed, op.ok)
			}
			if rows := e.audits.of(op.action); len(rows) != 1 || rows[0].Outcome != audit.Success {
				t.Fatalf("records = %+v, want one success", rows)
			}
			if status, _, _ := e.do(t.Context(), e.tok, http.MethodGet, "/api/v1/me", ""); status != http.StatusUnauthorized {
				t.Fatalf("the earlier credential = %d, want 401", status)
			}
		})
	}
}
