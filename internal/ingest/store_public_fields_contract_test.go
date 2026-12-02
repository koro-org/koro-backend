package ingest_test

import (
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

// publicFieldsContract (BE-230, 000196): an event stored without a source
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
