package ingest_test

import (
	"bytes"
	"errors"
	"slices"
	"testing"
	"time"
	"uuid"

	"koro/internal/ingest"
	"koro/internal/platform/clock"
)

// publicWorld adds a poster file to world (a files row in PostgreSQL: the
// imported_events_image_file_id_fkey parent).
type publicWorld struct {
	world
	file func(t *testing.T) uuid.UUID
}

// TestStore_PublicFields_Mem (BE-230): the in-memory store keeps the
// public fields and filters like PostgreSQL.
func TestStore_PublicFields_Mem(t *testing.T) {
	t.Parallel()
	publicFieldsContract(t, func(t *testing.T) (ingest.Store, publicWorld) {
		return ingest.NewMemStore(clock.NewFake(t0).Now), publicWorld{world: memWorld(),
			file: func(*testing.T) uuid.UUID { return uuid.NewV7() }}
	})
}

// publicFieldsContract (BE-230, 000195): an event stored without a source
// kind is a web one without a handle; an Instagram event keeps its account,
// its publication time, its sign-up form and its poster; the CHECKs refuse
// an Instagram event without an account, a web one with an account, an
// account that is not an Instagram name and a sign-up link that is not
// http(s); ListEvents narrows by category and by words of the title with
// Turkish case and accents folded, and a LIKE wildcard matches literally.
func publicFieldsContract(t *testing.T, mk func(t *testing.T) (ingest.Store, publicWorld)) {
	t.Run("fields", func(t *testing.T) {
		t.Parallel()
		st, w := mk(t)
		ctx := t.Context()
		uni := w.uni(t)
		start := t0.Add(48 * time.Hour).Truncate(time.Microsecond)

		web := importedEvent(uni, nil, start)
		if err := st.InsertEvent(ctx, web); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetEvent(ctx, web.ID)
		if err != nil || got.SourceKind != ingest.SourceKindWeb || got.SourceHandle != nil || got.SourcePublishedAt != nil ||
			got.RegistrationURL != nil || got.ImageFileID != nil || got.CreatedAt.IsZero() {
			t.Fatalf("web event = %+v %v", got, err)
		}

		ig := importedEvent(uni, nil, start)
		handle, form, posted, img := "skylab.ytu", "https://forms.example.org/kayit?id=7", t0.Add(-time.Hour).Truncate(time.Microsecond), w.file(t)
		ig.SourceKind, ig.SourceHandle, ig.SourcePublishedAt, ig.RegistrationURL, ig.ImageFileID = ingest.SourceKindInstagram,
			&handle, &posted, &form, &img
		ig.SourceURL = "https://www.instagram.com/p/C0deX/"
		if err := st.InsertEvent(ctx, ig); err != nil {
			t.Fatal(err)
		}
		got, err = st.GetEvent(ctx, ig.ID)
		if err != nil || got.SourceKind != ingest.SourceKindInstagram || got.SourceHandle == nil || *got.SourceHandle != handle ||
			got.SourcePublishedAt == nil || !got.SourcePublishedAt.Equal(posted) || got.RegistrationURL == nil ||
			*got.RegistrationURL != form || got.ImageFileID == nil || *got.ImageFileID != img {
			t.Fatalf("instagram event = %+v %v", got, err)
		}

		bad := "Sky Lab"
		js := "javascript:alert(1)"
		for name, edit := range map[string]func(e *ingest.ImportedEvent){
			"instagram without account": func(e *ingest.ImportedEvent) { e.SourceKind = ingest.SourceKindInstagram },
			"web with account":          func(e *ingest.ImportedEvent) { e.SourceHandle = &handle },
			"not an instagram name": func(e *ingest.ImportedEvent) {
				e.SourceKind, e.SourceHandle = ingest.SourceKindInstagram, &bad
			},
			"unknown kind":        func(e *ingest.ImportedEvent) { e.SourceKind = "tiktok" },
			"script sign-up link": func(e *ingest.ImportedEvent) { e.RegistrationURL = &js },
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				e := importedEvent(uni, nil, start)
				edit(&e)
				wantStatus(t, st.InsertEvent(t.Context(), e), 422)
			})
		}
	})

	t.Run("posters and their sources", func(t *testing.T) { // BE-257, 000207
		t.Parallel()
		st, w := mk(t)
		ctx := t.Context()
		uni := w.uni(t)
		account := socialSource(uni, w.club(t, uni), "afis_"+next())
		list := src(uni, ingest.KindEvents, ingest.AdapterSitemap)
		page := src(uni, ingest.KindEvents, ingest.AdapterHTMLPage) // a one-off page: the sources a purge deletes
		page.ParentID, page.IntervalSeconds, page.LastFetchedAt = &list.ID, 0, new(t0.Add(-time.Hour))
		for _, r := range []ingest.Source{account, list, page} {
			if _, _, err := st.InsertSource(ctx, r); err != nil {
				t.Fatal(err)
			}
		}
		// By start: one of the account (made the club's own), one of the page, one
		// of neither, one without a poster; the last of the account, expired first.
		var evs []ingest.ImportedEvent
		for i, source := range []*uuid.UUID{&account.ID, &page.ID, nil, nil, &account.ID} {
			e := importedEvent(uni, nil, t0.Add(time.Duration(i+1)*time.Hour).Truncate(time.Microsecond))
			e.SourceID = &list.ID
			switch i {
			case 0:
				e.Status = ingest.StatusPromoted
			case 4:
				e.ExpiresAt = e.StartsAt.Add(time.Hour)
			}
			if err := st.InsertEvent(ctx, e); err != nil {
				t.Fatal(err)
			}
			if i != 3 {
				if err := st.SetEventImage(ctx, e.ID, new(w.file(t)), source, nil); err != nil {
					t.Fatal(err)
				}
			}
			evs = append(evs, e)
		}
		want := func(what string, got []ingest.EventImage, err error, idx ...int) {
			t.Helper()
			if err != nil || len(got) != len(idx) {
				t.Fatalf("%s = %+v %v, want %v", what, got, err, idx)
			}
			for i, n := range idx {
				e, err := st.GetEvent(ctx, evs[n].ID)
				if err != nil || got[i].EventID != e.ID || e.ImageFileID == nil || got[i].FileID != *e.ImageFileID {
					t.Errorf("%s: %d = %+v, want event %d (%v %v)", what, i, got[i], n, e.ImageFileID, err)
				}
			}
		}
		of := func(limit int, ids ...uuid.UUID) ([]ingest.EventImage, error) {
			return st.SourceEventImages(ctx, ids, nil, limit)
		}
		got, err := of(10, account.ID)
		want("the account's and the unknown", got, err, 0, 2, 4)
		got, err = of(2, account.ID, page.ID)
		want("the first two of both", got, err, 0, 1)
		got, err = of(10)
		want("of no source", got, err, 2)
		got, err = st.StaleEventImages(ctx, t0, 10)
		want("stale", got, err, 2)
		got, err = st.StaleEventImages(ctx, evs[4].ExpiresAt, 10)
		want("stale, the last one expired", got, err, 4, 2)

		// A change of the event leaves the poster with its source.
		e, _ := st.GetEvent(ctx, evs[1].ID)
		if deref(e.ImageSourceID) != page.ID {
			t.Fatalf("poster of %v, want %v", e.ImageSourceID, page.ID)
		}
		e.Title, e.SourceID, e.ImageFileID, e.ImageSourceID = "Başka ad", &account.ID, nil, nil
		if err := st.UpdateEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
		if e, _ = st.GetEvent(ctx, e.ID); e.Title != "Başka ad" || e.ImageFileID == nil || deref(e.ImageSourceID) != page.ID {
			t.Fatalf("after a change = %q, poster %v of %v", e.Title, e.ImageFileID, e.ImageSourceID)
		}

		// The poster outlives its source, whose name is then not known.
		if n, err := st.DeleteFetchedChildren(ctx, t0, 10); err != nil || n != 1 {
			t.Fatalf("deleted pages = %d %v", n, err)
		}
		if e, _ = st.GetEvent(ctx, e.ID); e.ImageFileID == nil || e.ImageSourceID != nil || deref(e.SourceID) != account.ID {
			t.Fatalf("after its source went = poster %v of %v, event of %v", e.ImageFileID, e.ImageSourceID, e.SourceID)
		}
		got, err = st.StaleEventImages(ctx, t0, 10)
		want("stale with the page's", got, err, 1, 2)

		if err := st.SetEventImage(ctx, evs[0].ID, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		if e, _ = st.GetEvent(ctx, evs[0].ID); e.ImageFileID != nil || e.ImageSourceID != nil {
			t.Fatalf("cleared = %v of %v", e.ImageFileID, e.ImageSourceID)
		}
		if err := st.SetEventImage(ctx, evs[0].ID, new(w.file(t)), new(uuid.NewV7()), nil); err == nil {
			t.Fatal("a poster of a source that does not exist was stored")
		}
		if err := st.SetEventImage(ctx, uuid.NewV7(), nil, nil, nil); !errors.Is(err, ingest.ErrNoRow) {
			t.Fatalf("no such event = %v", err)
		}
	})

	t.Run("owners of shared posts", func(t *testing.T) { // BE-260, 000208
		t.Parallel()
		st, w := mk(t)
		ctx := t.Context()
		uni := w.uni(t)
		club := w.club(t, uni)
		account, other := socialSource(uni, club, "okunan_"+next()), socialSource(uni, club, "baska_"+next())
		for _, r := range []ingest.Source{account, other} {
			if _, _, err := st.InsertSource(ctx, r); err != nil {
				t.Fatal(err)
			}
		}
		owner := "ortak_" + next()
		key, stranger := ingest.AccountKeyForTest(ingest.PlatformInstagram, owner), fp("stranger")

		// By start: read from the owner's post; another's event with the owner's
		// poster; a stranger's post and poster; the account's own.
		var evs []ingest.ImportedEvent
		for i, c := range []struct {
			source      uuid.UUID
			owner, from []byte
		}{{account.ID, key, nil}, {account.ID, nil, key}, {account.ID, stranger, stranger}, {account.ID, nil, nil}} {
			e := importedEvent(uni, &club, t0.Add(time.Duration(i+1)*time.Hour).Truncate(time.Microsecond))
			e.SourceID, e.OwnerKey = &c.source, c.owner
			if err := st.InsertEvent(ctx, e); err != nil {
				t.Fatal(err)
			}
			if i > 0 {
				if err := st.SetEventImage(ctx, e.ID, new(w.file(t)), &other.ID, c.from); err != nil {
					t.Fatal(err)
				}
			}
			got, err := st.GetEvent(ctx, e.ID)
			if err != nil || !bytes.Equal(got.OwnerKey, c.owner) || !bytes.Equal(got.ImageOwnerKey, c.from) {
				t.Fatalf("event %d = %x %x %v", i, got.OwnerKey, got.ImageOwnerKey, err)
			}
			evs = append(evs, got)
		}
		if got, err := st.ListEvents(ctx, ingest.EventFilter{OwnerKey: key}, nil, 10); err != nil || len(got) != 1 || got[0].ID != evs[0].ID {
			t.Errorf("events of the owner = %+v %v", got, err)
		}
		if got, err := st.SourceEventImages(ctx, nil, key, 10); err != nil || len(got) != 1 || got[0].EventID != evs[1].ID {
			t.Errorf("posters of the owner = %+v %v", got, err)
		}
		if got, err := st.SharedEventSources(ctx, key); err != nil || !slices.Equal(got, sourceIDs(account.ID, other.ID)) {
			t.Errorf("sources = %v %v", got, err)
		}
		if got, err := st.SharedEventSources(ctx, fp("nobody")); err != nil || len(got) != 0 {
			t.Errorf("sources of nobody = %v %v", got, err)
		}

		// A change writes the owner of the post it came from; the poster keeps its own.
		e := evs[1]
		e.Title, e.OwnerKey, e.ImageOwnerKey = "Başka ad", stranger, nil
		if err := st.UpdateEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
		if e, _ = st.GetEvent(ctx, e.ID); !bytes.Equal(e.OwnerKey, stranger) || !bytes.Equal(e.ImageOwnerKey, key) {
			t.Errorf("after a change = %x %x", e.OwnerKey, e.ImageOwnerKey)
		}
		e.OwnerKey = nil
		if err := st.UpdateEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
		if err := st.SetEventImage(ctx, e.ID, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		if e, _ = st.GetEvent(ctx, e.ID); e.OwnerKey != nil || e.ImageOwnerKey != nil {
			t.Errorf("cleared = %x %x", e.OwnerKey, e.ImageOwnerKey)
		}
		bad := importedEvent(uni, &club, t0.Add(time.Hour))
		bad.OwnerKey = []byte(owner)
		wantStatus(t, st.InsertEvent(ctx, bad), 422)

		// The opt-out list answers for a key as for a name, and the lock needs no row.
		if err := st.LockAccount(ctx, key); err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			platform ingest.Platform
			want     bool
		}{{ingest.PlatformX, false}, {ingest.PlatformInstagram, true}} {
			if _, err := st.InsertOptOut(ctx, ingest.SocialOptOut{Platform: c.platform, Handle: owner}); err != nil {
				t.Fatal(err)
			}
			if out, err := st.AccountOptedOut(ctx, key); err != nil || out != c.want {
				t.Errorf("after the opt-out on %s = %v %v, want %v", c.platform, out, err, c.want)
			}
		}
	})

	t.Run("filters", func(t *testing.T) {
		t.Parallel()
		st, w := mk(t)
		ctx := t.Context()
		uni := w.uni(t)
		start := t0.Add(24 * time.Hour)
		mkEv := func(title string, cat ingest.Category, offset time.Duration) ingest.ImportedEvent {
			e := importedEvent(uni, nil, start.Add(offset))
			e.Title, e.Category = title, cat
			if err := st.InsertEvent(ctx, e); err != nil {
				t.Fatal(err)
			}
			return e
		}
		light := mkEv("Işık Atölyesi", "workshop", 0)
		talk := mkEv("Kariyer Söyleşisi: ÇAĞLA ile", "talk", time.Hour)
		mkEv("Yüzde 100 Kampı", "trip", 2*time.Hour)
		ids := func(f ingest.EventFilter) []uuid.UUID {
			t.Helper()
			f.UniversityID = &uni
			rows, err := st.ListEvents(ctx, f, nil, 10)
			if err != nil {
				t.Fatal(err)
			}
			out := make([]uuid.UUID, len(rows))
			for i, r := range rows {
				out[i] = r.ID
			}
			return out
		}
		workshop, career := ingest.Category("workshop"), ingest.Category("career")
		for name, c := range map[string]struct {
			f    ingest.EventFilter
			want []uuid.UUID
		}{
			"category":              {ingest.EventFilter{Category: &workshop}, []uuid.UUID{light.ID}},
			"empty category":        {ingest.EventFilter{Category: &career}, []uuid.UUID{}},
			"upper case dotted I":   {ingest.EventFilter{TitleQuery: "IŞIK"}, []uuid.UUID{light.ID}},
			"ascii folded":          {ingest.EventFilter{TitleQuery: "isik atol"}, []uuid.UUID{light.ID}},
			"accented query":        {ingest.EventFilter{TitleQuery: "çağla"}, []uuid.UUID{talk.ID}},
			"query and category":    {ingest.EventFilter{TitleQuery: "isik", Category: &career}, []uuid.UUID{}},
			"wildcard is a literal": {ingest.EventFilter{TitleQuery: "%%"}, []uuid.UUID{}},
		} {
			got := ids(c.f)
			if len(got) != len(c.want) || (len(got) > 0 && got[0] != c.want[0]) {
				t.Errorf("%s: got %v, want %v", name, got, c.want)
			}
		}
	})
}
