//go:build integration

package ingest_test

import (
	"errors"
	"net/url"
	"sync"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit/audittest"
	"koro/internal/authz"
	"koro/internal/ingest"
	"koro/internal/platform/clock"
	"koro/internal/platform/obs"
	"koro/internal/platform/problem/problemtest"
)

// pgInstagram is the module over PostgreSQL with the fake provider (BE-226): its
// transactions, advisory locks and partial unique indexes are the real ones.
type pgInstagram struct {
	mod   ingest.Module
	store ingest.Store
	login *ingest.FakeInstagramLogin
	audit *audittest.Recorder
	clk   *clock.Fake
	uni   uuid.UUID
	world world
}

func newPGInstagram(t *testing.T) *pgInstagram {
	t.Helper()
	p := newPGModules(t)
	e := &pgInstagram{store: ingest.NewGormStore(p.d.ORM), login: ingest.NewFakeInstagramLogin(testReturnURL),
		audit: &audittest.Recorder{}, clk: clock.NewFake(t0), world: p.world()}
	e.uni = e.world.uni(t)
	mod, err := ingest.New(ingest.Deps{Store: e.store, Tx: p.d.Tx, Directory: p.dir, Orgs: p.org, Fetcher: ingest.NewMemFetcher(),
		Extractor: &scriptedExtractor{}, Audit: e.audit, Clock: e.clk, Log: obs.Discard(), Sender: &fakeSender{},
		Instagram: e.login, Sealer: testEnvelope(t), Indexer: testIndexer(t),
		Config: ingest.Config{FetchEnabled: true, SocialEnabled: true, SourceDefaultEnabled: true, MinConfidence: 0.5,
			InstagramDeletionURL: "https://koro.example.org/veri-silme"}})
	if err != nil {
		t.Fatal(err)
	}
	e.mod = mod
	return e
}

// state starts an attempt of a; it is called before the goroutines of a race.
func (e *pgInstagram) state(t *testing.T, a authz.Actor, club uuid.UUID) string {
	t.Helper()
	r, err := e.mod.Service.StartInstagram(t.Context(), a, club)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(r.AuthorizeURL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query().Get("state")
}

func (e *pgInstagram) connect(t *testing.T, a authz.Actor, club uuid.UUID, code string) error {
	t.Helper()
	_, err := e.mod.Service.ConnectInstagram(t.Context(), a, club, code, e.state(t, a, club))
	return err
}

func (e *pgInstagram) account(name string) ingest.InstagramAccount {
	acc := clubAccount(name + next())
	e.login.SetAccount(acc)
	return acc
}

// active returns the active connections of the database.
func (e *pgInstagram) active(t *testing.T) []ingest.InstagramConnection {
	t.Helper()
	cs, err := e.store.ActiveInstagramConnections(t.Context(), nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

// public is the account's public page as a club's source, enabled.
func (e *pgInstagram) public(t *testing.T, club uuid.UUID, acc ingest.InstagramAccount) ingest.Source {
	t.Helper()
	v, err := e.mod.Service.AdminCreateSource(t.Context(), admin(t), ingest.SourceInput{Kind: ingest.KindSocial,
		Adapter: ingest.AdapterInstagramPublic, URL: "https://www.instagram.com/" + acc.Username + "/", Label: "Kulüp",
		UniversityID: e.uni, ClubOrgID: &club})
	if err != nil {
		t.Fatal(err)
	}
	return v.Source
}

// event stores a public event of a source.
func (e *pgInstagram) event(t *testing.T, src uuid.UUID, club uuid.UUID) ingest.ImportedEvent {
	t.Helper()
	ev := importedEvent(e.uni, &club, t0.Add(72*time.Hour))
	ev.SourceID = &src
	if err := e.store.InsertEvent(t.Context(), ev); err != nil {
		t.Fatal(err)
	}
	return ev
}

// together runs the calls at once and returns their errors.
func together(calls ...func() error) []error {
	errs := make([]error, len(calls))
	gate := make(chan struct{})
	var wg sync.WaitGroup
	for i, call := range calls {
		wg.Go(func() {
			<-gate
			errs[i] = call()
		})
	}
	close(gate)
	wg.Wait()
	return errs
}

// oneWins checks that exactly one call of a race succeeded and the others were
// refused with code.
func oneWins(t *testing.T, errs []error, code string) {
	t.Helper()
	won := 0
	for _, err := range errs {
		if err == nil {
			won++
			continue
		}
		problemtest.WantProblem(t, err, 409, code)
	}
	if won != 1 {
		t.Fatalf("%d of %d calls succeeded: %v", won, len(errs), errs)
	}
}

// TestInstagram_Races_Gorm (BE-226): over PostgreSQL two clubs that connect one
// account at once, or two admins of a club who connect two accounts, end with one
// connection and a refusal that says why, never with a server error; an opt-out
// recorded at the same time leaves no connection, whichever came first; a state
// used twice at once works once.
func TestInstagram_Races_Gorm(t *testing.T) {
	t.Parallel()
	e := newPGInstagram(t)
	svc, ctx := e.mod.Service, t.Context()
	for range 5 {
		// Two clubs, one account. The fake takes each spelling of a code once.
		one, two := e.world.club(t, e.uni), e.world.club(t, e.uni)
		a, b := clubAdmin(one), clubAdmin(two)
		acc := e.account("yaris")
		sa, sb := e.state(t, a, one), e.state(t, b, two)
		oneWins(t, together(
			func() error { _, err := svc.ConnectInstagram(ctx, a, one, "fake-"+acc.Username, sa); return err },
			func() error { _, err := svc.ConnectInstagram(ctx, b, two, "fake-@"+acc.Username, sb); return err },
		), "ingest.instagram_connected_elsewhere")
		if conns, err := e.store.InstagramConnectionsOf(ctx, acc.ID); err != nil || len(conns) != 1 || !conns[0].Active() {
			t.Fatalf("connections of the account = %+v %v", conns, err)
		}

		// One club, two admins, two accounts.
		club := e.world.club(t, e.uni)
		a, b = clubAdmin(club), clubAdmin(club)
		acc1, acc2 := e.account("ilk"), e.account("ikinci")
		sa, sb = e.state(t, a, club), e.state(t, b, club)
		oneWins(t, together(
			func() error { _, err := svc.ConnectInstagram(ctx, a, club, "fake-"+acc1.Username, sa); return err },
			func() error { _, err := svc.ConnectInstagram(ctx, b, club, "fake-"+acc2.Username, sb); return err },
		), "ingest.instagram_other_account")

		// A consent and the owner's opt-out.
		club = e.world.club(t, e.uni)
		a = clubAdmin(club)
		acc = e.account("itiraz")
		sa = e.state(t, a, club)
		errs := together(
			func() error { _, err := svc.ConnectInstagram(ctx, a, club, "fake-"+acc.Username, sa); return err },
			func() error {
				_, err := svc.AdminOptOutSocialAccount(ctx, admin(t), ingest.OptOutInput{Platform: ingest.PlatformInstagram, Handle: acc.Username})
				return err
			},
		)
		if errs[1] != nil {
			t.Fatalf("opt-out = %v", errs[1])
		}
		if errs[0] != nil {
			problemtest.WantProblem(t, errs[0], 422, "ingest.account_opted_out")
		}
		if on, err := e.store.InstagramConnected(ctx, acc.Username); err != nil || on {
			t.Fatalf("an account that opted out is connected: %v %v", on, err)
		}

		// One state, twice.
		acc = e.account("durum")
		club = e.world.club(t, e.uni)
		a = clubAdmin(club)
		sa = e.state(t, a, club)
		errs = together(
			func() error { _, err := svc.ConnectInstagram(ctx, a, club, "fake-"+acc.Username, sa); return err },
			func() error { _, err := svc.ConnectInstagram(ctx, a, club, "fake-@"+acc.Username, sa); return err },
		)
		if (errs[0] == nil) == (errs[1] == nil) {
			t.Fatalf("one state used twice = %v", errs)
		}
		for _, err := range errs {
			if err != nil {
				problemtest.WantProblem(t, err, 422, "ingest.instagram_state_invalid")
			}
		}
	}
}

// TestInstagram_RollsBack_Gorm (BE-226): connecting, disconnecting and the deletion
// Meta asks for are each one transaction: when the last write fails nothing of it
// stays, neither the source, nor the pause of the public page, nor half of a
// deletion; the deletion request is kept and finished later.
func TestInstagram_RollsBack_Gorm(t *testing.T) {
	t.Parallel()
	e := newPGInstagram(t)
	ctx, svc := t.Context(), e.mod.Service
	club := e.world.club(t, e.uni)
	a, acc := clubAdmin(club), e.account("geri_alinan")
	page := e.public(t, club, acc)
	seen := e.event(t, page.ID, club)
	down := errors.New("audit down")

	e.audit.FailOn(authz.IngestInstagramConnect, down)
	if err := e.connect(t, a, club, "fake-"+acc.Username); !errors.Is(err, down) {
		t.Fatalf("connect = %v", err)
	}
	if n := len(e.active(t)); n != 0 {
		t.Fatalf("%d connections after the rollback", n)
	}
	got, err := e.store.GetSource(ctx, page.ID)
	if err != nil || !got.Enabled || got.PausedReason != nil {
		t.Fatalf("the public page after the rollback = %+v %v", got, err)
	}
	if ev, err := e.store.GetEvent(ctx, seen.ID); err != nil || *ev.SourceID != page.ID {
		t.Fatalf("the event after the rollback = %+v %v", ev, err)
	}
	if e.login.Live(acc.ID) != 0 {
		t.Error("the consent that was not kept was not given back")
	}
	e.audit.FailOn(authz.IngestInstagramConnect, nil)
	e.login.Forget()
	if err := e.connect(t, a, club, "fake-"+acc.Username); err != nil {
		t.Fatal(err)
	}
	conns := e.active(t)
	if len(conns) != 1 {
		t.Fatalf("connections = %+v", conns)
	}
	src := conns[0].SourceID
	if ev, err := e.store.GetEvent(ctx, seen.ID); err != nil || *ev.SourceID != src {
		t.Fatalf("the public page's event = %+v %v, want the connection's", ev, err)
	}
	if got, err := e.store.GetSource(ctx, page.ID); err != nil || got.Enabled || deref(got.PausedReason) != ingest.PausedConnected {
		t.Fatalf("the public page = %+v %v", got, err)
	}

	e.audit.FailOn(authz.IngestInstagramDisconnect, down)
	if _, err := svc.DisconnectInstagram(ctx, a, club); !errors.Is(err, down) {
		t.Fatalf("disconnect = %v", err)
	}
	if cs := e.active(t); len(cs) != 1 || len(cs[0].AccessTokenEnc) == 0 {
		t.Fatalf("after the rollback of the end = %+v", cs)
	}

	e.clk.Advance(time.Minute)
	r, err := svc.InstagramDataDeletion(ctx, e.login.Sign(ingest.InstagramSigned{AccountID: acc.ScopedID, IssuedAt: e.clk.Now()}))
	if err != nil || r.Code == "" {
		t.Fatalf("receipt = %+v %v", r, err)
	}
	if _, err := e.store.GetEvent(ctx, seen.ID); err != nil {
		t.Fatalf("half a deletion: %v", err)
	}
	e.audit.FailOn(authz.IngestInstagramDisconnect, nil)
	e.clk.Advance(time.Hour)
	if err := e.mod.InstagramUpkeepForTest(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.GetEvent(ctx, seen.ID); !errors.Is(err, ingest.ErrNoRow) {
		t.Errorf("event after the retry = %v", err)
	}
	if _, err := e.store.GetSource(ctx, src); !errors.Is(err, ingest.ErrNoRow) {
		t.Errorf("source after the retry = %v", err)
	}
	if ds, err := e.store.PendingInstagramDeletions(ctx, 10); err != nil || len(ds) != 0 {
		t.Errorf("pending = %+v %v", ds, err)
	}
	if got, err := e.store.GetSource(ctx, page.ID); err != nil || deref(got.PausedReason) != ingest.PausedDisconnected {
		t.Errorf("the public page after the deletion = %+v %v", got, err)
	}
	_, err = svc.AdminUpdateSource(ctx, admin(t), page.ID, ingest.SourcePatch{Enabled: on()})
	problemtest.WantProblem(t, err, 409, "ingest.account_withdrawn")
}

// TestInstagram_ChangesClub_Gorm (BE-226): an account whose connection ended moves
// to the club that connects it next, with the name, under the unique indexes; the
// former club's events of it are deleted; another account that had the name keeps
// its own; Meta's notice then ends the connection once, however often it comes at
// once.
func TestInstagram_ChangesClub_Gorm(t *testing.T) {
	t.Parallel()
	e := newPGInstagram(t)
	ctx, svc := t.Context(), e.mod.Service
	one, two := e.world.club(t, e.uni), e.world.club(t, e.uni)
	a, b, acc := clubAdmin(one), clubAdmin(two), e.account("tasinan")
	if err := e.connect(t, a, one, "fake-"+acc.Username); err != nil {
		t.Fatal(err)
	}
	first := e.active(t)[0]
	ev := e.event(t, first.SourceID, one)
	if _, err := svc.DisconnectInstagram(ctx, a, one); err != nil {
		t.Fatal(err)
	}
	e.login.Forget()
	if err := e.connect(t, b, two, "fake-"+acc.Username); err != nil {
		t.Fatalf("the second club = %v", err)
	}
	if _, err := e.store.GetEvent(ctx, ev.ID); !errors.Is(err, ingest.ErrNoRow) {
		t.Errorf("the first club's event = %v", err)
	}
	if c, err := e.store.LockInstagramConnection(ctx, first.SourceID); err != nil || *c.EndedReason != ingest.EndedMoved {
		t.Errorf("the first club's connection = %+v %v", c, err)
	}

	// Another account takes the name while the second club is connected.
	second := e.active(t)[0]
	kept := e.event(t, second.SourceID, two)
	taker := clubAccount(acc.Username)
	renamed := acc
	renamed.Username = "yeni_" + next()
	e.login.SetAccount(renamed)
	e.login.SetAccount(taker)
	three := e.world.club(t, e.uni)
	e.login.Forget()
	if err := e.connect(t, clubAdmin(three), three, "fake-"+taker.Username); err != nil {
		t.Fatalf("the name's new account = %v", err)
	}
	if got, err := e.store.GetEvent(ctx, kept.ID); err != nil || *got.SourceID != second.SourceID {
		t.Errorf("the second club's event = %+v %v", got, err)
	}
	if n := len(e.active(t)); n != 2 {
		t.Fatalf("%d active connections, want the second's and the third's", n)
	}

	e.clk.Advance(time.Minute)
	signed := e.login.Sign(ingest.InstagramSigned{AccountID: acc.ID, IssuedAt: e.clk.Now()})
	notice := func() error { return svc.InstagramDeauthorized(ctx, signed) }
	if err := errors.Join(together(notice, notice, notice)...); err != nil {
		t.Fatal(err)
	}
	if cs := e.active(t); len(cs) != 1 || cs[0].ClubOrgID != three {
		t.Fatalf("after Meta's notices = %+v", cs)
	}
	ended := 0
	for _, r := range e.audit.Of(authz.IngestInstagramDisconnect) {
		if r.Metadata["why"] == string(ingest.EndedDeauthorized) {
			ended++
		}
	}
	if ended != 1 {
		t.Errorf("the connection ended %d times", ended)
	}
}
