package orgs_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"testing"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"koro/internal/orgs"
)

// TestSectors_Catalog (BE-243): every code fits companies_sector_code_chk,
// is there once and has both names; "other" closes the list.
func TestSectors_Catalog(t *testing.T) {
	t.Parallel()
	chk := regexp.MustCompile(`^[a-z_]{2,40}$`)
	all := orgs.Sectors()
	seen := map[string]bool{}
	for _, s := range all {
		if !chk.MatchString(s.Code) || seen[s.Code] || s.NameTR == "" || s.NameEN == "" {
			t.Errorf("sector %+v", s)
		}
		seen[s.Code] = true
	}
	if len(all) == 0 || all[len(all)-1].Code != orgs.SectorOther {
		t.Fatalf("catalog = %+v, want %q last", all, orgs.SectorOther)
	}
	// Published codes stay for good (BE-243).
	for _, code := range []string{"software", "finance", "manufacturing", "retail", "consulting", "energy", "logistics", "other"} {
		if !seen[code] {
			t.Errorf("published code %q is gone", code)
		}
	}
	all[0].Code = "changed"
	if orgs.Sectors()[0].Code == "changed" {
		t.Fatal("Sectors hands out the catalog itself")
	}
}

// TestSectors_NamesAndOrder (BE-247): no two entries share a name in either
// language, and the list reads in the order of the Turkish alphabet up to
// "other".
func TestSectors_NamesAndOrder(t *testing.T) {
	t.Parallel()
	all := orgs.Sectors()
	tr, en := map[string]bool{}, map[string]bool{}
	for _, s := range all {
		if tr[s.NameTR] || en[s.NameEN] {
			t.Errorf("name of %+v is taken", s)
		}
		tr[s.NameTR], en[s.NameEN] = true, true
	}
	col := collate.New(language.Turkish)
	named := all[:len(all)-1]
	for i := 1; i < len(named); i++ {
		if col.CompareString(named[i-1].NameTR, named[i].NameTR) >= 0 {
			t.Errorf("%q comes before %q", named[i-1].NameTR, named[i].NameTR)
		}
	}
}

// setSector writes a sector past the service (a company registered before
// the catalog, BE-243).
func (e *env) setSector(t *testing.T, v orgs.OrgView, code string) {
	t.Helper()
	c, err := e.store.GetCompany(t.Context(), v.Org.ID)
	if err != nil {
		t.Fatal(err)
	}
	c.SectorCode = &code
	if _, err := e.store.UpdateCompany(t.Context(), c); err != nil {
		t.Fatal(err)
	}
}

// TestCompanySector_WritesTakeTheCatalogOnly (BE-243): a new company needs
// a catalog code. A company with an older free code reads as it is, its
// form saves with that code unchanged, and it moves to the catalog but
// never to another free code, nor back.
func TestCompanySector_WritesTakeTheCatalogOnly(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	in := companyInput("Yeni Şirket")
	in.SectorCode = "yazilim"
	_, err := e.svc.CreateCompany(t.Context(), user(), in)
	wantField(t, err, "body.sector_code", "")

	v, owner := e.company(t, "Eski Şirket")
	e.setSector(t, v, "yazilim")
	update := func(sector, city string) (orgs.OrgView, error) {
		t.Helper()
		cur, err := e.svc.GetOrg(t.Context(), owner, v.Org.ID)
		if err != nil {
			t.Fatal(err)
		}
		return e.svc.UpdateOrg(t.Context(), owner, v.Org.ID, cur.ETag, orgs.OrgPatch{SectorCode: &sector, HQCity: &city})
	}
	got, err := update("yazilim", "Bursa")
	if err != nil || *got.Company.SectorCode != "yazilim" || *got.Company.HQCity != "Bursa" {
		t.Fatalf("the code it holds = %+v, %v", got.Company, err)
	}
	_, err = update("bilisim", "Bursa")
	wantField(t, err, "body.sector_code", "")
	if got, err = update("energy", "Bursa"); err != nil || *got.Company.SectorCode != "energy" {
		t.Fatalf("a catalog code = %+v, %v", got.Company, err)
	}
	_, err = update("yazilim", "Bursa")
	wantField(t, err, "body.sector_code", "")
}

// TestHTTP_CompanySectors (BE-243): the catalog answers everyone the same
// and may be cached; listCompanies filters by its codes and the cards carry
// the sector, an old free code included.
func TestHTTP_CompanySectors(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for name, sector := range map[string]string{"Arı": "software", "Bal": "software", "Cam": "energy", "Dut": "yazilim"} {
		v, _ := e.company(t, name+" Şirketi")
		e.setSector(t, v, sector)
		o, err := e.store.GetOrg(t.Context(), v.Org.ID)
		if err != nil {
			t.Fatal(err)
		}
		o.Status = orgs.StatusActive
		if _, err := e.store.UpdateOrg(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	}
	app := newHTTP(t, e)

	var bodies []string
	for _, p := range []string{"anonymous", "company_admin"} {
		rec := call(t, app, p, http.MethodGet, "/api/v1/company-sectors", "", nil)
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "public, max-age=3600" {
			t.Fatalf("%s = %d, Cache-Control %q", p, rec.Code, rec.Header().Get("Cache-Control"))
		}
		bodies = append(bodies, rec.Body.String())
	}
	var catalog orgs.CompanySectorList
	if err := json.Unmarshal([]byte(bodies[0]), &catalog); err != nil || bodies[0] != bodies[1] ||
		len(catalog.Items) != len(orgs.Sectors()) || catalog.Items[0].NameTR != orgs.Sectors()[0].NameTR {
		t.Fatalf("catalog = %s, %v", bodies[0], err)
	}

	list := func(q url.Values) orgs.OrgCardList {
		t.Helper()
		q.Set("sort", "name")
		rec := call(t, app, "anonymous", http.MethodGet, "/api/v1/companies?"+q.Encode(), "", nil)
		var l orgs.OrgCardList
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &l) != nil {
			t.Fatalf("%v = %d %s", q, rec.Code, rec.Body)
		}
		return l
	}
	sectors := func(l orgs.OrgCardList) (out []string) {
		for _, it := range l.Items {
			out = append(out, it.SectorCode)
		}
		return out
	}
	if got := sectors(list(url.Values{})); !slices.Equal(got, []string{"software", "software", "energy", "yazilim"}) {
		t.Fatalf("cards = %v", got)
	}
	first := list(url.Values{"sector_code": {"software"}, "limit": {"1"}})
	if len(first.Items) != 1 || first.Items[0].Name != "Arı Şirketi" || first.NextCursor == "" {
		t.Fatalf("page 1 = %+v", first)
	}
	second := list(url.Values{"sector_code": {"software"}, "limit": {"1"}, "cursor": {first.NextCursor}})
	if len(second.Items) != 1 || second.Items[0].Name != "Bal Şirketi" || second.NextCursor != "" {
		t.Fatalf("page 2 = %+v", second)
	}
	for name, q := range map[string]string{
		"a code outside the catalog": "sector_code=yazilim",
		"cursor of another sector":   "sector_code=energy&sort=name&cursor=" + first.NextCursor,
		"cursor without the sector":  "sort=name&cursor=" + first.NextCursor,
	} {
		if rec := call(t, app, "anonymous", http.MethodGet, "/api/v1/companies?"+q, "", nil); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s = %d %s, want 422", name, rec.Code, rec.Body)
		}
	}
}
