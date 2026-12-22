package ingest_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"slices"
	"testing"
	"time"
	"uuid"

	"koro/internal/ingest"
	"koro/internal/platform/clock"
	"koro/internal/platform/problem"
)

func TestStore_InstagramContract_Mem(t *testing.T) {
	t.Parallel()
	storeInstagramContract(t, func(*testing.T) (ingest.Store, world) {
		return ingest.NewMemStore(clock.NewFake(t0).Now), memWorld()
	})
}

// connectedSource is a club's connected Instagram account as a source (000219).
func connectedSource(uni, club uuid.UUID, acc ingest.InstagramAccount) ingest.Source {
	s := socialSource(uni, club, acc.Username)
	s.Adapter, s.URL, s.Host, s.PlatformAccountID = ingest.AdapterInstagramGraph, "https://instagram.com/"+acc.Username+"/",
		"instagram.com", &acc.ID
	return s
}

func activeConnection(src ingest.Source, acc ingest.InstagramAccount) ingest.InstagramConnection {
	until, at := t0.Add(60*24*time.Hour), t0
	return ingest.InstagramConnection{SourceID: src.ID, ClubOrgID: *src.ClubOrgID, AccountID: acc.ID, ScopedID: &acc.ScopedID,
		Username: acc.Username, Status: ingest.ConnectionActive, AccessTokenEnc: []byte("sealed"), TokenExpiresAt: &until,
		TokenRenewedAt: &at, ConnectedAt: t0}
}

func endedConnection(c ingest.InstagramConnection, why ingest.EndedReason, at time.Time) ingest.InstagramConnection {
	c.Status, c.EndedReason, c.EndedAt = ingest.ConnectionEnded, &why, &at
	c.AccessTokenEnc, c.TokenExpiresAt, c.TokenRenewedAt = nil, nil, nil
	return c
}

// storeInstagramContract (BE-226): a connect attempt works once before its
// expiry; a connection is one per source, one active per club and per account;
// an active one has its token, an ended one has none; it is found by its club,
// either of the account's IDs and its name; the breaks nobody was told of are
// listed until they are marked; the ended ones are purged by age with their
// sources, but for one an event was read from; a source is renamed, deleted with
// its connection, and hands what it read to another; a claimed club's sources
// pause but for the connected one; a withdrawal stays final; a deletion request is
// pending until it is done, and then keeps its code alone.
func storeInstagramContract(t *testing.T, mk func(t *testing.T) (ingest.Store, world)) {
	t.Run("states", func(t *testing.T) {
		t.Parallel()
		st, _ := mk(t)
		ctx := t.Context()
		a, b := fp("state "+next()), fp("state "+next())
		for _, h := range [][]byte{a, b} {
			if err := st.InsertInstagramState(ctx, h, t0.Add(10*time.Minute)); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.InsertInstagramState(ctx, []byte("short"), t0); err == nil {
			t.Error("a key that is no hash was stored")
		}
		if ok, err := st.TakeInstagramState(ctx, fp("unknown"), t0); err != nil || ok {
			t.Errorf("an unknown state = %v %v", ok, err)
		}
		if ok, err := st.TakeInstagramState(ctx, a, t0.Add(10*time.Minute)); err != nil || ok {
			t.Errorf("an expired state = %v %v", ok, err)
		}
		if ok, err := st.TakeInstagramState(ctx, a, t0); err != nil || !ok {
			t.Errorf("a state = %v %v", ok, err)
		}
		if ok, err := st.TakeInstagramState(ctx, a, t0); err != nil || ok {
			t.Errorf("a used state = %v %v", ok, err)
		}
		if n, err := st.DeleteInstagramStatesBefore(ctx, t0.Add(time.Hour), 10); err != nil || n != 1 {
			t.Errorf("purged states = %d %v", n, err)
		}
	})
	t.Run("connections", func(t *testing.T) {
		t.Parallel()
		st, w := mk(t)
		ctx := t.Context()
		uni := w.uni(t)
		club, other := w.club(t, uni), w.club(t, uni)
		insert := func(club uuid.UUID, acc ingest.InstagramAccount) ingest.Source {
			t.Helper()
			s, created, err := st.InsertSource(ctx, connectedSource(uni, club, acc))
			if err != nil || !created {
				t.Fatalf("insert source = %v %v", created, err)
			}
			return s
		}
		acc, acc2 := clubAccount("bagli_"+next()), clubAccount("bagli_"+next())
		src, src2 := insert(club, acc), insert(other, acc2)
		if _, err := st.ClubInstagramConnection(ctx, club); !errors.Is(err, ingest.ErrNoRow) {
			t.Fatalf("no connection = %v", err)
		}
		if _, err := st.LockInstagramConnection(ctx, src.ID); !errors.Is(err, ingest.ErrNoRow) {
			t.Fatalf("no connection of the source = %v", err)
		}
		c := activeConnection(src, acc)
		if err := st.PutInstagramConnection(ctx, c); err != nil {
			t.Fatal(err)
		}
		got, err := st.LockInstagramConnection(ctx, src.ID)
		if err != nil || !got.Active() || got.AccountID != acc.ID || deref(got.ScopedID) != acc.ScopedID || got.Username != acc.Username ||
			!bytes.Equal(got.AccessTokenEnc, c.AccessTokenEnc) || !got.TokenExpiresAt.Equal(*c.TokenExpiresAt) ||
			!got.TokenRenewedAt.Equal(t0) || !got.ConnectedAt.Equal(t0) || got.CreatedAt.IsZero() {
			t.Fatalf("connection = %+v %v", got, err)
		}
		for _, id := range []string{acc.ID, acc.ScopedID} {
			if cs, err := st.InstagramConnectionsOf(ctx, id); err != nil || len(cs) != 1 || cs[0].SourceID != src.ID {
				t.Errorf("connections of %s = %+v %v", id, cs, err)
			}
		}
		if on, err := st.InstagramConnected(ctx, acc.Username); err != nil || !on {
			t.Errorf("connected = %v %v", on, err)
		}

		// One active connection per account and per club.
		same := activeConnection(src2, acc)
		if err := st.PutInstagramConnection(ctx, same); !errors.Is(err, problem.ErrConflict) {
			t.Errorf("an account at two clubs = %v", err)
		}
		second := activeConnection(src2, acc2)
		second.ClubOrgID = club
		if err := st.PutInstagramConnection(ctx, second); !errors.Is(err, problem.ErrConflict) {
			t.Errorf("a club with two accounts = %v", err)
		}
		for name, change := range map[string]func(*ingest.InstagramConnection){
			"active without a token":   func(c *ingest.InstagramConnection) { c.AccessTokenEnc = nil },
			"active without an expiry": func(c *ingest.InstagramConnection) { c.TokenExpiresAt = nil },
			"active and ended":         func(c *ingest.InstagramConnection) { at := t0; c.EndedAt = &at },
			"ended with its token": func(c *ingest.InstagramConnection) {
				token := c.AccessTokenEnc
				*c = endedConnection(*c, ingest.EndedByClub, t0)
				c.AccessTokenEnc = token
			},
			"ended without a reason": func(c *ingest.InstagramConnection) {
				*c = endedConnection(*c, ingest.EndedByClub, t0)
				c.EndedReason = nil
			},
			"unknown reason":     func(c *ingest.InstagramConnection) { *c = endedConnection(*c, "bored", t0) },
			"an ID that is text": func(c *ingest.InstagramConnection) { c.AccountID = "abc" },
			"a name with a path": func(c *ingest.InstagramConnection) { c.Username = "a/b" },
		} {
			bad := activeConnection(src2, acc2)
			change(&bad)
			if err := st.PutInstagramConnection(ctx, bad); err == nil {
				t.Errorf("%s was stored", name)
			}
		}

		// The end: without its token; the club's next connection comes first.
		ended := endedConnection(got, ingest.EndedRefused, t0.Add(time.Hour))
		if err := st.PutInstagramConnection(ctx, ended); err != nil {
			t.Fatal(err)
		}
		if got, err := st.ClubInstagramConnection(ctx, club); err != nil || got.Active() || *got.EndedReason != ingest.EndedRefused ||
			got.AccessTokenEnc != nil {
			t.Fatalf("ended = %+v %v", got, err)
		}
		if on, err := st.InstagramConnected(ctx, acc.Username); err != nil || on {
			t.Errorf("an ended account is connected: %v %v", on, err)
		}
		if err := st.PutInstagramConnection(ctx, second); err != nil {
			t.Fatalf("another account after the end = %v", err)
		}
		if got, err := st.ClubInstagramConnection(ctx, club); err != nil || got.SourceID != src2.ID {
			t.Errorf("the club's connection = %+v %v, want the active one", got, err)
		}
		active := activeSources(t, st)
		if !slices.Contains(active, src2.ID) || slices.Contains(active, src.ID) {
			t.Errorf("active = %v", active)
		}

		untold := func() bool {
			t.Helper()
			cs, err := st.UntoldInstagramBreaks(ctx, 100)
			if err != nil {
				t.Fatal(err)
			}
			return slices.ContainsFunc(cs, func(c ingest.InstagramConnection) bool { return c.SourceID == src.ID })
		}
		if !untold() {
			t.Error("the break is not listed")
		}
		if err := st.MarkInstagramBreakTold(ctx, src.ID, t0, t0.Add(2*time.Hour)); err != nil || !untold() {
			t.Errorf("another break's mark counted: %v", err)
		}
		if err := st.MarkInstagramBreakTold(ctx, src.ID, t0.Add(time.Hour), t0.Add(2*time.Hour)); err != nil || untold() {
			t.Errorf("the mark did not count: %v", err)
		}
		chosen := endedConnection(got, ingest.EndedByClub, t0.Add(time.Hour))
		if err := st.PutInstagramConnection(ctx, chosen); err != nil || untold() {
			t.Errorf("the club's own end is to be told: %v", err)
		}
		if n, err := st.DeleteEndedInstagramConnections(ctx, t0.Add(time.Hour), 10); err != nil || n != 0 {
			t.Errorf("purged too early = %d %v", n, err)
		}
		ev := importedEvent(uni, &club, t0.Add(48*time.Hour))
		ev.SourceID = &src.ID
		if err := st.InsertEvent(ctx, ev); err != nil {
			t.Fatal(err)
		}
		if n, err := st.DeleteEndedInstagramConnections(ctx, t0.Add(2*time.Hour), 10); err != nil || n != 0 {
			t.Errorf("purged with an event of it left = %d %v", n, err)
		}
		if err := st.DeleteEvent(ctx, ev.ID); err != nil {
			t.Fatal(err)
		}
		if n, err := st.DeleteEndedInstagramConnections(ctx, t0.Add(2*time.Hour), 10); err != nil || n != 1 {
			t.Errorf("purged = %d %v", n, err)
		}
		if _, err := st.GetSource(ctx, src.ID); !errors.Is(err, ingest.ErrNoRow) {
			t.Errorf("the purged connection's source = %v", err)
		}

		since := t0.Add(time.Hour)
		if err := st.SetInstagramIdle(ctx, src2.ID, &since); err != nil {
			t.Fatal(err)
		}
		if c, err := st.LockInstagramConnection(ctx, src2.ID); err != nil || c.IdleSince == nil || !c.IdleSince.Equal(since) {
			t.Errorf("idle = %+v %v", c, err)
		}
		if err := st.SetInstagramIdle(ctx, src2.ID, nil); err != nil {
			t.Fatal(err)
		}
		if c, err := st.LockInstagramConnection(ctx, src2.ID); err != nil || c.IdleSince != nil {
			t.Errorf("read again = %+v %v", c, err)
		}
	})
	t.Run("withdrawals and deletions", func(t *testing.T) {
		t.Parallel()
		st, _ := mk(t)
		ctx := t.Context()
		key := fp("withdrawn " + next())
		if _, err := st.InstagramWithdrawal(ctx, key); !errors.Is(err, ingest.ErrNoRow) {
			t.Fatalf("none = %v", err)
		}
		for _, final := range []bool{false, true, false} {
			if err := st.PutInstagramWithdrawal(ctx, ingest.InstagramWithdrawal{AccountKey: key, Final: final, CreatedAt: t0}); err != nil {
				t.Fatal(err)
			}
		}
		if w, err := st.InstagramWithdrawal(ctx, key); err != nil || !w.Final || !w.CreatedAt.Equal(t0) {
			t.Errorf("a final withdrawal = %+v %v", w, err)
		}
		if err := st.DeleteInstagramWithdrawal(ctx, key); err != nil {
			t.Fatal(err)
		}
		if _, err := st.InstagramWithdrawal(ctx, key); !errors.Is(err, ingest.ErrNoRow) {
			t.Errorf("lifted = %v", err)
		}
		if err := st.PutInstagramWithdrawal(ctx, ingest.InstagramWithdrawal{AccountKey: []byte("robotik"), CreatedAt: t0}); err == nil {
			t.Error("a name was stored as a key")
		}
		// The same account under two blind index keys (BE-313): one record, which
		// moves to the key in use and stays final.
		old, now, x2 := fp("old "+next()), fp("new "+next()), "x2"
		if err := st.PutInstagramWithdrawal(ctx, ingest.InstagramWithdrawal{AccountKey: old, Final: true, CreatedAt: t0}); err != nil {
			t.Fatal(err)
		}
		if w, err := st.InstagramWithdrawal(ctx, now, old); err != nil || !bytes.Equal(w.AccountKey, old) || w.KeyID != nil {
			t.Errorf("by both keys = %+v %v", w, err)
		}
		if err := st.PutInstagramWithdrawal(ctx, ingest.InstagramWithdrawal{AccountKey: now, KeyID: &x2, CreatedAt: t0.Add(time.Hour)}, old); err != nil {
			t.Fatal(err)
		}
		if _, err := st.InstagramWithdrawal(ctx, old); !errors.Is(err, ingest.ErrNoRow) {
			t.Errorf("the record under the old key = %v, want none", err)
		}
		if w, err := st.InstagramWithdrawal(ctx, now); err != nil || !w.Final || w.KeyID == nil || *w.KeyID != x2 || !w.CreatedAt.Equal(t0) {
			t.Errorf("moved = %+v %v", w, err)
		}
		if err := st.DeleteInstagramWithdrawal(ctx, old, now); err != nil {
			t.Fatal(err)
		}
		if _, err := st.InstagramWithdrawal(ctx, now, old); !errors.Is(err, ingest.ErrNoRow) {
			t.Errorf("lifted by both keys = %v", err)
		}

		id, code := "17841400000000042", hex.EncodeToString(fp("code " + next())[:16])
		d := ingest.InstagramDeletionRequest{Code: code, AccountID: &id, SignedAt: t0, ReceivedAt: t0}
		if err := st.InsertInstagramDeletion(ctx, d); err != nil {
			t.Fatal(err)
		}
		pending := func() *ingest.InstagramDeletionRequest {
			t.Helper()
			ds, err := st.PendingInstagramDeletions(ctx, 100)
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range ds {
				if d.Code == code {
					return &d
				}
			}
			return nil
		}
		if got := pending(); got == nil || deref(got.AccountID) != id || !got.SignedAt.Equal(t0) {
			t.Errorf("pending = %+v", got)
		}
		for _, tc := range []struct {
			ids  []string
			want bool
		}{{[]string{"1", id}, true}, {[]string{"1", ""}, false}} {
			ds, err := st.PendingInstagramDeletionsOf(ctx, tc.ids)
			if err != nil || slices.ContainsFunc(ds, func(d ingest.InstagramDeletionRequest) bool { return d.Code == code }) != tc.want {
				t.Errorf("pending of %v = %+v %v", tc.ids, ds, err)
			}
		}
		if err := st.FinishInstagramDeletion(ctx, code, t0.Add(time.Hour)); err != nil || pending() != nil {
			t.Errorf("done = %v, pending %+v", err, pending())
		}
		if n, err := st.DeleteInstagramDeletionsBefore(ctx, t0.Add(2*time.Hour), 10); err != nil || n != 1 {
			t.Errorf("purged = %d %v", n, err)
		}
		bad := d
		bad.AccountID = nil
		if err := st.InsertInstagramDeletion(ctx, bad); err == nil {
			t.Error("a request under way without its account was stored")
		}
	})
	t.Run("sources", func(t *testing.T) {
		t.Parallel()
		st, w := mk(t)
		ctx := t.Context()
		uni := w.uni(t)
		club := w.club(t, uni)
		acc := clubAccount("devir_" + next())
		public, _, err := st.InsertSource(ctx, socialSource(uni, club, acc.Username))
		if err != nil {
			t.Fatal(err)
		}
		src, created, err := st.InsertSource(ctx, connectedSource(uni, club, acc))
		if err != nil || !created {
			t.Fatalf("both sources of one account = %v %v", created, err)
		}
		noID := connectedSource(uni, club, clubAccount("kimliksiz_"+next()))
		noID.PlatformAccountID = nil
		if _, _, err := st.InsertSource(ctx, noID); err == nil {
			t.Error("a connected source without the account's ID was stored")
		}
		public.Enabled, src.Enabled = true, true
		for _, s := range []ingest.Source{public, src} {
			if err := st.UpdateSource(ctx, s); err != nil {
				t.Fatal(err)
			}
		}
		if n, err := st.PauseClubSources(ctx, club, ingest.PausedClaimed); err != nil || n != 1 {
			t.Errorf("paused by a claim = %d %v, want the public page alone", n, err)
		}
		if got, err := st.GetSource(ctx, src.ID); err != nil || !got.Enabled {
			t.Errorf("the connected source after the claim = %+v %v", got, err)
		}
		ev := importedEvent(uni, &club, t0.Add(48*time.Hour))
		ev.SourceID = &public.ID
		if err := st.InsertEvent(ctx, ev); err != nil {
			t.Fatal(err)
		}
		post := "P" + next()
		if err := st.UpsertSocialPost(ctx, ingest.SocialPostRow{Platform: ingest.PlatformInstagram, ExternalID: post,
			SourceID: public.ID, PostedAt: t0, CaptionSHA256: fp("x"), ProcessedAt: t0, Outcome: ingest.PostImported}); err != nil {
			t.Fatal(err)
		}
		if err := st.UpsertRecord(ctx, ingest.EventRecord{Key: fp(post), Kind: ingest.RecordCurrent, SourceID: public.ID,
			ImportedEventID: ev.ID, Title: ev.Title, StartsAt: ev.StartsAt, SeenAt: t0}); err != nil {
			t.Fatal(err)
		}
		if err := st.HandOverSource(ctx, public.ID, src.ID); err != nil {
			t.Fatal(err)
		}
		if got, err := st.GetEvent(ctx, ev.ID); err != nil || got.SourceID == nil || *got.SourceID != src.ID {
			t.Errorf("event handed over = %+v %v", got, err)
		}
		if rows, err := st.SeenSocialPosts(ctx, ingest.PlatformInstagram, []string{post}); err != nil || rows[post].SourceID != src.ID {
			t.Errorf("post handed over = %+v %v", rows, err)
		}
		if recs, err := st.SourceRecords(ctx, src.ID); err != nil || len(recs) != 1 {
			t.Errorf("records handed over = %+v %v", recs, err)
		}

		name := "yeni_" + next()
		if err := st.RenameSource(ctx, src.ID, name, "https://instagram.com/"+name+"/", "Instagram @"+name); err != nil {
			t.Fatal(err)
		}
		if got, err := st.GetSource(ctx, src.ID); err != nil || deref(got.Handle) != name || got.URL != "https://instagram.com/"+name+"/" ||
			got.Label != "Instagram @"+name {
			t.Errorf("renamed = %+v %v", got, err)
		}
		taken, _, err := st.InsertSource(ctx, connectedSource(uni, club, clubAccount("dolu_"+next())))
		if err != nil {
			t.Fatal(err)
		}
		if err := st.RenameSource(ctx, src.ID, *taken.Handle, "https://instagram.com/x"+name+"/", "x"); !errors.Is(err, ingest.ErrSourceExists) {
			t.Errorf("a name another connected source has = %v", err)
		}
		if err := st.RenameSource(ctx, uuid.NewV7(), name+"2", "https://instagram.com/"+name+"2/", "x"); !errors.Is(err, ingest.ErrNoRow) {
			t.Errorf("rename of nothing = %v", err)
		}

		renamed := acc
		renamed.Username = name
		if err := st.PutInstagramConnection(ctx, activeConnection(src, renamed)); err != nil {
			t.Fatal(err)
		}
		if err := st.DeleteSource(ctx, src.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := st.LockInstagramConnection(ctx, src.ID); !errors.Is(err, ingest.ErrNoRow) {
			t.Errorf("the connection of a deleted source = %v", err)
		}
		if got, err := st.GetEvent(ctx, ev.ID); err != nil || got.SourceID != nil {
			t.Errorf("event of a deleted source = %+v %v", got, err)
		}
		if err := st.DeleteSource(ctx, src.ID); err != nil {
			t.Errorf("deleting it again = %v", err)
		}
	})
}

// activeSources are the sources of the active connections, read page by page.
func activeSources(t *testing.T, st ingest.Store) []uuid.UUID {
	t.Helper()
	var out []uuid.UUID
	var after *uuid.UUID
	for {
		cs, err := st.ActiveInstagramConnections(t.Context(), after, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(cs) == 0 {
			return out
		}
		out, after = append(out, cs[0].SourceID), &cs[0].SourceID
	}
}
