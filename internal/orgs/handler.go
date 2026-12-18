package orgs

import (
	"context"
	"net/http"
	"strconv"
	"uuid"

	"github.com/danielgtaylor/huma/v2"

	"koro/internal/authz"
	"koro/internal/consent"
	"koro/internal/identity"
	"koro/internal/platform/httpx/op"
	"koro/internal/platform/page"
	"koro/internal/platform/problem"
)

// Register adds the orgs operations (04 §2.2; BE-017's 11 and BE-019's 13,
// joinClub of 04 §2.3 included) to api. svc may be nil (`koro openapi`):
// handlers only touch it when called.
func Register(api huma.API, svc Service) {
	h := handler{svc: svc}

	op.Register(api, "orgs", huma.Operation{
		OperationID: "getOrg", Method: http.MethodGet, Path: "/orgs/{org_id}",
		Summary: "Get an organization's public profile",
		Description: "Active and suspended orgs are public; a pending_review or closed org is visible to its members and " +
			"platform staff only (others get 404). The ETag is the If-Match value of updateOrg.",
	}, op.Meta{Action: string(authz.OrgsOrgRead), Surface: op.SurfacePublic}, h.getOrg)

	op.Register(api, "orgs", huma.Operation{
		OperationID: "getOrgBySlug", Method: http.MethodGet, Path: "/orgs/by-slug/{slug}",
		Summary: "Get an organization's public profile by slug",
	}, op.Meta{Action: string(authz.OrgsOrgRead), Surface: op.SurfacePublic}, h.getOrgBySlug)

	op.Register(api, "orgs", huma.Operation{
		OperationID: "searchOrgs", Method: http.MethodGet, Path: "/orgs",
		Summary:     "Search organizations",
		Description: "Active and suspended orgs only. q matches name and description (full text) or part of the name.",
	}, op.Meta{Action: string(authz.OrgsOrgSearch), Surface: op.SurfacePublic, RateLimit: op.RateSearch}, h.searchOrgs)

	op.Register(api, "orgs", huma.Operation{
		OperationID: "listCompanies", Method: http.MethodGet, Path: "/companies",
		Summary: "List companies",
		Description: "The public company list (BE-120): active companies only — pending_review, suspended and closed " +
			"ones are left out, with q and city too (searchOrgs?kind=company also lists suspended ones). q matches name and " +
			"description (full text) or part of the name. sector_code keeps the companies of one sector of " +
			"listCompanySectors (422 for another code). sort=name for A-Z; default newest first.",
	}, op.Meta{Action: string(authz.OrgsOrgSearch), Surface: op.SurfacePublic}, h.listCompanies)

	op.Register(api, "orgs", huma.Operation{
		OperationID: "listCompanySectors", Method: http.MethodGet, Path: "/company-sectors",
		Summary: "List the company sectors",
		Description: "The sector catalog (BE-243) in display order, other last: the codes createCompany, updateOrg and " +
			"listCompanies take, with their Turkish and English names. The same for every caller and cacheable " +
			"(Cache-Control: public).",
	}, op.Meta{Action: string(authz.OrgsOrgSearch), Surface: op.SurfacePublic}, h.listCompanySectors)

	op.Register(api, "orgs", huma.Operation{
		OperationID: "createCompany", Method: http.MethodPost, Path: "/companies", DefaultStatus: http.StatusCreated,
		Summary: "Register a company",
		Description: "The company starts pending_review until a platform admin verifies it. The caller becomes its " +
			"company_owner; all of the caller's sessions are closed (role_change) so that the MFA policy of the role " +
			"applies at the next sign-in. The tax identity is required at registration: tax_no (VKN) or tckn (a sole " +
			"trader's, checked but never stored) with tax_office; missing → 422 orgs.tax_id_required (BE-165). The billing " +
			"party (title, address, MERSİS) is given later with the legal party (parties).",
	}, op.Meta{Action: string(authz.OrgsCompanyCreate), Surface: op.SurfaceSelf, Idempotency: op.IdempotencyOptional}, h.createCompany)

	op.Register(api, "orgs", huma.Operation{
		OperationID: "updateOrg", Method: http.MethodPatch, Path: "/orgs/{org_id}",
		Summary: "Update an organization's profile",
		Description: "If-Match with the ETag of getOrg is required: missing → 428, stale → 412. Company fields apply to " +
			"companies only. A suspended org cannot be changed by its members (403 orgs.org_suspended). Replacing the tax " +
			"identifier on file of a company past its review needs re-authentication (reauth; 403 " +
			"identity.reauth_required, identity.reauth_failed). When a member does it, the active company stays active " +
			"and the change waits for a platform admin (company.tax_id_review_requested_at; adminApproveTaxIdChange, " +
			"adminRejectTaxIdChange). Another identifier clears a rejection's company.tax_id_rejection_reason. The other " +
			"changes need no proof. " + asMemberNote,
	}, op.Meta{Action: string(authz.OrgsOrgUpdate), Surface: op.SurfaceOrg, Reauth: true}, h.updateOrg)

	op.Register(api, "orgs", huma.Operation{
		OperationID: "closeOrg", Method: http.MethodPost, Path: "/orgs/{org_id}/close",
		Summary: "Close an organization",
		Description: "Company owner or platform admin, with re-authentication. Open orders or payouts → 409 " +
			"orgs.open_commerce. Every membership ends (org_closed). Platform staff closing a pending_review org reject " +
			"its registration (its owner withdraws it): the reason is kept for the founder's notice. " +
			party("org", "the proof", "a rejection") + " " + asMemberNote,
	}, op.Meta{Action: string(authz.OrgsOrgClose), Surface: op.SurfaceOrg, Reauth: true, RateLimit: op.RateReauth,
		Idempotency: op.IdempotencyOptional}, h.closeOrg)

	op.Register(api, "orgs", huma.Operation{
		OperationID: "transferOrgOwnership", Method: http.MethodPost, Path: "/orgs/{org_id}/ownership-transfer",
		Summary: "Transfer company ownership",
		Description: "The new owner must be an active company_admin of the company (422 orgs.transfer_target_invalid). " +
			"The former owner stays as company_admin; both users' sessions are closed. " + asMemberNote,
	}, op.Meta{Action: string(authz.OrgsOwnershipTransfer), Surface: op.SurfaceOrg, Reauth: true, RateLimit: op.RateReauth,
		Idempotency: op.IdempotencyOptional}, h.transfer)

	op.Register(api, "orgs", huma.Operation{
		OperationID: "adminListOrgs", Method: http.MethodGet, Path: "/admin/orgs",
		Summary: "List organizations (platform staff)",
		Description: "tax_id_review=true lists the companies whose new tax identifier waits for a platform admin's " +
			"decision (any status but closed; company.tax_id_review_requested_at).",
	}, op.Meta{Action: string(authz.OrgsOrgListAdmin), Surface: op.SurfaceAdmin}, h.adminList)

	op.Register(api, "orgs", huma.Operation{
		OperationID: "adminVerifyOrg", Method: http.MethodPost, Path: "/admin/orgs/{org_id}/verify",
		Summary: "Verify an organization",
		Description: "pending_review → active; another status is 409 orgs.invalid_state. " +
			party("org", "the status", ""),
	}, op.Meta{Action: string(authz.OrgsOrgVerify), Surface: op.SurfaceAdmin, Idempotency: op.IdempotencyOptional}, h.adminVerify)

	op.Register(api, "orgs", huma.Operation{
		OperationID: "adminSuspendOrg", Method: http.MethodPost, Path: "/admin/orgs/{org_id}/suspend",
		Summary: "Suspend an organization",
		Description: "active → suspended, with re-authentication. The org's admins are told in-app and by e-mail. reason is " +
			"the internal note: audit record only, never shown to the org. org_reason is written for the org: its admins " +
			"read it in the e-mail and on the org (suspension_reason) while the suspension lasts; without it they are " +
			"told of the suspension without a reason. Write no personal data in org_reason. " + party("org", "the proof and the status", ""),
	}, op.Meta{Action: string(authz.OrgsOrgSuspend), Surface: op.SurfaceAdmin, Reauth: true, RateLimit: op.RateReauth,
		Idempotency: op.IdempotencyOptional}, h.adminSuspend)

	op.Register(api, "orgs", huma.Operation{
		OperationID: "adminReactivateOrg", Method: http.MethodPost, Path: "/admin/orgs/{org_id}/reactivate",
		Summary: "Reactivate a suspended organization",
		Description: "suspended → active, with re-authentication. A company's tax identifier rejection " +
			"(company.tax_id_rejection_reason) and suspension_reason end with the suspension. The org's admins are told " +
			"in-app and by e-mail, without the reason (audit record only). " + party("org", "the proof and the status", ""),
	}, op.Meta{Action: string(authz.OrgsOrgSuspend), Surface: op.SurfaceAdmin, Reauth: true, RateLimit: op.RateReauth,
		Idempotency: op.IdempotencyOptional}, h.adminReactivate)

	op.Register(api, "orgs", huma.Operation{
		OperationID: "adminApproveTaxIdChange", Method: http.MethodPost, Path: "/admin/orgs/{org_id}/tax-id-change/approve",
		Summary: "Approve a company's new tax identifier",
		Description: "The company's pending tax identifier review ends; its status and verification stay. If-Match with " +
			"the ETag of getOrg is required (missing → 428; stale → 412: the identifier changed since it was read). No " +
			"pending review (or a closed org) → 409 orgs.invalid_state. The company's admins are told in-app. " + taxIDParty,
	}, op.Meta{Action: string(authz.OrgsOrgVerify), Surface: op.SurfaceAdmin, Idempotency: op.IdempotencyOptional},
		h.adminApproveTaxID)

	op.Register(api, "orgs", huma.Operation{
		OperationID: "adminRejectTaxIdChange", Method: http.MethodPost, Path: "/admin/orgs/{org_id}/tax-id-change/reject",
		Summary: "Reject a company's new tax identifier",
		Description: "With re-authentication and a reason. The reason is shown to the company: its editors read it on " +
			"the org (company.tax_id_rejection_reason, never on the public profile) and in the rejection e-mail; write no " +
			"personal data in it. The pending review ends and an active company is suspended (a suspended one stays so); " +
			"the company's admins are told in-app and by e-mail. A platform admin can then correct the identifier " +
			"(updateOrg) and reactivate it; either clears the reason. If-Match with the ETag of getOrg is required " +
			"(428/412). No pending review (or a closed org) → 409 orgs.invalid_state. " + taxIDParty,
	}, op.Meta{Action: string(authz.OrgsOrgSuspend), Surface: op.SurfaceAdmin, Reauth: true, RateLimit: op.RateReauth,
		Idempotency: op.IdempotencyOptional}, h.adminRejectTaxID)

	registerMembers(api, h)
}

// party describes the party rule of a staff decision on an org (BE-208,
// BE-212) for the operation descriptions: who is refused, what the refusal
// comes before and, when the operation decides more than one thing, which
// decision it binds ("" for all).
func party(subject, before, decision string) string {
	on := ""
	if decision != "" {
		on = " in " + decision
	}
	return "A platform admin who is a member of the " + subject + " (any role) is a party" + on + ": 403 forbidden, " +
		"checked before " + before + " (another platform admin decides)."
}

// asMemberNote is the org surface's party rule (BE-214, Q-69) in an
// operation's description.
const asMemberNote = "Platform staff who are members of the org (any role; the platform org aside) act here with the " +
	"membership only: no platform role's right and no exemption from the suspension (403 forbidden, " +
	"orgs.org_suspended), checked before any proof; a company_admin who is a platform admin neither transfers the " +
	"ownership nor closes the company."

// taxIDParty is the party rule of the tax identifier decisions (BE-208).
var taxIDParty = party("company", "the review, If-Match and the proof", "")

type handler struct{ svc Service }

func proofOf(r *consent.ReauthDTO) identity.ReauthProof {
	if r == nil {
		return identity.ReauthProof{}
	}
	return identity.ReauthProof{Password: r.Password, TOTPCode: r.TOTPCode}
}

// OrgPath is the org_id path parameter (exported: huma reads the fields
// of an embedded struct only when its type is exported). A malformed ID
// becomes the nil UUID, which no org has: it answers like a missing org (404), after the admin
// surface's 403 for callers without a platform role (03 §7.2).
type OrgPath struct {
	OrgID string `path:"org_id" doc:"Organization ID"`
}

func (in OrgPath) id() uuid.UUID {
	id, err := uuid.Parse(in.OrgID)
	if err != nil {
		return uuid.Nil()
	}
	return id
}

type publicOutput struct {
	ETag string `header:"ETag"`
	Body OrgPublicDTO
}

type orgOutput struct {
	ETag string `header:"ETag"`
	Body OrgDTO
}

func orgOut(v OrgView) *orgOutput { return &orgOutput{ETag: v.ETag, Body: toOrgDTO(v)} }

// ---- getOrg / getOrgBySlug

func (h handler) getOrg(ctx context.Context, in *OrgPath) (*publicOutput, error) {
	v, err := h.svc.GetOrg(ctx, authz.ActorOrAnonymous(ctx), in.id())
	if err != nil {
		return nil, err
	}
	return &publicOutput{ETag: v.ETag, Body: toPublicDTO(v)}, nil
}

type slugInput struct {
	Slug string `path:"slug" maxLength:"80" doc:"Organization slug"`
}

func (h handler) getOrgBySlug(ctx context.Context, in *slugInput) (*publicOutput, error) {
	v, err := h.svc.GetOrgBySlug(ctx, authz.ActorOrAnonymous(ctx), in.Slug)
	if err != nil {
		return nil, err
	}
	return &publicOutput{ETag: v.ETag, Body: toPublicDTO(v)}, nil
}

// ---- searchOrgs / adminListOrgs

type searchInput struct {
	page.Params
	Q            string `query:"q" maxLength:"100" doc:"Free text, 2-100 characters"`
	Kind         string `query:"kind" enum:"platform,university,club,company"`
	UniversityID string `query:"university_id" format:"uuid" doc:"The university's own org and its clubs"`
	City         string `query:"city" maxLength:"60"`
	Sort         string `query:"sort" enum:"name" doc:"name (A-Z); default newest first"`
}

type searchOutput struct {
	Body OrgCardList
}

// cursorOf decodes a cursor of sort with the request's filter fingerprint.
func cursorOf(raw, sort, fp string) (*ListAfter, error) {
	n := 1
	if sort == SortName {
		n = 2
	}
	c, err := page.Decode(raw, sort, fp, n)
	if err != nil || c == nil {
		return nil, err
	}
	id, err := c.UUID(n - 1)
	if err != nil {
		return nil, err
	}
	a := &ListAfter{ID: id}
	if sort == SortName {
		a.Name = c.Vals[0]
	}
	return a, nil
}

func nextCursor(p OrgPage, fp string) string {
	if p.Next == nil {
		return ""
	}
	if p.Sort == SortName {
		return page.Next(SortName, fp, p.Next.Name, page.UUIDVal(p.Next.ID))
	}
	return page.Next(SortNewest, fp, page.UUIDVal(p.Next.ID))
}

func (h handler) searchOrgs(ctx context.Context, in *searchInput) (*searchOutput, error) {
	q := SearchQuery{Q: in.Q, Kind: Kind(in.Kind), City: in.City, Sort: sortOf(in.Sort), Limit: in.Limit}
	if in.UniversityID != "" {
		u, err := uuid.Parse(in.UniversityID)
		if err != nil {
			return nil, problem.Field("query.university_id", "must be a UUID")
		}
		q.UniversityID = &u
	}
	fp := page.Fingerprint("searchOrgs", in.Q, in.Kind, in.UniversityID, in.City)
	after, err := cursorOf(in.Cursor, q.Sort, fp)
	if err != nil {
		return nil, err
	}
	q.After = after
	p, err := h.svc.SearchOrgs(ctx, authz.ActorOrAnonymous(ctx), q)
	if err != nil {
		return nil, err
	}
	out := &searchOutput{Body: OrgCardList{Items: make([]OrgCardDTO, len(p.Items))}}
	for i, v := range p.Items {
		out.Body.Items[i] = toCardDTO(v)
	}
	out.Body.NextCursor = nextCursor(p, fp)
	return out, nil
}

type listCompaniesInput struct {
	page.Params
	Q      string `query:"q" maxLength:"100" doc:"Free text, 2-100 characters"`
	City   string `query:"city" maxLength:"60"`
	Sector string `query:"sector_code" maxLength:"40" doc:"Only the companies of this sector (a code of listCompanySectors)"`
	Sort   string `query:"sort" enum:"name" doc:"name (A-Z); default newest first"`
}

func (h handler) listCompanies(ctx context.Context, in *listCompaniesInput) (*searchOutput, error) {
	q := CompanyListQuery{Q: in.Q, City: in.City, Sector: in.Sector, Sort: sortOf(in.Sort), Limit: in.Limit}
	filter := []string{"listCompanies", in.Q, in.City}
	if in.Sector != "" { // a cursor without the filter keeps its fingerprint
		filter = append(filter, in.Sector)
	}
	fp := page.Fingerprint(filter...)
	after, err := cursorOf(in.Cursor, q.Sort, fp)
	if err != nil {
		return nil, err
	}
	q.After = after
	p, err := h.svc.ListCompanies(ctx, authz.ActorOrAnonymous(ctx), q)
	if err != nil {
		return nil, err
	}
	out := &searchOutput{Body: OrgCardList{Items: make([]OrgCardDTO, len(p.Items))}}
	for i, v := range p.Items {
		out.Body.Items[i] = toCardDTO(v)
	}
	out.Body.NextCursor = nextCursor(p, fp)
	return out, nil
}

// sectorsCache is the Cache-Control of listCompanySectors, the exception to
// the API's no-store: the catalog is code, changes with a release only and
// carries nothing of the caller.
const sectorsCache = "public, max-age=3600"

type sectorsOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         CompanySectorList
}

func (h handler) listCompanySectors(ctx context.Context, _ *struct{}) (*sectorsOutput, error) {
	all, err := h.svc.CompanySectors(ctx, authz.ActorOrAnonymous(ctx))
	if err != nil {
		return nil, err
	}
	out := &sectorsOutput{CacheControl: sectorsCache, Body: CompanySectorList{Items: make([]CompanySectorDTO, len(all))}}
	for i, s := range all {
		out.Body.Items[i] = CompanySectorDTO(s)
	}
	return out, nil
}

type adminListInput struct {
	page.Params
	Kind        string `query:"kind" enum:"platform,university,club,company,ngo"`
	Status      string `query:"status" enum:"pending_review,active,suspended,closed"`
	Q           string `query:"q" maxLength:"100"`
	TaxIDReview bool   `query:"tax_id_review" doc:"true: only the companies whose new tax identifier waits for a decision (BE-206)"`
}

type adminListOutput struct {
	Body AdminOrgList
}

func (h handler) adminList(ctx context.Context, in *adminListInput) (*adminListOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	fp := page.Fingerprint("adminListOrgs", in.Kind, in.Status, in.Q, strconv.FormatBool(in.TaxIDReview))
	after, err := cursorOf(in.Cursor, SortNewest, fp)
	if err != nil {
		return nil, err
	}
	p, err := h.svc.AdminListOrgs(ctx, a, AdminQuery{Kind: Kind(in.Kind), Status: Status(in.Status), Q: in.Q,
		TaxIDReview: in.TaxIDReview, Limit: in.Limit, After: after})
	if err != nil {
		return nil, err
	}
	out := &adminListOutput{Body: AdminOrgList{Items: make([]AdminOrgDTO, len(p.Items))}}
	for i, v := range p.Items {
		out.Body.Items[i] = toAdminDTO(v)
	}
	out.Body.NextCursor = nextCursor(p, fp)
	return out, nil
}

// ---- createCompany

type createCompanyInput struct {
	Body struct {
		Name        string `json:"name" minLength:"2" maxLength:"200"`
		Slug        string `json:"slug,omitempty" maxLength:"80" doc:"Derived from the name when omitted"`
		SectorCode  string `json:"sector_code" minLength:"2" maxLength:"40" doc:"A code of listCompanySectors (422 otherwise)"`
		SizeBand    string `json:"size_band" enum:"1-10,11-50,51-200,201-1000,1000+"`
		WebsiteURL  string `json:"website_url,omitempty" maxLength:"2048" doc:"https:// only"`
		EmailDomain string `json:"email_domain,omitempty" maxLength:"253" doc:"The company's own e-mail domain (no free e-mail provider); verified at once when the caller's account address is at it, otherwise the reviewer is warned"`
		HQCity      string `json:"hq_city,omitempty" maxLength:"60"`
		TaxNo       string `json:"tax_no,omitempty" maxLength:"20" doc:"Vergi kimlik numarası (10 digits with its check digit; spaces, dots and hyphens are ignored). This or tckn is required (422 orgs.tax_id_required)."`
		TCKN        string `json:"tckn,omitempty" maxLength:"20" doc:"A sole trader's T.C. kimlik numarası instead of tax_no (11 digits with its check digits). Checked, never stored or returned."`
		TaxOffice   string `json:"tax_office,omitempty" maxLength:"100" doc:"Vergi dairesi; required, checked by the service so the error is coded (422 orgs.tax_id_required)"`
	}
}

func (h handler) createCompany(ctx context.Context, in *createCompanyInput) (*orgOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	b := in.Body
	v, err := h.svc.CreateCompany(ctx, a, CompanyInput{
		Name: b.Name, Slug: b.Slug, SectorCode: b.SectorCode, SizeBand: b.SizeBand, WebsiteURL: b.WebsiteURL,
		EmailDomain: b.EmailDomain, HQCity: b.HQCity, TaxNo: b.TaxNo, TCKN: b.TCKN, TaxOffice: b.TaxOffice,
	})
	if err != nil {
		return nil, err
	}
	return orgOut(v), nil
}

// ---- updateOrg

type updateOrgInput struct {
	OrgPath
	IfMatch string `header:"If-Match" doc:"ETag of getOrg (required: missing → 428, stale → 412)"`
	Body    struct {
		Name        *string            `json:"name,omitempty" minLength:"2" maxLength:"200"`
		Description *string            `json:"description,omitempty" maxLength:"5000" doc:"Empty string clears it"`
		LogoFileID  *string            `json:"logo_file_id,omitempty" doc:"An org_logo upload (createUpload); empty string removes the logo"`
		WebsiteURL  *string            `json:"website_url,omitempty" maxLength:"2048" doc:"https:// only; empty string clears it"`
		City        *string            `json:"city,omitempty" maxLength:"60" doc:"Empty string clears it"`
		SectorCode  *string            `json:"sector_code,omitempty" maxLength:"40" doc:"Companies only: a code of listCompanySectors (422 otherwise); the code the company already holds is taken back as it is, even when it is not in the catalog"`
		SizeBand    *string            `json:"size_band,omitempty" maxLength:"10" doc:"Companies only: 1-10, 11-50, 51-200, 201-1000, 1000+"`
		EmailDomain *string            `json:"email_domain,omitempty" maxLength:"253" doc:"Companies only; no free e-mail provider. A change resets its verification; a member whose account address is at the domain verifies it."`
		HQCity      *string            `json:"hq_city,omitempty" maxLength:"60" doc:"Companies only; empty string clears it"`
		TaxNo       *string            `json:"tax_no,omitempty" maxLength:"20" doc:"Companies only: a VKN replaces the tax identifier on file; it cannot be cleared (empty string: 422 orgs.tax_id_required)"`
		TCKN        *string            `json:"tckn,omitempty" maxLength:"20" doc:"Companies only: a sole trader's TCKN replaces the tax identifier on file (checked, never stored or returned)"`
		TaxOffice   *string            `json:"tax_office,omitempty" maxLength:"100" doc:"Companies only; cannot be cleared (422 orgs.tax_id_required)"`
		Reauth      *consent.ReauthDTO `json:"reauth,omitempty" doc:"Re-authentication proof (03 §6.2): only for a new tax identifier of a company past its review"`
	}
}

func (h handler) updateOrg(ctx context.Context, in *updateOrgInput) (*orgOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	id := in.id()
	b := in.Body
	p := OrgPatch{
		Name: b.Name, Description: b.Description, WebsiteURL: b.WebsiteURL, City: b.City,
		SectorCode: b.SectorCode, SizeBand: b.SizeBand, EmailDomain: b.EmailDomain, HQCity: b.HQCity,
		TaxNo: b.TaxNo, TCKN: b.TCKN, TaxOffice: b.TaxOffice, Proof: proofOf(b.Reauth),
	}
	if b.LogoFileID != nil {
		if *b.LogoFileID == "" {
			p.ClearLogo = true
		} else {
			f, err := uuid.Parse(*b.LogoFileID)
			if err != nil {
				return nil, problem.Field("body.logo_file_id", "must be a UUID")
			}
			p.Logo = &f
		}
	}
	v, err := h.svc.UpdateOrg(ctx, a, id, in.IfMatch, p)
	if err != nil {
		return nil, err
	}
	return orgOut(v), nil
}

// ---- closeOrg / transferOrgOwnership

type reasonReauthInput struct {
	OrgPath
	Body struct {
		Reason string             `json:"reason" minLength:"3" maxLength:"500"`
		Reauth *consent.ReauthDTO `json:"reauth,omitempty" doc:"Re-authentication proof (03 §6.2)"`
	}
}

func (h handler) closeOrg(ctx context.Context, in *reasonReauthInput) (*orgOutput, error) {
	return h.reasonReauth(ctx, in, h.svc.CloseOrg)
}

type suspendInput struct {
	OrgPath
	Body struct {
		Reason    string             `json:"reason" minLength:"3" maxLength:"500" doc:"Internal note for the audit record; never shown to the org"`
		OrgReason string             `json:"org_reason,omitempty" minLength:"3" maxLength:"500" doc:"The reason the org's admins read (e-mail and panel): shown to the org, so no personal data and no internal information. Without it they are told of the suspension without a reason"`
		Reauth    *consent.ReauthDTO `json:"reauth,omitempty" doc:"Re-authentication proof (03 §6.2)"`
	}
}

func (h handler) adminSuspend(ctx context.Context, in *suspendInput) (*orgOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	v, err := h.svc.AdminSuspendOrg(ctx, a, in.id(), Suspension{Reason: in.Body.Reason, OrgReason: in.Body.OrgReason},
		proofOf(in.Body.Reauth))
	if err != nil {
		return nil, err
	}
	return orgOut(v), nil
}

func (h handler) adminReactivate(ctx context.Context, in *reasonReauthInput) (*orgOutput, error) {
	return h.reasonReauth(ctx, in, h.svc.AdminReactivateOrg)
}

func (h handler) reasonReauth(ctx context.Context, in *reasonReauthInput,
	fn func(context.Context, authz.Actor, uuid.UUID, string, identity.ReauthProof) (OrgView, error)) (*orgOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	id := in.id()
	v, err := fn(ctx, a, id, in.Body.Reason, proofOf(in.Body.Reauth))
	if err != nil {
		return nil, err
	}
	return orgOut(v), nil
}

type transferInput struct {
	OrgPath
	Body struct {
		NewOwnerUserID string             `json:"new_owner_user_id" format:"uuid" doc:"An active company_admin of the company"`
		Reauth         *consent.ReauthDTO `json:"reauth,omitempty" doc:"Re-authentication proof (03 §6.2)"`
	}
}

func (h handler) transfer(ctx context.Context, in *transferInput) (*orgOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	id := in.id()
	owner, err := uuid.Parse(in.Body.NewOwnerUserID)
	if err != nil {
		return nil, problem.Field("body.new_owner_user_id", "must be a UUID")
	}
	v, err := h.svc.TransferOwnership(ctx, a, id, owner, proofOf(in.Body.Reauth))
	if err != nil {
		return nil, err
	}
	return orgOut(v), nil
}

// ---- adminVerifyOrg

type verifyInput struct {
	OrgPath
	Body *struct {
		Note string `json:"note,omitempty" maxLength:"500" doc:"Internal note (audited)"`
	}
}

func (h handler) adminVerify(ctx context.Context, in *verifyInput) (*orgOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	id := in.id()
	var note string
	if in.Body != nil {
		note = in.Body.Note
	}
	v, err := h.svc.AdminVerifyOrg(ctx, a, id, note)
	if err != nil {
		return nil, err
	}
	return orgOut(v), nil
}

// ---- adminApproveTaxIdChange / adminRejectTaxIdChange (BE-206)

type taxIDApproveInput struct {
	OrgPath
	IfMatch string `header:"If-Match" doc:"ETag of getOrg (required: missing → 428, stale → 412)"`
	Body    *struct {
		Note string `json:"note,omitempty" maxLength:"500" doc:"Internal note (audited)"`
	}
}

func (h handler) adminApproveTaxID(ctx context.Context, in *taxIDApproveInput) (*orgOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	var note string
	if in.Body != nil {
		note = in.Body.Note
	}
	v, err := h.svc.AdminApproveTaxIDChange(ctx, a, in.id(), in.IfMatch, note)
	if err != nil {
		return nil, err
	}
	return orgOut(v), nil
}

type taxIDRejectInput struct {
	OrgPath
	IfMatch string `header:"If-Match" doc:"ETag of getOrg (required: missing → 428, stale → 412)"`
	Body    struct {
		Reason string             `json:"reason" minLength:"3" maxLength:"500" doc:"Why the identifier is rejected (audited and shown to the company's editors and in its e-mail; no personal data)"`
		Reauth *consent.ReauthDTO `json:"reauth,omitempty" doc:"Re-authentication proof (03 §6.2)"`
	}
}

func (h handler) adminRejectTaxID(ctx context.Context, in *taxIDRejectInput) (*orgOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	v, err := h.svc.AdminRejectTaxIDChange(ctx, a, in.id(), in.IfMatch, in.Body.Reason, proofOf(in.Body.Reauth))
	if err != nil {
		return nil, err
	}
	return orgOut(v), nil
}
