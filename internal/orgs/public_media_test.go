package orgs_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/files"
	"koro/internal/orgs"
)

// logoFiles is the files port of the logo tests: every logo is cleared,
// signed and has a public copy.
type logoFiles struct{}

func (logoFiles) Get(context.Context, uuid.UUID) (files.FileMeta, error) {
	return files.FileMeta{}, files.ErrNotFound
}
func (logoFiles) Attach(context.Context, authz.Actor, uuid.UUID, files.Owner) error {
	return nil
}
func (logoFiles) PresignGet(_ context.Context, id uuid.UUID, _ time.Duration) (files.Download, error) {
	return files.Download{URL: "https://s3.test/signed/" + id.String()}, nil
}
func (logoFiles) PresignGetMany(_ context.Context, ids []uuid.UUID, _ time.Duration) (map[uuid.UUID]files.Download, error) {
	out := map[uuid.UUID]files.Download{}
	for _, id := range ids {
		out[id] = files.Download{URL: "https://s3.test/signed/" + id.String()}
	}
	return out, nil
}
func (logoFiles) PublicURL(_ context.Context, id uuid.UUID) (string, error) {
	return publicLogo(id), nil
}
func (logoFiles) Delete(context.Context, authz.Actor, uuid.UUID) error { return nil }

func publicLogo(id uuid.UUID) string { return "https://media.test/org_logo/" + id.String() + ".png" }

// withLogo gives the org a logo file (store write: the attach rules are
// updateOrg's and tested there) and sets its status.
func (e *env) withLogo(t *testing.T, id uuid.UUID, status orgs.Status) uuid.UUID {
	t.Helper()
	o, err := e.store.GetOrg(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	logo := uuid.NewV7()
	o.LogoFileID, o.Status = &logo, status
	if _, err := e.store.UpdateOrg(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	return logo
}

// TestOrgs_LogoPublicURL_OnlyPublicOrgs (BE-120): the permanent logo URL is
// shown for an active org that is not a sensitive club; a sensitive club,
// a club unknown to directory and a suspended org keep the signed URL only.
// PublicLogoURLs (BE-126) answers the same for a batch.
func TestOrgs_LogoPublicURL_OnlyPublicOrgs(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(d *orgs.Deps) { d.Files = logoFiles{} })
	anon := authz.Anonymous()
	club := e.club(t, "Robotik Kulübü", "open", false)
	sensitive := e.club(t, "İnanç Topluluğu", "open", true)
	unknown, err := e.svc.Create(t.Context(), orgs.CreateOrg{Kind: orgs.KindClub, Name: "Dizinde Olmayan Kulüp"})
	if err != nil {
		t.Fatal(err)
	}
	company, _ := e.company(t, "Acme Yazılım")
	suspended, _ := e.company(t, "Askıdaki Şirket")
	logos := map[uuid.UUID]uuid.UUID{
		club: e.withLogo(t, club, orgs.StatusActive), sensitive: e.withLogo(t, sensitive, orgs.StatusActive),
		unknown: e.withLogo(t, unknown, orgs.StatusActive), company.Org.ID: e.withLogo(t, company.Org.ID, orgs.StatusActive),
		suspended.Org.ID: e.withLogo(t, suspended.Org.ID, orgs.StatusSuspended),
	}
	wantPublic := map[uuid.UUID]bool{club: true, company.Org.ID: true}
	for id, logo := range logos {
		v, err := e.svc.GetOrg(t.Context(), anon, id)
		if err != nil {
			t.Fatalf("GetOrg(%s): %v", v.Org.Name, err)
		}
		if v.LogoURL == "" {
			t.Errorf("%s: no signed logo_url", v.Org.Name)
		}
		if got, want := v.LogoPublicURL, wantPublic[id]; (got != "") != want || (want && got != publicLogo(logo)) {
			t.Errorf("%s (%s): logo_public_url = %q, want public %v", v.Org.Name, v.Org.Status, got, want)
		}
	}
	page, err := e.svc.SearchOrgs(t.Context(), anon, orgs.SearchQuery{Kind: orgs.KindClub})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range page.Items {
		if (v.LogoPublicURL != "") != wantPublic[v.Org.ID] {
			t.Errorf("searchOrgs card %s: logo_public_url = %q", v.Org.Name, v.LogoPublicURL)
		}
	}
	// BE-126: other modules' cards read the same rule in one call.
	ids := []uuid.UUID{uuid.NewV7()} // an unknown org is missing too
	for id := range logos {
		ids = append(ids, id)
	}
	got, err := e.svc.PublicLogoURLs(t.Context(), ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(wantPublic) {
		t.Errorf("PublicLogoURLs = %v, want %d orgs", got, len(wantPublic))
	}
	for id := range wantPublic {
		if got[id] != publicLogo(logos[id]) {
			t.Errorf("PublicLogoURLs[%s] = %q", id, got[id])
		}
	}
	// Without the directory hook every club counts as sensitive.
	noDir := newEnv(t, func(d *orgs.Deps) { d.Files, d.Clubs = logoFiles{}, nil })
	c, err := noDir.svc.Create(t.Context(), orgs.CreateOrg{Kind: orgs.KindClub, Name: "Hooksuz Kulüp"})
	if err != nil {
		t.Fatal(err)
	}
	noDir.withLogo(t, c, orgs.StatusActive)
	if v, _ := noDir.svc.GetOrg(t.Context(), anon, c); v.LogoPublicURL != "" {
		t.Fatalf("club without directory facts: logo_public_url = %q", v.LogoPublicURL)
	}
}

// TestHTTP_ListCompanies_ActiveOnly (BE-120): GET /companies is public and
// lists active companies only (no pending_review, suspended, closed, no
// other kind), A-Z with sort=name, paged by cursor.
func TestHTTP_ListCompanies_ActiveOnly(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(d *orgs.Deps) { d.Files = logoFiles{} })
	set := func(id uuid.UUID, st orgs.Status) {
		o, err := e.store.GetOrg(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		o.Status = st
		if st == orgs.StatusClosed {
			at := e.clk.Now()
			o.ClosedAt = &at
		}
		if _, err := e.store.UpdateOrg(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	}
	for name, st := range map[string]orgs.Status{
		"Zeta Lojistik": orgs.StatusActive, "Acme Yazılım": orgs.StatusActive, "Beklemede A.Ş.": orgs.StatusPendingReview,
		"Askıda Ltd.": orgs.StatusSuspended, "Kapalı Şirket": orgs.StatusClosed,
	} {
		v, _ := e.company(t, name)
		set(v.Org.ID, st)
	}
	e.withLogo(t, e.club(t, "Aktif Kulüp", "open", false), orgs.StatusActive)
	app := newHTTP(t, e)
	var names []string
	cursor := ""
	for range 3 {
		path := "/api/v1/companies?sort=name&limit=1"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		rec := call(t, app, "anonymous", http.MethodGet, path, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("listCompanies = %d %s", rec.Code, rec.Body)
		}
		var page orgs.OrgCardList
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		for _, it := range page.Items {
			if it.Kind != "company" {
				t.Fatalf("listCompanies returned a %s", it.Kind)
			}
			names = append(names, it.Name)
		}
		if cursor = page.NextCursor; cursor == "" {
			break
		}
	}
	if len(names) != 2 || names[0] != "Acme Yazılım" || names[1] != "Zeta Lojistik" {
		t.Fatalf("listCompanies = %q, want the two active companies A-Z", names)
	}
	// The search rate class does not apply: 61 reads stay 200.
	for i := range 61 {
		if rec := call(t, app, "student", http.MethodGet, "/api/v1/companies", "", nil); rec.Code != http.StatusOK {
			t.Fatalf("read %d = %d", i+1, rec.Code)
		}
	}
}

// TestOrgs_OrgCards (BE-242): the orgs behind the rows of a reader's own
// list in one call: the summary and the signed logo URL, a suspended org
// and a sensitive club included (the reader already deals with them); an
// org without a logo has none, an unknown one no entry; without files the
// names stay.
func TestOrgs_OrgCards(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(d *orgs.Deps) { d.Files = logoFiles{} })
	plain := e.club(t, "Robotik Kulübü", "open", false)
	sensitive := e.club(t, "İnanç Topluluğu", "open", true)
	suspended, _ := e.company(t, "Askıdaki Şirket")
	logos := map[uuid.UUID]uuid.UUID{
		sensitive:        e.withLogo(t, sensitive, orgs.StatusActive),
		suspended.Org.ID: e.withLogo(t, suspended.Org.ID, orgs.StatusSuspended),
	}
	got, err := e.svc.OrgCards(t.Context(), []uuid.UUID{plain, sensitive, suspended.Org.ID, uuid.NewV7()})
	if err != nil || len(got) != 3 {
		t.Fatalf("OrgCards = %+v, %v; want 3 orgs", got, err)
	}
	if c := got[plain]; c.Name != "Robotik Kulübü" || c.Slug == "" || c.Kind != orgs.KindClub || c.LogoURL != "" {
		t.Fatalf("club without a logo = %+v", c)
	}
	for id, logo := range logos {
		if got[id].LogoURL != "https://s3.test/signed/"+logo.String() {
			t.Errorf("%s: logo_url = %q", got[id].Name, got[id].LogoURL)
		}
	}
	if got, err := e.svc.OrgCards(t.Context(), nil); err != nil || len(got) != 0 {
		t.Fatalf("OrgCards(nil) = %v, %v", got, err)
	}
	noFiles := newEnv(t, func(d *orgs.Deps) { d.Files = nil })
	c := noFiles.club(t, "Dosyasız Kulüp", "open", false)
	noFiles.withLogo(t, c, orgs.StatusActive)
	if got, err := noFiles.svc.OrgCards(t.Context(), []uuid.UUID{c}); err != nil || got[c].Name != "Dosyasız Kulüp" || got[c].LogoURL != "" {
		t.Fatalf("without files = %+v, %v", got, err)
	}
}

// TestListMyMemberships_ClubUniversity (BE-248): my clubs name their
// university, read in one call per page; a company and a club the directory
// does not know have none; a directory that cannot answer, or is not wired,
// leaves the label out and the list stands.
func TestListMyMemberships_ClubUniversity(t *testing.T) {
	t.Parallel()
	var (
		asked [][]uuid.UUID
		fail  error
		unis  = map[uuid.UUID]orgs.ClubUniversity{}
	)
	e := newEnv(t, func(d *orgs.Deps) {
		d.ClubUniversities = func(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]orgs.ClubUniversity, error) {
			asked = append(asked, ids)
			return unis, fail
		}
	})
	ctx := t.Context()
	robotics, chess := e.club(t, "Robotik Kulübü", "open", false), e.club(t, "Satranç Kulübü", "open", false)
	unknown := e.club(t, "Yeni Kulüp", "open", false)
	uni := orgs.ClubUniversity{ID: uuid.NewV7(), Name: "Örnek Üniversitesi", ShortName: "ÖÜ"}
	unis[robotics], unis[chess] = uni, orgs.ClubUniversity{ID: uuid.NewV7(), Name: "Kısa Adsız Üniversite"}
	company, me := e.company(t, "Örnek Şirket")
	for _, club := range []uuid.UUID{robotics, chess, unknown} {
		now := e.clk.Now()
		if _, err := e.store.InsertMember(ctx, orgs.Membership{ID: uuid.NewV7(), OrgID: club, UserID: me.UserID,
			Role: authz.MemberMember, Status: orgs.MemberActive, Source: orgs.SourceJoinRequest, JoinedAt: &now}); err != nil {
			t.Fatal(err)
		}
	}
	list := func() map[string]*orgs.MembershipUniversityDTO {
		t.Helper()
		p, err := e.svc.ListMyMemberships(ctx, me, orgs.MyMembershipQuery{})
		if err != nil || len(p.Items) != 4 {
			t.Fatalf("ListMyMemberships = %+v, %v", p, err)
		}
		out := map[string]*orgs.MembershipUniversityDTO{}
		for _, x := range p.Items {
			d := orgs.ToMyMembershipDTO(x)
			out[d.Org.OrgID] = d.Org.University
		}
		return out
	}
	got := list()
	if len(asked) != 1 || len(asked[0]) != 3 || slices.Contains(asked[0], company.Org.ID) {
		t.Fatalf("asked = %v, want the three clubs in one call", asked)
	}
	if u := got[robotics.String()]; u == nil || *u != (orgs.MembershipUniversityDTO{UniversityID: uni.ID.String(), Name: uni.Name, ShortName: "ÖÜ"}) {
		t.Fatalf("university = %+v", u)
	}
	if u := got[chess.String()]; u == nil || u.Name != "Kısa Adsız Üniversite" || u.ShortName != "" {
		t.Fatalf("university without a short name = %+v", u)
	}
	if got[unknown.String()] != nil || got[company.Org.ID.String()] != nil {
		t.Fatalf("a company or an unknown club names a university: %+v", got)
	}
	unis, fail = nil, errors.New("directory is down")
	for id, u := range list() {
		if u != nil {
			t.Fatalf("%s names %+v without the directory", id, u)
		}
	}
}
