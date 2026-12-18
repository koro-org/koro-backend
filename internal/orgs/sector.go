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

// sectors is the catalog in display order: by Turkish name (Turkish
// alphabet), SectorOther last. It is code, not a table: an entry is added
// here alone (companies_sector_code_chk pins only the shape of a code). A
// code is never renamed or taken out once published; a name may be made
// clearer.
//
// The entries do not contain one another (BE-247): manufacturing is the
// industry without an entry of its own (furniture, packaging, glass ...),
// and a narrow sector goes into the broad one's name instead of next to it
// (e-commerce in retail, games in software).
//
// A company registered before the catalog may hold a free code. It reads
// as it is (a client shows no sector name for a code it does not find
// here) and updateOrg takes it back unchanged, so the profile form still
// saves; any other code has to be one of these (cleanSector).
var sectors = []Sector{
	{Code: "finance", NameTR: "Bankacılık ve finans", NameEN: "Banking and finance"},
	{Code: "software", NameTR: "Bilişim ve yazılım", NameEN: "IT and software"},
	{Code: "environment", NameTR: "Çevre ve geri dönüşüm", NameEN: "Environment and recycling"},
	{Code: "education", NameTR: "Eğitim", NameEN: "Education"},
	{Code: "electronics", NameTR: "Elektrik, elektronik ve beyaz eşya", NameEN: "Electrical, electronics and home appliances"},
	{Code: "energy", NameTR: "Enerji", NameEN: "Energy"},
	{Code: "food_beverage", NameTR: "Gıda ve içecek üretimi", NameEN: "Food and beverage production"},
	{Code: "facility_services", NameTR: "Güvenlik, temizlik ve tesis yönetimi", NameEN: "Security, cleaning and facility management"},
	{Code: "holding", NameTR: "Holding (çok sektörlü)", NameEN: "Holding (multi-sector)"},
	{Code: "legal", NameTR: "Hukuk", NameEN: "Legal services"},
	{Code: "pharma_medical", NameTR: "İlaç, biyoteknoloji ve tıbbi cihaz", NameEN: "Pharmaceuticals, biotechnology and medical devices"},
	{Code: "human_resources", NameTR: "İnsan kaynakları", NameEN: "Human resources"},
	{Code: "construction_real_estate", NameTR: "İnşaat ve gayrimenkul", NameEN: "Construction and real estate"},
	{Code: "chemicals", NameTR: "Kimya ve plastik", NameEN: "Chemicals and plastics"},
	{Code: "personal_care", NameTR: "Kozmetik, temizlik ve kişisel bakım ürünleri", NameEN: "Cosmetics, cleaning and personal care products"},
	{Code: "culture_entertainment", NameTR: "Kültür, sanat ve eğlence", NameEN: "Culture, arts and entertainment"},
	{Code: "logistics", NameTR: "Lojistik ve kargo", NameEN: "Logistics and cargo"},
	{Code: "mining", NameTR: "Madencilik", NameEN: "Mining"},
	{Code: "machinery_metal", NameTR: "Makine ve metal", NameEN: "Machinery and metal"},
	{Code: "media", NameTR: "Medya ve yayıncılık", NameEN: "Media and publishing"},
	{Code: "accounting_audit", NameTR: "Muhasebe ve denetim", NameEN: "Accounting and audit"},
	{Code: "engineering_architecture", NameTR: "Mühendislik ve mimarlık", NameEN: "Engineering and architecture"},
	{Code: "automotive", NameTR: "Otomotiv", NameEN: "Automotive"},
	{Code: "retail", NameTR: "Perakende ve e-ticaret", NameEN: "Retail and e-commerce"},
	{Code: "advertising", NameTR: "Reklam, pazarlama ve halkla ilişkiler", NameEN: "Advertising, marketing and public relations"},
	{Code: "food_service", NameTR: "Restoran, kafe ve yemek hizmetleri", NameEN: "Restaurants, cafes and catering"},
	{Code: "healthcare", NameTR: "Sağlık hizmetleri", NameEN: "Healthcare services"},
	{Code: "defense_aerospace", NameTR: "Savunma, havacılık ve uzay sanayii", NameEN: "Defense and aerospace industry"},
	{Code: "insurance", NameTR: "Sigorta ve bireysel emeklilik", NameEN: "Insurance and private pensions"},
	{Code: "sports", NameTR: "Spor", NameEN: "Sports"},
	{Code: "agriculture", NameTR: "Tarım ve hayvancılık", NameEN: "Agriculture and livestock"},
	{Code: "textile_apparel", NameTR: "Tekstil ve hazır giyim", NameEN: "Textiles and apparel"},
	{Code: "telecommunications", NameTR: "Telekomünikasyon", NameEN: "Telecommunications"},
	{Code: "wholesale_trade", NameTR: "Toptan ticaret, ithalat ve ihracat", NameEN: "Wholesale, import and export"},
	{Code: "tourism", NameTR: "Turizm ve konaklama", NameEN: "Tourism and accommodation"},
	{Code: "manufacturing", NameTR: "Üretim (diğer)", NameEN: "Manufacturing (other)"},
	{Code: "passenger_transport", NameTR: "Yolcu taşımacılığı ve havayolu", NameEN: "Passenger transport and airlines"},
	{Code: "consulting", NameTR: "Yönetim ve iş danışmanlığı", NameEN: "Management and business consulting"},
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
