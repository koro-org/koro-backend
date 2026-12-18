package orgs

import (
	"context"
	"errors"
	"log/slog"
	"time"
	"unicode/utf8"
	"uuid"

	"koro/internal/authz"
	"koro/internal/files"
	"koro/internal/platform/httpx"
	"koro/internal/platform/page"
	"koro/internal/platform/problem"
	"koro/internal/platform/textx"
)

// logoTTL is the lifetime of a logo_url (04 §1.11: signed URLs ≤ 5 min).
const logoTTL = 5 * time.Minute

// CompanyListQuery narrows listCompanies (BE-120, BE-184): free text and
// city as searchOrgs, sort name or newest first, keyset pages.
type CompanyListQuery struct {
	Q    string
	City string
	// Sector keeps the companies of one catalog sector (BE-243).
	Sector string
	Sort   string // SortNewest (default) or SortName
	Limit  int
	After  *ListAfter
}

// SearchQuery narrows searchOrgs (04 §2.2: q, kind, university_id, city,
// sort name).
type SearchQuery struct {
	Q            string
	Kind         Kind
	UniversityID *uuid.UUID
	City         string
	Sort         string // SortNewest (default) or SortName
	Limit        int
	After        *ListAfter
}

// AdminQuery narrows adminListOrgs (04 §2.2: kind, status, q;
// tax_id_review, BE-206).
type AdminQuery struct {
	Kind   Kind
	Status Status
	Q      string
	// TaxIDReview keeps the companies whose new tax identifier waits for a
	// decision (BE-206).
	TaxIDReview bool
	Limit       int
	After       *ListAfter
}

// OrgPage is a page of orgs (views without a company profile or ETag).
// Next is the keyset position of the next page (nil: last page).
type OrgPage struct {
	Items []OrgView
	Next  *ListAfter
	Sort  string
}

// Get implements OrgDirectory.
func (s *service) Get(ctx context.Context, orgID uuid.UUID) (OrgSummary, error) {
	o, err := s.orgs().GetOrg(ctx, orgID)
	if err != nil {
		return OrgSummary{}, err
	}
	return o.Summary(), nil
}

// ReportedProfile implements OrgProfiles.
func (s *service) ReportedProfile(ctx context.Context, orgID uuid.UUID) (Profile, error) {
	o, err := s.orgs().ShareLockOrg(ctx, orgID)
	if err != nil {
		return Profile{}, err
	}
	return Profile{Kind: o.Kind, Name: o.Name, Description: o.Description, WebsiteURL: o.WebsiteURL, LogoFileID: o.LogoFileID}, nil
}

// GetMany implements OrgDirectory.
func (s *service) GetMany(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]OrgSummary, error) {
	rows, err := s.orgs().GetOrgs(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]OrgSummary, len(rows))
	for _, o := range rows {
		out[o.ID] = o.Summary()
	}
	return out, nil
}

// PublicLogoURLs implements OrgLogos: one batch read of the orgs, then
// logoPublicURL (the BE-120 rule) for each org with a logo.
func (s *service) PublicLogoURLs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	out := map[uuid.UUID]string{}
	if len(ids) == 0 || s.d.Files == nil {
		return out, nil
	}
	rows, err := s.orgs().GetOrgs(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, o := range rows {
		if u := s.logoPublicURL(ctx, o); u != "" {
			out[o.ID] = u
		}
	}
	return out, nil
}

// OrgCards implements OrgLogos: one read of the orgs, one of their logos.
// A logo that cannot be read never fails the list.
func (s *service) OrgCards(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]OrgCard, error) {
	out := make(map[uuid.UUID]OrgCard, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.orgs().GetOrgs(ctx, ids)
	if err != nil {
		return nil, err
	}
	var logos []uuid.UUID
	for _, o := range rows {
		if o.LogoFileID != nil {
			logos = append(logos, *o.LogoFileID)
		}
	}
	var signed map[uuid.UUID]files.Download
	if s.d.Files != nil && len(logos) > 0 {
		if signed, err = s.d.Files.PresignGetMany(ctx, logos, logoTTL); err != nil {
			s.d.Log.LogAttrs(ctx, slog.LevelWarn, "org logo URLs not signed", slog.Int("logos", len(logos)),
				slog.String("err", err.Error()))
		}
	}
	for _, o := range rows {
		c := OrgCard{OrgSummary: o.Summary()}
		if o.LogoFileID != nil {
			c.LogoURL = signed[*o.LogoFileID].URL
		}
		out[o.ID] = c
	}
	return out, nil
}

// GetOrg implements Service.
func (s *service) GetOrg(ctx context.Context, a authz.Actor, id uuid.UUID) (OrgView, error) {
	o, err := s.orgs().GetOrg(ctx, id)
	if err != nil {
		return OrgView{}, err
	}
	return s.readable(ctx, a, o)
}

// GetOrgBySlug implements Service.
func (s *service) GetOrgBySlug(ctx context.Context, a authz.Actor, slug string) (OrgView, error) {
	o, err := s.orgs().GetOrgBySlug(ctx, slug)
	if err != nil {
		return OrgView{}, err
	}
	return s.readable(ctx, a, o)
}

// readable authorises the public profile read (03 §3.6: pending_review
// and closed orgs only for members and staff) and builds the view.
func (s *service) readable(ctx context.Context, a authz.Actor, o Org) (OrgView, error) {
	r := authz.OrgResource(o.ID, string(o.Kind), string(o.Status))
	if err := authz.Can(ctx, a, authz.OrgsOrgRead, r); err != nil {
		return OrgView{}, err
	}
	v, err := s.view(ctx, o)
	if err != nil {
		return OrgView{}, err
	}
	// A company's editors also read its e-mail domain (the updateOrg form,
	// BE-127). Only a member or a platform admin is asked, so a public read
	// never takes the deny path.
	if o.Kind == KindCompany && (a.MemberOf(o.ID) || a.HasPlatformRole(authz.PlatformAdmin)) {
		v.Manage = authz.Can(ctx, a, authz.OrgsOrgUpdate, r) == nil
		v.FullTaxNo = v.Manage && fullTaxNo(a, o.ID)
	} else if readsSuspension(a, o) { // the other kinds' editors read why it is suspended (BE-252)
		v.Manage = authz.Can(ctx, a, authz.OrgsOrgUpdate, r) == nil
	}
	return v, nil
}

// fullTaxNo reports whether a reads the VKN of the company orgID unmasked:
// platform admins, who verify the application (BE-165; 06 H-60 masks it for
// the org roles), unless they are a member of it (BE-214: a member reads as
// a member).
func fullTaxNo(a authz.Actor, orgID uuid.UUID) bool {
	return authz.ActsAsStaff(a, orgID, authz.PlatformAdmin)
}

// view loads the company profile and the logo URLs of o.
func (s *service) view(ctx context.Context, o Org) (OrgView, error) {
	v := OrgView{Org: o, ETag: httpx.ETag(o.UpdatedAt), LogoURL: s.logoURL(ctx, o), LogoPublicURL: s.logoPublicURL(ctx, o)}
	if o.Kind == KindCompany {
		c, err := s.companies().GetCompany(ctx, o.ID)
		switch {
		case err == nil:
			v.Company = &c
		case !errors.Is(err, ErrNotFound): // a company org without a profile row shows none
			return OrgView{}, err
		}
	}
	return v, nil
}

// logoURL returns a short-lived URL of the logo, or "" (no logo, files not
// wired, scan not clean): a missing logo never fails a read.
func (s *service) logoURL(ctx context.Context, o Org) string {
	if o.LogoFileID == nil || s.d.Files == nil {
		return ""
	}
	dl, err := s.d.Files.PresignGet(ctx, *o.LogoFileID, logoTTL)
	if err != nil {
		if !errors.Is(err, files.ErrNotClean) && !errors.Is(err, files.ErrNotFound) {
			s.d.Log.LogAttrs(ctx, slog.LevelWarn, "org logo URL not signed",
				slog.String("org_id", o.ID.String()), slog.String("err", err.Error()))
		}
		return ""
	}
	return dl.URL
}

// logoPublicURL returns the permanent public URL of the logo (BE-120), or
// "": only an active org shows one (pending_review and closed are not
// public, a suspended org may be suspended for its content), and never a
// sensitive club (its images stay behind short-lived URLs; an unknown club
// or a missing directory counts as sensitive). files decides whether the
// image itself is cleared and copied.
func (s *service) logoPublicURL(ctx context.Context, o Org) string {
	if o.LogoFileID == nil || s.d.Files == nil || o.Status != StatusActive {
		return ""
	}
	if o.Kind == KindClub {
		if s.d.Clubs == nil {
			return ""
		}
		c, found, err := s.d.Clubs(ctx, o.ID)
		if err != nil || !found || c.Sensitive {
			if err != nil {
				s.d.Log.LogAttrs(ctx, slog.LevelWarn, "club facts not read: no public logo",
					slog.String("org_id", o.ID.String()), slog.String("err", err.Error()))
			}
			return ""
		}
	}
	u, err := s.d.Files.PublicURL(ctx, *o.LogoFileID)
	if err != nil {
		if !errors.Is(err, files.ErrNotClean) && !errors.Is(err, files.ErrNotFound) && !errors.Is(err, files.ErrRejected) {
			s.d.Log.LogAttrs(ctx, slog.LevelWarn, "org logo public URL not read",
				slog.String("org_id", o.ID.String()), slog.String("err", err.Error()))
		}
		return ""
	}
	return u
}

// cleanQuery normalises a free-text query (04 §1.7: 2–100 characters).
func cleanQuery(loc, q string) (string, error) {
	if q == "" {
		return "", nil
	}
	n, err := textx.NormalizeText(q)
	if err != nil {
		return "", problem.Field(loc, "contains control or bidi characters")
	}
	if c := utf8.RuneCountInString(n); c < 2 || c > 100 {
		return "", problem.Field(loc, "must be 2-100 characters")
	}
	return n, nil
}

// cleanSearch normalises the free text and the city of a public org list;
// an absent city is "".
func cleanSearch(q, city string) (string, string, error) {
	text, err := cleanQuery("query.q", q)
	if err != nil {
		return "", "", err
	}
	c, err := cleanLine("query.city", city, maxCity)
	if err != nil || c == nil {
		return text, "", err
	}
	return text, *c, nil
}

// publicKinds are the kinds the public directory lists (ngo is phase 2).
var publicKinds = []Kind{KindPlatform, KindUniversity, KindClub, KindCompany}

// SearchOrgs implements Service. Only orgs whose public profile everyone
// may see are listed (03 §3.6: active and suspended).
func (s *service) SearchOrgs(ctx context.Context, a authz.Actor, q SearchQuery) (OrgPage, error) {
	if err := authz.Can(ctx, a, authz.OrgsOrgSearch, catalogResource); err != nil {
		return OrgPage{}, err
	}
	text, city, err := cleanSearch(q.Q, q.City)
	if err != nil {
		return OrgPage{}, err
	}
	f := ListFilter{Statuses: []Status{StatusActive, StatusSuspended}, Kinds: publicKinds, Q: text, City: city, Sort: sortOf(q.Sort)}
	if q.Kind != "" {
		f.Kinds = []Kind{q.Kind}
	}
	if q.UniversityID != nil {
		f.OrgIDs = []uuid.UUID{}
		if s.d.UniversityOrgs != nil {
			ids, err := s.d.UniversityOrgs(ctx, *q.UniversityID)
			if err != nil {
				return OrgPage{}, err
			}
			f.OrgIDs = append(f.OrgIDs, ids...)
		}
	}
	return s.cards(ctx, f, q.Limit, q.After)
}

// ListCompanies implements Service (BE-120): the public company list of
// the web — active companies only (pending_review, suspended and closed
// are left out, with q and city too: BE-184), name or newest order, read
// rate class.
func (s *service) ListCompanies(ctx context.Context, a authz.Actor, q CompanyListQuery) (OrgPage, error) {
	if err := authz.Can(ctx, a, authz.OrgsOrgSearch, catalogResource); err != nil {
		return OrgPage{}, err
	}
	text, city, err := cleanSearch(q.Q, q.City)
	if err != nil {
		return OrgPage{}, err
	}
	if q.Sector != "" && !knownSector(q.Sector) {
		return OrgPage{}, problem.Field("query.sector_code", "must be a sector code of listCompanySectors")
	}
	f := ListFilter{Statuses: []Status{StatusActive}, Kinds: []Kind{KindCompany}, Q: text, City: city, Sector: q.Sector,
		Sort: sortOf(q.Sort)}
	return s.cards(ctx, f, q.Limit, q.After)
}

// cards is list for the public cards: the company views carry their
// profile (the sector on the card, BE-243).
func (s *service) cards(ctx context.Context, f ListFilter, limit int, after *ListAfter) (OrgPage, error) {
	p, err := s.list(ctx, f, limit, after)
	if err != nil {
		return OrgPage{}, err
	}
	if err := s.withCompanies(ctx, p.Items); err != nil {
		return OrgPage{}, err
	}
	return p, nil
}

// sortOf maps the sort query value (04 §2.2 searchOrgs: "name") to the
// store order; anything else is newest first. T-203: "name" used to fall
// through to newest first.
func sortOf(s string) string {
	if s == "name" || s == SortName {
		return SortName
	}
	return SortNewest
}

// list reads one page (limit+1 rows, 05 §10.3) and builds card views.
func (s *service) list(ctx context.Context, f ListFilter, limit int, after *ListAfter) (OrgPage, error) {
	limit = page.ClampLimit(limit)
	rows, err := s.orgs().ListOrgs(ctx, f, after, limit+1)
	if err != nil {
		return OrgPage{}, err
	}
	rows, more := page.Cut(rows, limit)
	out := OrgPage{Items: make([]OrgView, len(rows)), Sort: f.Sort}
	for i, o := range rows {
		out.Items[i] = OrgView{Org: o, LogoURL: s.logoURL(ctx, o), LogoPublicURL: s.logoPublicURL(ctx, o)}
	}
	if more {
		last := rows[len(rows)-1]
		out.Next = &ListAfter{Name: last.Name, ID: last.ID}
	}
	return out, nil
}

// AdminListOrgs implements Service: every org, any status (03 §5.2
// orgs.org.list_admin: moderator, support, platform_admin); tax_id_review
// keeps the companies whose new tax identifier waits (BE-206).
func (s *service) AdminListOrgs(ctx context.Context, a authz.Actor, q AdminQuery) (OrgPage, error) {
	if err := authz.Can(ctx, a, authz.OrgsOrgListAdmin, adminSurface); err != nil {
		return OrgPage{}, err
	}
	text, err := cleanQuery("query.q", q.Q)
	if err != nil {
		return OrgPage{}, err
	}
	f := ListFilter{Q: text, Sort: SortNewest, TaxIDReview: q.TaxIDReview}
	if q.Kind != "" {
		f.Kinds = []Kind{q.Kind}
	}
	if q.Status != "" {
		f.Statuses = []Status{q.Status}
	}
	p, err := s.list(ctx, f, q.Limit, q.After)
	if err != nil {
		return OrgPage{}, err
	}
	if err := s.withCompanies(ctx, p.Items); err != nil {
		return OrgPage{}, err
	}
	return p, nil
}

// withCompanies adds the company profiles to the company views of items
// (the review facts of the admin list, BE-165; the sector of the public
// cards, BE-243): one read for the page.
func (s *service) withCompanies(ctx context.Context, items []OrgView) error {
	var ids []uuid.UUID
	for _, v := range items {
		if v.Org.Kind == KindCompany {
			ids = append(ids, v.Org.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	cs, err := s.companies().CompaniesOf(ctx, ids)
	if err != nil {
		return err
	}
	for i := range items {
		if c, ok := cs[items[i].Org.ID]; ok {
			items[i].Company = &c
		}
	}
	return nil
}
