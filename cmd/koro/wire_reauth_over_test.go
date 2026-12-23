package main

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/clock"
)

// changingStore is the identity store under another request that does
// something right before an operation's transaction holds its account: after
// the operation's proof was accepted (BE-277).
type changingStore struct {
	identity.Store
	mu   sync.Mutex
	own  bool // the operation is identity's own
	skip int
	next func(ctx context.Context, id uuid.UUID)
	held int // how often a transaction held the account for another module since armed
}

// arm changes the account the next operation of another module holds.
func (s *changingStore) arm(change func(u *identity.User)) {
	s.armBefore(false, func(ctx context.Context, id uuid.UUID) {
		if u, err := s.User(ctx, id); err == nil {
			change(&u)
			_ = s.UpdateUser(ctx, u)
		}
	})
}

// armBefore runs f before the next operation of another module or, own, of
// identity itself holds the account. An own one locks it once before, to clear
// the failure counter with the accepted password.
func (s *changingStore) armBefore(own bool, f func(ctx context.Context, id uuid.UUID)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.own, s.skip, s.next, s.held = own, 0, f, 0
	if own {
		s.skip = 1
	}
}

func (s *changingStore) before(ctx context.Context, id uuid.UUID, own bool) {
	s.mu.Lock()
	var f func(ctx context.Context, id uuid.UUID)
	switch {
	case s.next == nil || own != s.own:
	case s.skip > 0:
		s.skip--
	default:
		f, s.next = s.next, nil
	}
	if !own {
		s.held++
	}
	s.mu.Unlock()
	if f != nil {
		f(ctx, id)
	}
}

func (s *changingStore) LockUser(ctx context.Context, id uuid.UUID) (identity.User, error) {
	s.before(ctx, id, true)
	return s.Store.LockUser(ctx, id)
}

func (s *changingStore) ShareLockUser(ctx context.Context, id uuid.UUID) (identity.User, error) {
	s.before(ctx, id, false)
	return s.Store.ShareLockUser(ctx, id)
}

// TestWire_ReauthOver_ChangedBeforeTheWrite (BE-277) over HTTP, with
// identity's real re-authentication behind the modules that bind its service
// directly (orgs, billing) and those that bind it late (consent, kvkk): the
// right password is accepted, then the password changes, or the account is
// suspended or locked out, before the operation writes. The operation answers
// as for a refused proof (403 identity.reauth_failed, 429 of a locked
// account), writes one denied reauth_failed row tied to the request and
// nothing else, and counts no failed attempt.
func TestWire_ReauthOver_ChangedBeforeTheWrite(t *testing.T) {
	t.Parallel()
	const reauth = `"reauth": {"password": "` + matrixReauthPassword + `"}`
	company := uuid.NewV7()
	until := clock.Real().Now().Add(time.Hour)
	changes := []struct {
		name   string
		change func(u *identity.User)
		status int
		code   string
		failed int
	}{
		{"another password", func(u *identity.User) { u.PasswordHash = "$argon2id$another" }, http.StatusForbidden, "identity.reauth_failed", 0},
		{"suspended", func(u *identity.User) { u.Status, u.SuspendedAt = identity.StatusSuspended, &u.CreatedAt },
			http.StatusForbidden, "identity.reauth_failed", 0},
		{"locked out", func(u *identity.User) { u.FailedLogins, u.LockedUntil = 5, &until }, http.StatusTooManyRequests, "rate_limited", 5},
	}
	for _, tc := range []struct {
		name         string
		role         authz.PlatformRole
		action       authz.Action
		method, path string
		body         string
	}{
		{"orgs adminSuspendOrg", authz.PlatformAdmin, authz.OrgsOrgSuspend, http.MethodPost,
			"/api/v1/admin/orgs/" + company.String() + "/suspend", `{"reason": "Kullanım koşulları ihlali", ` + reauth + `}`},
		{"billing adminPutIntegration", authz.PlatformFinanceAdmin, authz.BillingIntegrationManage, http.MethodPut,
			"/api/v1/admin/integrations/parasut", `{"credentials": {"access_token": "wire-access-token-not-real"}, ` + reauth + `}`},
		{"consent adminUpdateConsentPurpose", authz.PlatformDPO, authz.ConsentPurposeManage, http.MethodPatch,
			"/api/v1/admin/consent-purposes/commercial_push", `{"active": false, ` + reauth + `}`},
		{"kvkk createMyDataRequest erasure", authz.PlatformSupport, authz.KvkkDsrCreate, http.MethodPost,
			"/api/v1/me/data-requests", `{"type": "erasure", ` + reauth + `}`},
	} {
		for _, ch := range changes {
			t.Run(tc.name+"/"+ch.name, func(t *testing.T) {
				t.Parallel()
				st := &changingStore{}
				e := newReauthBudgetEnv(t, func(m *identity.MemStore) identity.Store { st.Store = m; return st }, testHasher())
				e.activeCompany(t, company)
				tok, staff := e.passwordStaff(t, tc.role)
				st.arm(ch.change)
				status, code, raw := e.do(t.Context(), tok, tc.method, tc.path, tc.body)
				if status != ch.status || code != ch.code {
					t.Fatalf("answer = %d %s, want %d %s", status, raw, ch.status, ch.code)
				}
				if st.held != 1 {
					t.Fatalf("the account was read %d times in the writing transaction, want once", st.held)
				}
				rows := e.audits.of(tc.action)
				if len(rows) != 1 || rows[0].Outcome != audit.Denied || rows[0].Reason != audit.ReasonReauthFailed ||
					rows[0].ActorUserID == nil || *rows[0].ActorUserID != staff || rows[0].RequestID == "" {
					t.Fatalf("audit rows = %+v, want the operation's one denied record", rows)
				}
				if u, err := e.mem.User(t.Context(), staff); err != nil || u.FailedLogins != ch.failed {
					t.Fatalf("failed_logins = %d (%v), want %d: the proof was not wrong", u.FailedLogins, err, ch.failed)
				}
			})
		}
	}
}
