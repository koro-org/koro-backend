package orgs_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/identity"
	"koro/internal/orgs"
	"koro/internal/platform/problem"
	"koro/internal/platform/problem/problemtest"
)

// named adds an active member of org whose account identity names first
// last (status: the account's status, active when empty).
func (e *env) named(t *testing.T, org uuid.UUID, role authz.MemberRole, first, last string, status identity.Status) orgs.Membership {
	t.Helper()
	if status == "" {
		status = identity.StatusActive
	}
	id := uuid.NewV7()
	e.users.mu.Lock()
	e.users.sum[id] = identity.UserSummary{ID: id, Status: status, FirstName: first, LastName: last}
	e.users.mu.Unlock()
	e.clk.Advance(time.Minute)
	now := e.clk.Now()
	m, err := e.store.InsertMember(t.Context(), orgs.Membership{ID: uuid.NewV7(), OrgID: org, UserID: id, Role: role,
		Status: orgs.MemberActive, Source: orgs.SourceInvitation, JoinedAt: &now})
	if err != nil {
		t.Fatalf("InsertMember: %v", err)
	}
	return m
}

// fieldLocations returns the locations of the field errors of a problem.
func fieldLocations(err error) []string {
	var pe *problem.Error
	if !errors.As(err, &pe) {
		return nil
	}
	var out []string
	for _, f := range pe.Fields() {
		out = append(out, f.Location)
	}
	return out
}

// itemKeys returns the sorted JSON keys of the item of a member page body
// with the membership ID (nil when absent), the user object's included.
func itemKeys(t *testing.T, body, membershipID string) []string {
	t.Helper()
	var p struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	for _, it := range p.Items {
		if string(it["membership_id"]) != `"`+membershipID+`"` {
			continue
		}
		var keys []string
		for k, v := range it {
			keys = append(keys, k)
			if k == "user" {
				var u map[string]json.RawMessage
				if err := json.Unmarshal(v, &u); err != nil {
					t.Fatal(err)
				}
				for uk := range u {
					keys = append(keys, "user."+uk)
				}
			}
		}
		slices.Sort(keys)
		return keys
	}
	return nil
}

// fullNames returns "first last" of the items of p in order.
func fullNames(p orgs.MemberPage) []string {
	out := make([]string, len(p.Items))
	for i, v := range p.Items {
		out[i] = v.FirstName + " " + v.LastName
	}
	return out
}

// TestQueryOrgMembers_FoldsTurkishNames (BE-285): the search keeps the
// members whose first and last name hold every word of q, whatever the
// case, the Turkish letters, the accents and the order of the words; the
// items are the list's own (names and avatars); an erased account, a
// missing one and the e-mail never match.
func TestQueryOrgMembers_FoldsTurkishNames(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	club := e.club(t, "Arama Kulübü", orgs.JoinOpen, false)
	admin := e.clubAdmin(t, club) // "Ada Yılmaz"
	ayse := e.named(t, club, authz.MemberMember, "Ayşe", "Yılmaz", "")
	e.named(t, club, authz.MemberMember, "Çağla", "Işık", "")
	e.named(t, club, authz.MemberMember, "İsmail", "Öztürk", "")
	e.named(t, club, authz.MemberMember, "José", "Hâkim", "")
	e.named(t, club, authz.MemberMember, "Ayşe", "Silinmiş", identity.StatusErased)
	ghost := uuid.NewV7() // no account in identity
	now := e.clk.Now()
	if _, err := e.store.InsertMember(t.Context(), orgs.Membership{ID: uuid.NewV7(), OrgID: club, UserID: ghost,
		Role: authz.MemberMember, Status: orgs.MemberActive, Source: orgs.SourceInvitation, JoinedAt: &now}); err != nil {
		t.Fatal(err)
	}
	e.avatars.mu.Lock()
	e.avatars.urls[ayse.UserID] = "https://files.test/ayse"
	e.avatars.mu.Unlock()

	for q, want := range map[string][]string{
		"ayse":          {"Ayşe Yılmaz"},
		"AYŞE":          {"Ayşe Yılmaz"},
		"yılmaz ayşe":   {"Ayşe Yılmaz"},
		"YIL":           {"Ayşe Yılmaz", "Ada Yılmaz"},
		"cagla isik":    {"Çağla Işık"},
		"IŞIK":          {"Çağla Işık"},
		"ismail ozturk": {"İsmail Öztürk"},
		"ISMAIL":        {"İsmail Öztürk"},
		"jose hakim":    {"José Hâkim"},
		"  ada   yıl  ": {"Ada Yılmaz"},
		"silinmis":      nil,
		"ogr.example":   nil, // the e-mail is never searched
		"zz":            nil,
	} {
		p, err := e.svc.ListMembers(t.Context(), admin, club, orgs.MemberQuery{Name: q}, orgs.Access{})
		if got := fullNames(p); err != nil || !slices.Equal(got, want) || p.Next != nil {
			t.Errorf("search %q = %v (next %v), %v; want %v", q, got, p.Next, err, want)
		}
	}
	p, err := e.svc.ListMembers(t.Context(), admin, club, orgs.MemberQuery{Name: "ayse"}, orgs.Access{})
	if err != nil || len(p.Items) != 1 || p.Items[0].Membership.ID != ayse.ID || p.Items[0].AvatarURL != "https://files.test/ayse" {
		t.Fatalf("search item = %+v, %v", p.Items, err)
	}
	// The list's filters hold: a role nobody matching has.
	p, err = e.svc.ListMembers(t.Context(), admin, club, orgs.MemberQuery{Name: "yilmaz", Role: authz.MemberClubAdmin}, orgs.Access{})
	if got := fullNames(p); err != nil || !slices.Equal(got, []string{"Ada Yılmaz"}) {
		t.Fatalf("search with role = %v, %v", got, err)
	}
	// A plain list read is not audited in a plain club, nor is a search.
	if ev := e.audit.Of(authz.OrgsMemberList); len(ev) != 0 {
		t.Fatalf("audit %+v", ev)
	}
}

// TestQueryOrgMembers_QueryBounds: q holds 2-100 characters of text, its
// words at least 2 together (422 body.q); the surface decides first, so an
// outsider gets 404 and a member 403 whatever q is.
func TestQueryOrgMembers_QueryBounds(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	club := e.club(t, "Sınır Kulübü", orgs.JoinOpen, false)
	admin := e.clubAdmin(t, club)
	_, member := e.join(t, club, e.student(false))
	for _, q := range []string{"a", "  a  ", "\u0301\u0301", "a\u200b", strings.Repeat("a", 101), "ab\x01"} {
		_, err := e.svc.ListMembers(t.Context(), admin, club, orgs.MemberQuery{Name: q}, orgs.Access{})
		problemtest.WantProblem(t, err, 422, "validation_failed")
		if at := fieldLocations(err); !slices.Equal(at, []string{"body.q"}) {
			t.Errorf("q %q: problem fields %v, want body.q", q, at)
		}
	}
	for _, q := range []string{"al", "a b", strings.Repeat("a", 100)} {
		if _, err := e.svc.ListMembers(t.Context(), admin, club, orgs.MemberQuery{Name: q}, orgs.Access{}); err != nil {
			t.Errorf("q %q: %v", q, err)
		}
	}
	_, err := e.svc.ListMembers(t.Context(), e.student(false), club, orgs.MemberQuery{Name: "a"}, orgs.Access{})
	problemtest.WantErr(t, err, orgs.ErrNotFound)
	_, err = e.svc.ListMembers(t.Context(), member, club, orgs.MemberQuery{Name: "a"}, orgs.Access{})
	problemtest.WantErr(t, err, authz.ErrForbidden)
	// A role filter of another org kind is named in the body.
	_, err = e.svc.ListMembers(t.Context(), admin, club, orgs.MemberQuery{Name: "ada", Role: authz.MemberRecruiter}, orgs.Access{})
	if at := fieldLocations(err); !slices.Equal(at, []string{"body.role"}) {
		t.Fatalf("role of another kind: %v (fields %v)", err, at)
	}
}

// TestQueryOrgMembers_PagesAndScanLimit: the matches page in the list's
// order (newest first, or by join date) with the cursor position; one
// request reads at most 1000 memberships, so a match beyond them comes on
// the next page of an empty one.
func TestQueryOrgMembers_PagesAndScanLimit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	club := e.club(t, "Kalabalık Kulüp", orgs.JoinOpen, false)
	admin := e.clubAdmin(t, club)
	first := e.named(t, club, authz.MemberMember, "Zeynep", "Önce", "")
	for i := range 1100 {
		e.named(t, club, authz.MemberMember, "Üye", "Numara"+strconv.Itoa(i), "")
	}
	for _, n := range []string{"Bir", "İki", "Üç"} {
		e.named(t, club, authz.MemberMember, "Kemal", n, "")
	}
	// Three matches among the newest, two to a page.
	p1, err := e.svc.ListMembers(t.Context(), admin, club, orgs.MemberQuery{Name: "kemal", Limit: 2}, orgs.Access{})
	if got := fullNames(p1); err != nil || !slices.Equal(got, []string{"Kemal Üç", "Kemal İki"}) || p1.Next == nil {
		t.Fatalf("page 1 = %v (next %v), %v", got, p1.Next, err)
	}
	p2, err := e.svc.ListMembers(t.Context(), admin, club, orgs.MemberQuery{Name: "kemal", Limit: 2, After: p1.Next}, orgs.Access{})
	if got := fullNames(p2); err != nil || !slices.Equal(got, []string{"Kemal Bir"}) {
		t.Fatalf("page 2 = %v, %v", got, err)
	}
	// p2 read on to the scan limit without another match: it goes on.
	if p2.Next == nil {
		t.Fatal("page 2 ended inside the scan limit")
	}
	// By join date the oldest comes first.
	p, err := e.svc.ListMembers(t.Context(), admin, club, orgs.MemberQuery{Name: "kemal", Sort: orgs.SortMemberJoined, Limit: 2},
		orgs.Access{})
	if err != nil || len(p.Items) != 0 || p.Next == nil || p.Sort != orgs.SortMemberJoined {
		t.Fatalf("by join date, page 1 = %v (next %v), %v", fullNames(p), p.Next, err)
	}
	// The oldest member is beyond the first 1000 newest: an empty page with
	// a cursor, then the match and the end.
	p, err = e.svc.ListMembers(t.Context(), admin, club, orgs.MemberQuery{Name: "zeynep"}, orgs.Access{})
	if err != nil || len(p.Items) != 0 || p.Next == nil {
		t.Fatalf("zeynep, page 1 = %v (next %v), %v", fullNames(p), p.Next, err)
	}
	p, err = e.svc.ListMembers(t.Context(), admin, club, orgs.MemberQuery{Name: "zeynep", After: p.Next}, orgs.Access{})
	if err != nil || len(p.Items) != 1 || p.Items[0].Membership.ID != first.ID || p.Next != nil {
		t.Fatalf("zeynep, page 2 = %v (next %v), %v", fullNames(p), p.Next, err)
	}
}

// TestQueryOrgMembers_AuditWithoutQuery: a sensitive club's search and a
// break-glass search are audited as the list is (count, sensitive,
// break_glass, the reason) and say they were a name search; no record
// holds the query's words. Platform staff find nothing in a sensitive
// club, even by break-glass (404).
func TestQueryOrgMembers_AuditWithoutQuery(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sens := e.club(t, "Hassas Kulüp", orgs.JoinOpen, true)
	admin := e.clubAdmin(t, sens)
	e.named(t, sens, authz.MemberMember, "Ayşe", "Gizli", "")
	plain := e.club(t, "Açık Kulüp", orgs.JoinOpen, false)
	e.named(t, plain, authz.MemberMember, "Ayşe", "Açık", "")

	if p, err := e.svc.ListMembers(t.Context(), admin, sens, orgs.MemberQuery{Name: "Ayşe Gizli"}, orgs.Access{}); err != nil ||
		len(p.Items) != 1 {
		t.Fatalf("sensitive search = %+v, %v", p, err)
	}
	reason := "Destek talebi 4711 inceleniyor"
	_, err := e.svc.ListMembers(t.Context(), persona(t, "support"), plain, orgs.MemberQuery{Name: "ayse acik"}, orgs.Access{})
	problemtest.WantErr(t, err, authz.ErrBreakGlassReason)
	if p, err := e.svc.ListMembers(t.Context(), persona(t, "support"), plain, orgs.MemberQuery{Name: "ayse acik"},
		orgs.Access{Reason: reason}); err != nil || len(p.Items) != 1 {
		t.Fatalf("break-glass search = %+v, %v", p, err)
	}
	for _, name := range []string{"support", "platform_admin"} {
		_, err := e.svc.ListMembers(t.Context(), persona(t, name), sens, orgs.MemberQuery{Name: "ayse"}, orgs.Access{Reason: reason})
		problemtest.WantErr(t, err, orgs.ErrNotFound)
	}
	ev := e.audit.Of(authz.OrgsMemberList)
	if len(ev) != 2 {
		t.Fatalf("audit %+v", ev)
	}
	s, bg := ev[0], ev[1]
	if *s.OrgID != sens || s.Metadata[audit.MetaSensitive] != true || s.Metadata["query_kind"] != "name" ||
		s.Metadata["count"] != 1 || s.Reason != "" {
		t.Fatalf("sensitive search audit %+v", s)
	}
	if *bg.OrgID != plain || bg.Metadata[audit.MetaBreakGlass] != true || bg.Metadata["query_kind"] != "name" ||
		bg.Reason != reason || bg.Metadata[audit.MetaSubjectUserID] != nil {
		t.Fatalf("break-glass search audit %+v", bg)
	}
	for _, x := range ev {
		b, err := json.Marshal(x)
		if err != nil {
			t.Fatal(err)
		}
		low := strings.ToLower(string(b))
		for _, word := range []string{"ayse", "ayşe", "gizli", "acik", "açık"} {
			if strings.Contains(low, word) {
				t.Fatalf("audit record holds the query word %q: %s", word, b)
			}
		}
	}
}

// TestQueryOrgMembers_SuspendedClub_403: a suspended club's admin searches
// no member (403 orgs.org_suspended, as the list) and the q check comes
// after it; the reactivation opens the search again.
func TestQueryOrgMembers_SuspendedClub_403(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	club := e.club(t, "Askıda Arama", orgs.JoinOpen, false)
	admin := e.clubAdmin(t, club)
	e.setStatus(t, club, orgs.StatusSuspended)
	for _, q := range []string{"ada", "a"} {
		_, err := e.svc.ListMembers(t.Context(), admin, club, orgs.MemberQuery{Name: q}, orgs.Access{})
		problemtest.WantProblem(t, err, 403, "orgs.org_suspended")
	}
	e.setStatus(t, club, orgs.StatusActive)
	if p, err := e.svc.ListMembers(t.Context(), admin, club, orgs.MemberQuery{Name: "ada"}, orgs.Access{}); err != nil || len(p.Items) != 1 {
		t.Fatalf("after reactivation = %+v, %v", p, err)
	}
}

// TestHTTP_QueryOrgMembers_BodyAndCursor (BE-285): POST
// /orgs/{org_id}/members/search takes q, the filters, limit and cursor in
// the body and answers the list's MemberDTO page; the cursor is bound to
// q; q under 2 characters is 422 after the authorization (another company
// is 404 whatever q is), a missing q 422; the operation is
// in the search rate class (60 a minute per account).
func TestHTTP_QueryOrgMembers_BodyAndCursor(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := authztest.ID("company_a")
	if _, _, err := e.store.InsertOrg(t.Context(), orgs.Org{ID: id, Kind: orgs.KindCompany, Name: "Matris A", Slug: "company-a",
		Status: orgs.StatusActive}); err != nil {
		t.Fatal(err)
	}
	e.named(t, id, authz.MemberRecruiter, "Ayşe", "Işık", "")
	e.named(t, id, authz.MemberRecruiter, "Ayse", "Kaya", "")
	e.named(t, id, authz.MemberCompanyAdmin, "Burak", "Şahin", "")
	app := newHTTP(t, e)
	path := "/api/v1/orgs/" + id.String() + "/members/search"
	type page struct {
		Items []struct {
			MembershipID string `json:"membership_id"`
			User         struct {
				UserID    string `json:"user_id"`
				FirstName string `json:"first_name"`
				LastName  string `json:"last_name"`
			} `json:"user"`
			Role   string `json:"role"`
			Status string `json:"status"`
		} `json:"items"`
		Next string `json:"next_cursor"`
	}
	read := func(body string) (int, page, string) {
		rec := call(t, app, "company_admin", http.MethodPost, path, body, nil)
		var p page
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
				t.Fatal(err)
			}
		}
		return rec.Code, p, rec.Body.String()
	}
	code, p1, raw := read(`{"q":"AYSE","limit":1}`)
	if code != http.StatusOK || len(p1.Items) != 1 || p1.Items[0].User.LastName != "Kaya" || p1.Next == "" ||
		p1.Items[0].Role != "recruiter" || p1.Items[0].Status != "active" {
		t.Fatalf("page 1 = %d %s", code, raw)
	}
	// The item is the list's MemberDTO, key for key.
	if got, want := itemKeys(t, raw, p1.Items[0].MembershipID),
		itemKeys(t, call(t, app, "company_admin", http.MethodGet, "/api/v1/orgs/"+id.String()+"/members", "", nil).Body.String(),
			p1.Items[0].MembershipID); want == nil || !slices.Equal(got, want) {
		t.Fatalf("search item keys %v, list item keys %v", got, want)
	}
	code, p2, raw := read(`{"q":"AYSE","limit":1,"cursor":"` + p1.Next + `"}`)
	if code != http.StatusOK || len(p2.Items) != 1 || p2.Items[0].User.LastName != "Işık" || p2.Next != "" {
		t.Fatalf("page 2 = %d %s", code, raw)
	}
	if code, _, raw := read(`{"q":"burak","limit":1,"cursor":"` + p1.Next + `"}`); code != http.StatusUnprocessableEntity {
		t.Fatalf("cursor of another q = %d %s", code, raw)
	}
	if code, _, raw := read(`{"q":"a"}`); code != http.StatusUnprocessableEntity {
		t.Fatalf("q of 1 character = %d %s", code, raw)
	}
	if code, _, raw := read(`{"limit":5}`); code != http.StatusUnprocessableEntity {
		t.Fatalf("no q = %d %s", code, raw)
	}
	if code, p, raw := read(`{"q":"ayse","role":"company_admin"}`); code != http.StatusOK || len(p.Items) != 0 {
		t.Fatalf("role filter = %d %s", code, raw)
	}
	for _, body := range []string{`{"q":"ayse"}`, `{"q":"a"}`} { // the surface decides before q's rule
		if rec := call(t, app, "other_company_member", http.MethodPost, path, body, nil); rec.Code != http.StatusNotFound {
			t.Fatalf("another company, %s = %d %s", body, rec.Code, rec.Body)
		}
	}
	for i := range 54 { // 6 searches above, 1 list read
		if code, _, raw := read(`{"q":"burak"}`); code != http.StatusOK {
			t.Fatalf("search %d = %d %s", i+7, code, raw)
		}
	}
	rec := call(t, app, "company_admin", http.MethodPost, path, `{"q":"burak"}`, nil)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("61st search = %d %s", rec.Code, rec.Body)
	}
	// The plain list is in read_default, apart from the search class.
	if rec := call(t, app, "company_admin", http.MethodGet, "/api/v1/orgs/"+id.String()+"/members", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("listOrgMembers after the search limit = %d %s", rec.Code, rec.Body)
	}
}
