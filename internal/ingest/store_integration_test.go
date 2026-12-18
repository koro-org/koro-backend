//go:build integration

package ingest_test

import (
	"os"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit/audittest"
	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/ingest"
	"koro/internal/orgs"
	"koro/internal/platform/clock"
	"koro/internal/platform/db"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/obs"
	"koro/internal/platform/outbox"
	"koro/internal/platform/queue"
	"koro/internal/platform/testutil"
)

func TestMain(m *testing.M) { os.Exit(testutil.Run(m)) }

// pgModules are orgs and directory over PostgreSQL (the parents of the
// ingest rows and the club import of the pipeline).
type pgModules struct {
	d   *db.DB
	dir directory.Service
	org orgs.Service
}

func newPGModules(t *testing.T) pgModules {
	t.Helper()
	d := testutil.NewDB(t)
	clk := clock.NewFake(t0)
	log := obs.Discard()
	out := outbox.New(outbox.Deps{Store: outbox.NewGormStore(d.ORM), Tx: d.Tx, Subs: outbox.NewRegistry(), Queue: queue.NewMem(), Clock: clk, Log: log})
	idem := idempotency.New(idempotency.Deps{Tx: d.Tx, Store: idempotency.NewGormStore(d.ORM), Clock: clk, Log: log})
	al := &audittest.Recorder{}
	om, err := orgs.New(orgs.Deps{Store: orgs.NewGormStore(d.ORM), Tx: d.Tx, Outbox: out, Audit: al, Idempotency: idem, Clock: clk, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	dm, err := directory.New(directory.Deps{Store: directory.NewGormStore(d.ORM), Tx: d.Tx, Outbox: out, Queue: queue.NewMem(),
		Audit: al, Orgs: om.Service, Idempotency: idem, Clock: clk, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	return pgModules{d: d, dir: dm.Service, org: om.Service}
}

func (p pgModules) world() world {
	return world{
		uni: func(t *testing.T) uuid.UUID {
			t.Helper()
			code := "ING" + next()
			if _, err := p.dir.ImportReference(t.Context(), directory.ReferenceData{Universities: []directory.RefUniversity{
				{YokCode: code, Name: "Üniversite " + code, City: "Ankara", Type: directory.UniversityState}}}); err != nil {
				t.Fatal(err)
			}
			return universityID(t, p.d, code)
		},
		club: func(t *testing.T, uni uuid.UUID) uuid.UUID {
			t.Helper()
			id, _, err := p.dir.ImportClub(t.Context(), directory.ImportedClub{UniversityID: uni, Name: "Kulüp " + next(),
				Category: directory.CategoryHobby, Job: "test"})
			if err != nil {
				t.Fatal(err)
			}
			return id
		},
	}
}

func universityID(t *testing.T, d *db.DB, code string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := d.Pool.QueryRow(t.Context(), `SELECT id FROM universities WHERE yok_code = $1`, code).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestStore_Contract_Gorm(t *testing.T) {
	t.Parallel()
	storeContract(t, func(t *testing.T) (ingest.Store, world) {
		p := newPGModules(t)
		return ingest.NewGormStore(p.d.ORM), p.world()
	})
}

// pgPipeline is the ingest module over PostgreSQL with ext as its
// extractor; tick moves the clock a minute and runs the due sources.
func pgPipeline(t *testing.T, p pgModules, ext ingest.Extractor) (ingest.Module, *ingest.MemFetcher, func()) {
	t.Helper()
	clk := clock.NewFake(t0)
	fetch := ingest.NewMemFetcher()
	mod, err := ingest.New(ingest.Deps{
		Store: ingest.NewGormStore(p.d.ORM), Tx: p.d.Tx, Directory: p.dir, Orgs: p.org, Fetcher: fetch,
		Extractor: ext, Audit: &audittest.Recorder{}, Clock: clk, Log: obs.Discard(),
		Config: ingest.Config{FetchEnabled: true, SourceDefaultEnabled: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	tick := func() {
		t.Helper()
		clk.Advance(time.Minute)
		if _, err := mod.Service.RunDue(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	return mod, fetch, tick
}

// pgCount runs a count query.
func pgCount(t *testing.T, p pgModules, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := p.d.Pool.QueryRow(t.Context(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestPipeline_ClubListAndEvents_Gorm (BE-210, BE-216): the pipeline over
// PostgreSQL. With an extractor that may publish (the language model's
// stand-in): the official list opens the clubs through directory in the
// ingest transaction (org, clubs row, imported_clubs row, the club's site
// source and, BE-223, its social account's), the same list again opens
// nothing, and the events page stores
// its event once. With the development extractor (never publishes, saha
// testi B-03): the same events page stores nothing and keeps no body hash.
func TestPipeline_ClubListAndEvents_Gorm(t *testing.T) {
	t.Parallel()
	pad := authz.Actor{Kind: authz.KindUser, UserID: uuid.NewV7(), SessionID: uuid.NewV7(), MFAVerified: true,
		PlatformRoles: []authz.PlatformRole{authz.PlatformAdmin}}
	const eventsPage = "<main><p>Satranç Turnuvası 21.11.2026 saat 14:00</p><p>Satranç Turnuvası 21.11.2026 saat 14:00</p></main>"

	t.Run("publishable extractor", func(t *testing.T) {
		t.Parallel()
		p := newPGModules(t) // its own database: a module runs every due source of it
		ctx := t.Context()
		uni := p.world().uni(t)
		mod, fetch, tick := pgPipeline(t, p, &scriptedExtractor{})
		list, err := mod.Service.AdminCreateSource(ctx, pad, ingest.SourceInput{Kind: ingest.KindClubList,
			Adapter: ingest.AdapterClubListBOUN, URL: bounList, Label: "Liste", UniversityID: uni})
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile("testdata/boun_clubs.html")
		if err != nil {
			t.Fatal(err)
		}
		fetch.Set(bounList, ingest.Page{ContentType: "text/html", Body: b})
		tick()
		if n := pgCount(t, p, `SELECT count(*) FROM clubs WHERE university_id = $1 AND claim_status = 'unclaimed'`, uni); n != 5 {
			t.Fatalf("clubs = %d", n)
		}
		if n := pgCount(t, p, `SELECT count(*) FROM imported_clubs WHERE university_id = $1`, uni); n != 5 {
			t.Fatalf("imported clubs = %d", n)
		}
		clubSources := func(when string) {
			t.Helper()
			if n := pgCount(t, p, `SELECT count(*) FROM ingest_sources WHERE club_org_id IS NOT NULL AND university_id = $1
				AND kind = 'events' AND adapter = 'htmlpage' AND url = 'https://compec.example.com/'`, uni); n != 1 {
				t.Fatalf("club site sources %s = %d, want 1", when, n)
			}
			// BE-223: the account the list names is its club's, verified.
			if n := pgCount(t, p, `SELECT count(*) FROM ingest_sources WHERE club_org_id IS NOT NULL AND university_id = $1
				AND kind = 'social' AND adapter = 'instagram_public' AND handle = 'briceample' AND enabled AND club_verified
				AND found_via = 'official_list' AND club_match_score IS NOT NULL`, uni); n != 1 {
				t.Fatalf("social sources %s = %d, want 1", when, n)
			}
			if n := pgCount(t, p, `SELECT count(*) FROM ingest_sources WHERE club_org_id IS NOT NULL AND university_id = $1`, uni); n != 2 {
				t.Fatalf("club sources %s = %d, want the site and the account", when, n)
			}
		}
		clubSources("after the list")
		if _, err := mod.Service.AdminRunSource(ctx, pad, list.Source.ID); err != nil {
			t.Fatal(err)
		}
		fetch.Set(bounList, ingest.Page{ContentType: "text/html", Body: append(b, []byte("<!-- changed -->")...)})
		tick()
		if n := pgCount(t, p, `SELECT count(*) FROM clubs WHERE university_id = $1`, uni); n != 5 {
			t.Fatalf("clubs after a second list = %d", n)
		}
		clubSources("after a second list")

		page := "https://kim.metu.edu.tr/tr/etkinlikler"
		if _, err := mod.Service.AdminCreateSource(ctx, pad, ingest.SourceInput{Kind: ingest.KindEvents,
			Adapter: ingest.AdapterHTMLPage, URL: page, Label: "Etkinlikler", UniversityID: uni}); err != nil {
			t.Fatal(err)
		}
		fetch.Set(page, ingest.Page{ContentType: "text/html", Body: []byte(eventsPage)})
		tick()
		tick()
		if n := pgCount(t, p, `SELECT count(*) FROM imported_events WHERE university_id = $1`, uni); n != 1 {
			t.Fatalf("imported events = %d", n)
		}
		l, err := mod.Service.ListImportedEvents(ctx, authz.Anonymous(), ingest.EventQuery{UniversityID: &uni})
		if err != nil || len(l.Items) != 1 || !strings.HasPrefix(l.Items[0].Event.Title, "Satranç Turnuvası") {
			t.Fatalf("public list = %+v %v", l, err)
		}
	})

	t.Run("fake extractor stores nothing", func(t *testing.T) {
		t.Parallel()
		p := newPGModules(t) // its own database: a module runs every due source of it
		ctx := t.Context()
		uni := p.world().uni(t)
		mod, fetch, tick := pgPipeline(t, p, ingest.FakeExtractor{})
		page := "https://kim.metu.edu.tr/tr/etkinlikler-fake"
		src, err := mod.Service.AdminCreateSource(ctx, pad, ingest.SourceInput{Kind: ingest.KindEvents,
			Adapter: ingest.AdapterHTMLPage, URL: page, Label: "Etkinlikler", UniversityID: uni})
		if err != nil {
			t.Fatal(err)
		}
		fetch.Set(page, ingest.Page{ContentType: "text/html", Body: []byte(eventsPage)})
		tick()
		if n := pgCount(t, p, `SELECT count(*) FROM imported_events WHERE university_id = $1`, uni); n != 0 {
			t.Fatalf("imported events from the fake extractor = %d, want 0", n)
		}
		if n := pgCount(t, p, `SELECT count(*) FROM ingest_runs WHERE source_id = $1 AND outcome = 'ok' AND found > 0 AND created = 0`,
			src.Source.ID); n != 1 {
			t.Fatalf("runs that found and stored nothing = %d, want 1", n)
		}
		if n := pgCount(t, p, `SELECT count(*) FROM ingest_sources WHERE id = $1 AND content_hash IS NULL`, src.Source.ID); n != 1 {
			t.Fatal("the fake extractor's page kept its body hash")
		}
		l, err := mod.Service.ListImportedEvents(ctx, authz.Anonymous(), ingest.EventQuery{UniversityID: &uni})
		if err != nil || len(l.Items) != 0 {
			t.Fatalf("public list = %+v %v", l, err)
		}
	})
}
