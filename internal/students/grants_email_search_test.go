package students_test

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/consent"
	"koro/internal/identity"
	"koro/internal/students"
)

// shares makes s share its e-mail with org (the acceptance of req with
// share_contact).
func (e *env) shares(t *testing.T, s authz.Actor, org, req uuid.UUID) {
	t.Helper()
	if err := e.svc.ShareContactWithCompany(t.Context(), s, org, *proof(), consent.ChannelWeb, req); err != nil {
		t.Fatal(err)
	}
}

// search is one page of org's granted students filtered by q.
func (e *env) search(t *testing.T, rec authz.Actor, org uuid.UUID, q string) students.CompanyStudentPage {
	t.Helper()
	p, err := e.svc.ListCompanyStudents(t.Context(), rec, org, students.CompanyStudentQuery{Q: q})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	return p
}

// TestCompanySearch_ByTheSharedEmail (BE-241, koro-design#3 A28): q finds a
// student by the e-mail shared with the company, whole or in part and in any
// case, next to the name; the card never carries the address. Another
// company the student did not share with does not find it.
func TestCompanySearch_ByTheSharedEmail(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	orgA, recA, _ := e.company("Acme")
	orgB, recB, _ := e.company("Beta")
	s, req := e.granted(t, orgA)
	if err := e.svc.Grant(t.Context(), s.UserID, orgB, students.SourceContactRequest, uuid.NewV7()); err != nil {
		t.Fatal(err)
	}
	e.shares(t, s, orgA, req)
	quiet, _ := e.granted(t, orgA) // shares nothing
	e.users.mu.Lock()
	sum := e.users.sum[quiet.UserID]
	sum.FirstName, sum.LastName = "Işık", "Çelik"
	e.users.sum[quiet.UserID] = sum
	e.users.mu.Unlock()

	mail := emailOf(s.UserID)
	for _, q := range []string{mail, strings.ToUpper(mail), "  " + mail + " ", mail[:len("student-")+8], "@EXAMPLE.test"} {
		p := e.search(t, recA, orgA, q)
		if len(p.Items) != 1 || p.Items[0].UserID != s.UserID.String() || p.Next != nil {
			t.Fatalf("q = %q: %d students", q, len(p.Items))
		}
		if b, err := json.Marshal(p.Items); err != nil || strings.Contains(string(b), "@") {
			t.Fatalf("the card carries an address: %s, %v", b, err)
		}
	}
	if p := e.search(t, recA, orgA, "ÇELİK"); len(p.Items) != 1 || p.Items[0].UserID != quiet.UserID.String() {
		t.Fatalf("by name: %+v", p.Items)
	}
	if p := e.search(t, recB, orgB, mail); len(p.Items) != 0 || p.Next != nil {
		t.Fatalf("company B found an address it was not given: %+v", p)
	}
}

// TestCompanySearch_HiddenEmailIsNoOracle (BE-241): a company that searches
// for an address it may not see — of a granted student who shares nothing,
// shares with another company only, stopped sharing, withdrew the consent,
// is hidden (lapsed verification, minor, suspended account) or granted it
// nothing — gets exactly the answer of an address nobody has, and the server
// does exactly the same work: it asks identity for the same addresses (those
// shared with the company) whatever q is. So neither the answer, its count
// nor its time tells that the account exists.
func TestCompanySearch_HiddenEmailIsNoOracle(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	org, rec, _ := e.company("Acme")
	elsewhere, _, _ := e.company("Beta")

	open, req := e.granted(t, org) // the one address the company sees
	e.shares(t, open, org, req)

	hidden := map[string]uuid.UUID{}
	private, _ := e.granted(t, org)
	hidden["shares nothing"] = private.UserID
	other, _ := e.granted(t, org)
	if err := e.svc.Grant(ctx, other.UserID, elsewhere, students.SourceContactRequest, uuid.NewV7()); err != nil {
		t.Fatal(err)
	}
	e.shares(t, other, elsewhere, uuid.NewV7())
	hidden["shares with another company"] = other.UserID
	stopped, req := e.granted(t, org)
	e.shares(t, stopped, org, req)
	if err := e.svc.UnshareMyAccessGrantContact(ctx, stopped, e.grantOf(t, stopped, org).ID); err != nil {
		t.Fatal(err)
	}
	hidden["stopped sharing"] = stopped.UserID
	withdrawn, req := e.granted(t, org)
	e.shares(t, withdrawn, org, req)
	e.setConsent(withdrawn, false)
	hidden["withdrew the consent"] = withdrawn.UserID
	lapsed, req := e.granted(t, org)
	e.shares(t, lapsed, org, req)
	e.users.lapse(lapsed.UserID)
	hidden["verification lapsed"] = lapsed.UserID
	minor, req := e.granted(t, org)
	e.shares(t, minor, org, req)
	e.users.setMinor(minor.UserID, true)
	hidden["minor"] = minor.UserID
	suspended, req := e.granted(t, org)
	e.shares(t, suspended, org, req)
	e.users.mu.Lock()
	sum := e.users.sum[suspended.UserID]
	sum.Status = identity.StatusSuspended
	e.users.sum[suspended.UserID] = sum
	e.users.mu.Unlock()
	hidden["account suspended"] = suspended.UserID
	hidden["no grant"] = e.profiled(t).UserID

	e.contacts.taken()
	nobody := e.search(t, rec, org, "nobody@example.invalid")
	work := e.contacts.taken()
	if len(nobody.Items) != 0 || nobody.Next != nil || !reflect.DeepEqual(work, [][]uuid.UUID{{open.UserID}}) {
		t.Fatalf("an address nobody has: %+v, addresses read %v (want the shared one only)", nobody, work)
	}
	for why, id := range hidden {
		p := e.search(t, rec, org, emailOf(id))
		if got := e.contacts.taken(); !reflect.DeepEqual(p, nobody) || !reflect.DeepEqual(got, work) {
			t.Errorf("%s: answer %+v, addresses read %v; an unknown address: %+v, %v", why, p, got, nobody, work)
		}
	}
	// Without a filter no address is read at all.
	if p := e.search(t, rec, org, ""); len(p.Items) != 5 || len(e.contacts.taken()) != 0 {
		t.Fatalf("unfiltered: %d students", len(p.Items))
	}
}

// TestCompanySearch_EmailPages (BE-241): the pages of an e-mail filter hold
// the matching students only and their cursor follows them; the students who
// do not share add neither a page nor a cursor.
func TestCompanySearch_EmailPages(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	org, rec, _ := e.company("Acme")
	var want []string
	for i := range 6 {
		s, req := e.granted(t, org)
		if i%2 == 0 {
			e.shares(t, s, org, req)
			want = append([]string{s.UserID.String()}, want...) // newest first
		}
		e.clk.Advance(time.Minute)
	}
	var got []string
	q := students.CompanyStudentQuery{Q: "@example.test", Limit: 2}
	for page := 1; ; page++ {
		p, err := e.svc.ListCompanyStudents(t.Context(), rec, org, q)
		if err != nil || len(p.Items) > 2 {
			t.Fatalf("page %d: %d students, %v", page, len(p.Items), err)
		}
		for _, c := range p.Items {
			got = append(got, c.UserID)
		}
		if p.Next == nil {
			if page != 2 {
				t.Fatalf("%d pages, want 2", page)
			}
			break
		}
		q.After = p.Next
	}
	if !slices.Equal(got, want) {
		t.Fatalf("students %v, want %v", got, want)
	}
}
