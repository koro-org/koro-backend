package messaging_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"uuid"

	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/messaging"
	"koro/internal/platform/httpx"
	"koro/internal/platform/httpx/httpxtest"
	"koro/internal/platform/obs"
)

// withoutMFA are the personas and helpers with a session that passed no
// MFA; their tokens are their own.
func withoutMFA() []authztest.Persona {
	ps := append(authztest.Personas(), authztest.Helpers()...)
	for i := range ps {
		ps[i].Actor.MFAVerified = false
	}
	return ps
}

// TestInquiryStatus_WithoutMFA (BE-304): over every persona, a session
// without MFA changes the status read for the roles of the action that need
// one (k-mfa) alone: they learn whether the feature is open and that their
// MFA is missing. Everyone else gets what an MFA session gets, 403 and 404
// included, and the counts stay behind the MFA.
func TestInquiryStatus_WithoutMFA(t *testing.T) {
	t.Parallel()
	needMFA := map[string]string{"company_admin": "company_a", "company_owner_a": "company_a",
		"other_company_member": "company_b", "university_rep": "uni_a"}
	for _, open := range []bool{true, false} {
		e := newInquiryEnv(t, func(d *messaging.Deps) { d.ClubInquiries = open })
		for name, org := range map[string]uuid.UUID{"company_a": e.companyA, "company_b": e.companyB, "club_a": e.clubA,
			"club_b": e.clubB, "uni_a": e.uniA} {
			for _, p := range withoutMFA() {
				full, _ := authztest.Get(p.Name)
				want, wantErr := e.svc.InquiriesEnabled(t.Context(), full.Actor, org)
				got, err := e.svc.InquiriesEnabled(t.Context(), p.Actor, org)
				_, counts := e.svc.CountInquiries(t.Context(), p.Actor, org)
				if needMFA[p.Name] == name {
					if err != nil || got != (messaging.InquiryAccess{Enabled: open, MFARequired: open}) {
						t.Errorf("open=%v: %s on %s = %+v, %v", open, p.Name, name, got, err)
					}
					refused := authz.ErrMFARequired
					if !open {
						refused = messaging.ErrNotFound
					}
					if !errors.Is(counts, refused) {
						t.Errorf("open=%v: counts for %s on %s = %v, want %v", open, p.Name, name, counts, refused)
					}
					continue
				}
				if got != want || !sameDenial(err, wantErr) {
					t.Errorf("open=%v: %s on %s = %+v, %v; with MFA %+v, %v", open, p.Name, name, got, err, want, wantErr)
				}
				if got.MFARequired {
					t.Errorf("open=%v: %s on %s is told to pass MFA", open, p.Name, name)
				}
			}
		}
	}
}

// sameDenial reports whether two answers of the status read are the same
// one of nil, 403 forbidden and 404.
func sameDenial(a, b error) bool {
	for _, d := range []error{authz.ErrForbidden, authz.ErrNotFound} {
		if errors.Is(a, d) != errors.Is(b, d) {
			return false
		}
	}
	return (a == nil) == (b == nil) && !errors.Is(a, authz.ErrMFARequired)
}

// TestHTTP_InquiryStatusWithoutMFA (BE-304): the whole answer to a session
// without MFA, key by key, and that a closed feature and an MFA session
// keep the answer they had.
func TestHTTP_InquiryStatusWithoutMFA(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		open, mfa bool
		persona   string
		org       string
		status    int
		body      string // the exact answer of a 200, the problem code otherwise
	}{
		{true, false, "company_admin", "company_a", 200, `{"enabled":true,"mfa_required":true}`},
		{true, false, "university_rep", "uni_a", 200, `{"enabled":true,"mfa_required":true}`},
		{true, true, "company_admin", "company_a", 200, `{"enabled":true}`},
		{true, false, "company_member", "company_a", 200, `{"enabled":true}`},
		{true, false, "club_admin", "club_a", 200, `{"enabled":true}`},
		{false, false, "company_admin", "company_a", 200, `{"enabled":false}`},
		{false, true, "company_admin", "company_a", 200, `{"enabled":false}`},
		{true, false, "club_member", "club_a", 403, `"code":"forbidden"`},
		{true, false, "platform_admin", "company_a", 403, `"code":"forbidden"`},
		{true, false, "other_company_member", "company_a", 404, `"code":"not_found"`},
		{true, false, "student", "company_a", 404, `"code":"not_found"`},
	} {
		e := newInquiryEnv(t, func(d *messaging.Deps) { d.ClubInquiries = tc.open })
		p, _ := authztest.Get(tc.persona)
		p.Actor.MFAVerified = tc.mfa
		app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: authztest.NewResolver(p)})
		if err != nil {
			t.Fatal(err)
		}
		messaging.Register(app.V1, e.svc)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/api/v1/orgs/"+authztest.ID(tc.org).String()+"/club-inquiry-status", nil)
		req.Header.Set("Authorization", "Bearer "+p.Token)
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		body := strings.TrimSpace(rec.Body.String())
		if rec.Code != tc.status || tc.status == http.StatusOK && body != tc.body || !strings.Contains(body, tc.body) {
			t.Errorf("open=%v mfa=%v %s on %s: %d %s, want %d %s", tc.open, tc.mfa, tc.persona, tc.org, rec.Code, body, tc.status, tc.body)
		}
		httpxtest.WantConforms(t, app.API, "getClubInquiryStatus", rec.Code, rec.Body.Bytes())
	}
}
