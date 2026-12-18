package ingest_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"uuid"

	"koro/internal/ingest"
	"koro/internal/orgs"
)

// The sources another source named go by its match (BE-273, match_events.go).

// named stores a source that parent named, with parent's match, and one event
// of it in state st for rs.
func (m *matchEnv) named(t *testing.T, parent ingest.Source, st ingest.Status, rs ...string) (ingest.Source, ingest.ImportedEvent) {
	t.Helper()
	row := src(m.uni, ingest.KindEvents, ingest.AdapterHTMLPage)
	row.ClubOrgID, row.ParentID, row.IntervalSeconds, row.Enabled = &m.club, &parent.ID, 0, true
	row.ClubVerified, row.ClubMatchRefused = parent.ClubVerified, parent.ClubMatchRefused
	out, _, err := m.store.InsertSource(t.Context(), row)
	if err != nil {
		t.Fatal(err)
	}
	return out, m.add(t, st, rs, func(e *ingest.ImportedEvent) { e.SourceID = &out.ID })
}

func (m *matchEnv) site(t *testing.T, url string) ingest.Source {
	t.Helper()
	return m.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage, URL: url,
		Label: "Bilgisayar Kulübü", UniversityID: m.uni, ClubOrgID: &m.club})
}

// wantMatch checks a source's stored match.
func (m *matchEnv) wantMatch(t *testing.T, what string, id uuid.UUID, verified, refused, decided bool) {
	t.Helper()
	if s := m.stored(t, id); s.ClubVerified != verified || s.ClubMatchRefused != refused || s.ClubMatchDecided != decided {
		t.Errorf("%s: verified %v refused %v decided %v, want %v %v %v", what, s.ClubVerified, s.ClubMatchRefused,
			s.ClubMatchDecided, verified, refused, decided)
	}
}

// TestMatch_SourcesItNamedFollow (BE-273): withdrawing a site's match withdraws
// it of the pages and the calendar it named, however deep, and sends their
// public events back to the queue; confirming it again gives them back. A page
// whose own match an admin decided on keeps it, with what that page named,
// either way; so does an event an admin approved or hid.
func TestMatch_SourcesItNamedFollow(t *testing.T) {
	t.Parallel()
	m := newMatchEnv(t)
	const pub, pend = ingest.StatusImported, ingest.StatusPendingReview
	site := m.site(t, "https://bilgisayar.example.org/")
	page, pageEv := m.named(t, site, pub)
	deep, deepEv := m.named(t, page, pub)
	own, ownEv := m.named(t, site, pub)
	under, underEv := m.named(t, own, pub)
	turned, turnedEv := m.named(t, site, pub)
	hidden := ingest.HiddenByAdmin
	hid := m.add(t, ingest.StatusHidden, nil, func(e *ingest.ImportedEvent) { e.SourceID, e.HiddenReason = &page.ID, &hidden })
	approved := m.add(t, pub, []string{unverified}, func(e *ingest.ImportedEvent) { e.SourceID = &deep.ID })
	doubtful := m.add(t, pend, []string{"low_confidence"}, func(e *ingest.ImportedEvent) { e.SourceID = &deep.ID })
	other := m.site(t, "https://baska.example.org/")
	_, otherEv := m.named(t, other, pub)

	// The admin's own decisions: one page is the club's, one is not.
	m.match(t, own.ID, true)
	m.match(t, turned.ID, false)
	decided := func(when string) {
		t.Helper()
		m.wantMatch(t, when+": confirmed itself", own.ID, true, false, true)
		m.want(t, when+": confirmed itself", ownEv.ID, pub)
		m.wantMatch(t, when+": named by it", under.ID, true, false, false)
		m.want(t, when+": named by it", underEv.ID, pub)
		m.wantMatch(t, when+": withdrawn itself", turned.ID, false, true, true)
		m.want(t, when+": withdrawn itself", turnedEv.ID, pend, unverified)
		m.want(t, when+": hidden by an admin", hid.ID, ingest.StatusHidden)
		m.want(t, when+": approved by an admin", approved.ID, pub, unverified)
		m.want(t, when+": another site's page", otherEv.ID, pub)
	}
	decided("before")

	m.match(t, site.ID, false)
	m.wantMatch(t, "withdrawn: page", page.ID, false, true, false)
	m.wantMatch(t, "withdrawn: page of the page", deep.ID, false, true, false)
	m.want(t, "withdrawn: page's", pageEv.ID, pend, unverified)
	m.want(t, "withdrawn: page's page's", deepEv.ID, pend, unverified)
	decided("withdrawn")
	if md := m.lastUpdate(t).Metadata; md["events_held"] != 2 || md["child_sources"] != 2 || md["events_published"] != 0 {
		t.Fatalf("withdrawal's audit = %v", md)
	}

	m.match(t, site.ID, true)
	m.wantMatch(t, "confirmed: page", page.ID, true, false, false)
	m.wantMatch(t, "confirmed: page of the page", deep.ID, true, false, false)
	m.want(t, "confirmed: page's", pageEv.ID, pub)
	m.want(t, "confirmed: page's page's", deepEv.ID, pub)
	m.want(t, "confirmed: doubtful", doubtful.ID, pend, "low_confidence")
	decided("confirmed")
	if md := m.lastUpdate(t).Metadata; md["events_published"] != 2 || md["child_sources"] != 2 {
		t.Fatalf("confirmation's audit = %v", md)
	}

	// The same again moves nothing; a page still on an older match follows now.
	m.match(t, site.ID, true)
	if _, ok := m.lastUpdate(t).Metadata["child_sources"]; ok {
		t.Fatalf("second confirmation's audit = %v", m.lastUpdate(t).Metadata)
	}
	if err := m.store.SetClubMatch(t.Context(), []uuid.UUID{page.ID}, false, true); err != nil {
		t.Fatal(err)
	}
	m.match(t, site.ID, true)
	m.wantMatch(t, "left behind", page.ID, true, false, false)
}

// TestMatch_ConfirmPublishesNothingUnder (BE-273): a confirmed match makes
// nothing public of the pages of a site that no longer reads as the club's, nor
// of the pages of an account that opted out.
func TestMatch_ConfirmPublishesNothingUnder(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(*testing.T, *matchEnv) ingest.Source{
		"a site that changed hands": func(t *testing.T, m *matchEnv) ingest.Source {
			t.Helper()
			s, why := m.site(t, "https://bilgisayar.example.org/"), ingest.PausedContentMismatch
			s.Enabled, s.PausedReason = false, &why
			if err := m.store.UpdateSource(t.Context(), s); err != nil {
				t.Fatal(err)
			}
			return s
		},
		"an account that opted out": func(t *testing.T, m *matchEnv) ingest.Source {
			t.Helper()
			s := m.lumaPage(t, m.uni, m.club, "/ornekbilgisayar", nil)
			m.optOut(t, ingest.PlatformLuma, "ornekbilgisayar")
			return s
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMatchEnv(t)
			parent := set(t, m)
			m.match(t, parent.ID, false)
			_, ev := m.named(t, m.stored(t, parent.ID), ingest.StatusPendingReview, unverified)
			m.match(t, parent.ID, true)
			m.want(t, name, ev.ID, ingest.StatusPendingReview, unverified)
		})
	}
}

// TestMatch_SourceNamedLaterFollows (BE-273): the calendar a club's site names
// has the site's match as it is then, a withdrawn one too; and when the match is
// withdrawn while the site is being read, the calendar it named with the match
// it had read is judged by the one that holds when the run ends.
func TestMatch_SourceNamedLaterFollows(t *testing.T) {
	t.Parallel()
	for name, during := range map[string]bool{"withdrawn before the run": false, "withdrawn during the run": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fetch := &hookFetcher{MemFetcher: ingest.NewMemFetcher(), before: func() {}}
			m := newMatchEnv(t, func(d *ingest.Deps) { d.Fetcher = fetch })
			const url = "https://bilgisayar.example.org/"
			site := m.site(t, url)
			if during {
				fetch.before = func() { m.match(t, site.ID, false) } // the run has read the source, not yet its page
			} else {
				m.match(t, site.ID, false)
			}
			m.ext.script = func(ingest.ExtractRequest) (ingest.Extraction, error) { return ingest.Extraction{}, nil }
			body := strings.Replace(string(clubSite("Bilgisayar Kulübü", "Yazılım Gecesi 20 Kasım 2026 19:00", "")), "<head>",
				`<head><link rel="alternate" type="text/calendar" href="/takvim.ics">`, 1)
			fetch.Set(url, ingest.Page{ContentType: "text/html", Body: []byte(body)})
			m.run(t)
			if m.ext.count() != 1 {
				t.Fatalf("the site was read %d times", m.ext.count())
			}
			line, err := m.store.LockDescendants(t.Context(), site.ID)
			if err != nil || len(line) != 1 || line[0].URL != url+"takvim.ics" {
				t.Fatalf("named = %+v %v", line, err)
			}
			m.wantMatch(t, "the calendar", line[0].ID, false, true, false)
		})
	}
}

// hookFetcher calls before ahead of each fetch.
type hookFetcher struct {
	*ingest.MemFetcher
	before func()
}

func (f *hookFetcher) Fetch(ctx context.Context, req ingest.FetchRequest) (ingest.Page, error) {
	f.before()
	return f.MemFetcher.Fetch(ctx, req)
}

// countingOrgs counts the batch reads of the org directory.
type countingOrgs struct {
	orgs.Service
	mu   sync.Mutex
	many [][]uuid.UUID
	one  int
}

func (o *countingOrgs) GetMany(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]orgs.OrgSummary, error) {
	o.mu.Lock()
	o.many = append(o.many, slices.Clone(ids))
	o.mu.Unlock()
	return o.Service.GetMany(ctx, ids)
}

func (o *countingOrgs) Get(ctx context.Context, id uuid.UUID) (orgs.OrgSummary, error) {
	o.mu.Lock()
	o.one++
	o.mu.Unlock()
	return o.Service.Get(ctx, id)
}

// TestAdmin_SourceListClubNamesAndRefusedMatches (BE-273): a page of sources
// carries its clubs' names with one read, whatever its length; a source alone
// carries its club's too; the withdrawn matches are a list of their own, apart
// from the ones that wait for a decision.
func TestAdmin_SourceListClubNamesAndRefusedMatches(t *testing.T) {
	t.Parallel()
	dir := &countingOrgs{}
	m := newMatchEnv(t, func(d *ingest.Deps) { dir.Service, d.Orgs = d.Orgs.(orgs.Service), dir })
	refused := m.site(t, "https://yanlis.example.org/")
	m.match(t, refused.ID, false)
	for range 5 {
		m.site(t, "https://k"+next()+".example.org/")
	}
	m.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage,
		URL: "https://uni.example.org/etkinlik", UniversityID: m.uni})

	list := func(f ingest.SourceFilter) ingest.SourcePage {
		t.Helper()
		dir.many, dir.one = nil, 0
		p, err := m.svc.AdminListSources(t.Context(), admin(t), ingest.SourceQuery{Filter: f, Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		if len(dir.many) != 1 || !slices.Equal(dir.many[0], []uuid.UUID{m.club}) || dir.one != 0 {
			t.Fatalf("names read as %v and %d alone, want one read of one club", dir.many, dir.one)
		}
		return p
	}
	if p := list(ingest.SourceFilter{}); len(p.Items) != 8 || p.ClubNames[m.club] != "Bilgisayar Kulübü" || len(p.ClubNames) != 1 {
		t.Fatalf("all = %d, names %v", len(p.Items), p.ClubNames)
	}
	yes, no := true, false
	if p := list(ingest.SourceFilter{ClubVerified: &no, ClubMatchRefused: &no}); len(p.Items) != 1 || p.Items[0].ID != m.src.ID {
		t.Fatalf("match queue = %+v", p.Items)
	}
	if p := list(ingest.SourceFilter{ClubMatchRefused: &yes}); len(p.Items) != 1 || p.Items[0].ID != refused.ID {
		t.Fatalf("withdrawn matches = %+v", p.Items)
	}
	v, err := m.svc.AdminGetSource(t.Context(), admin(t), refused.ID)
	if err != nil || v.ClubName != "Bilgisayar Kulübü" {
		t.Fatalf("one source's club = %q %v", v.ClubName, err)
	}
}
