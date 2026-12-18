package ingest_test

import (
	"slices"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/ingest"
)

// matchEnv is a club with one imported account: its match to the club is by
// name only (unverified, read all the same).
type matchEnv struct {
	*env
	uni, club uuid.UUID
	src       ingest.Source
	posters   *recPosters
}

func newMatchEnv(t *testing.T, opts ...func(*ingest.Deps)) *matchEnv {
	t.Helper()
	rec := &recPosters{}
	opts = append(opts, func(d *ingest.Deps) { d.Posters = rec })
	m := &matchEnv{env: newEnv(t, ingest.Config{SourceDefaultEnabled: true}, opts...), posters: rec}
	m.uni = m.university(t, "SU", "Sabancı Üniversitesi", "example.org").ID
	var err error
	if m.club, _, err = m.dir.ImportClub(t.Context(), directory.ImportedClub{UniversityID: m.uni, Name: "Bilgisayar Kulübü",
		Category: directory.CategoryTechnology, Job: "test"}); err != nil {
		t.Fatal(err)
	}
	res, err := m.svc.AdminBulkAddSocialSources(t.Context(), admin(t), []ingest.BulkSocialItem{
		{UniversityID: m.uni, ClubName: "Bilgisayar Kulübü", Handle: "cssexample"}})
	if err != nil || res.Created != 1 || res.Rows[0].ClubVerified {
		t.Fatalf("bulk = %+v %v", res, err)
	}
	m.src = m.stored(t, *res.Rows[0].SourceID)
	return m
}

func (m *matchEnv) stored(t *testing.T, id uuid.UUID) ingest.Source {
	t.Helper()
	s, err := m.store.GetSource(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// add stores an event the source gave, in state st for rs.
func (m *matchEnv) add(t *testing.T, st ingest.Status, rs []string, edit func(*ingest.ImportedEvent)) ingest.ImportedEvent {
	t.Helper()
	ev := importedEvent(m.uni, &m.club, t0.Add(72*time.Hour))
	ev.SourceID, ev.Status, ev.ReviewReasons = &m.src.ID, st, rs
	if edit != nil {
		edit(&ev)
	}
	if err := m.store.InsertEvent(t.Context(), ev); err != nil {
		t.Fatal(err)
	}
	return ev
}

func (m *matchEnv) match(t *testing.T, id uuid.UUID, verified bool) ingest.Source {
	t.Helper()
	v, err := m.svc.AdminUpdateSource(t.Context(), admin(t), id, ingest.SourcePatch{ClubVerified: &verified})
	if err != nil {
		t.Fatal(err)
	}
	return v.Source
}

// want checks an event's state and its reasons.
func (m *matchEnv) want(t *testing.T, what string, id uuid.UUID, st ingest.Status, rs ...string) {
	t.Helper()
	ev, err := m.store.GetEvent(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Status != st || !slices.Equal([]string(ev.ReviewReasons), rs) {
		t.Errorf("%s: %s %v, want %s %v", what, ev.Status, ev.ReviewReasons, st, rs)
	}
}

// lastUpdate is the last audit record of a source's update.
func (m *matchEnv) lastUpdate(t *testing.T) audit.Event {
	t.Helper()
	evs := m.audit.Of(authz.IngestSourceUpdate)
	if len(evs) == 0 {
		t.Fatal("no audit record of the source's update")
	}
	return evs[len(evs)-1]
}

const unverified = string(ingest.ReviewUnverifiedClub)

// TestMatch_ConfirmPublishesWaitingEvents (BE-270): confirming a source's
// match publishes its events that waited for the match alone (their posters
// too); one with another reason keeps it and waits; what somebody decided,
// another source's event and a shared post's event stay as they are.
// Withdrawing the match sends the public ones back to the queue, but not one
// an admin had approved although the match was not verified.
func TestMatch_ConfirmPublishesWaitingEvents(t *testing.T) {
	t.Parallel()
	m := newMatchEnv(t)
	other := m.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage,
		URL: "https://baska.example.org/", UniversityID: m.uni, ClubOrgID: &m.club, Enabled: new(bool)})
	poster := uuid.NewV7()
	hidden, wrong := ingest.HiddenByAdmin, ingest.RejectWrongClub
	pend := ingest.StatusPendingReview
	alone := m.add(t, pend, []string{unverified}, func(e *ingest.ImportedEvent) { e.ImageFileID = &poster })
	doubtful := m.add(t, pend, []string{"low_confidence", unverified}, nil)
	facts := m.add(t, pend, []string{"low_confidence"}, nil)
	hid := m.add(t, ingest.StatusHidden, []string{unverified}, func(e *ingest.ImportedEvent) { e.HiddenReason = &hidden })
	rejected := m.add(t, ingest.StatusRejected, []string{unverified}, func(e *ingest.ImportedEvent) { e.RejectReason = &wrong })
	declined := m.add(t, ingest.StatusRejected, []string{unverified}, nil)
	shared := m.add(t, pend, []string{unverified}, func(e *ingest.ImportedEvent) { e.OwnerKey = fp("owner") })
	elsewhere := m.add(t, pend, []string{unverified}, func(e *ingest.ImportedEvent) { e.SourceID = &other.ID })
	approved := m.add(t, pend, []string{unverified}, nil)
	if _, err := m.svc.AdminApproveImportedEvent(t.Context(), admin(t), approved.ID); err != nil {
		t.Fatal(err)
	}
	decided := func(when string) {
		t.Helper()
		m.want(t, when+": hidden by an admin", hid.ID, ingest.StatusHidden, unverified)
		m.want(t, when+": rejected by an admin", rejected.ID, ingest.StatusRejected, unverified)
		m.want(t, when+": declined by the club", declined.ID, ingest.StatusRejected, unverified)
		m.want(t, when+": a shared post's", shared.ID, pend, unverified)
		m.want(t, when+": another source's", elsewhere.ID, pend, unverified)
		m.want(t, when+": approved by an admin", approved.ID, ingest.StatusImported, unverified)
		m.want(t, when+": waiting for its facts", facts.ID, pend, "low_confidence")
	}

	if s := m.match(t, m.src.ID, true); !s.ClubVerified || s.ClubMatchRefused {
		t.Fatalf("confirmed = %+v", s)
	}
	m.want(t, "confirmed: waited for the match alone", alone.ID, ingest.StatusImported)
	m.want(t, "confirmed: doubtful too", doubtful.ID, pend, "low_confidence")
	decided("confirmed")
	if p, w := m.posters.calls(); !slices.Equal(p, []uuid.UUID{poster}) || len(w) != 0 {
		t.Fatalf("confirmed: posters published %v, withdrawn %v", p, w)
	}
	if md := m.lastUpdate(t).Metadata; md["events_published"] != 1 || md["events_held"] != 0 {
		t.Fatalf("confirm's audit = %v", md)
	}
	// The same again moves nothing.
	m.match(t, m.src.ID, true)
	if _, ok := m.lastUpdate(t).Metadata["events_published"]; ok {
		t.Fatalf("second confirmation's audit = %v", m.lastUpdate(t).Metadata)
	}

	if s := m.match(t, m.src.ID, false); s.ClubVerified || !s.ClubMatchRefused || !s.Enabled {
		t.Fatalf("withdrawn = %+v", s)
	}
	m.want(t, "withdrawn: public before", alone.ID, pend, unverified)
	m.want(t, "withdrawn: doubtful", doubtful.ID, pend, "low_confidence")
	decided("withdrawn")
	if _, w := m.posters.calls(); !slices.Equal(w, []uuid.UUID{poster}) {
		t.Fatalf("withdrawn: posters withdrawn %v", w)
	}
	if md := m.lastUpdate(t).Metadata; md["events_published"] != 0 || md["events_held"] != 1 {
		t.Fatalf("withdrawal's audit = %v", md)
	}
}

// TestMatch_ConfirmReadsTheClubAgain (BE-270): the club's reasons are the ones
// it has now: a club marked sensitive since keeps its events in the queue.
func TestMatch_ConfirmReadsTheClubAgain(t *testing.T) {
	t.Parallel()
	m := newMatchEnv(t)
	ev := m.add(t, ingest.StatusPendingReview, []string{unverified}, nil)
	c, err := m.dirMem.GetClub(t.Context(), m.club)
	if err != nil {
		t.Fatal(err)
	}
	why, at := directory.SensitiveReason("philosophical_belief"), t0
	c.IsSensitive, c.SensitiveReason, c.SensitivitySetAt = true, &why, &at
	if _, err := m.dirMem.UpdateClub(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	m.match(t, m.src.ID, true)
	m.want(t, "a sensitive club's", ev.ID, ingest.StatusPendingReview, string(ingest.ReviewSensitiveClub))
}

// claim makes the club claimed.
func (m *matchEnv) claim(t *testing.T) {
	t.Helper()
	claimClub(t, m.env, m.club)
}

func claimClub(t *testing.T, e *env, club uuid.UUID) {
	t.Helper()
	c, err := e.dirMem.GetClub(t.Context(), club)
	if err != nil {
		t.Fatal(err)
	}
	c.ClaimStatus = directory.ClaimClaimed
	if _, err := e.dirMem.UpdateClub(t.Context(), c); err != nil {
		t.Fatal(err)
	}
}

// TestMatch_ConfirmPublishesNothingOf (BE-270): a confirmed match publishes
// nothing of an account that opted out, of a club that claimed its profile,
// nor of a site that no longer reads as the club's.
func TestMatch_ConfirmPublishesNothingOf(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(*testing.T, *matchEnv){
		"an account that opted out": func(t *testing.T, m *matchEnv) {
			t.Helper()
			m.optOut(t, ingest.PlatformInstagram, "cssexample")
		},
		"a claimed club": func(t *testing.T, m *matchEnv) {
			t.Helper()
			m.claim(t)
		},
		"a site that changed hands": func(t *testing.T, m *matchEnv) {
			t.Helper()
			s, why := m.src, ingest.PausedContentMismatch
			s.Enabled, s.PausedReason = false, &why
			if err := m.store.UpdateSource(t.Context(), s); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMatchEnv(t)
			set(t, m)
			ev := m.add(t, ingest.StatusPendingReview, []string{unverified}, nil)
			m.match(t, m.src.ID, true)
			m.want(t, name, ev.ID, ingest.StatusPendingReview, unverified)
		})
	}
}

// TestMatch_OfficialListPublishes_NotAWithdrawnMatch (BE-270): the official
// list that names the account vouches for its match and publishes what waited
// for it; once an admin withdrew the match, the list, read again, does not
// verify it nor publish anything, and an admin's new confirmation does.
func TestMatch_OfficialListPublishes_NotAWithdrawnMatch(t *testing.T) {
	t.Parallel()
	m := newMatchEnv(t)
	ev := m.add(t, ingest.StatusPendingReview, []string{unverified}, nil)
	list := m.source(t, ingest.SourceInput{Kind: ingest.KindClubList, Adapter: ingest.AdapterClubListSU, URL: suList,
		UniversityID: m.uni})
	m.fixture(t, suList, "sabanci_clubs.html", "text/html")
	m.run(t)
	if s := m.stored(t, m.src.ID); !s.ClubVerified {
		t.Fatalf("after the list = %+v", s)
	}
	m.want(t, "the list names the account", ev.ID, ingest.StatusImported)
	if a := m.lastUpdate(t); a.SystemJob != ingest.FetchDueJobName || a.Metadata["events_published"] != 1 ||
		a.Metadata["verified_by"] != string(ingest.FoundOfficialList) {
		t.Fatalf("audit = %+v", a)
	}

	m.match(t, m.src.ID, false)
	l := m.stored(t, list.ID)
	now := m.clk.Now()
	l.NextRunAt, l.ContentHash, l.ETag, l.LastModified = &now, nil, nil, nil
	if err := m.store.UpdateSource(t.Context(), l); err != nil {
		t.Fatal(err)
	}
	m.run(t)
	if r := m.runs(t, list.ID); len(r) != 2 || r[0].Outcome != ingest.OutcomeOK {
		t.Fatalf("list runs = %+v", r)
	}
	if s := m.stored(t, m.src.ID); s.ClubVerified || !s.ClubMatchRefused {
		t.Fatalf("the list overruled the admin: %+v", s)
	}
	m.want(t, "a withdrawn match", ev.ID, ingest.StatusPendingReview, unverified)
	if s := m.match(t, m.src.ID, true); !s.ClubVerified || s.ClubMatchRefused {
		t.Fatalf("confirmed again = %+v", s)
	}
	m.want(t, "confirmed again", ev.ID, ingest.StatusImported)
}

// TestMatch_WithdrawnDuringARun (BE-270): an admin withdraws a club site's
// match while the site is being read: what the run stored as public by the
// match it had read goes to the queue when the run ends; confirmed during a
// run, what it held is public.
func TestMatch_WithdrawnDuringARun(t *testing.T) {
	t.Parallel()
	m := newMatchEnv(t)
	const url = "https://bilgisayar.example.org/"
	site := m.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage, URL: url,
		Label: "Bilgisayar Kulübü", UniversityID: m.uni, ClubOrgID: &m.club})
	due := func(line string, during bool) {
		t.Helper()
		m.fetch.Set(url, ingest.Page{ContentType: "text/html", Body: clubSite("Bilgisayar Kulübü", line, "")})
		m.ext.script = func(req ingest.ExtractRequest) (ingest.Extraction, error) {
			if _, err := m.svc.AdminUpdateSource(t.Context(), admin(t), site.ID, ingest.SourcePatch{ClubVerified: &during}); err != nil {
				t.Error(err)
			}
			return ingest.FakeExtractor{}.Extract(t.Context(), req)
		}
		s := m.stored(t, site.ID)
		now := m.clk.Now()
		s.NextRunAt = &now
		if err := m.store.UpdateSource(t.Context(), s); err != nil {
			t.Fatal(err)
		}
		m.run(t)
	}
	due("Yazılım Gecesi 20 Kasım 2026 19:00", false)
	first := byTitle(t, m.env, "Yazılım Gecesi")
	m.want(t, "withdrawn during the run", first.ID, ingest.StatusPendingReview, unverified)
	due("Donanım Atölyesi 21 Kasım 2026 18:00", true)
	m.want(t, "confirmed during the next run", byTitle(t, m.env, "Donanım Atölyesi").ID, ingest.StatusImported)
	m.want(t, "confirmed: the first", first.ID, ingest.StatusImported)
}

// TestMatch_PostersAtOnce (BE-270): the confirmation copies only the first
// posters of what it publishes to public media; files.publish_public makes the
// other copies.
func TestMatch_PostersAtOnce(t *testing.T) {
	t.Parallel()
	m := newMatchEnv(t)
	var ids []uuid.UUID
	for range 25 {
		ids = append(ids, m.add(t, ingest.StatusPendingReview, []string{unverified}, func(e *ingest.ImportedEvent) {
			id := uuid.NewV7()
			e.ImageFileID = &id
		}).ID)
	}
	m.match(t, m.src.ID, true)
	for _, id := range ids {
		m.want(t, "published", id, ingest.StatusImported)
	}
	if p, _ := m.posters.calls(); len(p) != 20 {
		t.Fatalf("posters copied at once = %d", len(p))
	}
}

// TestAdmin_DisableHoldsAPausedSource (BE-270): an account waiting for its
// match that an admin turns down (enabled=false) is paused by the admin: the
// official list that names it later does not start it.
func TestAdmin_DisableHoldsAPausedSource(t *testing.T) {
	t.Parallel()
	m := newMatchEnv(t)
	s, why, off := m.src, ingest.PausedMatchReview, false
	s.Enabled, s.PausedReason, s.NextRunAt = false, &why, nil
	if err := m.store.UpdateSource(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if _, err := m.svc.AdminUpdateSource(t.Context(), admin(t), s.ID, ingest.SourcePatch{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	if got := m.stored(t, s.ID); got.Enabled || deref(got.PausedReason) != ingest.PausedAdmin {
		t.Fatalf("turned down = %+v", got)
	}
	m.source(t, ingest.SourceInput{Kind: ingest.KindClubList, Adapter: ingest.AdapterClubListSU, URL: suList,
		UniversityID: m.uni})
	m.fixture(t, suList, "sabanci_clubs.html", "text/html")
	m.run(t)
	if got := m.stored(t, s.ID); got.Enabled || deref(got.PausedReason) != ingest.PausedAdmin {
		t.Fatalf("after the list = %+v", got)
	}
}
