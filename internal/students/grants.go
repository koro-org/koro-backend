package students

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/files"
	"koro/internal/identity"
	"koro/internal/orgs"
	"koro/internal/platform/page"
	"koro/internal/platform/problem"
	"koro/internal/platform/textx"
)

// Level 3 access grants (02 §9.7, 03 §5.4, 04 §2.4, §V.3; BE-046).
const (
	// companyCVTTL is the lifetime of a company's CV download URL: shorter
	// than the student's own (04 §1.14 allows ≤ 5 minutes) so a URL a
	// company fetched just before the student revoked expires within a
	// minute.
	companyCVTTL = time.Minute
	// maxRevokeReason is profile_access_grants.revoke_reason's limit.
	maxRevokeReason = 300
	// maxStudentQuery is the longest name or e-mail filter of
	// queryCompanyGrantedStudents: the longest e-mail address.
	maxStudentQuery = 254
	// companyScanLimit is the most grants one company list request
	// inspects; a sparse filter answers a short page with a cursor.
	companyScanLimit = 1000
	// grantBatch is how many grants a list reads per store call.
	grantBatch = 100

	// grantJob is the system actor of AccessGrants.Revoke (another module
	// ends a grant).
	grantJob = "students.access_grants"
	// auditGrantCreate is the audit action of AccessGrants.Grant (the
	// student's acceptance, written in messaging's transaction; 03 §4.1
	// format, not an HTTP action).
	auditGrantCreate = "students.access_grant.create"
)

// GrantView is one of the student's grants with the company's name
// (listMyAccessGrants, resumeMyAccessGrant). ResumableUntil is the end of
// a suspended grant's window (BE-088; nil otherwise).
type GrantView struct {
	Grant          AccessGrant
	CompanyName    string
	ResumableUntil *time.Time
}

// GrantPage is a page of the student's open grants (active and
// suspended); Next is the position after the last item when there is
// another page.
type GrantPage struct {
	Items []GrantView
	Next  *GrantKey
}

// CompanyStudentQuery narrows queryCompanyGrantedStudents: Q filters by the
// student's name (case and Turkish letters folded) or by the e-mail the
// student shares with the company (BE-241), After is the keyset position
// (granted_at DESC, id DESC), Limit the page size (1–100).
type CompanyStudentQuery struct {
	Q     string
	After *GrantKey
	Limit int
}

// CompanyStudentPage is a page of a company's granted students.
type CompanyStudentPage struct {
	Items []StudentL3CardDTO
	Next  *GrantKey
}

// companyTarget is what a company view of a student decides on, read
// before authz: the company's active grant and whether the student is one
// a company may see at all (a live adult account with an active student
// verification and a stored profile, 04 §V.0-3; BE-077: a lapsed
// verification hides the student at once, before its grants are
// suspended). visible is false otherwise, and the view is then the same
// 404 as for an unknown student.
type companyTarget struct {
	grant   AccessGrant
	profile Profile
	user    identity.UserSummary
	visible bool
}

// accessAttr is the Attrs access_grant of t (03 §3.5).
func (t companyTarget) accessAttr() string {
	if t.visible {
		return "active"
	}
	return "none"
}

func (s *service) companyTarget(ctx context.Context, orgID, userID uuid.UUID) (companyTarget, error) {
	var t companyTarget
	if orgID == uuid.Nil() || userID == uuid.Nil() {
		return t, nil
	}
	g, err := s.grants().ActiveGrant(ctx, userID, orgID)
	switch {
	case errors.Is(err, ErrNotFound):
		return t, nil
	case err != nil:
		return t, err
	}
	users, err := s.d.Users.GetMany(ctx, []uuid.UUID{userID})
	if err != nil {
		return t, err
	}
	u, ok := users[userID]
	if !ok || u.Status != identity.StatusActive || u.IsMinor {
		return t, nil
	}
	switch verified, err := s.verifiedAmong(ctx, []uuid.UUID{userID}); {
	case err != nil:
		return t, err
	case !verified[userID]:
		return t, nil
	}
	p, err := s.profiles().GetProfile(ctx, userID)
	switch {
	case errors.Is(err, ErrNotFound):
		return t, nil
	case err != nil:
		return t, err
	}
	return companyTarget{grant: g, profile: p, user: u, visible: true}, nil
}

// companyOpen is the company's own side of a read about its granted
// students (BE-245): orgs.StudentDataAccess on its status now, 403
// orgs.org_suspended while it is suspended. An org the directory does not
// have is not found; without the directory the read is closed (503).
func (s *service) companyOpen(ctx context.Context, orgID uuid.UUID) error {
	if s.d.OrgNames == nil {
		return errUnavailable
	}
	sums, err := s.d.OrgNames.GetMany(ctx, []uuid.UUID{orgID})
	if err != nil {
		return err
	}
	o, ok := sums[orgID]
	if !ok {
		return ErrNotFound
	}
	return orgs.StudentDataAccess(o)
}

// companyRead authorises act, a company's read of one student, and returns
// what it may see. Order: the path (another company 404; staff and other
// members 403; MFA), decided as if the grant were there → the company
// (companyOpen) → the grant and the student's facts → authz on them (404
// without them). A suspended company thus gets one answer for every
// student: it cannot learn who revoked meanwhile.
func (s *service) companyRead(ctx context.Context, a authz.Actor, act authz.Action, typ string, orgID, userID uuid.UUID) (companyTarget, error) {
	if err := authz.Can(ctx, a, act, companyResource(typ, orgID, userID, companyTarget{visible: true})); err != nil {
		return companyTarget{}, err
	}
	if err := s.companyOpen(ctx, orgID); err != nil {
		return companyTarget{}, err
	}
	t, err := s.companyTarget(ctx, orgID, userID)
	if err != nil {
		return companyTarget{}, err
	}
	if err := authz.Can(ctx, a, act, companyResource(typ, orgID, userID, t)); err != nil {
		return companyTarget{}, err
	}
	if !t.visible {
		return companyTarget{}, ErrNotFound
	}
	return t, nil
}

// companyResource is the authz view of a company's request about a student
// (03 §3.5; BE-046): OrgID = the company of the path, OwnerUserID = the
// student, the access grant the service read (Y5 hides the student from
// company roles without "active").
func companyResource(typ string, orgID, userID uuid.UUID, t companyTarget) authz.Resource {
	org, user := orgID, userID
	r := authz.Resource{Type: typ, ID: user, OrgID: &org, OwnerUserID: &user}
	switch typ {
	case authz.TypeStudentProfile:
		minor := ""
		if t.visible {
			minor = strconv.FormatBool(t.user.IsMinor)
		}
		r.Attrs = map[string]string{authz.AttrAccessGrant: t.accessAttr(), "discoverable": "", "minor": minor}
	case authz.TypeStudentCV:
		r.Attrs = map[string]string{authz.AttrAccessGrant: t.accessAttr()}
	}
	return r
}

// ownGrantResource is the authz view of the caller's own grants (the /me
// path: no OrgID; 06 H-27 OwnerUserID always set). id is one grant or
// uuid.Nil() for the list.
func ownGrantResource(a authz.Actor, id uuid.UUID) authz.Resource {
	me := a.UserID
	return authz.Resource{Type: authz.TypeAccessGrant, ID: id, OwnerUserID: &me}
}

// canOwnGrants checks an own-grant action: the O cell of every account,
// no student verification needed (BE-077, KVKK md. 11: a student whose
// verification lapsed still lists and revokes the grants they gave).
func (s *service) canOwnGrants(ctx context.Context, a authz.Actor, act authz.Action, id uuid.UUID) error {
	return authz.Can(ctx, a, act, ownGrantResource(a, id))
}

// verifiedAmong reports which of ids have an active student verification
// now (none without Verifications: fail closed).
func (s *service) verifiedAmong(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	out := map[uuid.UUID]bool{}
	if s.d.Verifications == nil || len(ids) == 0 {
		return out, nil
	}
	vs, err := s.d.Verifications.ActiveMany(ctx, ids)
	if err != nil {
		return nil, err
	}
	for id := range vs {
		out[id] = true
	}
	return out, nil
}

// cleanReason validates an optional revocation reason (≤ 300 characters,
// one line); "" is none.
func cleanReason(reason string) (*string, error) {
	return cleanLine("body.reason", reason, maxRevokeReason)
}

// grantEvent is the audit record of a grant write or read.
func grantEvent(action string, g AccessGrant, meta map[string]any) audit.Event {
	id, org := g.ID, g.CompanyOrgID
	if meta == nil {
		meta = map[string]any{}
	}
	meta[audit.MetaSubjectUserID] = g.StudentUserID.String()
	return audit.Event{Action: action, Outcome: audit.Success, OrgID: &org, ResourceType: authz.TypeAccessGrant,
		ResourceID: &id, Metadata: meta}
}

// ---- AccessGrants (01 §4.9)

// Grant implements AccessGrants. Order: the arguments → the account (an
// unknown or inactive one is not found, a minor 422) → an active student
// verification (403 students.verification_required: a new grant keeps the
// verification condition, BE-077) → in the caller's transaction: the
// student's grant lock, a replay of the same source (no change; the source
// naming another student or company is a conflict), an active grant of the
// company (no change), the company's suspended grants ended (by the system:
// the new acceptance replaces them), the new row and its audit record (the
// student is the actor: the acceptance is theirs).
func (s *service) Grant(ctx context.Context, studentID, companyOrgID uuid.UUID, src GrantSource, srcID uuid.UUID) error {
	if studentID == uuid.Nil() || companyOrgID == uuid.Nil() || srcID == uuid.Nil() || !src.Valid() {
		return problem.ErrValidation.Wrap(errors.New("students: invalid access grant"))
	}
	users, err := s.d.Users.GetMany(ctx, []uuid.UUID{studentID})
	if err != nil {
		return err
	}
	u, ok := users[studentID]
	switch {
	case !ok || u.Status != identity.StatusActive:
		return ErrNotFound
	case u.IsMinor: // 04 §V.0-3: a minor never reaches a company view
		return ErrMinorRestricted
	}
	switch verified, err := s.verifiedAmong(ctx, []uuid.UUID{studentID}); {
	case err != nil:
		return err
	case !verified[studentID]:
		return ErrVerificationRequired
	}
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		if err := s.grants().LockGrants(ctx, studentID); err != nil {
			return err
		}
		switch g, err := s.grants().GrantBySource(ctx, src, srcID); {
		case err == nil:
			if g.StudentUserID != studentID || g.CompanyOrgID != companyOrgID {
				return problem.ErrConflict
			}
			return nil // a replay; a revoked grant is not given again by its old request
		case !errors.Is(err, ErrNotFound):
			return err
		}
		switch _, err := s.grants().ActiveGrant(ctx, studentID, companyOrgID); {
		case err == nil:
			return nil
		case !errors.Is(err, ErrNotFound):
			return err
		}
		// No active grant: what is still open of the company is suspended.
		replaced, err := s.grants().RevokeGrants(ctx, studentID, companyOrgID, RevokedBySystem, nil, s.now())
		if err != nil {
			return err
		}
		if err := s.auditRevocations(ctx, authz.SystemActor(grantJob), replaced, RevokedBySystem); err != nil {
			return err
		}
		g, ok, err := s.grants().InsertGrant(ctx, AccessGrant{
			ID: uuid.NewV7(), StudentUserID: studentID, CompanyOrgID: companyOrgID, Source: src, SourceID: srcID,
			GrantedAt: s.now(),
		})
		if err != nil {
			return err
		}
		if !ok {
			return problem.ErrConflict
		}
		ev := grantEvent(auditGrantCreate, g, map[string]any{"source": string(src), "source_id": srcID.String()})
		student := studentID
		ev.ActorUserID = &student
		return s.d.Audit.Log(ctx, ev)
	})
}

// Revoke implements AccessGrants: the grant of source srcID, when it is
// the pair's and still open (active or suspended), is revoked by the
// system with every other open grant of the pair (audited). The reason is
// stored and shown in no answer of the app (only the student's KVKK
// export carries it, Q-08).
func (s *service) Revoke(ctx context.Context, studentID, companyOrgID uuid.UUID, src GrantSource, srcID uuid.UUID, reason string) error {
	why, err := cleanReason(reason)
	if err != nil {
		return err
	}
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		if err := s.grants().LockGrants(ctx, studentID); err != nil {
			return err
		}
		g, err := s.grants().GrantBySource(ctx, src, srcID)
		switch {
		case errors.Is(err, ErrNotFound):
			return nil
		case err != nil:
			return err
		}
		if g.StudentUserID != studentID || g.CompanyOrgID != companyOrgID || !g.Open() {
			return nil
		}
		revoked, err := s.grants().RevokeGrants(ctx, studentID, companyOrgID, RevokedBySystem, why, s.now())
		if err != nil {
			return err
		}
		return s.auditRevocations(ctx, authz.SystemActor(grantJob), revoked, RevokedBySystem)
	})
}

// Has implements AccessGrants: an active (not suspended) grant of the
// company, which is not suspended itself (BE-245), and an active student
// verification now (a lapsed verification ends the access at once, before
// its grants are suspended; BE-077).
func (s *service) Has(ctx context.Context, studentID, companyOrgID uuid.UUID) (bool, error) {
	if open, err := s.companySees(ctx, companyOrgID); err != nil || !open {
		return false, err
	}
	_, err := s.grants().ActiveGrant(ctx, studentID, companyOrgID)
	switch {
	case errors.Is(err, ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	}
	verified, err := s.verifiedAmong(ctx, []uuid.UUID{studentID})
	if err != nil {
		return false, err
	}
	return verified[studentID], nil
}

// companySees is companyOpen for the contracts of other modules: a company
// that may not read (suspended) or does not exist sees nobody.
func (s *service) companySees(ctx context.Context, orgID uuid.UUID) (bool, error) {
	err := s.companyOpen(ctx, orgID)
	if errors.Is(err, orgs.ErrOrgSuspended) || errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// LevelThreeNames implements AccessGrants: nobody for a suspended company
// (BE-245); else the company's active grants on the students, then the
// level 3 sources (cardSources: an active, adult, verified account with a
// profile), as queryCompanyGrantedStudents builds its cards.
func (s *service) LevelThreeNames(ctx context.Context, companyOrgID uuid.UUID, studentIDs []uuid.UUID) (map[uuid.UUID]GrantedName, error) {
	out := map[uuid.UUID]GrantedName{}
	if len(studentIDs) == 0 {
		return out, nil
	}
	if open, err := s.companySees(ctx, companyOrgID); err != nil || !open {
		return out, err
	}
	rows, err := s.grants().ActiveGrantsAmong(ctx, companyOrgID, studentIDs)
	if err != nil {
		return nil, err
	}
	srcs, err := s.cardSources(ctx, rows)
	if err != nil {
		return nil, err
	}
	for _, g := range rows {
		if src, ok := srcs[g.StudentUserID]; ok && src.grantFor(companyOrgID, g.view()) {
			out[g.StudentUserID] = GrantedName{FirstName: src.FirstName, LastName: src.LastName}
		}
	}
	return out, nil
}

// auditRevocations writes one record per revoked grant (no free text: the
// reason stays in the row).
func (s *service) auditRevocations(ctx context.Context, by authz.Actor, revoked []AccessGrant, kind RevokedBy) error {
	for _, g := range revoked {
		ev := grantEvent(string(authz.StudentsAccessGrantRevoke), g, map[string]any{"revoked_by": string(kind)})
		if kind == RevokedByCompany {
			org := g.CompanyOrgID
			ev.ActorOrgID = &org
		}
		if err := s.d.Audit.Log(ctx, ev.By(by)); err != nil {
			return err
		}
	}
	return nil
}

// ---- the student's side

// ListMyAccessGrants implements Service: the caller's open grants (active
// and suspended), newest first, with the company names (orgs). Any account
// lists its own (no student verification needed, BE-077).
func (s *service) ListMyAccessGrants(ctx context.Context, a authz.Actor, after *GrantKey, limit int) (GrantPage, error) {
	if err := s.canOwnGrants(ctx, a, authz.StudentsAccessGrantListOwn, uuid.Nil()); err != nil {
		return GrantPage{}, err
	}
	limit = page.ClampLimit(limit)
	rows, err := s.grants().StudentGrants(ctx, a.UserID, after, limit+1)
	if err != nil {
		return GrantPage{}, err
	}
	var out GrantPage
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		out.Next = &GrantKey{GrantedAt: last.GrantedAt, ID: last.ID}
	}
	if out.Items, err = s.grantViews(ctx, rows); err != nil {
		return GrantPage{}, err
	}
	return out, nil
}

// grantViews are rows, grants of the caller, as their student sees them: the
// company's name, until when a suspended one may be resumed, and the e-mail
// share only while the company may see it (sharesInForce). One read each of
// the names and the consents, however many rows.
func (s *service) grantViews(ctx context.Context, rows []AccessGrant) ([]GrantView, error) {
	ids := make([]uuid.UUID, len(rows))
	for i, g := range rows {
		ids[i] = g.CompanyOrgID
	}
	names, err := s.orgNames(ctx, ids)
	if err != nil {
		return nil, err
	}
	shares, err := s.sharesInForce(ctx, rows)
	if err != nil {
		return nil, err
	}
	out := make([]GrantView, len(rows))
	for i, g := range rows {
		if _, ok := shares[g.ID]; !ok {
			g.ContactSharedAt = nil
		}
		out[i] = GrantView{Grant: g, CompanyName: names[g.CompanyOrgID], ResumableUntil: s.resumableUntil(g)}
	}
	return out, nil
}

// orgNames returns the names of the orgs among ids that exist (none
// without OrgNames).
func (s *service) orgNames(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	out := map[uuid.UUID]string{}
	if s.d.OrgNames == nil || len(ids) == 0 {
		return out, nil
	}
	uniq := slices.Clone(ids)
	slices.SortFunc(uniq, compareUUID)
	sums, err := s.d.OrgNames.GetMany(ctx, slices.Compact(uniq))
	if err != nil {
		return nil, err
	}
	for id, o := range sums {
		out[id] = o.Name
	}
	return out, nil
}

// RevokeMyAccessGrant implements Service (students.access_grant.revoke,
// the student's path; any account on its own grants, no student
// verification needed: BE-077). Order: authz → the reason (422) → in one
// transaction: the student's grant lock, the grant (another student's or
// an unknown one: 404; an already revoked one: done, nothing written),
// every open grant (active or suspended) of that company revoked (by the
// student) and audited. The company's next read fails: every company view
// checks the grant.
func (s *service) RevokeMyAccessGrant(ctx context.Context, a authz.Actor, grantID uuid.UUID, reason string) error {
	if err := s.canOwnGrants(ctx, a, authz.StudentsAccessGrantRevoke, grantID); err != nil {
		return err
	}
	why, err := cleanReason(reason)
	if err != nil {
		return err
	}
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		if err := s.grants().LockGrants(ctx, a.UserID); err != nil {
			return err
		}
		g, err := s.grants().GetGrant(ctx, a.UserID, grantID)
		if err != nil {
			return err
		}
		if !g.Open() {
			return nil
		}
		revoked, err := s.grants().RevokeGrants(ctx, a.UserID, g.CompanyOrgID, RevokedByStudent, why, s.now())
		if err != nil {
			return err
		}
		return s.auditRevocations(ctx, a, revoked, RevokedByStudent)
	})
}

// ---- the company's side

// RevokeCompanyAccessGrant implements Service (students.access_grant.revoke,
// the company's path). Order: authz on the company's surface (another
// company 404, staff 403) → the reason → in one transaction: the student's
// grant lock, the company's active grant on the student (none: 404; a
// suspended grant is the student's to end, the company never learns of
// it), every open grant of the pair revoked (by the company) and audited.
// The one write a suspended company keeps (BE-251, Q-110): it only takes
// access away and answers nothing about the student.
func (s *service) RevokeCompanyAccessGrant(ctx context.Context, a authz.Actor, orgID, userID uuid.UUID, reason string) error {
	if err := authz.Can(ctx, a, authz.StudentsAccessGrantRevoke,
		companyResource(authz.TypeAccessGrant, orgID, userID, companyTarget{})); err != nil {
		return err
	}
	why, err := cleanReason(reason)
	if err != nil {
		return err
	}
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		if err := s.grants().LockGrants(ctx, userID); err != nil {
			return err
		}
		if _, err := s.grants().ActiveGrant(ctx, userID, orgID); err != nil {
			return err
		}
		revoked, err := s.grants().RevokeGrants(ctx, userID, orgID, RevokedByCompany, why, s.now())
		if err != nil {
			return err
		}
		return s.auditRevocations(ctx, a, revoked, RevokedByCompany)
	})
}

// ListCompanyStudents implements Service (students.access_grant.list_company):
// the company's active grants, newest first, as level 3 cards of the
// students a company may see (no minor, no inactive account, no lapsed
// verification, no missing profile), optionally filtered by name or by the
// e-mail (BE-241). One request inspects at most companyScanLimit grants; a
// sparse filter then answers a short page with a cursor.
//
// The e-mail filter sees exactly the addresses the company sees on the
// level 3 profile (sharedEmails). An address that is not shared with the
// company is never read here, whatever q is, so neither the answer nor the
// work done (nor the time) depends on q being such an address: a company
// cannot learn that an account has it, or that a student it knows does.
func (s *service) ListCompanyStudents(ctx context.Context, a authz.Actor, orgID uuid.UUID, q CompanyStudentQuery) (CompanyStudentPage, error) {
	org := orgID
	if err := authz.Can(ctx, a, authz.StudentsAccessGrantListCompany,
		authz.Resource{Type: authz.TypeAccessGrant, OrgID: &org}); err != nil {
		return CompanyStudentPage{}, err
	}
	if err := s.companyOpen(ctx, orgID); err != nil { // 403 while the company is suspended (BE-245)
		return CompanyStudentPage{}, err
	}
	needle, err := cleanLine("body.q", q.Q, maxStudentQuery)
	if err != nil {
		return CompanyStudentPage{}, err
	}
	var name, address string
	if needle != nil {
		name, address = textx.LowerTR(*needle), textx.NormalizeEmail(*needle)
	}
	match := func(src CompanySource, email string) bool { // email "": not shared, holds no needle
		return needle == nil || strings.Contains(textx.LowerTR(src.FirstName+" "+src.LastName), name) ||
			strings.Contains(textx.NormalizeEmail(email), address)
	}
	limit := page.ClampLimit(q.Limit)
	type card struct {
		dto StudentL3CardDTO
		key GrantKey
	}
	var cards []card
	pos, scanned, exhausted := q.After, 0, false
	for len(cards) <= limit && scanned < companyScanLimit {
		rows, err := s.grants().CompanyGrants(ctx, orgID, pos, grantBatch)
		if err != nil {
			return CompanyStudentPage{}, err
		}
		if len(rows) < grantBatch {
			exhausted = true
		}
		srcs, err := s.cardSources(ctx, rows)
		if err != nil {
			return CompanyStudentPage{}, err
		}
		var emails map[uuid.UUID]string
		if needle != nil {
			visible := func(g AccessGrant) bool { _, ok := srcs[g.StudentUserID]; return ok }
			if emails, err = s.sharedEmails(ctx, rows, visible); err != nil {
				return CompanyStudentPage{}, err
			}
		}
		for _, g := range rows {
			scanned++
			pos = &GrantKey{GrantedAt: g.GrantedAt, ID: g.ID}
			src, ok := srcs[g.StudentUserID]
			if !ok || !match(src, emails[g.ID]) {
				continue
			}
			d, err := ToStudentL3Card(src, orgID, g.view())
			if err != nil {
				continue // not a student a company may see (04 §V.0-3)
			}
			if cards = append(cards, card{dto: d, key: *pos}); len(cards) > limit {
				break
			}
		}
		if exhausted {
			break
		}
	}
	out := CompanyStudentPage{Items: make([]StudentL3CardDTO, 0, min(len(cards), limit))}
	switch {
	case len(cards) > limit:
		cards = cards[:limit]
		out.Next = &cards[limit-1].key
	case !exhausted && pos != nil:
		out.Next = pos // the scan limit: carry on after the last inspected grant
	}
	for _, c := range cards {
		out.Items = append(out.Items, c.dto)
	}
	return out, nil
}

// cardSources returns the card facts of the students of rows a company may
// see: a live adult account with an active student verification and a
// stored profile (others are absent).
func (s *service) cardSources(ctx context.Context, rows []AccessGrant) (map[uuid.UUID]CompanySource, error) {
	out := map[uuid.UUID]CompanySource{}
	if len(rows) == 0 {
		return out, nil
	}
	ids := make([]uuid.UUID, 0, len(rows))
	for _, g := range rows {
		ids = append(ids, g.StudentUserID)
	}
	users, err := s.d.Users.GetMany(ctx, ids)
	if err != nil {
		return nil, err
	}
	verified, err := s.verifiedAmong(ctx, ids)
	if err != nil {
		return nil, err
	}
	profiles, err := s.profiles().Profiles(ctx, ids)
	if err != nil {
		return nil, err
	}
	unis, depts := map[uuid.UUID]string{}, map[uuid.UUID]string{}
	for _, p := range profiles {
		u, ok := users[p.UserID]
		if !ok || u.Status != identity.StatusActive || u.IsMinor || !verified[p.UserID] {
			continue
		}
		v := ProfileView{Profile: p, Stored: true}
		if v.UniversityName, err = cachedName(unis, p.UniversityID, s.universityName(ctx)); err != nil {
			return nil, err
		}
		if p.DepartmentID != nil {
			if v.DepartmentName, err = cachedName(depts, *p.DepartmentID, s.departmentName(ctx)); err != nil {
				return nil, err
			}
		}
		v.AvatarURL = s.avatarURL(ctx, p.UserID, p.AvatarFileID)
		out[p.UserID] = CompanySource{View: v, FirstName: u.FirstName, LastName: u.LastName, IsMinor: u.IsMinor, Verified: true}
	}
	return out, nil
}

// GetCompanyStudentProfile implements Service (students.profile.read_company;
// 03 S·G, 04 §V.3). Order: companyRead (another company 404; staff 403; a
// suspended company 403 orgs.org_suspended; a company role without an
// active grant, a minor, an inactive account, a lapsed verification or no
// profile: 404 — the answer of an unknown student) → the level 3 projection → the audit
// record (the read fails if the record cannot be written).
func (s *service) GetCompanyStudentProfile(ctx context.Context, a authz.Actor, orgID, userID uuid.UUID) (StudentProfileL3DTO, error) {
	t, err := s.companyRead(ctx, a, authz.StudentsProfileReadCompany, authz.TypeStudentProfile, orgID, userID)
	if err != nil {
		return StudentProfileL3DTO{}, err
	}
	src, err := s.companySource(ctx, t)
	if err != nil {
		return StudentProfileL3DTO{}, err
	}
	d, err := ToStudentProfileL3(src, orgID, t.grant.view())
	if err != nil {
		return StudentProfileL3DTO{}, err
	}
	ev := grantEvent(string(authz.StudentsProfileReadCompany), t.grant, map[string]any{
		"grant_id": t.grant.ID.String(), "contact_shared": d.Contact != nil, "clubs_shared": d.Clubs != nil,
	})
	if err := s.auditRead(ctx, a, orgID, authz.TypeStudentProfile, userID, ev); err != nil {
		return StudentProfileL3DTO{}, err
	}
	return d, nil
}

// auditRead writes the audit record of a company read in its own
// transaction (03 §6.5: every read of these actions is audited).
func (s *service) auditRead(ctx context.Context, a authz.Actor, orgID uuid.UUID, typ string, userID uuid.UUID, ev audit.Event) error {
	org, user := orgID, userID
	ev.ActorOrgID, ev.OrgID, ev.ResourceType, ev.ResourceID = &org, &org, typ, &user
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error { return s.d.Audit.Log(ctx, ev.By(a)) })
}

// companySource fills the level 3 source of a visible target: the full
// view, the names, the clubs (only with show_clubs_on_grant: the
// projection drops the sensitive ones) and the e-mail when the student
// shares it with this company now (sharedEmails).
func (s *service) companySource(ctx context.Context, t companyTarget) (CompanySource, error) {
	v, err := s.view(ctx, t.profile, true)
	if err != nil {
		return CompanySource{}, err
	}
	user := t.profile.UserID
	// A visible target has an active verification (companyTarget).
	src := CompanySource{View: v, FirstName: t.user.FirstName, LastName: t.user.LastName, IsMinor: t.user.IsMinor,
		Verified: true}
	src.SkillNames = v.SkillNames // named by view (one SkillNamer call)
	for _, c := range v.CVs {
		if c.CV.IsCurrent {
			at := c.CV.CreatedAt
			src.CVUploadedAt = &at
		}
	}
	if v.Privacy.ShowClubsOnGrant {
		if src.Clubs, err = s.clubFacts(ctx, user); err != nil {
			return CompanySource{}, err
		}
	}
	emails, err := s.sharedEmails(ctx, []AccessGrant{t.grant}, nil)
	if err != nil {
		return CompanySource{}, err
	}
	src.Email, src.ContactConsent = emails[t.grant.ID]
	return src, nil
}

// sharedEmails returns, by grant ID, the student's e-mail of each grant
// among rows (active grants of one company; keep, when set, narrows them)
// that shares it with the company now (sharesInForce, read now): the level
// 3 profile and the company's search. No other address is asked for.
func (s *service) sharedEmails(ctx context.Context, rows []AccessGrant, keep func(AccessGrant) bool) (map[uuid.UUID]string, error) {
	out := map[uuid.UUID]string{}
	if s.d.Contacts == nil {
		return out, nil
	}
	if keep != nil {
		kept := make([]AccessGrant, 0, len(rows))
		for _, g := range rows {
			if keep(g) {
				kept = append(kept, g)
			}
		}
		rows = kept
	}
	shares, err := s.sharesInForce(ctx, rows)
	if err != nil {
		return nil, err
	}
	var ids []uuid.UUID
	for _, g := range rows {
		if _, ok := shares[g.ID]; ok {
			ids = append(ids, g.StudentUserID)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	contacts, err := s.d.Contacts.ContactMany(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, g := range rows {
		if _, ok := shares[g.ID]; !ok {
			continue
		}
		if c, ok := contacts[g.StudentUserID]; ok {
			out[g.ID] = c.Email
		}
	}
	return out, nil
}

// skillNames names the skills of a company view (none without the namer).
func (s *service) skillNames(ctx context.Context, skills []Skill) (map[uuid.UUID]string, error) {
	if s.d.SkillNames == nil || len(skills) == 0 {
		return map[uuid.UUID]string{}, nil
	}
	ids := make([]uuid.UUID, len(skills))
	for i, k := range skills {
		ids[i] = k.SkillID
	}
	return s.d.SkillNames.SkillNames(ctx, ids)
}

// clubFacts returns the student's active club memberships with their
// names; an unknown club counts as sensitive (T-240) and a sensitive club
// is marked so the projection drops it (03 Y2).
func (s *service) clubFacts(ctx context.Context, userID uuid.UUID) ([]ClubFact, error) {
	ms, err := s.d.Orgs.MembershipsOf(ctx, userID)
	if err != nil {
		return nil, err
	}
	var out []ClubFact
	var ids []uuid.UUID
	for _, m := range ms {
		if m.OrgKind != authz.OrgClub || slices.ContainsFunc(out, func(c ClubFact) bool { return c.OrgID == m.OrgID }) {
			continue
		}
		_, sensitive, err := s.clubSensitive(ctx, m.OrgID)
		if err != nil {
			return nil, err
		}
		out = append(out, ClubFact{OrgID: m.OrgID, Role: string(m.Role), Sensitive: sensitive})
		ids = append(ids, m.OrgID)
	}
	names, err := s.orgNames(ctx, ids)
	if err != nil {
		return nil, err
	}
	kept := out[:0]
	for _, c := range out {
		n, ok := names[c.OrgID]
		if !ok { // no name to show: left out
			continue
		}
		c.Name = n
		kept = append(kept, c)
	}
	return kept, nil
}

// DownloadCompanyStudentCV implements Service (students.cv.read_company;
// 03 S·G, §6.5). Order: companyRead (as getCompanyStudentProfile) → files
// (503 without) → the current CV (none: 404) → a 1-minute signed URL of the
// clean file (409 files.not_clean while the scan is pending) → the audit
// record of every call (no URL leaves without it).
func (s *service) DownloadCompanyStudentCV(ctx context.Context, a authz.Actor, orgID, userID uuid.UUID) (files.Download, error) {
	t, err := s.companyRead(ctx, a, authz.StudentsCvReadCompany, authz.TypeStudentCV, orgID, userID)
	if err != nil {
		return files.Download{}, err
	}
	if s.d.Files == nil {
		return files.Download{}, errUnavailable
	}
	cvs, err := s.cvs().CVs(ctx, userID)
	if err != nil {
		return files.Download{}, err
	}
	i := slices.IndexFunc(cvs, func(c CV) bool { return c.IsCurrent })
	if i < 0 {
		return files.Download{}, ErrNotFound
	}
	cur := cvs[i]
	dl, err := s.d.Files.PresignGet(ctx, cur.FileID, companyCVTTL)
	if err != nil {
		return files.Download{}, err
	}
	ev := grantEvent(string(authz.StudentsCvReadCompany), t.grant, map[string]any{
		"grant_id": t.grant.ID.String(), "cv_id": cur.ID.String(), "file_id": cur.FileID.String(),
	})
	if err := s.auditRead(ctx, a, orgID, authz.TypeStudentCV, userID, ev); err != nil {
		return files.Download{}, err
	}
	return dl, nil
}

// cachedName returns the name of id from cache, or reads it with get.
func cachedName(cache map[uuid.UUID]string, id uuid.UUID, get func(uuid.UUID) (string, error)) (string, error) {
	if n, ok := cache[id]; ok {
		return n, nil
	}
	n, err := get(id)
	if err != nil {
		return "", err
	}
	cache[id] = n
	return n, nil
}

// universityName reads a university's name ("" when the catalog no longer
// has it).
func (s *service) universityName(ctx context.Context) func(uuid.UUID) (string, error) {
	return func(id uuid.UUID) (string, error) {
		u, err := s.d.Catalog.GetUniversity(ctx, id)
		switch {
		case errors.Is(err, directory.ErrNotFound):
			return "", nil
		case err != nil:
			return "", err
		}
		return u.Name, nil
	}
}

// departmentName reads a department's name ("" when the catalog no longer
// has it).
func (s *service) departmentName(ctx context.Context) func(uuid.UUID) (string, error) {
	return func(id uuid.UUID) (string, error) {
		d, err := s.d.Catalog.GetDepartment(ctx, id)
		switch {
		case errors.Is(err, directory.ErrNotFound):
			return "", nil
		case err != nil:
			return "", err
		}
		return d.Name, nil
	}
}
