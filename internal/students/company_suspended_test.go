package students_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"uuid"

	"koro/internal/authz"
	"koro/internal/orgs"
	"koro/internal/platform/problem"
	"koro/internal/students"
)

// orgStatuses is orgs' GetMany with a status per org (active unless set).
type orgStatuses struct {
	students.OrgNames
	mu sync.Mutex
	st map[uuid.UUID]orgs.Status
}

func (o *orgStatuses) GetMany(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]orgs.OrgSummary, error) {
	out, err := o.OrgNames.GetMany(ctx, ids)
	o.mu.Lock()
	defer o.mu.Unlock()
	for id, s := range out {
		s.Status = orgs.StatusActive
		if st, ok := o.st[id]; ok {
			s.Status = st
		}
		out[id] = s
	}
	return out, err
}

func (o *orgStatuses) set(id uuid.UUID, st orgs.Status) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.st[id] = st
}

// withStatuses is newEnv whose companies have a status.
func withStatuses(t *testing.T) (*env, *orgStatuses) {
	t.Helper()
	st := &orgStatuses{st: map[uuid.UUID]orgs.Status{}}
	e := newEnv(t, func(d *students.Deps) {
		st.OrgNames = d.OrgNames
		d.OrgNames = st
	})
	return e, st
}

// companyReads are the company's three reads of its granted students.
func (e *env) companyReads(ctx context.Context, a authz.Actor, org, user uuid.UUID) map[string]error {
	_, list := e.svc.ListCompanyStudents(ctx, a, org, students.CompanyStudentQuery{})
	_, profile := e.svc.GetCompanyStudentProfile(ctx, a, org, user)
	_, cv := e.svc.DownloadCompanyStudentCV(ctx, a, org, user)
	return map[string]error{"list": list, "profile": profile, "cv": cv}
}

// TestSuspendedCompany_SeesNoStudent (BE-245, Q-107): while the platform
// has suspended a company its recruiters and admins read no student: the
// list, the profile and the CV are 403 orgs.org_suspended, the same answer
// for a granted, a never granted and an unknown student; nothing is audited
// as read; the cross-module contracts (Has, LevelThreeNames) see nothing.
// The path still decides first: another company's member 404, platform staff
// 403 forbidden. The other companies are not affected. The grants stay: the
// reactivation alone opens them again.
func TestSuspendedCompany_SeesNoStudent(t *testing.T) {
	t.Parallel()
	e, st := withStatuses(t)
	ctx := t.Context()
	orgA, recA, admA := e.company("Acme")
	orgB, recB, _ := e.company("Beta")
	s, _ := e.granted(t, orgA)
	e.withCV(t, s)
	if err := e.svc.Grant(ctx, s.UserID, orgB, students.SourceContactRequest, uuid.NewV7()); err != nil {
		t.Fatal(err)
	}
	stranger := e.profiled(t)

	open := func(step string) {
		t.Helper()
		for what, err := range e.companyReads(ctx, recA, orgA, s.UserID) {
			if err != nil {
				t.Errorf("%s: %s %v, want it open", step, what, err)
			}
		}
		names, err := e.svc.LevelThreeNames(ctx, orgA, []uuid.UUID{s.UserID})
		if has, herr := e.svc.Has(ctx, s.UserID, orgA); err != nil || herr != nil || !has || len(names) != 1 {
			t.Errorf("%s: Has %v (%v), names %v (%v)", step, has, herr, names, err)
		}
	}
	open("active")
	reads := func() int {
		return len(e.audit.Of(authz.StudentsProfileReadCompany)) + len(e.audit.Of(authz.StudentsCvReadCompany))
	}
	audited := reads()

	st.set(orgA, orgs.StatusSuspended)
	for who, a := range map[string]authz.Actor{"recruiter": recA, "admin": admA} {
		for name, user := range map[string]uuid.UUID{"granted": s.UserID, "not granted": stranger.UserID, "unknown": uuid.NewV7()} {
			for what, err := range e.companyReads(ctx, a, orgA, user) {
				if !errors.Is(err, orgs.ErrOrgSuspended) {
					t.Errorf("%s, %s student: %s %v, want 403 orgs.org_suspended", who, name, what, err)
				}
			}
		}
	}
	names, err := e.svc.LevelThreeNames(ctx, orgA, []uuid.UUID{s.UserID})
	if has, herr := e.svc.Has(ctx, s.UserID, orgA); err != nil || herr != nil || has || len(names) != 0 {
		t.Errorf("suspended: Has %v (%v), names %v (%v); want nothing", has, herr, names, err)
	}
	if n := reads(); n != audited {
		t.Errorf("%d audit records of refused reads", n-audited)
	}
	for what, err := range e.companyReads(ctx, recB, orgA, s.UserID) {
		if !errors.Is(err, problem.ErrNotFound) {
			t.Errorf("another company's member: %s %v, want 404", what, err)
		}
	}
	for what, err := range e.companyReads(ctx, staffActor(t, "platform_admin"), orgA, s.UserID) {
		if !errors.Is(err, authz.ErrForbidden) {
			t.Errorf("platform staff: %s %v, want 403 forbidden", what, err)
		}
	}
	for what, err := range e.companyReads(ctx, recB, orgB, s.UserID) {
		if err != nil {
			t.Errorf("the other company: %s %v, want it open", what, err)
		}
	}

	st.set(orgA, orgs.StatusActive)
	open("reactivated")
}

// TestSuspendedCompany_StudentKeepsControl (BE-245): the student of a
// suspended company still lists the grant as active (the suspension is the
// company's, not the grant's) and revokes it; the reactivated company then
// finds nobody.
func TestSuspendedCompany_StudentKeepsControl(t *testing.T) {
	t.Parallel()
	e, st := withStatuses(t)
	org, rec, _ := e.company("Acme")
	s, _ := e.granted(t, org)
	st.set(org, orgs.StatusSuspended)

	p, err := e.svc.ListMyAccessGrants(t.Context(), s, nil, 0)
	if err != nil || len(p.Items) != 1 || !p.Items[0].Grant.Active() || p.Items[0].CompanyName != "Acme" {
		t.Fatalf("my grants = %+v, %v", p.Items, err)
	}
	if err := e.svc.RevokeMyAccessGrant(t.Context(), s, p.Items[0].Grant.ID, ""); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	st.set(org, orgs.StatusActive)
	if _, err := e.svc.GetCompanyStudentProfile(t.Context(), rec, org, s.UserID); !errors.Is(err, problem.ErrNotFound) {
		t.Fatalf("profile after the revocation = %v, want 404", err)
	}
}

// TestSuspendedCompany_MayGiveUpAccess (BE-251, Q-110): revoking a grant only
// takes access away, so a suspended company still may; the reactivation then
// opens nothing of that student.
func TestSuspendedCompany_MayGiveUpAccess(t *testing.T) {
	t.Parallel()
	e, st := withStatuses(t)
	org, rec, _ := e.company("Acme")
	s, _ := e.granted(t, org)
	st.set(org, orgs.StatusSuspended)
	if err := e.svc.RevokeCompanyAccessGrant(t.Context(), rec, org, s.UserID, ""); err != nil {
		t.Fatalf("revoke by a suspended company: %v", err)
	}
	if p, err := e.svc.ListMyAccessGrants(t.Context(), s, nil, 0); err != nil || len(p.Items) != 0 {
		t.Fatalf("my grants = %+v, %v; want none", p.Items, err)
	}
	st.set(org, orgs.StatusActive)
	if _, err := e.svc.GetCompanyStudentProfile(t.Context(), rec, org, s.UserID); !errors.Is(err, problem.ErrNotFound) {
		t.Fatalf("profile after the revocation = %v, want 404", err)
	}
}
