package orgs

import (
	"context"
	"slices"

	"koro/internal/authz"
)

// Sector is an entry of the company sector catalog (BE-243, design B11):
// the closed list companies.sector_code is written from and listCompanies
// filters by. Both names are given, so the answer does not depend on the
// reader's language.
type Sector struct {
	Code   string
	NameTR string
	NameEN string
}

// SectorOther is the sector of a company none of the others fits.
const SectorOther = "other"

// sectors is the catalog in display order (SectorOther last). It is code,
// not a table: an entry is added here alone (companies_sector_code_chk
// pins only the shape of a code). A code is never renamed or taken out
// while companies hold it.
//
// A company registered before the catalog may hold a free code. It reads
// as it is (a client shows no sector name for a code it does not find
// here) and updateOrg takes it back unchanged, so the profile form still
// saves; any other code has to be one of these (cleanSector).
var sectors = []Sector{
	{Code: "software", NameTR: "Bilişim ve yazılım", NameEN: "IT and software"},
	{Code: "finance", NameTR: "Finans", NameEN: "Finance"},
	{Code: "manufacturing", NameTR: "Üretim", NameEN: "Manufacturing"},
	{Code: "retail", NameTR: "Perakende", NameEN: "Retail"},
	{Code: "consulting", NameTR: "Danışmanlık", NameEN: "Consulting"},
	{Code: "energy", NameTR: "Enerji", NameEN: "Energy"},
	{Code: "logistics", NameTR: "Lojistik", NameEN: "Logistics"},
	{Code: SectorOther, NameTR: "Diğer", NameEN: "Other"},
}

// Sectors lists the catalog in display order.
func Sectors() []Sector { return slices.Clone(sectors) }

// knownSector reports whether code is a catalog code.
func knownSector(code string) bool {
	return slices.ContainsFunc(sectors, func(s Sector) bool { return s.Code == code })
}

// CompanySectors implements Service.
func (s *service) CompanySectors(ctx context.Context, a authz.Actor) ([]Sector, error) {
	if err := authz.Can(ctx, a, authz.OrgsOrgSearch, catalogResource); err != nil {
		return nil, err
	}
	return Sectors(), nil
}
