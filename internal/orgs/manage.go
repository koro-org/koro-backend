package orgs

import (
	"context"
	"errors"
	"strings"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/files"
	"koro/internal/identity"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/httpx"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/outbox"
	"koro/internal/platform/problem"
)

// OrgPatch is the body of updateOrg (04 §2.2): nil leaves a field as it
// is, an empty string clears an optional one. The company fields apply to
// companies only.
type OrgPatch struct {
	Name        *string
	Description *string
	Logo        *uuid.UUID // a new logo (files purpose org_logo)
	ClearLogo   bool
	WebsiteURL  *string
	City        *string

	SectorCode  *string
	SizeBand    *string
	EmailDomain *string
	HQCity      *string
	// The tax identity (BE-165): a VKN or a TCKN replaces the identifier on
	// file; empty values are refused (Q-45: it is never cleared).
	TaxNo     *string
	TCKN      *string
	TaxOffice *string
	// Proof is the re-authentication proof a reviewed company's new tax
	// identifier needs (BE-183; read for that change only).
	Proof reauthProof
}

func (p OrgPatch) companyFields() bool {
	return p.SectorCode != nil || p.SizeBand != nil || p.EmailDomain != nil || p.HQCity != nil || p.taxID() ||
		p.TaxOffice != nil
}

// taxID reports whether p touches the tax identifier.
func (p OrgPatch) taxID() bool { return p.TaxNo != nil || p.TCKN != nil }

func (p OrgPatch) empty() bool {
	return p.Name == nil && p.Description == nil && p.Logo == nil && !p.ClearLogo && p.WebsiteURL == nil &&
		p.City == nil && !p.companyFields()
}

// writable is the org status rule of writes on behalf of an org (03 §2.3):
// a closed org takes no change, a suspended one only a platform admin's who
// is no member of it (BE-214, Q-69: a member writes as a member).
func writable(a authz.Actor, o Org) error {
	switch o.Status {
	case StatusClosed:
		return ErrInvalidState
	case StatusSuspended:
		if !authz.ActsAsStaff(a, o.ID, authz.PlatformAdmin) {
			return ErrOrgSuspended
		}
	}
	return nil
}

// UpdateOrg implements Service. Order: the org (404) → authz (404/403) →
// status (403 orgs.org_suspended, 409) → If-Match (428/412) → the patch;
// a real change writes org.updated (O) in the transaction (BE-106). A
// replaced or removed logo file is deleted in the transaction, after the
// row stops naming it (files.DeleteReplaced, BE-155), unless the moderators
// keep it for a report on the org (dropLogo, BE-180); org.updated then
// revalidates the public page. A new tax identifier of a reviewed company
// takes the proof, checked before the transaction (taxChange, BE-183). A
// member's one leaves the active company as it is and waits for the
// platform admins (BE-206, Q-55): the first one while none is pending flags
// the company (companies.tax_id_review_requested_at) and writes
// org.review_requested in the transaction; a platform admin's correction
// flags nothing (they are the reviewers), unless they are a member of the
// company (BE-214: a member's change waits like any member's). A refusal of
// the party rule is recorded (recordRefusal).
func (s *service) UpdateOrg(ctx context.Context, a authz.Actor, id uuid.UUID, ifMatch string, p OrgPatch) (_ OrgView, err error) {
	defer func() { err = s.recordRefusal(ctx, err) }()
	proven, err := s.taxChangeProof(ctx, a, id, ifMatch, p)
	if err != nil {
		return OrgView{}, err
	}
	var out Org
	err = proven.WithTx(ctx, s.d.Tx, func(ctx context.Context) error {
		o, err := s.orgs().LockOrg(ctx, id)
		if err != nil {
			return err
		}
		if err := checkUpdate(ctx, a, o, ifMatch); err != nil {
			return err
		}
		if p.empty() {
			return ErrEmptyPatch
		}
		next, changed, err := s.applyPatch(ctx, a, o, p)
		if err != nil {
			return err
		}
		newTax, err := s.taxChange(ctx, o, p)
		if err != nil {
			return err
		}
		if newTax && proven.Kind() == "" { // the company was reviewed after the first read
			return identity.ErrReauthRequired
		}
		review := newTax && o.Status == StatusActive && !authz.ActsAsStaff(a, o.ID, authz.PlatformAdmin)
		if out, err = s.orgs().UpdateOrg(ctx, next); err != nil {
			return err
		}
		if err := s.dropLogo(ctx, a, o, next); err != nil {
			return err
		}
		requested := false
		if p.companyFields() {
			var cc []string
			if cc, requested, err = s.patchCompany(ctx, a, o, p, review); err != nil {
				return err
			}
			changed = append(changed, cc...)
		}
		if err := s.emitOrgUpdated(ctx, o, changed); err != nil {
			return err
		}
		meta := map[string]any{"fields": changed}
		if newTax {
			meta["reauth"] = proven.Kind()
		}
		switch {
		case requested:
			if err := s.emitReviewRequested(ctx, out); err != nil {
				return err
			}
			meta["tax_id_review"] = taxReviewRequested
		case review: // a review was pending already: the admins hear of it once
			meta["tax_id_review"] = taxReviewPending
		}
		return s.d.Audit.Log(ctx, auditEvent(a, authz.OrgsOrgUpdate, o.ID, "", meta))
	})
	if err != nil {
		return OrgView{}, err
	}
	v, err := s.view(ctx, out)
	v.FullTaxNo = fullTaxNo(a, out.ID)
	return v, err
}

// checkUpdate is what updateOrg asks of the caller on the org: authz (404/403),
// the status rule (403 orgs.org_suspended, 409), If-Match (428/412).
func checkUpdate(ctx context.Context, a authz.Actor, o Org, ifMatch string) error {
	if err := can(ctx, a, authz.OrgsOrgUpdate, authz.OrgResource(o.ID, string(o.Kind), string(o.Status)), nil); err != nil {
		return err
	}
	if err := writable(a, o); err != nil {
		return err
	}
	return httpx.CheckIfMatch(ifMatch, httpx.ETag(o.UpdatedAt))
}

// taxChangeProof checks the proof of a new tax identifier (audit.NoProof when
// p needs none). It runs before the transaction, as the other R
// operations do: the proof's hashing must not hold the org's row, and its
// denied record must outlive the refusal. The caller's right comes first, so a
// proof is never checked for someone who may not make the change.
func (s *service) taxChangeProof(ctx context.Context, a authz.Actor, id uuid.UUID, ifMatch string, p OrgPatch) (audit.Proven, error) {
	if !p.taxID() {
		return audit.NoProof(), nil
	}
	o, err := s.orgs().GetOrg(ctx, id)
	if err != nil {
		return audit.Proven{}, err
	}
	if err := checkUpdate(ctx, a, o, ifMatch); err != nil {
		return audit.Proven{}, err
	}
	newTax, err := s.taxChange(ctx, o, p)
	if err != nil || !newTax {
		return audit.NoProof(), err
	}
	return s.reauth(ctx, a, p.Proof, reauthDenied(authz.OrgsOrgUpdate, o.ID, map[string]any{"fields": []string{"tax_id"}}))
}

// taxChange reports whether p replaces the tax identifier on file of a company
// past its review with another one (BE-183). A company in review shows the
// admin whatever it holds, and a first identifier (a company from before
// BE-165) replaces nothing. The same VKN again is no change; a TCKN is not
// stored, so a TCKN given over a TCKN cannot be compared and counts as one.
func (s *service) taxChange(ctx context.Context, o Org, p OrgPatch) (bool, error) {
	if !p.taxID() || o.Kind != KindCompany || o.Status == StatusPendingReview {
		return false, nil
	}
	val := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	tax, err := cleanTaxID(val(p.TaxNo), val(p.TCKN))
	if err != nil || tax.kind == nil {
		return false, err // a blank one is applyPatch's refusal
	}
	c, err := s.companies().GetCompany(ctx, o.ID)
	switch {
	case errors.Is(err, ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	}
	return tax.replaces(c), nil
}

// replaces reports whether t, a given identifier, replaces the one on file
// of c with another: c holds one and t is not the same VKN (a TCKN is not
// stored, so a TCKN over a TCKN counts as another).
func (t taxIdentity) replaces(c Company) bool {
	if t.kind == nil || c.TaxIDKind == nil {
		return false
	}
	same := *t.kind == TaxIDVKN && *c.TaxIDKind == TaxIDVKN && equalPtr(c.TaxNo, t.no)
	return !same
}

// dropLogo ends the logo o named and next no longer does: it goes with its
// public copy (BE-155) unless the moderators keep it for a report on the org
// (BE-180). The audit record of the update says nothing either way: the org
// must not learn from its own trail that it was reported.
func (s *service) dropLogo(ctx context.Context, a authz.Actor, o, next Org) error {
	if s.d.LogoKeeper != nil && o.LogoFileID != nil && (next.LogoFileID == nil || *next.LogoFileID != *o.LogoFileID) {
		kept, err := s.d.LogoKeeper.KeepReplacedLogo(ctx, a, o.ID, *o.LogoFileID)
		if err != nil || kept {
			return err
		}
	}
	return files.DeleteReplaced(ctx, s.d.Files, a, o.LogoFileID, next.LogoFileID)
}

// applyPatch validates the org fields of p and returns the new row and the
// names of the changed fields (audit metadata: names only, no values).
func (s *service) applyPatch(ctx context.Context, a authz.Actor, o Org, p OrgPatch) (Org, []string, error) {
	// The patch-wide refusals come before any write (the logo attach).
	if p.companyFields() && o.Kind != KindCompany {
		return Org{}, nil, ErrCompanyFieldOnly
	}
	if err := p.keepsTaxIdentity(); err != nil {
		return Org{}, nil, err
	}
	next, changed := o, []string{}
	if p.Name != nil {
		n, err := cleanName("body.name", *p.Name)
		if err != nil {
			return Org{}, nil, err
		}
		next.Name, changed = n, append(changed, "name")
	}
	if p.Description != nil {
		d, err := cleanDescription("body.description", *p.Description)
		if err != nil {
			return Org{}, nil, err
		}
		next.Description, changed = d, append(changed, "description")
	}
	if p.WebsiteURL != nil {
		w, err := cleanWebsite("body.website_url", *p.WebsiteURL)
		if err != nil {
			return Org{}, nil, err
		}
		next.WebsiteURL, changed = w, append(changed, "website_url")
	}
	if p.City != nil {
		c, err := cleanLine("body.city", *p.City, maxCity)
		if err != nil {
			return Org{}, nil, err
		}
		next.City, changed = c, append(changed, "city")
	}
	switch {
	case p.Logo != nil:
		if err := s.attachLogo(ctx, a, o, *p.Logo); err != nil {
			return Org{}, nil, err
		}
		logo := *p.Logo
		next.LogoFileID, changed = &logo, append(changed, "logo_file_id")
	case p.ClearLogo:
		next.LogoFileID, changed = nil, append(changed, "logo_file_id")
	}
	return next, changed, nil
}

// keepsTaxIdentity refuses a patch that would clear the tax identifier or
// the tax office (Q-45: they are replaced, never cleared; a company from
// before BE-165 may lack them until it gives them). It runs before any
// write; patchCompany checks the values themselves.
func (p OrgPatch) keepsTaxIdentity() error {
	blank := func(s *string) bool { return s == nil || strings.TrimSpace(*s) == "" }
	clearID := p.taxID() && blank(p.TaxNo) && blank(p.TCKN)
	clearOffice := false
	if p.TaxOffice != nil {
		office, err := cleanTaxOffice(*p.TaxOffice)
		if err != nil {
			return err
		}
		clearOffice = office == nil
	}
	if clearID || clearOffice {
		return taxIDRequired(clearID, clearOffice)
	}
	return nil
}

// patchCompany writes the company fields of p. A new e-mail domain loses
// its verification; an editor who is a member of the company and whose
// account address is at the domain verifies it (BE-165: a platform
// admin's own address never does). review flags the new tax identifier for
// the platform admins (BE-206) unless a review is pending already; requested
// reports that this write flagged it. Another identifier ends a rejection of
// the previous one (BE-208: its reason no longer applies).
func (s *service) patchCompany(ctx context.Context, a authz.Actor, o Org, p OrgPatch, review bool) (changed []string,
	requested bool, err error) {
	c, err := s.companies().GetCompany(ctx, o.ID)
	if errors.Is(err, ErrNotFound) {
		if err := s.companies().InsertCompany(ctx, Company{OrgID: o.ID}); err != nil {
			return nil, false, err
		}
		c, err = s.companies().GetCompany(ctx, o.ID)
	}
	if err != nil {
		return nil, false, err
	}
	val := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	cf, err := cleanCompany(val(p.SectorCode), val(p.SizeBand), val(p.EmailDomain), val(p.HQCity), c.SectorCode, false)
	if err != nil {
		return nil, false, err
	}
	if cf.tax, err = cleanTaxID(val(p.TaxNo), val(p.TCKN)); err != nil {
		return nil, false, err
	}
	if cf.taxOffice, err = cleanTaxOffice(val(p.TaxOffice)); err != nil {
		return nil, false, err
	}
	if p.SectorCode != nil {
		c.SectorCode, changed = cf.sector, append(changed, "sector_code")
	}
	if p.SizeBand != nil {
		c.SizeBand, changed = cf.size, append(changed, "size_band")
	}
	if p.EmailDomain != nil {
		if !equalPtr(c.EmailDomain, cf.domain) {
			c.DomainVerifiedAt = nil // a new domain is not verified
		}
		c.EmailDomain, changed = cf.domain, append(changed, "email_domain")
		if c.EmailDomain != nil && c.DomainVerifiedAt == nil && a.MemberOf(o.ID) {
			ok, err := s.holdsAddressAt(ctx, a.UserID, *c.EmailDomain)
			if err != nil {
				return nil, false, err
			}
			if ok {
				now := s.now()
				c.DomainVerifiedAt, changed = &now, append(changed, "domain_verified_at")
			}
		}
	}
	if p.HQCity != nil {
		c.HQCity, changed = cf.hq, append(changed, "hq_city")
	}
	if p.taxID() {
		if cf.tax.replaces(c) {
			c.clearTaxIDRejection()
		}
		c.TaxIDKind, c.TaxNo, changed = cf.tax.kind, cf.tax.no, append(changed, "tax_id")
	}
	if review && c.TaxIDReviewRequestedAt == nil {
		now := s.now()
		c.TaxIDReviewRequestedAt, requested = &now, true
	}
	if p.TaxOffice != nil {
		c.TaxOffice, changed = cf.taxOffice, append(changed, "tax_office")
	}
	if _, err := s.companies().UpdateCompany(ctx, c); err != nil {
		return nil, false, err
	}
	return changed, requested, nil
}

func equalPtr(a, b *string) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

// attachLogo checks that fileID is an org_logo upload of this org (or of
// the caller) and attaches it to the org in the transaction (files k30:
// the upload was authorised for org_logo already). A logo kept for the
// moderators (BE-180) answers like a deleted one: to the org it is gone.
func (s *service) attachLogo(ctx context.Context, a authz.Actor, o Org, fileID uuid.UUID) error {
	if s.d.Files == nil {
		return problem.ErrUnavailable
	}
	bad := problem.Field("body.logo_file_id", "must be an org_logo upload of this organization")
	f, err := s.d.Files.Get(ctx, fileID)
	switch {
	case errors.Is(err, files.ErrNotFound):
		return bad
	case err != nil:
		return err
	}
	ownOrg := f.OrgID != nil && *f.OrgID == o.ID
	ownUpload := f.UploadedBy != nil && *f.UploadedBy == a.UserID
	if f.Purpose != files.PurposeOrgLogo || f.Retired || !ownOrg && !ownUpload {
		return bad
	}
	return s.d.Files.Attach(ctx, a, fileID, files.Owner{Module: logoOwner, EntityID: o.ID, Purpose: files.PurposeOrgLogo})
}

// orgAggType is the aggregate type of org.updated.
const orgAggType = "org"

// emitOrgUpdated writes org.updated (O) in the caller's transaction: the
// public profile of o changed (BE-106: the web revalidates its page).
// Nothing changed → no event.
func (s *service) emitOrgUpdated(ctx context.Context, o Org, fields []string) error {
	if len(fields) == 0 {
		return nil
	}
	return outbox.Emit(ctx, s.d.Outbox, domainevent.OrgUpdated{OrgID: o.ID, OrgKind: string(o.Kind), Fields: fields}, orgAggType, o.ID)
}

// openCommerce returns the closeOrg checks bound at call time.
func (s *service) openCommerce() []OpenCommerceCheck {
	if s.d.OpenCommerce == nil {
		return nil
	}
	return s.d.OpenCommerce()
}

// CloseOrg implements Service: authz (404/403) → reason → the party rule of
// a rejection (403) → re-authentication → in one transaction: status rules,
// the open-commerce checks, closed + closed_at, every open membership ended
// (org_closed), audit. Closing a pending_review org as platform staff
// rejects its registration (BE-144): the reason is kept (rejection_reason)
// and org.review_decided (rejected) tells the founder. The rejection decides
// the review adminVerifyOrg approves, so its party rule is the approval's
// (orgs.org.verify on the org, BE-212): a platform admin who is a member of
// the org is refused before the proof; its owner withdrawing it is no
// rejection. Since BE-214 the org surface's rule refuses such a member
// first (orgs.org.close: only the owner closes as a member, and the
// owner's close is no rejection), so the approval's check stays as a
// second line.
func (s *service) CloseOrg(ctx context.Context, a authz.Actor, id uuid.UUID, reason string, proof reauthProof) (_ OrgView, err error) {
	defer func() { err = s.recordRefusal(ctx, err) }()
	o, err := s.orgs().GetOrg(ctx, id)
	if err != nil {
		return OrgView{}, err
	}
	if err := can(ctx, a, authz.OrgsOrgClose, authz.OrgResource(o.ID, string(o.Kind), string(o.Status)), nil); err != nil {
		return OrgView{}, err
	}
	reason, err = cleanReason("body.reason", reason)
	if err != nil {
		return OrgView{}, err
	}
	if rejection(a, o) {
		meta := map[string]any{"review_outcome": domainevent.OrgReviewRejected}
		if err := s.canDecide(ctx, a, authz.OrgsOrgVerify, o, meta); err != nil {
			return OrgView{}, err
		}
	}
	proven, err := s.reauth(ctx, a, proof, reauthDenied(authz.OrgsOrgClose, o.ID, nil))
	if err != nil {
		return OrgView{}, err
	}
	hash, err := idempotency.Hash(struct {
		Op     string
		Org    uuid.UUID
		Reason string
	}{"close", id, reason})
	if err != nil {
		return OrgView{}, err
	}
	_, _, err = audit.DoProven(ctx, proven, s.d.Idempotency, hash, func(ctx context.Context) (uuid.UUID, error) {
		o, err := s.orgs().LockOrg(ctx, id)
		if err != nil {
			return uuid.Nil(), err
		}
		if o.Kind == KindPlatform {
			return uuid.Nil(), ErrInvalidState
		}
		if err := writable(a, o); err != nil {
			return uuid.Nil(), err
		}
		for _, check := range s.openCommerce() {
			open, err := check(ctx, o.ID)
			if err != nil {
				return uuid.Nil(), err
			}
			if open {
				return uuid.Nil(), ErrOpenCommerce
			}
		}
		now := s.now()
		rejected := rejection(a, o)
		o.Status, o.ClosedAt = StatusClosed, &now
		o.endSuspension()
		if rejected {
			o.RejectionReason = &reason // the founder's notice reads it (BE-144)
		}
		if _, err := s.orgs().UpdateOrg(ctx, o); err != nil {
			return uuid.Nil(), err
		}
		if err := s.emitOrgUpdated(ctx, o, []string{"status"}); err != nil {
			return uuid.Nil(), err
		}
		if rejected {
			if err := s.emitReviewDecided(ctx, o, domainevent.OrgReviewRejected); err != nil {
				return uuid.Nil(), err
			}
		}
		if err := s.endTaxIDRejection(ctx, o); err != nil { // nobody reads it any more (BE-208)
			return uuid.Nil(), err
		}
		gone, err := s.members().EndOpenMembers(ctx, o.ID, now, EndOrgClosed)
		if err != nil {
			return uuid.Nil(), err
		}
		// A sensitive club's ended memberships are deleted at once (02 §7.3).
		sens, err := s.sensitive(ctx, o.ID, o.Kind)
		if err != nil {
			return uuid.Nil(), err
		}
		for i := 0; sens && i < len(gone); i++ {
			if err := s.members().DeleteMember(ctx, o.ID, gone[i].ID); err != nil {
				return uuid.Nil(), err
			}
		}
		meta := map[string]any{"reauth": proven.Kind(), "ended_memberships": len(gone)}
		if rejected {
			meta["review_outcome"] = domainevent.OrgReviewRejected
		}
		if err := s.d.Audit.Log(ctx, auditEvent(a, authz.OrgsOrgClose, o.ID, reason, meta)); err != nil {
			return uuid.Nil(), err
		}
		for _, m := range gone {
			if m.Status == MemberActive {
				s.emitEnded(ctx, m, EndOrgClosed)
			}
		}
		return o.ID, nil
	})
	if err != nil {
		return OrgView{}, err
	}
	return s.reload(ctx, id)
}

// TransferOwnership implements Service: authz → re-authentication → in one
// transaction: the current owner's row and the target's company_admin row
// end (role_changed), the target gets a company_owner row and the former
// owner a company_admin row (02 §7.3: a role change keeps the history).
// Both users' sessions are closed after the commit (03 §2.2-6). A platform
// admin who is a member but not the owner is refused (BE-214), recorded with
// the target named (a self-transfer shows).
func (s *service) TransferOwnership(ctx context.Context, a authz.Actor, id, newOwner uuid.UUID, proof reauthProof) (_ OrgView, err error) {
	defer func() { err = s.recordRefusal(ctx, err) }()
	o, err := s.orgs().GetOrg(ctx, id)
	if err != nil {
		return OrgView{}, err
	}
	if err := can(ctx, a, authz.OrgsOwnershipTransfer, authz.OrgResource(o.ID, string(o.Kind), string(o.Status)),
		map[string]any{"new_owner_user_id": newOwner.String()}); err != nil {
		return OrgView{}, err
	}
	if newOwner == uuid.Nil() {
		return OrgView{}, problem.Field("body.new_owner_user_id", "is required")
	}
	proven, err := s.reauth(ctx, a, proof, reauthDenied(authz.OrgsOwnershipTransfer, o.ID, nil))
	if err != nil {
		return OrgView{}, err
	}
	hash, err := idempotency.Hash(struct {
		Op         string
		Org, Owner uuid.UUID
	}{"transfer", id, newOwner})
	if err != nil {
		return OrgView{}, err
	}
	_, _, err = audit.DoProven(ctx, proven, s.d.Idempotency, hash, func(ctx context.Context) (uuid.UUID, error) {
		o, err := s.orgs().LockOrg(ctx, id)
		if err != nil {
			return uuid.Nil(), err
		}
		if o.Kind != KindCompany {
			return uuid.Nil(), ErrInvalidState
		}
		if err := writable(a, o); err != nil {
			return uuid.Nil(), err
		}
		owner, err := s.members().LockOwner(ctx, o.ID)
		if errors.Is(err, ErrNotFound) {
			return uuid.Nil(), ErrNoOwner
		}
		if err != nil {
			return uuid.Nil(), err
		}
		if owner.UserID == newOwner {
			return uuid.Nil(), ErrTransferTarget
		}
		target, err := s.members().LockActiveMember(ctx, o.ID, newOwner)
		if errors.Is(err, ErrNotFound) || err == nil && target.Role != authz.MemberCompanyAdmin {
			return uuid.Nil(), ErrTransferTarget
		}
		if err != nil {
			return uuid.Nil(), err
		}
		now, by := s.now(), a.UserID
		var ended, started []Membership
		for _, m := range []Membership{owner, target} {
			e, err := s.members().EndMember(ctx, o.ID, m.ID, now, EndRoleChanged)
			if err != nil {
				return uuid.Nil(), err
			}
			ended = append(ended, e)
		}
		for _, r := range []struct {
			user uuid.UUID
			role authz.MemberRole
		}{{newOwner, ownerRole}, {owner.UserID, authz.MemberCompanyAdmin}} {
			m, err := s.members().InsertMember(ctx, Membership{
				ID: uuid.NewV7(), OrgID: o.ID, UserID: r.user, Role: r.role, Status: MemberActive, Source: SourceAdmin,
				JoinedAt: &now, ApprovedBy: &by,
			})
			if err != nil {
				return uuid.Nil(), err
			}
			started = append(started, m)
		}
		meta := map[string]any{
			"reauth": proven.Kind(), "previous_owner_user_id": owner.UserID.String(), "new_owner_user_id": newOwner.String(),
		}
		if err := s.d.Audit.Log(ctx, auditEvent(a, authz.OrgsOwnershipTransfer, o.ID, "", meta)); err != nil {
			return uuid.Nil(), err
		}
		for _, m := range ended {
			s.emitEnded(ctx, m, EndRoleChanged)
		}
		for _, m := range started {
			s.emitStarted(ctx, m)
		}
		s.revokeAfterCommit(ctx, newOwner)
		s.revokeAfterCommit(ctx, owner.UserID)
		return o.ID, nil
	})
	if err != nil {
		return OrgView{}, err
	}
	return s.reload(ctx, id)
}

// reload reads the org after a write and builds its view.
func (s *service) reload(ctx context.Context, id uuid.UUID) (OrgView, error) {
	o, err := s.orgs().GetOrg(ctx, id)
	if err != nil {
		return OrgView{}, err
	}
	return s.view(ctx, o)
}
