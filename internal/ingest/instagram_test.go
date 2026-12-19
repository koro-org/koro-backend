package ingest_test

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/ingest"
	"koro/internal/orgs"
	"koro/internal/platform/crypto"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/problem/problemtest"
)

// testEnvelope seals the tokens of the tests.
func testEnvelope(t *testing.T) *crypto.Envelope {
	t.Helper()
	kek, err := crypto.NewLocalKEK([]crypto.Key{{ID: "test", Secret: bytes.Repeat([]byte{7}, crypto.KeySize)}})
	if err != nil {
		t.Fatal(err)
	}
	env, err := crypto.NewEnvelope(kek)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// testIndexer digests the withdrawn accounts of the tests.
func testIndexer(t *testing.T) *crypto.Indexer {
	t.Helper()
	x, err := crypto.NewIndexer(bytes.Repeat([]byte{9}, crypto.MinMACKeySize))
	if err != nil {
		t.Fatal(err)
	}
	return x
}

// instagramEnv is socialEnv whose club may connect its Instagram account (the
// fake provider) and whose club_admin is a member of it.
type instagramEnv struct {
	*socialEnv
	login *ingest.FakeInstagramLogin
	admin authz.Actor
	acc   ingest.InstagramAccount
}

// newInstagramEnv builds it; the club's account is handle, which is also a
// public source of the club.
func newInstagramEnv(t *testing.T, handle string, opts ...func(*ingest.Deps)) *instagramEnv {
	t.Helper()
	e := &instagramEnv{login: ingest.NewFakeInstagramLogin(testReturnURL), acc: clubAccount(handle)}
	e.login.SetAccount(e.acc)
	e.socialEnv = newSocialEnv(t, ingest.Config{InstagramDeletionURL: "https://koro.example.org/veri-silme"}, handle,
		append([]func(*ingest.Deps){func(d *ingest.Deps) {
			d.Instagram, d.Sealer, d.Indexer = e.login, testEnvelope(t), testIndexer(t)
		}}, opts...)...)
	e.admin = e.newAdmin(t, e.club)
	return e
}

// newAdmin is a club_admin of a club, as orgs knows it.
func (e *instagramEnv) newAdmin(t *testing.T, club uuid.UUID) authz.Actor {
	t.Helper()
	a := clubAdmin(club)
	now := t0
	if _, err := e.orgsMem.InsertMember(t.Context(), orgs.Membership{ID: uuid.NewV7(), OrgID: club, UserID: a.UserID,
		Role: authz.MemberClubAdmin, Status: orgs.MemberActive, Source: orgs.SourceClaim, JoinedAt: &now}); err != nil {
		t.Fatal(err)
	}
	return a
}

func (e *instagramEnv) newClub(t *testing.T, name string) uuid.UUID {
	t.Helper()
	club, _, err := e.dir.ImportClub(t.Context(), directory.ImportedClub{UniversityID: e.uni.ID, Name: name,
		Category: directory.CategoryArts, Job: "test"})
	if err != nil {
		t.Fatal(err)
	}
	return club
}

func (e *instagramEnv) setStatus(t *testing.T, club uuid.UUID, st orgs.Status) {
	t.Helper()
	o, err := e.orgsMem.GetOrg(t.Context(), club)
	if err != nil {
		t.Fatal(err)
	}
	o.Status = st
	if st == orgs.StatusClosed {
		now := t0
		o.ClosedAt = &now
	}
	if _, err := e.orgsMem.UpdateOrg(t.Context(), o); err != nil {
		t.Fatal(err)
	}
}

// start is the admin's first call; it returns the state Instagram sends back.
func (e *instagramEnv) start(t *testing.T, a authz.Actor, club uuid.UUID) string {
	t.Helper()
	r, err := e.svc.StartInstagram(t.Context(), a, club)
	if err != nil {
		t.Fatalf("StartInstagram: %v", err)
	}
	u, err := url.Parse(r.AuthorizeURL)
	if err != nil || u.Query().Get("state") == "" || !r.ExpiresAt.Equal(e.clk.Now().UTC().Add(10*time.Minute)) {
		t.Fatalf("start = %+v %v", r, err)
	}
	return u.Query().Get("state")
}

func (e *instagramEnv) connectAs(t *testing.T, a authz.Actor, club uuid.UUID, acc ingest.InstagramAccount) (ingest.InstagramView, error) {
	t.Helper()
	e.login.Forget() // a new consent has a new code
	return e.svc.ConnectInstagram(t.Context(), a, club, "fake-"+acc.Username, e.start(t, a, club))
}

func (e *instagramEnv) connect(t *testing.T) ingest.Source {
	t.Helper()
	v, err := e.connectAs(t, e.admin, e.club, e.acc)
	if err != nil || v.State != ingest.InstagramConnected {
		t.Fatalf("connect = %+v %v", v, err)
	}
	return e.connected(t, e.club)
}

// connected is the club's connected source.
func (e *instagramEnv) connected(t *testing.T, club uuid.UUID) ingest.Source {
	t.Helper()
	srcs, err := e.store.ListSources(t.Context(), ingest.SourceFilter{ClubOrgID: &club, Kind: ingest.KindSocial}, nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range srcs {
		if s.Adapter == ingest.AdapterInstagramGraph {
			return s
		}
	}
	t.Fatal("no connected source")
	return ingest.Source{}
}

func (e *instagramEnv) connection(t *testing.T, source uuid.UUID) ingest.InstagramConnection {
	t.Helper()
	c, err := e.store.LockInstagramConnection(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (e *instagramEnv) view(t *testing.T, a authz.Actor, club uuid.UUID) ingest.InstagramView {
	t.Helper()
	v, err := e.svc.GetInstagram(t.Context(), a, club)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func (e *instagramEnv) upkeep(t *testing.T) {
	t.Helper()
	if err := e.mod.InstagramUpkeepForTest(t.Context()); err != nil {
		t.Fatalf("upkeep: %v", err)
	}
}

// wantPaused checks why a source is paused ("" it runs).
func (e *instagramEnv) wantPaused(t *testing.T, step string, src ingest.Source, want ingest.PausedReason) {
	t.Helper()
	got := e.get(t, src)
	if deref(got.PausedReason) != want || got.Enabled != (want == "") {
		t.Errorf("%s: %s enabled %v paused %q, want %q", step, got.Adapter, got.Enabled, deref(got.PausedReason), want)
	}
}

// TestInstagram_ConnectReadsThePostsInsteadOfThePublicPage (BE-226, R-006 §4.9):
// the club's admin connects the club's account: a verified source of its own,
// the public one paused (connected). What that one had read stays the club's and
// is not read again; a new post is read through the connection, at no cost, and
// its event is public with the account's name. The token is stored sealed, and
// neither it, the code, the state nor the account's name is in the audit log or
// the log.
func TestInstagram_ConnectReadsThePostsInsteadOfThePublicPage(t *testing.T) {
	t.Parallel()
	e := newInstagramEnv(t, "robotik.kulubu")
	e.feed.SetAccount("robotik.kulubu", ingest.AccountOK, igPost("OLD", t0.Add(-time.Hour), workshopCaption))
	e.setScript(func(req ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
		d := workshop(0.95)
		if strings.Contains(req.Text, "Dron") {
			d.Title, d.Evidence = "Dron Atölyesi", "Dron Atölyesi 21 Kasım 2026 18:00'de B-201'de"
			d.StartDate = "2026-11-21"
		}
		return []ingest.DraftCandidate{d}, nil
	})
	e.poll(t)
	if evs := e.events(t); len(evs) != 1 || *evs[0].SourceID != e.source.ID {
		t.Fatalf("events of the public page = %+v", evs)
	}
	if v := e.view(t, e.admin, e.club); !v.Available || v.State != ingest.InstagramNone || v.Username != "" || v.Reading {
		t.Fatalf("before = %+v", v)
	}

	state := e.start(t, e.admin, e.club)
	v, err := e.svc.ConnectInstagram(t.Context(), e.admin, e.club, " fake-robotik.kulubu#_", state)
	if err != nil || v.State != ingest.InstagramConnected || v.Username != "robotik.kulubu" || !v.Reading || !v.ConnectedAt.Equal(t0) {
		t.Fatalf("connect = %+v %v", v, err)
	}
	src := e.connected(t, e.club)
	if !src.Enabled || !src.ClubVerified || src.Handle == nil || *src.Handle != "robotik.kulubu" ||
		deref(src.PlatformAccountID) != e.acc.ID || src.UniversityID != e.uni.ID || src.NextRunAt == nil {
		t.Fatalf("connected source = %+v", src)
	}
	e.wantPaused(t, "connected", e.source, ingest.PausedConnected)

	// The public page has a newer post: nobody asks for it any more.
	e.feed.AddPosts("robotik.kulubu", igPost("PUB", t0.Add(time.Hour), workshopCaption))
	e.login.SetAccount(e.acc, igPost("OLD", t0.Add(-time.Hour), workshopCaption),
		igPost("NEW", t0.Add(time.Hour), "Dron Atölyesi 21 Kasım 2026 18:00'de B-201'de"))
	asked, calls := len(e.feed.Requests()), e.ext.count()
	e.clk.Advance(7 * time.Hour)
	if res := e.poll(t); res.Accounts != 1 || res.Posts != 1 || res.Calls != 1 {
		t.Fatalf("poll of the connection = %+v", res)
	}
	if len(e.feed.Requests()) != asked || e.ext.count() != calls+1 {
		t.Fatalf("the public page was read, or the old post again: %d requests, %d calls", len(e.feed.Requests())-asked, e.ext.count()-calls)
	}
	evs := e.events(t)
	if len(evs) != 2 {
		t.Fatalf("events = %+v", evs)
	}
	for _, ev := range evs {
		if ev.SourceID == nil || *ev.SourceID != src.ID || ev.Status != ingest.StatusImported || deref(ev.SourceHandle) != "robotik.kulubu" {
			t.Errorf("event = %+v, want the connection's, public", ev)
		}
	}
	if got := e.get(t, src); deref(got.CursorAt) != t0.Add(time.Hour) || got.ProviderHint != nil || got.LastOKAt == nil {
		t.Errorf("source after the poll = %+v", got)
	}
	if v := e.view(t, e.admin, e.club); v.LastReadAt == nil {
		t.Errorf("view after the poll = %+v", v)
	}
	// K-11: the new events are the club's suggestions, and its admin hears of them.
	if p, err := e.svc.ListSuggestions(t.Context(), e.admin, e.club, ingest.EventQuery{}); err != nil || len(p.Items) != 2 {
		t.Errorf("suggestions = %+v %v", p, err)
	}
	if len(e.sender.msgs) != 1 || e.sender.msgs[0].Template != "ingest.suggestions_new" || *e.sender.msgs[0].UserID != e.admin.UserID {
		t.Errorf("notices = %+v", e.sender.msgs)
	}

	c := e.connection(t, src.ID)
	raw, err := testEnvelope(t).Open(t.Context(), ingest.InstagramPurposePrefix+e.acc.ID, c.AccessTokenEnc)
	if err != nil || e.login.Live(e.acc.ID) != 1 || bytes.Contains(c.AccessTokenEnc, raw) {
		t.Fatalf("stored token: %v", err)
	}
	if _, err := testEnvelope(t).Open(t.Context(), ingest.InstagramPurposePrefix+"1", c.AccessTokenEnc); err == nil {
		t.Error("the token opens as another account's")
	}
	recs := e.audit.Of(authz.IngestInstagramConnect)
	if len(recs) != 1 || recs[0].ActorUserID == nil || *recs[0].ActorUserID != e.admin.UserID || *recs[0].OrgID != e.club {
		t.Fatalf("audit = %+v", recs)
	}
	for _, secret := range []string{string(raw), state, "fake-robotik", "robotik.kulubu", e.acc.ID} {
		for _, r := range recs {
			for k, v := range r.Metadata {
				if s, ok := v.(string); ok && strings.Contains(s, secret) {
					t.Errorf("audit %s shows %q", k, secret)
				}
			}
		}
		if strings.Contains(e.logs.String(), secret) {
			t.Errorf("the log shows %q", secret)
		}
	}
}

// TestInstagram_OverTheGraphAPI (BE-226): the same flow with the real adapter
// against a local Instagram: code, two tokens, the account, the posts; then the
// owner removes the app and the next poll finds it out. Nothing of the token in
// the log.
func TestInstagram_OverTheGraphAPI(t *testing.T) {
	t.Parallel()
	srv := newFakeMeta(t)
	e := newInstagramEnv(t, "meta_kulubu", func(d *ingest.Deps) { d.Instagram = newMetaLogin(t, srv) })
	srv.set(e.acc, igPost("M1", t0.Add(-time.Hour), workshopCaption))
	e.setScript(func(ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
		return []ingest.DraftCandidate{workshop(0.95)}, nil
	})
	if _, err := e.svc.ConnectInstagram(t.Context(), e.admin, e.club, srv.consent(e.acc.ID), e.start(t, e.admin, e.club)); err != nil {
		t.Fatal(err)
	}
	src := e.connected(t, e.club)
	e.poll(t)
	evs := e.events(t)
	if len(evs) != 1 || evs[0].SourceURL != "https://www.instagram.com/p/M1/" || evs[0].Confidence < 0.9 {
		t.Fatalf("events = %+v, want the post's at full trust", evs)
	}
	srv.removeApp(e.acc.ID)
	e.clk.Advance(7 * time.Hour)
	e.poll(t)
	if c := e.connection(t, src.ID); c.Active() || *c.EndedReason != ingest.EndedRefused {
		t.Fatalf("connection = %+v", c)
	}
	if l := e.logs.String(); strings.Contains(l, "long-lived-") || strings.Contains(l, "short-") || strings.Contains(l, "code-") ||
		strings.Contains(l, testAppKey) {
		t.Errorf("the log shows a credential: %s", l)
	}
}

// TestInstagram_StateIsOneUseAndItsOwners (BE-226): a state works once, for ten
// minutes, for the session, the user and the club it was given to; anything else
// is refused before the code is looked at, and a refused attempt of another does
// not use it up.
func TestInstagram_StateIsOneUseAndItsOwners(t *testing.T) {
	t.Parallel()
	e := newInstagramEnv(t, "durum_kulubu")
	second := e.newClub(t, "Dans Kulübü")
	both := e.admin
	both.Memberships = append(both.Memberships, authz.Membership{OrgID: second, OrgKind: authz.OrgClub, Role: authz.MemberClubAdmin})
	state := e.start(t, both, e.club)
	otherSession, colleague := both, e.newAdmin(t, e.club)
	otherSession.SessionID = uuid.NewV7()
	colleague.SessionID = both.SessionID
	try := func(a authz.Actor, club uuid.UUID, state string) error {
		_, err := e.svc.ConnectInstagram(t.Context(), a, club, "fake-durum_kulubu", state)
		return err
	}
	for name, err := range map[string]error{
		"another session": try(otherSession, e.club, state), "another user": try(colleague, e.club, state),
		"another club": try(both, second, state), "made up": try(both, e.club, strings.Repeat("A", 43)),
		"not a state": try(both, e.club, "x"), "empty": try(both, e.club, ""),
	} {
		if err == nil {
			t.Fatalf("%s: connected", name)
		}
		problemtest.WantProblem(t, err, 422, "ingest.instagram_state_invalid")
	}
	if n := e.login.Calls("Exchange"); n != 0 {
		t.Fatalf("a refused state had its code exchanged %d times", n)
	}
	if err := try(both, e.club, state); err != nil {
		t.Fatalf("its owner = %v", err)
	}
	problemtest.WantProblem(t, try(both, e.club, state), 422, "ingest.instagram_state_invalid")

	late := e.start(t, both, e.club)
	e.clk.Advance(10 * time.Minute)
	problemtest.WantProblem(t, try(both, e.club, late), 422, "ingest.instagram_state_invalid")
	if err := e.mod.PurgeForTest(t.Context()); err != nil {
		t.Fatal(err)
	}

	// The state is used up whatever comes of the code.
	failed := e.start(t, both, e.club)
	_, err := e.svc.ConnectInstagram(t.Context(), both, e.club, "never-given", failed)
	problemtest.WantProblem(t, err, 422, "ingest.instagram_code_refused")
	problemtest.WantProblem(t, try(both, e.club, failed), 422, "ingest.instagram_state_invalid")
	_, err = e.svc.ConnectInstagram(t.Context(), both, e.club, strings.Repeat("c", 3000), e.start(t, both, e.club))
	if code, _ := problemtest.StatusCode(err); code != 422 {
		t.Fatalf("an endless code = %v", err)
	}
}

// TestInstagram_AuthorisationIsAskedAgain (BE-226): who may connect is decided
// at each call, not when the attempt began: an admin who lost the role, a club
// suspended or closed meanwhile connect nothing. A member, another club's admin
// and the platform's staff never may; a suspended club may still disconnect.
func TestInstagram_AuthorisationIsAskedAgain(t *testing.T) {
	t.Parallel()
	e := newInstagramEnv(t, "yetki_kulubu")
	ctx := t.Context()
	state := e.start(t, e.admin, e.club)
	demoted := e.admin
	demoted.Memberships = []authz.Membership{{OrgID: e.club, OrgKind: authz.OrgClub, Role: authz.MemberMember}}
	_, err := e.svc.ConnectInstagram(ctx, demoted, e.club, "fake-yetki_kulubu", state)
	problemtest.WantErr(t, err, authz.ErrForbidden)
	e.setStatus(t, e.club, orgs.StatusSuspended)
	_, err = e.svc.ConnectInstagram(ctx, e.admin, e.club, "fake-yetki_kulubu", state)
	problemtest.WantErr(t, err, orgs.ErrOrgSuspended)
	_, err = e.svc.StartInstagram(ctx, e.admin, e.club)
	problemtest.WantErr(t, err, orgs.ErrOrgSuspended)
	e.setStatus(t, e.club, orgs.StatusActive)

	stranger := clubAdmin(uuid.NewV7())
	for name, tc := range map[string]struct {
		a    authz.Actor
		want error
	}{"member": {member(e.club), authz.ErrForbidden}, "platform admin": {admin(t), authz.ErrForbidden},
		"another club's admin": {stranger, authz.ErrNotFound}} {
		_, get := e.svc.GetInstagram(ctx, tc.a, e.club)
		_, start := e.svc.StartInstagram(ctx, tc.a, e.club)
		_, connect := e.svc.ConnectInstagram(ctx, tc.a, e.club, "c", state)
		_, leave := e.svc.DisconnectInstagram(ctx, tc.a, e.club)
		for _, err := range []error{get, start, connect, leave} {
			if !errors.Is(err, tc.want) {
				t.Errorf("%s = %v, want %v", name, err, tc.want)
			}
		}
	}
	if e.login.Calls("Exchange") != 0 {
		t.Fatal("a code was exchanged without the right")
	}
	src := e.connect(t)
	e.setStatus(t, e.club, orgs.StatusSuspended)
	if v := e.view(t, e.admin, e.club); v.State != ingest.InstagramConnected || v.Reading {
		t.Errorf("a suspended club's view = %+v", v)
	}
	if _, err := e.svc.DisconnectInstagram(ctx, e.admin, e.club); err != nil {
		t.Fatalf("a suspended club disconnects = %v", err)
	}
	if e.connection(t, src.ID).Active() {
		t.Error("still connected")
	}
}

// TestInstagram_OneAccountOneClub (BE-226): an account connected to a club is
// refused to another one, whose attempt must not break the first connection; a
// club connected to an account is not moved to another by a browser signed in to
// the wrong one. Once the first club has left, the account's owner may connect it
// elsewhere: what it gave the first club is deleted with its source.
func TestInstagram_OneAccountOneClub(t *testing.T) {
	t.Parallel()
	e := newInstagramEnv(t, "tek_hesap")
	src := e.connect(t)
	mine := e.storedEvent(t, &src.ID, 3, nil)
	second := e.newClub(t, "Dans Kulübü")
	dancer := e.newAdmin(t, second)
	_, err := e.connectAs(t, dancer, second, e.acc)
	problemtest.WantProblem(t, err, 409, "ingest.instagram_connected_elsewhere")
	if e.login.Calls("Withdraw") != 0 || !e.connection(t, src.ID).Active() {
		t.Fatal("another club's attempt touched the connection")
	}
	other := clubAccount("baska_hesap")
	e.login.SetAccount(other)
	_, err = e.connectAs(t, e.admin, e.club, other)
	problemtest.WantProblem(t, err, 409, "ingest.instagram_other_account")
	if e.login.Calls("Withdraw") != 1 || e.login.Live(other.ID) != 0 {
		t.Fatal("the token of the account nobody kept was not given back")
	}
	// The same account again: the consent is renewed, the source is the same.
	before := e.connection(t, src.ID)
	e.clk.Advance(time.Hour)
	if again := e.connect(t); again.ID != src.ID {
		t.Fatalf("a second consent opened another source: %v", again.ID)
	}
	if c := e.connection(t, src.ID); !c.ConnectedAt.After(before.ConnectedAt) || bytes.Equal(c.AccessTokenEnc, before.AccessTokenEnc) {
		t.Error("the second consent was not kept")
	}

	if _, err := e.svc.DisconnectInstagram(t.Context(), e.admin, e.club); err != nil {
		t.Fatal(err)
	}
	e.event(t, mine.ID) // the events stay with the club that leaves
	v, err := e.connectAs(t, dancer, second, e.acc)
	if err != nil || v.State != ingest.InstagramConnected {
		t.Fatalf("the second club = %+v %v", v, err)
	}
	if _, err := e.store.GetEvent(t.Context(), mine.ID); !errors.Is(err, ingest.ErrNoRow) {
		t.Errorf("the first club's event = %v, want deleted", err)
	}
	if got := e.get(t, src); deref(got.Handle) != "was-"+src.ID.String() || got.Enabled {
		t.Errorf("the first club's source = %+v, want it off and without the name", got)
	}
	if v := e.view(t, e.admin, e.club); v.State != ingest.InstagramBroken || v.EndedReason != ingest.EndedMoved {
		t.Errorf("the first club's view = %+v", v)
	}
	// Its admins are told, once, that the account and its events are gone.
	e.upkeep(t)
	e.upkeep(t)
	if len(e.sender.msgs) != 1 || e.sender.msgs[0].Template != "ingest.instagram_moved" || *e.sender.msgs[0].UserID != e.admin.UserID {
		t.Errorf("notices = %+v", e.sender.msgs)
	}
	// What the first club's records say of it names nobody of the second.
	for _, rec := range e.audit.All() {
		if rec.OrgID != nil && *rec.OrgID == e.club && rec.ActorUserID != nil && *rec.ActorUserID == dancer.UserID {
			t.Errorf("the first club's record %s names the second's admin", rec.Action)
		}
	}
	if recs := e.audit.Of(authz.IngestInstagramConnect); *recs[len(recs)-1].ActorUserID != dancer.UserID || *recs[len(recs)-1].OrgID != second {
		t.Errorf("the second club's own record = %+v", recs[len(recs)-1])
	}
	// The second club renews its consent: that is no second move.
	moved := e.connection(t, src.ID)
	e.clk.Advance(time.Hour)
	if _, err := e.connectAs(t, dancer, second, e.acc); err != nil {
		t.Fatal(err)
	}
	e.upkeep(t)
	if c := e.connection(t, src.ID); !c.EndedAt.Equal(*moved.EndedAt) || len(e.sender.msgs) != 1 {
		t.Errorf("after the second club's renewal = %+v, %d notices", c, len(e.sender.msgs))
	}
	// Nor after the first club has put the notice away.
	if _, err := e.svc.DisconnectInstagram(t.Context(), e.admin, e.club); err != nil {
		t.Fatal(err)
	}
	if _, err := e.connectAs(t, dancer, second, e.acc); err != nil {
		t.Fatal(err)
	}
	e.upkeep(t)
	if v := e.view(t, e.admin, e.club); v.State != ingest.InstagramNone || len(e.sender.msgs) != 1 {
		t.Errorf("the first club after it put the notice away = %+v, %d notices", v, len(e.sender.msgs))
	}
	// The first club's public source of the account waits too: it is the second's.
	e.wantPaused(t, "connected by the second club", e.source, ingest.PausedConnected)
}

// TestInstagram_OptOutHolds (BE-226, Q-97): an account on the opt-out list is
// not connected until the entry is taken back; an opt-out recorded for a
// connected account ends the connection and deletes the token.
func TestInstagram_OptOutHolds(t *testing.T) {
	t.Parallel()
	e := newInstagramEnv(t, "itiraz_kulubu")
	e.optOut(t, ingest.PlatformInstagram, "itiraz_kulubu")
	_, err := e.connectAs(t, e.admin, e.club, e.acc)
	problemtest.WantProblem(t, err, 422, "ingest.account_opted_out")
	if e.login.Live(e.acc.ID) != 0 {
		t.Error("the token of the refused account was not given back")
	}
	if _, err := e.svc.AdminWithdrawOptOut(t.Context(), admin(t), ingest.WithdrawInput{Platform: ingest.PlatformInstagram,
		Handle: "itiraz_kulubu", Reason: ingest.WithdrawReturned}); err != nil {
		t.Fatal(err)
	}
	src := e.connect(t)
	ev := e.storedEvent(t, &src.ID, 3, nil)
	out := e.optOut(t, ingest.PlatformInstagram, "itiraz_kulubu")
	if out.EventsHidden != 1 || out.SourcesPaused != 2 {
		t.Fatalf("opt-out = %+v", out)
	}
	c := e.connection(t, src.ID)
	if c.Active() || *c.EndedReason != ingest.EndedOptOut || c.AccessTokenEnc != nil || e.login.Live(e.acc.ID) != 0 {
		t.Fatalf("connection after the opt-out = %+v, %d live tokens", c, e.login.Live(e.acc.ID))
	}
	e.wantPaused(t, "opted out", src, ingest.PausedOptOut)
	if got := e.event(t, ev.ID); got.Status != ingest.StatusHidden {
		t.Errorf("event = %s", got.Status)
	}
	if v := e.view(t, e.admin, e.club); v.State != ingest.InstagramNone {
		t.Errorf("view = %+v", v)
	}
	_, err = e.svc.AdminUpdateSource(t.Context(), admin(t), src.ID, ingest.SourcePatch{Enabled: on()})
	problemtest.WantProblem(t, err, 422, "ingest.account_opted_out")
}

// TestInstagram_Disconnect (BE-226): the token is gone at once, Meta is asked to
// take it back and the answer says whether it did; neither the connection nor the
// public page is read any more by itself; an admin may start the public page, not
// the connection, and neither of them while the other holds.
func TestInstagram_Disconnect(t *testing.T) {
	t.Parallel()
	e := newInstagramEnv(t, "ayrilan")
	ctx, pad := t.Context(), admin(t)
	src := e.connect(t)
	_, err := e.svc.AdminUpdateSource(ctx, pad, e.source.ID, ingest.SourcePatch{Enabled: on()})
	problemtest.WantProblem(t, err, 409, "ingest.account_connected")
	e.login.RefuseWithdrawal(true)
	revoked, err := e.svc.DisconnectInstagram(ctx, e.admin, e.club)
	if err != nil || revoked || e.login.Calls("Withdraw") != 1 {
		t.Fatalf("disconnect = %v %v", revoked, err)
	}
	c := e.connection(t, src.ID)
	if c.Active() || *c.EndedReason != ingest.EndedByClub || c.AccessTokenEnc != nil || c.TokenExpiresAt != nil {
		t.Fatalf("connection = %+v", c)
	}
	e.wantPaused(t, "left", src, ingest.PausedDisconnected)
	e.wantPaused(t, "left", e.source, ingest.PausedDisconnected)
	_, err = e.svc.DisconnectInstagram(ctx, e.admin, e.club)
	problemtest.WantErr(t, err, ingest.ErrNotFound)
	e.clk.Advance(7 * time.Hour)
	if res := e.poll(t); res.Accounts != 0 {
		t.Fatalf("poll = %+v", res)
	}
	e.upkeep(t)
	if len(e.sender.msgs) != 0 {
		t.Errorf("the club was told of its own act: %+v", e.sender.msgs)
	}
	_, err = e.svc.AdminUpdateSource(ctx, pad, src.ID, ingest.SourcePatch{Enabled: on()})
	problemtest.WantProblem(t, err, 409, "ingest.instagram_not_connected")
	if _, err := e.svc.AdminUpdateSource(ctx, pad, e.source.ID, ingest.SourcePatch{Enabled: on()}); err != nil {
		t.Fatalf("the public page after the connection = %v", err)
	}

	e.login.RefuseWithdrawal(false)
	e.connect(t)
	e.wantPaused(t, "connected again", e.source, ingest.PausedConnected)
	if revoked, err := e.svc.DisconnectInstagram(ctx, e.admin, e.club); err != nil || !revoked {
		t.Fatalf("a provider that takes it back = %v %v", revoked, err)
	}
	acts := e.audit.Of(authz.IngestInstagramDisconnect)
	if len(acts) != 2 || acts[0].Metadata["why"] != "disconnected" || *acts[0].ActorUserID != e.admin.UserID {
		t.Errorf("audit = %+v", acts)
	}
}

// TestInstagram_OnlyTheConsentOpensASource (BE-226): an admin cannot add a
// connected source by hand; a public source that appears for a connected account
// is paused before it is read; a connected source without its connection too.
func TestInstagram_OnlyTheConsentOpensASource(t *testing.T) {
	t.Parallel()
	e := newInstagramEnv(t, "elle_olmaz")
	_, err := e.svc.AdminCreateSource(t.Context(), admin(t), ingest.SourceInput{Kind: ingest.KindSocial,
		Adapter: ingest.AdapterInstagramGraph, URL: "https://www.instagram.com/elle_olmaz/", Label: "x", UniversityID: e.uni.ID,
		ClubOrgID: &e.club})
	problemtest.WantProblem(t, err, 422, "ingest.not_fetchable")
	src := e.connect(t)
	pub := e.get(t, e.source)
	now := e.clk.Now().UTC()
	pub.Enabled, pub.PausedReason, pub.NextRunAt = true, nil, &now // as if found and started meanwhile
	if err := e.store.UpdateSource(t.Context(), pub); err != nil {
		t.Fatal(err)
	}
	e.poll(t)
	if len(e.feed.Requests()) != 0 {
		t.Fatal("the public page of a connected account was read")
	}
	e.wantPaused(t, "found later", e.source, ingest.PausedConnected)

	c := e.connection(t, src.ID)
	why, at := ingest.EndedByClub, now
	c.Status, c.EndedReason, c.EndedAt, c.AccessTokenEnc, c.TokenExpiresAt, c.TokenRenewedAt = ingest.ConnectionEnded, &why, &at, nil, nil, nil
	if err := e.store.PutInstagramConnection(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(48 * time.Hour) // a quiet account is asked every other day
	media := e.login.Calls("Media")
	e.poll(t)
	if e.login.Calls("Media") != media {
		t.Fatal("a source without its connection was read")
	}
	e.wantPaused(t, "without its connection", src, ingest.PausedDisconnected)
}

// TestInstagram_BrokenConnectionIsToldOnce (BE-226, R-006 §4.9): the owner
// removes Koro in Instagram: the next poll ends the connection without reading
// the public page in its stead, the club's admins are told once, and the club
// sees why; connecting again goes on with the same source. A failure of the
// provider breaks nothing.
func TestInstagram_BrokenConnectionIsToldOnce(t *testing.T) {
	t.Parallel()
	e := newInstagramEnv(t, "kopan_kulup")
	colleague := e.newAdmin(t, e.club)
	src := e.connect(t)
	e.login.Fail(errors.New("down"))
	e.poll(t)
	if !e.connection(t, src.ID).Active() || e.get(t, src).FailCount != 0 {
		t.Fatal("an outage broke the connection")
	}
	e.login.Fail(ingest.ErrInstagramRateForTest)
	e.clk.Advance(7 * time.Hour)
	e.poll(t)
	e.login.Fail(nil)
	e.login.RemoveApp(e.acc.ID)
	e.clk.Advance(7 * time.Hour)
	e.poll(t)
	c := e.connection(t, src.ID)
	if c.Active() || *c.EndedReason != ingest.EndedRefused || c.AccessTokenEnc != nil {
		t.Fatalf("connection = %+v", c)
	}
	e.wantPaused(t, "broken", src, ingest.PausedDisconnected)
	e.wantPaused(t, "broken", e.source, ingest.PausedDisconnected)
	runs := e.runs(t, src.ID)
	if len(runs) == 0 || runs[0].Outcome != ingest.OutcomeUnsupported || deref(runs[0].ErrorCode) != "account_disconnected" ||
		e.get(t, src).FailCount != 0 {
		t.Errorf("run = %+v", runs)
	}
	v := e.view(t, e.admin, e.club)
	if v.State != ingest.InstagramBroken || v.EndedReason != ingest.EndedRefused || v.EndedAt == nil || v.Reading || v.Username != "kopan_kulup" {
		t.Fatalf("view = %+v", v)
	}
	e.upkeep(t)
	e.upkeep(t)
	told := map[uuid.UUID]int{}
	for _, m := range e.sender.msgs {
		told[*m.UserID]++
		if m.Template != "ingest.instagram_disconnected" || len(m.Data) != 1 || m.Data["club_org_id"] != e.club {
			t.Errorf("notice = %+v", m)
		}
	}
	if len(told) != 2 || told[e.admin.UserID] != 1 || told[colleague.UserID] != 1 {
		t.Fatalf("told = %v, want both admins once", told)
	}
	if again := e.connect(t); again.ID != src.ID || !again.Enabled {
		t.Fatalf("connected again = %+v", again)
	}
	// It breaks again: a new break, a new notice.
	e.login.RemoveApp(e.acc.ID)
	e.clk.Advance(7 * time.Hour)
	e.poll(t)
	e.upkeep(t)
	if len(e.sender.msgs) != 4 {
		t.Errorf("notices after the second break = %d, want 4", len(e.sender.msgs))
	}
	// A broken connection can be put away.
	if revoked, err := e.svc.DisconnectInstagram(t.Context(), e.admin, e.club); err != nil || revoked {
		t.Fatalf("clearing = %v %v", revoked, err)
	}
	if v := e.view(t, e.admin, e.club); v.State != ingest.InstagramNone {
		t.Errorf("view after clearing = %+v", v)
	}
}

// TestInstagram_SuspendedOrClosedClubIsNotRead (BE-226): while the club is
// suspended its posts are not read, nor its token used, and no failure is
// counted; they are read again once it is back. A closed club's connection ends
// with the token.
func TestInstagram_SuspendedOrClosedClubIsNotRead(t *testing.T) {
	t.Parallel()
	e := newInstagramEnv(t, "askida")
	src := e.connect(t)
	e.setStatus(t, e.club, orgs.StatusSuspended)
	e.clk.Advance(35 * 24 * time.Hour) // due for a renewal too
	e.poll(t)
	e.upkeep(t)
	if e.login.Calls("Account")+e.login.Calls("Media")+e.login.Calls("Renew") != 0 {
		t.Fatal("a suspended club's token was used")
	}
	got := e.get(t, src)
	if !got.Enabled || got.FailCount != 0 || !e.connection(t, src.ID).Active() {
		t.Fatalf("source of the suspended club = %+v", got)
	}
	if runs := e.runs(t, src.ID); len(runs) != 1 || deref(runs[0].ErrorCode) != "club_inactive" {
		t.Errorf("runs = %+v", runs)
	}
	e.setStatus(t, e.club, orgs.StatusActive)
	e.clk.Advance(7 * time.Hour)
	e.poll(t)
	if e.login.Calls("Media") != 1 {
		t.Fatal("the club is back but its posts are not read")
	}
	e.setStatus(t, e.club, orgs.StatusClosed)
	e.upkeep(t)
	if c := e.connection(t, src.ID); c.Active() || *c.EndedReason != ingest.EndedOrgClosed || e.login.Live(e.acc.ID) != 0 {
		t.Fatalf("a closed club's connection = %+v", c)
	}
	if len(e.sender.msgs) != 0 {
		t.Errorf("a closed club was told: %+v", e.sender.msgs)
	}
}

// TestInstagram_TokensAreRenewedInTime (BE-226): a token is renewed with a month
// left and not before; a failed renewal is tried again and changes nothing; one
// that is never renewed expires, which ends the connection.
func TestInstagram_TokensAreRenewedInTime(t *testing.T) {
	t.Parallel()
	e := newInstagramEnv(t, "yenilenen")
	src := e.connect(t)
	first := e.connection(t, src.ID)
	e.clk.Advance(29 * 24 * time.Hour)
	e.upkeep(t)
	if e.login.Calls("Renew") != 0 {
		t.Fatal("renewed with more than a month left")
	}
	e.clk.Advance(2 * 24 * time.Hour)
	e.login.Fail(errors.New("down"))
	e.upkeep(t)
	if c := e.connection(t, src.ID); !c.Active() || !bytes.Equal(c.AccessTokenEnc, first.AccessTokenEnc) {
		t.Fatalf("a failed renewal changed the connection: %+v", c)
	}
	e.login.Fail(nil)
	e.upkeep(t)
	c := e.connection(t, src.ID)
	if !c.TokenExpiresAt.Equal(e.clk.Now().UTC().Add(60*24*time.Hour)) || bytes.Equal(c.AccessTokenEnc, first.AccessTokenEnc) {
		t.Fatalf("renewed = %+v", c)
	}
	e.upkeep(t)
	if e.login.Calls("Renew") != 2 {
		t.Fatalf("renewals = %d, want the failed one and one", e.login.Calls("Renew"))
	}
	e.login.Fail(errors.New("down"))
	e.clk.Advance(61 * 24 * time.Hour)
	e.upkeep(t)
	if c := e.connection(t, src.ID); c.Active() || *c.EndedReason != ingest.EndedExpired {
		t.Fatalf("expired = %+v", c)
	}
	if len(e.sender.msgs) != 1 {
		t.Errorf("notices = %+v", e.sender.msgs)
	}
	e.clk.Advance(201 * 24 * time.Hour)
	if err := e.mod.PurgeForTest(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.LockInstagramConnection(t.Context(), src.ID); !errors.Is(err, ingest.ErrNoRow) {
		t.Errorf("an old ended connection = %v, want purged", err)
	}
	// Nothing of it keeps the account's name or number.
	if _, err := e.store.GetSource(t.Context(), src.ID); !errors.Is(err, ingest.ErrNoRow) {
		t.Errorf("its source = %v, want purged", err)
	}
}

// reconnecting is an InstagramLogin whose dead token is met while the club
// connects again.
type reconnecting struct {
	ingest.InstagramLogin
	once func()
}

func (r *reconnecting) Account(ctx context.Context, a ingest.InstagramAccess) (ingest.InstagramAccount, error) {
	if f := r.once; f != nil {
		r.once = nil
		f()
		return ingest.InstagramAccount{}, ingest.ErrInstagramRefusedForTest
	}
	return r.InstagramLogin.Account(ctx, a)
}

// TestInstagram_ADeadTokenDoesNotEndItsSuccessor (BE-226): a poll that meets a
// dead token while the club connects anew leaves the new consent alone.
func TestInstagram_ADeadTokenDoesNotEndItsSuccessor(t *testing.T) {
	t.Parallel()
	var login *reconnecting
	e := newInstagramEnv(t, "yarisan", func(d *ingest.Deps) {
		login = &reconnecting{InstagramLogin: d.Instagram}
		d.Instagram = login
	})
	src := e.connect(t)
	e.clk.Advance(7 * time.Hour)
	login.once = func() { e.connect(t) }
	e.poll(t)
	if c := e.connection(t, src.ID); !c.Active() {
		t.Fatalf("the new consent was ended: %+v", c)
	}
	e.wantPaused(t, "reconnected", src, "")
}

// TestInstagram_FollowsARename (BE-226): a connection goes by the account's ID:
// after a rename its posts are read as its own and the source takes the new name;
// a new name on the opt-out list ends it.
func TestInstagram_FollowsARename(t *testing.T) {
	t.Parallel()
	e := newInstagramEnv(t, "eski_ad")
	src := e.connect(t)
	e.setScript(func(ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
		return []ingest.DraftCandidate{workshop(0.95)}, nil
	})
	renamed := e.acc
	renamed.Username = "yeni_ad"
	post := igPost("REN", t0.Add(time.Hour), workshopCaption)
	post.Owner = "yeni_ad"
	e.login.SetAccount(renamed, post)
	e.clk.Advance(7 * time.Hour)
	e.poll(t)
	got := e.get(t, src)
	if deref(got.Handle) != "yeni_ad" || got.URL != "https://instagram.com/yeni_ad/" || e.connection(t, src.ID).Username != "yeni_ad" {
		t.Fatalf("renamed source = %+v", got)
	}
	if evs := e.events(t); len(evs) != 1 || evs[0].Status != ingest.StatusImported || evs[0].OwnerKey != nil {
		t.Fatalf("events = %+v, want the account's own, public", evs)
	}
	e.optOut(t, ingest.PlatformInstagram, "son_ad")
	renamed.Username = "son_ad"
	e.login.SetAccount(renamed)
	e.clk.Advance(7 * time.Hour)
	e.poll(t)
	if c := e.connection(t, src.ID); c.Active() || *c.EndedReason != ingest.EndedOptOut {
		t.Fatalf("a name on the opt-out list = %+v", c)
	}
}

// TestInstagram_MetaCallbacks (BE-226): Meta's signed notice that the owner
// removed Koro ends the connection; its data deletion request, which may come
// after that and may name the account by its app-scoped ID, deletes what was read
// through the connection, whatever became of it, and answers with a code and the
// page that explains it. Neither says whether the account is known; an unsigned
// one is 401; one signed before the present consent is about a former one.
func TestInstagram_MetaCallbacks(t *testing.T) {
	t.Parallel()
	e := newInstagramEnv(t, "geri_ceken")
	ctx := t.Context()
	src := e.connect(t)
	public, hidden := e.storedEvent(t, &src.ID, 3, nil), e.storedEvent(t, &src.ID, 4, func(x *ingest.ImportedEvent) {
		why := ingest.HiddenByAdmin
		x.Status, x.HiddenReason = ingest.StatusHidden, &why
	})
	site := e.env.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage,
		URL: "https://geri.example.org/", UniversityID: e.uni.ID, ClubOrgID: &e.club})
	elsewhere := e.storedEvent(t, &site.ID, 5, nil)

	problemtest.WantProblem(t, e.svc.InstagramDeauthorized(ctx, ""), 401, "ingest.instagram_signature_invalid")
	_, err := e.svc.InstagramDataDeletion(ctx, ingest.SignInstagramForTest("somebody-else", ingest.InstagramSigned{AccountID: e.acc.ID}))
	problemtest.WantProblem(t, err, 401, "ingest.instagram_signature_invalid")

	stale := e.login.Sign(ingest.InstagramSigned{AccountID: e.acc.ID, IssuedAt: t0.Add(-time.Hour)})
	if err := e.svc.InstagramDeauthorized(ctx, stale); err != nil || !e.connection(t, src.ID).Active() {
		t.Fatalf("a notice older than the consent = %v", err)
	}
	if _, err := e.svc.InstagramDataDeletion(ctx, stale); err != nil {
		t.Fatal(err)
	}
	e.event(t, public.ID)

	e.clk.Advance(time.Hour)
	now := e.clk.Now()
	if err := e.svc.InstagramDeauthorized(ctx, e.login.Sign(ingest.InstagramSigned{AccountID: e.acc.ScopedID, IssuedAt: now})); err != nil {
		t.Fatal(err)
	}
	c := e.connection(t, src.ID)
	if c.Active() || *c.EndedReason != ingest.EndedDeauthorized || c.AccessTokenEnc != nil {
		t.Fatalf("connection = %+v", c)
	}
	e.event(t, public.ID) // removing the app is not asking for the deletion
	r, err := e.svc.InstagramDataDeletion(ctx, e.login.Sign(ingest.InstagramSigned{AccountID: e.acc.ScopedID, IssuedAt: now}))
	if err != nil || len(r.Code) != 32 || r.StatusURL != "https://koro.example.org/veri-silme?code="+r.Code {
		t.Fatalf("receipt = %+v %v", r, err)
	}
	for _, id := range []uuid.UUID{public.ID, hidden.ID} {
		if _, err := e.store.GetEvent(ctx, id); !errors.Is(err, ingest.ErrNoRow) {
			t.Errorf("event %v = %v, want deleted", id, err)
		}
	}
	if _, err := e.store.GetSource(ctx, src.ID); !errors.Is(err, ingest.ErrNoRow) {
		t.Errorf("source = %v, want deleted", err)
	}
	if conns, err := e.store.InstagramConnectionsOf(ctx, e.acc.ID); err != nil || len(conns) != 0 {
		t.Errorf("connections = %+v %v", conns, err)
	}
	e.event(t, elsewhere.ID)
	acts := e.audit.Of(authz.IngestInstagramDisconnect)
	if len(acts) != 2 || acts[1].Metadata["confirmation"] != r.Code || acts[1].Metadata["events_deleted"] != 2 {
		t.Errorf("audit = %+v", acts)
	}
	// Again, and about an account nobody connected: the same answer.
	for _, id := range []string{e.acc.ID, "17841499999999999"} {
		if r, err := e.svc.InstagramDataDeletion(ctx, e.login.Sign(ingest.InstagramSigned{AccountID: id, IssuedAt: now})); err != nil || r.Code == "" {
			t.Errorf("unknown account = %+v %v", r, err)
		}
	}
}

// TestInstagram_OffWithoutItsSettings (BE-226, Q-74): without a Meta app, or
// without a key to seal a token with, nothing can be connected and the club is
// told so (503), Meta's callbacks do not exist (404), and the rest of the
// collection works as before.
func TestInstagram_OffWithoutItsSettings(t *testing.T) {
	t.Parallel()
	for name, off := range map[string]func(*ingest.Deps){
		"no app": func(d *ingest.Deps) { d.Instagram = nil }, "no key": func(d *ingest.Deps) { d.Sealer = nil },
		"no digest key": func(d *ingest.Deps) { d.Indexer = nil },
	} {
		e := newInstagramEnv(t, "kapali", off)
		if v := e.view(t, e.admin, e.club); v.Available || v.State != ingest.InstagramNone {
			t.Errorf("%s: view = %+v", name, v)
		}
		_, err := e.svc.StartInstagram(t.Context(), e.admin, e.club)
		problemtest.WantProblem(t, err, 503, "ingest.instagram_off")
		_, err = e.svc.ConnectInstagram(t.Context(), e.admin, e.club, "c", strings.Repeat("A", 43))
		problemtest.WantProblem(t, err, 503, "ingest.instagram_off")
		if name == "no app" {
			problemtest.WantErr(t, e.svc.InstagramDeauthorized(t.Context(), "x"), ingest.ErrNotFound)
		}
		e.feed.SetAccount("kapali", ingest.AccountOK)
		if res := e.poll(t); res.Accounts != 1 {
			t.Errorf("%s: the public page = %+v", name, res)
		}
		e.upkeep(t)
	}
	// A key service that fails stores nothing.
	e := newInstagramEnv(t, "anahtarsiz", func(d *ingest.Deps) { d.Sealer = brokenSealer{} })
	if _, err := e.connectAs(t, e.admin, e.club, e.acc); err == nil {
		t.Fatal("connected without a key")
	}
	if e.login.Live(e.acc.ID) != 0 || e.view(t, e.admin, e.club).State != ingest.InstagramNone {
		t.Error("the token nobody can keep was not given back")
	}
}

type brokenSealer struct{}

func (brokenSealer) Seal(context.Context, string, []byte) ([]byte, error) {
	return nil, crypto.ErrUnavailable
}
func (brokenSealer) Open(context.Context, string, []byte) ([]byte, error) {
	return nil, crypto.ErrUnavailable
}

// TestInstagram_AnAdminsRefusalOfTheMatchHolds (BE-226): the platform admin had
// said that the account is not this club's: the consent shows who runs the
// account, so it is read, but its events wait for review. An admin's pause of the
// connected source survives a new consent.
func TestInstagram_AnAdminsRefusalOfTheMatchHolds(t *testing.T) {
	t.Parallel()
	e := newInstagramEnv(t, "supheli")
	no := false
	if _, err := e.svc.AdminUpdateSource(t.Context(), admin(t), e.source.ID, ingest.SourcePatch{ClubVerified: &no}); err != nil {
		t.Fatal(err)
	}
	e.login.SetAccount(e.acc, igPost("S1", t0.Add(-time.Hour), workshopCaption))
	e.setScript(func(ingest.DraftRequest) ([]ingest.DraftCandidate, error) {
		return []ingest.DraftCandidate{workshop(0.95)}, nil
	})
	src := e.connect(t)
	e.poll(t)
	evs := e.events(t)
	if src.ClubVerified || len(evs) != 1 || evs[0].Status != ingest.StatusPendingReview {
		t.Fatalf("source %+v, events %+v", src, evs)
	}
	if _, err := e.svc.AdminUpdateSource(t.Context(), admin(t), src.ID, ingest.SourcePatch{Enabled: &no}); err != nil {
		t.Fatal(err)
	}
	if v, err := e.connectAs(t, e.admin, e.club, e.acc); err != nil || v.State != ingest.InstagramConnected || v.Reading {
		t.Fatalf("connected again = %+v %v", v, err)
	}
	e.wantPaused(t, "an admin's pause", src, ingest.PausedAdmin)
}

// TestInstagram_AClaimEndsTheConnection (BE-226): the club's profile goes to a new
// admin: the connection the former ones had consented to ends with its token, not
// only its reading, and the club's admins are told; one made after the claim was
// decided, which the late event finds, stays.
func TestInstagram_AClaimEndsTheConnection(t *testing.T) {
	t.Parallel()
	e := newInstagramEnv(t, "devredilen")
	src := e.connect(t)
	decided := func(at time.Time) {
		t.Helper()
		ev, err := domainevent.New(domainevent.ClubClaimDecided{ClaimID: uuid.NewV7(), ClubOrgID: e.club, UserID: uuid.NewV7(),
			Outcome: "approved"}, "club_claim", e.club)
		if err != nil {
			t.Fatal(err)
		}
		ev.OccurredAt = at
		if err := e.mod.HandleClaimDecidedForTest(t.Context(), ev); err != nil {
			t.Fatal(err)
		}
	}
	decided(t0.Add(-time.Minute))
	if !e.connection(t, src.ID).Active() || !e.get(t, src).Enabled {
		t.Fatal("a connection made after the claim was ended")
	}
	decided(t0.Add(time.Minute))
	c := e.connection(t, src.ID)
	if c.Active() || *c.EndedReason != ingest.EndedClaimed || c.AccessTokenEnc != nil || e.login.Live(e.acc.ID) != 0 {
		t.Fatalf("connection after the claim = %+v", c)
	}
	e.wantPaused(t, "claimed", src, ingest.PausedDisconnected)
	if v := e.view(t, e.admin, e.club); v.State != ingest.InstagramBroken || v.EndedReason != ingest.EndedClaimed {
		t.Errorf("view = %+v", v)
	}
	e.upkeep(t)
	if len(e.sender.msgs) != 1 || e.sender.msgs[0].Template != "ingest.instagram_disconnected" {
		t.Errorf("notices = %+v", e.sender.msgs)
	}
}

// TestInstagram_AStoppedSourceLosesItsToken (BE-226): while a platform admin has
// stopped the source its token is not renewed, and after two weeks the connection
// ends; started again before that, it goes on. A suspended club's likewise.
func TestInstagram_AStoppedSourceLosesItsToken(t *testing.T) {
	t.Parallel()
	no := false
	for name, tc := range map[string]struct {
		stop, start func(e *instagramEnv, src ingest.Source)
	}{
		"stopped by an admin": {
			stop: func(e *instagramEnv, src ingest.Source) {
				if _, err := e.svc.AdminUpdateSource(t.Context(), admin(t), src.ID, ingest.SourcePatch{Enabled: &no}); err != nil {
					t.Fatal(err)
				}
			},
			start: func(e *instagramEnv, src ingest.Source) {
				if _, err := e.svc.AdminUpdateSource(t.Context(), admin(t), src.ID, ingest.SourcePatch{Enabled: on()}); err != nil {
					t.Fatal(err)
				}
			},
		},
		"suspended club": {
			stop:  func(e *instagramEnv, _ ingest.Source) { e.setStatus(t, e.club, orgs.StatusSuspended) },
			start: func(e *instagramEnv, _ ingest.Source) { e.setStatus(t, e.club, orgs.StatusActive) },
		},
	} {
		e := newInstagramEnv(t, "durdurulan")
		src := e.connect(t)
		e.clk.Advance(40 * 24 * time.Hour) // due for a renewal
		tc.stop(e, src)
		e.upkeep(t)
		e.clk.Advance(13 * 24 * time.Hour)
		e.upkeep(t)
		if c := e.connection(t, src.ID); !c.Active() || c.IdleSince == nil || e.login.Calls("Renew") != 0 {
			t.Fatalf("%s: after 13 days = %+v, %d renewals", name, c, e.login.Calls("Renew"))
		}
		tc.start(e, src)
		e.upkeep(t)
		if c := e.connection(t, src.ID); !c.Active() || c.IdleSince != nil || e.login.Calls("Renew") != 1 {
			t.Fatalf("%s: started again = %+v, %d renewals", name, c, e.login.Calls("Renew"))
		}
		tc.stop(e, src)
		e.upkeep(t)
		e.clk.Advance(14 * 24 * time.Hour)
		e.upkeep(t)
		c := e.connection(t, src.ID)
		if c.Active() || *c.EndedReason != ingest.EndedIdle || c.AccessTokenEnc != nil || e.login.Live(e.acc.ID) != 1 {
			// 1: the token before the renewal; the fake keeps it alive as Meta does.
			t.Fatalf("%s: after two weeks = %+v, %d live tokens", name, c, e.login.Live(e.acc.ID))
		}
		if len(e.sender.msgs) != 1 {
			t.Errorf("%s: notices = %+v", name, e.sender.msgs)
		}
	}
}

// TestInstagram_AWithdrawnAccountIsNotReadAgainByItself (BE-226, R-006 §4.9): once
// its connection ended, an account's public page is not read when an import or the
// official list makes it a source later, nor when a source of it turns up enabled;
// what is kept for that does not show the name. A platform admin who enables the
// page lifts it, and so does a new consent; after a data deletion request only the
// consent does.
func TestInstagram_AWithdrawnAccountIsNotReadAgainByItself(t *testing.T) {
	t.Parallel()
	e := newInstagramEnv(t, "cekilen_kulup")
	ctx, pad := t.Context(), admin(t)
	src := e.connect(t)
	if _, err := e.svc.DisconnectInstagram(ctx, e.admin, e.club); err != nil {
		t.Fatal(err)
	}
	key := testIndexer(t).BlindIndex("ingest.instagram_withdrawals.account_key", []byte("cekilen_kulup"))
	if w, err := e.store.InstagramWithdrawal(ctx, key); err != nil || w.Final || bytes.Contains(w.AccountKey, []byte("cekilen")) {
		t.Fatalf("trace = %+v %v", w, err)
	}
	imported := func() ingest.Source {
		t.Helper()
		if err := e.store.DeleteSource(ctx, e.source.ID); err != nil { // the list had not named it yet
			t.Fatal(err)
		}
		r, err := e.svc.AdminBulkAddSocialSources(ctx, pad, []ingest.BulkSocialItem{{UniversityID: e.uni.ID, ClubID: &e.club,
			Platform: ingest.PlatformInstagram, Handle: "cekilen_kulup"}})
		if err != nil || r.Created != 1 {
			t.Fatalf("import = %+v %v", r, err)
		}
		got, err := e.store.GetSource(ctx, *r.Rows[0].SourceID)
		if err != nil {
			t.Fatal(err)
		}
		e.source = got
		return got
	}
	added := imported()
	e.wantPaused(t, "imported after the end", added, ingest.PausedDisconnected)
	now := e.clk.Now().UTC()
	added.Enabled, added.PausedReason, added.NextRunAt = true, nil, &now // as a path that knows nothing of it would
	if err := e.store.UpdateSource(ctx, added); err != nil {
		t.Fatal(err)
	}
	e.poll(t)
	if len(e.feed.Requests()) != 0 {
		t.Fatal("a withdrawn account's public page was read")
	}
	e.wantPaused(t, "due after the end", added, ingest.PausedDisconnected)

	e.feed.SetAccount("cekilen_kulup", ingest.AccountOK)
	if _, err := e.svc.AdminUpdateSource(ctx, pad, added.ID, ingest.SourcePatch{Enabled: on()}); err != nil {
		t.Fatalf("an admin's decision = %v", err)
	}
	e.poll(t)
	if len(e.feed.Requests()) != 1 {
		t.Fatal("the page an admin enabled was not read")
	}

	if again := e.connect(t); again.ID != src.ID {
		t.Fatalf("connected again = %v", again.ID)
	}
	if _, err := e.svc.InstagramDataDeletion(ctx, e.login.Sign(ingest.InstagramSigned{AccountID: e.acc.ID, IssuedAt: e.clk.Now()})); err != nil {
		t.Fatal(err)
	}
	added = imported()
	e.wantPaused(t, "imported after the deletion", added, ingest.PausedDisconnected)
	_, err := e.svc.AdminUpdateSource(ctx, pad, added.ID, ingest.SourcePatch{Enabled: on()})
	problemtest.WantProblem(t, err, 409, "ingest.account_withdrawn")
	e.clk.Advance(time.Hour)
	e.connect(t)
	if _, err := e.store.InstagramWithdrawal(ctx, key); !errors.Is(err, ingest.ErrNoRow) {
		t.Errorf("trace after a new consent = %v", err)
	}
}

// TestInstagram_ANameIsNotAnAccount (BE-226): an account that took a name another
// one had is not that one: the former account's source keeps its events and its
// club, also while it is connected, and loses the name, which its next poll
// replaces by its own new one.
func TestInstagram_ANameIsNotAnAccount(t *testing.T) {
	t.Parallel()
	e := newInstagramEnv(t, "ortak_ad")
	second := e.newClub(t, "Dans Kulübü")
	dancer := e.newAdmin(t, second)
	first := e.connect(t)
	mine := e.storedEvent(t, &first.ID, 3, nil)
	// The first club's account is renamed; another account takes the name.
	renamed := e.acc
	renamed.Username = "yeni_adi"
	e.login.SetAccount(renamed)
	taker := clubAccount("ortak_ad")
	e.login.SetAccount(taker)
	if v, err := e.connectAs(t, dancer, second, taker); err != nil || v.Username != "ortak_ad" {
		t.Fatalf("the name's new account = %+v %v", v, err)
	}
	if !e.connection(t, first.ID).Active() || e.event(t, mine.ID).Status != ingest.StatusImported {
		t.Fatal("another account's source lost its connection or its events")
	}
	e.clk.Advance(7 * time.Hour)
	e.poll(t)
	if got := e.get(t, first); deref(got.Handle) != "yeni_adi" || !got.Enabled || e.connection(t, first.ID).Username != "yeni_adi" {
		t.Fatalf("the first club's source = %+v", got)
	}
	if got := e.connected(t, second); deref(got.Handle) != "ortak_ad" {
		t.Fatalf("the second club's source = %+v", got)
	}

	// The same with a connection that has ended.
	if _, err := e.svc.DisconnectInstagram(t.Context(), e.admin, e.club); err != nil {
		t.Fatal(err)
	}
	third := e.newClub(t, "Müzik Kulübü")
	later := clubAccount("yeni_adi")
	e.login.SetAccount(e.acc) // the first account moved on once more
	e.login.SetAccount(later)
	if _, err := e.connectAs(t, e.newAdmin(t, third), third, later); err != nil {
		t.Fatal(err)
	}
	if got := e.event(t, mine.ID); got.SourceID == nil || *got.SourceID != first.ID {
		t.Fatalf("the first club's event = %+v", got)
	}
	if c := e.connection(t, first.ID); *c.EndedReason != ingest.EndedByClub {
		t.Errorf("the first club's connection = %+v, want untouched", c)
	}
	e.upkeep(t)
	if len(e.sender.msgs) != 0 {
		t.Errorf("notices = %+v", e.sender.msgs)
	}
}

// TestInstagram_ACallbackNeedsItsDate (BE-226): what Meta signed without a date, or
// more than a day ago, is refused like what it did not sign, and an operator is
// told: a copy cannot end a connection or delete what it gave.
func TestInstagram_ACallbackNeedsItsDate(t *testing.T) {
	t.Parallel()
	e := newInstagramEnv(t, "tarihsiz")
	src := e.connect(t)
	e.clk.Advance(30 * time.Hour)
	for name, at := range map[string]time.Time{"no date": {}, "a day old": t0.Add(5 * time.Hour), "in the future": e.clk.Now().Add(time.Hour)} {
		signed := e.login.Sign(ingest.InstagramSigned{AccountID: e.acc.ID, IssuedAt: at})
		problemtest.WantProblem(t, e.svc.InstagramDeauthorized(t.Context(), signed), 401, "ingest.instagram_signature_invalid")
		_, err := e.svc.InstagramDataDeletion(t.Context(), signed)
		problemtest.WantProblem(t, err, 401, "ingest.instagram_signature_invalid")
		if !e.connection(t, src.ID).Active() {
			t.Fatalf("%s: the connection ended", name)
		}
	}
	if n := strings.Count(e.logs.String(), "instagram callback refused"); n != 6 || strings.Contains(e.logs.String(), e.acc.ID) {
		t.Errorf("alarms = %d", n)
	}
}

// TestInstagram_AFailedDeletionIsTriedAgain (BE-226): a data deletion request is
// stored before anything is deleted: when the deletion fails Meta still gets its
// receipt, an operator is told, and the hourly job finishes it; then only the code
// is left, and the purge takes that too.
func TestInstagram_AFailedDeletionIsTriedAgain(t *testing.T) {
	t.Parallel()
	e := newInstagramEnv(t, "silinemeyen")
	ctx := t.Context()
	src := e.connect(t)
	ev := e.storedEvent(t, &src.ID, 3, nil)
	e.audit.FailOn(authz.IngestInstagramDisconnect, errors.New("down"))
	r, err := e.svc.InstagramDataDeletion(ctx, e.login.Sign(ingest.InstagramSigned{AccountID: e.acc.ScopedID, IssuedAt: e.clk.Now()}))
	if err != nil || r.Code == "" {
		t.Fatalf("receipt of a deletion that failed = %+v %v", r, err)
	}
	pending, err := e.store.PendingInstagramDeletions(ctx, 10)
	if err != nil || len(pending) != 1 || pending[0].Code != r.Code || !strings.Contains(e.logs.String(), "data deletion request not done") {
		t.Fatalf("pending = %+v %v", pending, err)
	}
	e.event(t, ev.ID)
	e.audit.FailOn(authz.IngestInstagramDisconnect, nil)
	e.clk.Advance(time.Hour)
	e.upkeep(t)
	if _, err := e.store.GetEvent(ctx, ev.ID); !errors.Is(err, ingest.ErrNoRow) {
		t.Errorf("event = %v, want deleted", err)
	}
	if _, err := e.store.GetSource(ctx, src.ID); !errors.Is(err, ingest.ErrNoRow) {
		t.Errorf("source = %v, want deleted", err)
	}
	if pending, err := e.store.PendingInstagramDeletions(ctx, 10); err != nil || len(pending) != 0 {
		t.Errorf("pending after the retry = %+v %v", pending, err)
	}
}

// cancelling is a Sealer whose key service fails while the owner's request ends.
type cancelling struct{ cancel context.CancelFunc }

func (c cancelling) Seal(context.Context, string, []byte) ([]byte, error) {
	c.cancel()
	return nil, crypto.ErrUnavailable
}
func (cancelling) Open(context.Context, string, []byte) ([]byte, error) {
	return nil, crypto.ErrUnavailable
}

// patient is an InstagramLogin that notices a request that is over.
type patient struct{ *ingest.FakeInstagramLogin }

func (p patient) Withdraw(ctx context.Context, a ingest.InstagramAccess) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return p.FakeInstagramLogin.Withdraw(ctx, a)
}

// TestInstagram_AnUnkeptConsentIsGivenBackAfterTheRequest (BE-226): a consent that
// could not be kept is given back although the request it came with is over.
func TestInstagram_AnUnkeptConsentIsGivenBackAfterTheRequest(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e := newInstagramEnv(t, "yarim_kalan", func(d *ingest.Deps) {
		d.Sealer = cancelling{cancel}
		if f, ok := d.Instagram.(*ingest.FakeInstagramLogin); ok {
			d.Instagram = patient{f}
		}
	})
	if _, err := e.svc.ConnectInstagram(ctx, e.admin, e.club, "fake-yarim_kalan", e.start(t, e.admin, e.club)); err == nil {
		t.Fatal("connected without a key")
	}
	if e.login.Calls("Withdraw") != 1 || e.login.Live(e.acc.ID) != 0 {
		t.Errorf("the consent was not given back: %d calls, %d live", e.login.Calls("Withdraw"), e.login.Live(e.acc.ID))
	}
}

// TestInstagram_AConsentAfterAFailedDeletion (BE-226): the owner asked for the
// deletion, it failed, and the club connects the account again before it is tried
// again: what was read before goes with the new consent, which stays, and the
// request is done because it is done.
func TestInstagram_AConsentAfterAFailedDeletion(t *testing.T) {
	t.Parallel()
	e := newInstagramEnv(t, "silip_donen")
	ctx := t.Context()
	src := e.connect(t)
	old := e.storedEvent(t, &src.ID, 3, nil)
	e.audit.FailOn(authz.IngestInstagramDisconnect, errors.New("down"))
	r, err := e.svc.InstagramDataDeletion(ctx, e.login.Sign(ingest.InstagramSigned{AccountID: e.acc.ScopedID, IssuedAt: e.clk.Now()}))
	if err != nil {
		t.Fatal(err)
	}
	e.audit.FailOn(authz.IngestInstagramDisconnect, nil)
	e.clk.Advance(2 * time.Minute) // within the tolerance of Meta's clock
	again := e.connect(t)
	if _, err := e.store.GetEvent(ctx, old.ID); !errors.Is(err, ingest.ErrNoRow) {
		t.Errorf("what was read before the deletion request = %v, want deleted", err)
	}
	if ds, err := e.store.PendingInstagramDeletions(ctx, 10); err != nil || len(ds) != 0 {
		t.Errorf("pending = %+v %v", ds, err)
	}
	acts := e.audit.Of(authz.IngestInstagramDisconnect)
	if len(acts) != 1 || acts[0].Metadata["confirmation"] != r.Code || acts[0].Metadata["events_deleted"] != 1 || acts[0].ActorUserID != nil {
		t.Errorf("audit = %+v", acts)
	}
	fresh := e.storedEvent(t, &again.ID, 4, nil)
	e.clk.Advance(time.Hour)
	e.upkeep(t)
	if !e.connection(t, again.ID).Active() {
		t.Error("the new consent was ended by the old request")
	}
	e.event(t, fresh.ID)
}

// asking is an InstagramLogin that says in which order the tokens and the
// deletions are looked after.
type asking struct {
	*ingest.FakeInstagramLogin
	onRenew func()
}

func (a *asking) Renew(ctx context.Context, x ingest.InstagramAccess) (ingest.InstagramAccess, error) {
	a.onRenew()
	return a.FakeInstagramLogin.Renew(ctx, x)
}

// TestInstagram_UpkeepDeletesBeforeItRenews (BE-226): the deletion that failed is
// carried out before any token is used, so the account's own is not renewed.
func TestInstagram_UpkeepDeletesBeforeItRenews(t *testing.T) {
	t.Parallel()
	login := &asking{}
	e := newInstagramEnv(t, "once_sil", func(d *ingest.Deps) {
		if f, ok := d.Instagram.(*ingest.FakeInstagramLogin); ok {
			login.FakeInstagramLogin = f
			d.Instagram = login
		}
	})
	e.connect(t)
	second := e.newClub(t, "Dans Kulübü")
	other := clubAccount("yenilenecek")
	e.login.SetAccount(other)
	if _, err := e.connectAs(t, e.newAdmin(t, second), second, other); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(40 * 24 * time.Hour)
	e.audit.FailOn(authz.IngestInstagramDisconnect, errors.New("down"))
	if _, err := e.svc.InstagramDataDeletion(t.Context(), e.login.Sign(ingest.InstagramSigned{AccountID: e.acc.ID, IssuedAt: e.clk.Now()})); err != nil {
		t.Fatal(err)
	}
	e.audit.FailOn(authz.IngestInstagramDisconnect, nil)
	e.clk.Advance(time.Hour)
	renewals := 0
	login.onRenew = func() {
		renewals++
		if ds, err := e.store.PendingInstagramDeletions(t.Context(), 10); err != nil || len(ds) != 0 {
			t.Errorf("a token was renewed before the deletion: %+v %v", ds, err)
		}
	}
	e.upkeep(t)
	if renewals != 1 {
		t.Errorf("renewals = %d, want the other account's alone", renewals)
	}
}

// TestInstagram_ATokenIsNotKeptWhereNothingIsRead (BE-226): where the collection is
// off, or no extractor publishes, the connected accounts are not read: their tokens
// are not renewed, and the connection ends like any other nobody reads.
func TestInstagram_ATokenIsNotKeptWhereNothingIsRead(t *testing.T) {
	t.Parallel()
	for name, off := range map[string]func(*ingest.Deps){
		"collection off":          func(d *ingest.Deps) { d.Config.SocialEnabled = false },
		"no language model":       func(d *ingest.Deps) { d.Extractor = nil },
		"a development extractor": func(d *ingest.Deps) { d.Extractor = ingest.FakeExtractor{} },
	} {
		e := newInstagramEnv(t, "okunmayan", off)
		src := e.connect(t)
		e.clk.Advance(40 * 24 * time.Hour)
		e.upkeep(t)
		if c := e.connection(t, src.ID); !c.Active() || c.IdleSince == nil || e.login.Calls("Renew") != 0 {
			t.Fatalf("%s: %+v, %d renewals", name, c, e.login.Calls("Renew"))
		}
		e.clk.Advance(14 * 24 * time.Hour)
		e.upkeep(t)
		if c := e.connection(t, src.ID); c.Active() || *c.EndedReason != ingest.EndedIdle || e.login.Live(e.acc.ID) != 0 {
			t.Errorf("%s: after two weeks = %+v", name, c)
		}
	}
}
