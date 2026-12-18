package orgs_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/orgs"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/problem/problemtest"
	"koro/internal/platform/ratelimit"
)

// TestPreviewInvitation (BE-241, B7): the invited person sees the org, the
// offered role and the deadline before accepting; nothing is written and the
// invitation stays acceptable.
func TestPreviewInvitation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	co, owner := e.company(t, "Davet Şirketi")
	invitee := user()
	e.users.add(invitee.UserID, "Ayse@Example.com", false)
	inv, raw := e.invite(t, owner, co.Org.ID, "ayse@example.com", authz.MemberRecruiter)
	audits, events := len(e.audit.All()), len(e.out.Events())

	for _, typed := range []string{raw, strings.ToLower(raw[:20]) + " " + raw[20:]} {
		p, err := e.svc.PreviewInvitation(t.Context(), invitee, typed)
		if err != nil {
			t.Fatal(err)
		}
		if p.Org.ID != co.Org.ID || p.Org.Name != "Davet Şirketi" || p.Org.Kind != orgs.KindCompany ||
			p.Role != authz.MemberRecruiter || !p.ExpiresAt.Equal(inv.ExpiresAt) {
			t.Fatalf("preview = %+v", p)
		}
	}
	if len(e.audit.All()) != audits || len(e.out.Events()) != events {
		t.Fatal("the preview wrote")
	}
	// The same token still accepts; afterwards there is nothing to preview.
	if _, err := e.svc.AcceptInvitation(t.Context(), invitee, raw); err != nil {
		t.Fatal(err)
	}
	_, err := e.svc.PreviewInvitation(t.Context(), invitee, raw)
	problemtest.WantErr(t, err, orgs.ErrNotFound)
}

// TestPreviewInvitation_OneAnswer (BE-241): whatever makes an invitation not
// the caller's to accept — an unknown or malformed token, another account, an
// account without an address, a revoked, used or expired invitation, a closed
// org — the answer is the same 404, byte for byte.
func TestPreviewInvitation_OneAnswer(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	co, owner := e.company(t, "Tek Yanıt")
	invited := func(email string) (authz.Actor, orgs.Invitation, string) {
		t.Helper()
		a := user()
		e.users.add(a.UserID, email, false)
		inv, raw := e.invite(t, owner, co.Org.ID, email, authz.MemberRecruiter)
		return a, inv, raw
	}
	answer := func(a authz.Actor, raw string) string {
		t.Helper()
		_, err := e.svc.PreviewInvitation(ctx, a, raw)
		problemtest.WantErr(t, err, orgs.ErrNotFound)
		return err.Error()
	}
	a, _, raw := invited("acik@example.com")
	want := answer(a, strings.Repeat("A", 52)) // well formed, unknown
	same := func(why, got string) {
		t.Helper()
		if got != want {
			t.Errorf("%s: %q, an unknown token: %q", why, got, want)
		}
	}
	same("malformed", answer(a, "x"))
	thief := user()
	e.users.add(thief.UserID, "baska@example.com", false)
	same("another account", answer(thief, raw))
	same("an account without an address", answer(user(), raw))

	b, inv, revoked := invited("iptal@example.com")
	if err := e.svc.RevokeInvitation(ctx, owner, co.Org.ID, inv.ID); err != nil {
		t.Fatal(err)
	}
	same("revoked", answer(b, revoked))
	c, _, used := invited("kabul@example.com")
	if _, err := e.svc.AcceptInvitation(ctx, c, used); err != nil {
		t.Fatal(err)
	}
	same("used", answer(c, used))

	if _, err := e.svc.PreviewInvitation(ctx, a, raw); err != nil {
		t.Fatalf("the open invitation: %v", err)
	}
	e.clk.Advance(7 * 24 * time.Hour)
	same("expired", answer(a, raw))

	d, _, closed := invited("kapali@example.com")
	if _, err := e.svc.AdminVerifyOrg(ctx, pad(t), co.Org.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AdminSuspendOrg(ctx, pad(t), co.Org.ID, orgs.Suspension{Reason: "inceleme"}, proof(goodPassword)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.PreviewInvitation(ctx, d, closed); err != nil {
		t.Fatalf("a suspended org's invitation (accepting it is 403): %v", err)
	}
	if _, err := e.svc.CloseOrg(ctx, pad(t), co.Org.ID, "kapandı", proof(goodPassword)); err != nil {
		t.Fatal(err)
	}
	same("closed org", answer(d, closed))
}

// TestHTTP_InvitationPreview (BE-241): the contract. The token travels in the
// body of a POST only; the answer holds the org, the role and the deadline,
// never the invited address or the inviter; a refusal is the same 404 for an
// unknown token and for another account's. B14: the admins' invitation says
// when it was sent.
func TestHTTP_InvitationPreview(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	org := authztest.ID("company_a")
	if _, _, err := e.store.InsertOrg(t.Context(), orgs.Org{ID: org, Kind: orgs.KindCompany, Name: "Matris A", Slug: "company-a",
		Status: orgs.StatusActive}); err != nil {
		t.Fatal(err)
	}
	student, _ := authztest.Get("student")
	e.users.add(student.User(), "ece@example.com", false)
	app := newHTTP(t, e)

	rec := call(t, app, "company_admin", http.MethodPost, "/api/v1/orgs/"+org.String()+"/invitations",
		`{"email": "ece@example.com", "role": "recruiter"}`, nil)
	var created orgs.InvitationDTO
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &created) != nil || created.Email != "ece@example.com" ||
		!created.CreatedAt.Equal(t0) || !created.ExpiresAt.Equal(t0.Add(7*24*time.Hour)) {
		t.Fatalf("invite = %d %s", rec.Code, rec.Body)
	}
	rec = call(t, app, "company_admin", http.MethodGet, "/api/v1/orgs/"+org.String()+"/invitations", "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"created_at":"`) {
		t.Fatalf("list = %d %s", rec.Code, rec.Body)
	}
	e.deliver(t, domainevent.TopicOrgInvitationCreated)
	raw, _ := e.mailer.messages()[0].Data["token"].(string)

	preview := func(persona, token string) *httptest.ResponseRecorder {
		t.Helper()
		return call(t, app, persona, http.MethodPost, "/api/v1/invitations/preview", `{"token": "`+token+`"}`, nil)
	}
	rec = preview("student", raw)
	var got map[string]any
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil {
		t.Fatalf("preview = %d %s", rec.Code, rec.Body)
	}
	delete(got, "$schema")
	want := map[string]any{"org": map[string]any{"org_id": org.String(), "kind": "company", "name": "Matris A"}, "role": "recruiter",
		"expires_at": t0.Add(7 * 24 * time.Hour).Format(time.RFC3339)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("preview = %v, want %v", got, want)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("Cache-Control = %q", cc)
	}
	refusal := func(persona, token string) string {
		t.Helper()
		rec := preview(persona, token)
		var p struct {
			Type, Title, Detail, Code string
			Status                    int
			Errors                    []any
		}
		if rec.Code != http.StatusNotFound || json.Unmarshal(rec.Body.Bytes(), &p) != nil || strings.Contains(rec.Body.String(), token) {
			t.Fatalf("%s = %d %s", persona, rec.Code, rec.Body)
		}
		return fmt.Sprintf("%+v", p)
	}
	if unknown, other := refusal("student", strings.Repeat("A", 52)), refusal("club_admin", raw); unknown != other {
		t.Fatalf("another account's invitation %s, an unknown token %s", other, unknown)
	}
	if rec := preview("anonymous", raw); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, app, "student", http.MethodGet, "/api/v1/invitations/preview?token="+raw, "", nil); rec.Code != http.StatusMethodNotAllowed &&
		rec.Code != http.StatusNotFound {
		t.Fatalf("GET with the token in the URL = %d", rec.Code)
	}
}

// TestHTTP_InvitationLimits (BE-259): 20 previews and 20 acceptances an hour
// per account, in two buckets. Looking at an invitation never uses up the
// right to accept it, accounts behind one address (a campus network) do not
// use up each other's, and neither operation touches token_confirm's per-IP
// bucket. The preview is no unlimited token oracle: the class holds for wrong
// tokens too and fails closed without the limiter's store.
func TestHTTP_InvitationLimits(t *testing.T) {
	t.Parallel()
	const perHour = 20
	e := newEnv(t)
	co, owner := e.company(t, "Kampüs Şirketi")
	student, _ := authztest.Get("student")
	other, _ := authztest.Get("club_admin")
	e.users.add(student.User(), "ece@example.com", false)
	e.users.add(other.User(), "can@example.com", false)
	_, raw := e.invite(t, owner, co.Org.ID, "ece@example.com", authz.MemberRecruiter)
	_, otherRaw := e.invite(t, owner, co.Org.ID, "can@example.com", authz.MemberRecruiter)
	mem := ratelimit.NewMem(e.clk)
	app := newHTTPLimited(t, e, mem)

	post := func(persona, verb, token string) *httptest.ResponseRecorder {
		t.Helper()
		return call(t, app, persona, http.MethodPost, "/api/v1/invitations/"+verb, `{"token": "`+token+`"}`, nil)
	}
	want := func(rec *httptest.ResponseRecorder, code int, why string) {
		t.Helper()
		if rec.Code != code {
			t.Fatalf("%s = %d %s, want %d", why, rec.Code, rec.Body, code)
		}
	}
	unknown := strings.Repeat("A", 52)

	// Every request comes from the same address.
	for i := range perHour {
		if i%2 == 0 {
			want(post("student", "preview", raw), http.StatusOK, "preview")
		} else {
			want(post("student", "preview", unknown), http.StatusNotFound, "preview of an unknown token")
		}
	}
	rec := post("student", "preview", raw)
	want(rec, http.StatusTooManyRequests, "preview past the limit")
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("429 without Retry-After")
	}
	want(post("club_admin", "preview", otherRaw), http.StatusOK, "another account's preview")
	want(post("student", "accept", raw), http.StatusOK, "accept after the previews ran out")

	for range perHour - 1 {
		want(post("student", "accept", unknown), http.StatusNotFound, "accept of an unknown token")
	}
	want(post("student", "accept", unknown), http.StatusTooManyRequests, "accept past the limit")
	want(post("club_admin", "accept", otherRaw), http.StatusOK, "another account's accept")

	keys := map[string]int{}
	for _, c := range mem.Calls() {
		keys[c]++
	}
	s, o := "|user:"+student.User().String(), "|user:"+other.User().String()
	if want := map[string]int{"invitation_preview" + s: perHour + 1, "invitation_accept" + s: perHour + 1,
		"invitation_preview" + o: 1, "invitation_accept" + o: 1}; !reflect.DeepEqual(keys, want) {
		t.Fatalf("limiter calls = %v, want %v", keys, want)
	}

	e.clk.Advance(time.Hour)
	want(post("student", "preview", unknown), http.StatusNotFound, "preview an hour later")
	mem.Fail(ratelimit.ErrUnavailable)
	for _, verb := range []string{"preview", "accept"} {
		want(post("student", verb, unknown), http.StatusServiceUnavailable, verb+" without the limiter's store")
	}
}
