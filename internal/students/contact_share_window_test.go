package students_test

import (
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/consent"
	"koro/internal/students"
)

// contactReads are the places that say whether org sees s's e-mail: the
// level 3 profile, the company's search by the address, and the student's
// own views (the conversation line and the list of the companies with
// access).
func (e *env) contactReads(t *testing.T, rec authz.Actor, org uuid.UUID, s authz.Actor) map[string]bool {
	t.Helper()
	since, err := e.svc.ContactSharedSince(t.Context(), s.UserID, []uuid.UUID{org})
	if err != nil {
		t.Fatal(err)
	}
	mine, err := e.svc.ListMyAccessGrants(t.Context(), s, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	listed := false
	for _, v := range mine.Items {
		listed = listed || (v.Grant.CompanyOrgID == org && v.Grant.ContactSharedAt != nil)
	}
	return map[string]bool{
		"level 3 profile": e.sharedWith(t, rec, org, s),
		"company search":  len(e.search(t, rec, org, emailOf(s.UserID)).Items) == 1,
		"conversation":    !since[org].IsZero(),
		"my grants":       listed,
	}
}

// wantContact fails unless every read of contactReads answers want.
func (e *env) wantContact(t *testing.T, step string, rec authz.Actor, org uuid.UUID, s authz.Actor, want bool) {
	t.Helper()
	for read, got := range e.contactReads(t, rec, org, s) {
		if got != want {
			t.Errorf("%s: %s shows the e-mail = %v, want %v", step, read, got, want)
		}
	}
}

// TestShareContact_NewConsentWithoutTheTask (BE-324): a share belongs to
// the consent it was given under. The consent withdrawn and given again in
// the consent module leaves every earlier share closed, although
// students.clear_contact_shares never ran. Sharing again with one company
// opens the e-mail to it alone; the withdrawal delivered late changes
// nothing.
func TestShareContact_NewConsentWithoutTheTask(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	orgA, recA, _ := e.company("Acme")
	orgB, recB, _ := e.company("Beta")
	s, req := e.granted(t, orgA)
	if err := e.svc.Grant(t.Context(), s.UserID, orgB, students.SourceContactRequest, uuid.NewV7()); err != nil {
		t.Fatal(err)
	}
	e.shares(t, s, orgA, req)
	e.shares(t, s, orgB, req)
	e.wantContact(t, "shared", recA, orgA, s, true)
	e.wantContact(t, "shared", recB, orgB, s, true)

	e.clk.Advance(time.Minute)
	e.ledger(t, s, consent.PurposeContactInfoShare, consent.Withdrawn)
	withdrawnAt := e.clk.Now()
	e.wantContact(t, "withdrawn", recA, orgA, s, false)
	e.clk.Advance(time.Second)
	e.ledger(t, s, consent.PurposeContactInfoShare, consent.Granted)
	e.wantContact(t, "given again", recA, orgA, s, false)
	e.wantContact(t, "given again", recB, orgB, s, false)

	e.clk.Advance(time.Second)
	e.shares(t, s, orgA, uuid.NewV7())
	e.wantContact(t, "shared again", recA, orgA, s, true)
	e.wantContact(t, "shared again with A", recB, orgB, s, false)

	e.deliverAt(t, withdrawal(s, consent.PurposeContactInfoShare), withdrawnAt)
	e.wantContact(t, "late task", recA, orgA, s, true)
	e.wantContact(t, "late task", recB, orgB, s, false)
}

// TestShareContact_RepeatedConsentKeepsTheShare (BE-324): a consent given
// again while it is in force (a new text, a second form) is the same
// consent: no share closes, and the withdrawal task of an earlier consent
// clears none.
func TestShareContact_RepeatedConsentKeepsTheShare(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	org, rec, _ := e.company("Acme")
	s, req := e.granted(t, org)
	e.ledger(t, s, consent.PurposeContactInfoShare, consent.Granted)
	e.clk.Advance(time.Second)
	e.ledger(t, s, consent.PurposeContactInfoShare, consent.Withdrawn)
	withdrawnAt := e.clk.Now()
	e.clk.Advance(time.Second)
	e.shares(t, s, org, req) // gives the consent again
	for range 2 {
		e.clk.Advance(time.Minute)
		e.ledger(t, s, consent.PurposeContactInfoShare, consent.Granted)
		e.wantContact(t, "consent repeated", rec, org, s, true)
	}
	e.deliverAt(t, withdrawal(s, consent.PurposeContactInfoShare), withdrawnAt)
	e.wantContact(t, "the earlier withdrawal's task", rec, org, s, true)
}

// TestShareContact_ConsentClockAhead (BE-324): the consent and the share of
// one acceptance are two readings of the clock. Equal ones share, and a
// share is never written before the consent it is given under, even when
// that consent carries the time of a server whose clock is ahead.
func TestShareContact_ConsentClockAhead(t *testing.T) {
	t.Parallel()
	for _, ahead := range []time.Duration{0, time.Microsecond, 3 * time.Second} {
		t.Run(ahead.String(), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.consent.now = func() time.Time { return e.clk.Now().Add(ahead) }
			orgA, recA, _ := e.company("Acme")
			orgB, recB, _ := e.company("Beta")
			s, req := e.granted(t, orgA)
			if err := e.svc.Grant(t.Context(), s.UserID, orgB, students.SourceContactRequest, uuid.NewV7()); err != nil {
				t.Fatal(err)
			}
			e.shares(t, s, orgA, req) // records the consent
			e.wantContact(t, "one acceptance", recA, orgA, s, true)
			if at := e.grantOf(t, s, orgA).ContactSharedAt; at == nil || !at.Equal(t0.Add(ahead)) {
				t.Fatalf("shared at %v, want the consent's %s", at, t0.Add(ahead))
			}
			e.shares(t, s, orgB, req) // finds the consent in force
			e.wantContact(t, "the next acceptance", recB, orgB, s, true)
			e.wantContact(t, "the next acceptance", recA, orgA, s, true)
		})
	}
}

// TestShareContact_ResumedGrantUnderANewConsent (BE-324): a suspended grant
// keeps its share. Resumed after the consent was withdrawn and given again,
// it gives the company its access back without the e-mail, and says so.
func TestShareContact_ResumedGrantUnderANewConsent(t *testing.T) {
	t.Parallel()
	for _, renewed := range []bool{false, true} {
		e := newEnv(t)
		org, rec, _ := e.company("Acme")
		s, req := e.granted(t, org)
		e.shares(t, s, org, req)
		e.lapse(t, s)
		e.clk.Advance(time.Minute)
		if renewed {
			e.ledger(t, s, consent.PurposeContactInfoShare, consent.Withdrawn)
			e.clk.Advance(time.Minute)
			e.ledger(t, s, consent.PurposeContactInfoShare, consent.Granted)
		}
		e.users.verify(s.UserID, e.uniA, e.clk.Now())
		v, err := e.svc.ResumeMyAccessGrant(t.Context(), s, e.grantOf(t, s, org).ID)
		if err != nil {
			t.Fatal(err)
		}
		if (v.Grant.ContactSharedAt == nil) != renewed {
			t.Errorf("renewed %v: the resumed grant says shared at %v", renewed, v.Grant.ContactSharedAt)
		}
		e.wantContact(t, "resumed", rec, org, s, !renewed)
	}
}

// TestContactReads_OneConsentRead (BE-324): a list asks for the consents
// once, however many of its students or companies share, and not at all when
// nobody shares.
func TestContactReads_OneConsentRead(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	org, rec, _ := e.company("Acme")
	one, req := e.granted(t, org)
	orgs := []uuid.UUID{org}
	reads := func(want int, what string, read func() (int, error)) {
		t.Helper()
		e.consent.sinceCalls()
		items, err := read()
		if err != nil {
			t.Fatal(err)
		}
		if n := e.consent.sinceCalls(); n != want {
			t.Errorf("%s of %d items: %d consent reads, want %d", what, items, n, want)
		}
	}
	search := func() (int, error) {
		p, err := e.svc.ListCompanyStudents(ctx, rec, org, students.CompanyStudentQuery{Q: "@example.test", Limit: 50})
		return len(p.Items), err
	}
	mine := func() (int, error) {
		p, err := e.svc.ListMyAccessGrants(ctx, one, nil, 50)
		return len(p.Items), err
	}
	since := func() (int, error) {
		m, err := e.svc.ContactSharedSince(ctx, one.UserID, orgs)
		return len(m), err
	}
	reads(0, "search, nobody shares", search)
	reads(0, "my grants, nothing shared", mine)
	reads(0, "conversations, nothing shared", since)
	e.shares(t, one, org, req)
	reads(1, "search", search)
	reads(1, "my grants", mine)
	reads(1, "conversations", since)
	for range 20 {
		s, req := e.granted(t, org)
		e.shares(t, s, org, req)
		o, _, _ := e.company("Beta")
		orgs = append(orgs, o)
		if err := e.svc.Grant(ctx, one.UserID, o, students.SourceContactRequest, uuid.NewV7()); err != nil {
			t.Fatal(err)
		}
		e.shares(t, one, o, uuid.NewV7())
	}
	reads(1, "search", search)
	reads(1, "my grants", mine)
	reads(1, "conversations", since)
	if n, _ := search(); n != 21 {
		t.Fatalf("search found %d students, want 21", n)
	}
	if n, _ := since(); n != 21 {
		t.Fatalf("%d companies see the e-mail, want 21", n)
	}
}

// TestShareContact_NoCheckerClosesEveryRead: without the consent checker no
// read shows a share (fail closed).
func TestShareContact_NoCheckerClosesEveryRead(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(d *students.Deps) { d.Consents = nil })
	org, rec, _ := e.company("Acme")
	s, req := e.granted(t, org)
	e.shares(t, s, org, req)
	if e.grantOf(t, s, org).ContactSharedAt == nil {
		t.Fatal("the share was not written")
	}
	e.wantContact(t, "no checker", rec, org, s, false)
}
