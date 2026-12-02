package ingest_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/files"
	"koro/internal/ingest"
	"koro/internal/platform/problem"
	"koro/internal/platform/problem/problemtest"
)

// fakeMedia is files' PublicURL over a map; a missing file is
// files.ErrNotClean (a poster still being scanned).
type fakeMedia map[uuid.UUID]string

func (m fakeMedia) PublicURL(_ context.Context, id uuid.UUID) (string, error) {
	if u, ok := m[id]; ok {
		return u, nil
	}
	return "", files.ErrNotClean
}

// TestPublic_ImportedEventFieldsAndFilters (BE-230, 07 §6.2, §8.2): the
// public list narrows by category and by words of the title (Turkish case
// folded) and never shows an event waiting for review (Q-82); a card says
// when Koro first found it, its source kind and handle (Instagram: the
// account; web: the host), the post's time, the sign-up form and the
// poster's public media URL (none before its copy exists, nor for a file
// files refuses). An unknown category, a one-letter search and a control
// character are 422 on their field.
func TestPublic_ImportedEventFieldsAndFilters(t *testing.T) {
	t.Parallel()
	poster, scanning := uuid.NewV7(), uuid.NewV7()
	media := fakeMedia{poster: "https://media.example.org/imported_event_poster/a.webp"}
	e := newEnv(t, ingest.Config{}, func(d *ingest.Deps) { d.Media = media })
	ctx := t.Context()
	anon := authz.Anonymous()
	uni := e.university(t, "YTU", "Yıldız Teknik Üniversitesi", "ytu.example.org")
	start := t0.Add(48 * time.Hour)

	insert := func(title string, cat ingest.Category, edit func(*ingest.ImportedEvent)) ingest.ImportedEvent {
		t.Helper()
		ev := importedEvent(uni.ID, nil, start)
		ev.Title, ev.Category = title, cat
		if edit != nil {
			edit(&ev)
		}
		if err := e.store.InsertEvent(ctx, ev); err != nil {
			t.Fatal(err)
		}
		return ev
	}
	web := insert("Yapay Zekâ Atölyesi", "workshop", func(ev *ingest.ImportedEvent) {
		ev.SourceURL = "https://skylab.ytu.edu.tr/etkinlikler/yapay-zeka"
	})
	handle, form, posted := "skylab.ytu", "https://forms.example.org/kayit", t0.Add(-3*time.Hour)
	ig := insert("İHA Yarışması Tanıtımı", "competition", func(ev *ingest.ImportedEvent) {
		ev.SourceKind, ev.SourceHandle, ev.SourcePublishedAt, ev.RegistrationURL, ev.ImageFileID =
			ingest.SourceKindInstagram, &handle, &posted, &form, &poster
		ev.SourceURL = "https://www.instagram.com/p/C0deX/"
	})
	insert("Yapay Zekâ Söyleşisi", "talk", func(ev *ingest.ImportedEvent) {
		ev.Status, ev.ImageFileID = ingest.StatusPendingReview, &scanning
		ev.ReviewReasons = []string{"low_confidence"}
	})

	list := func(q ingest.EventQuery) []ingest.ImportedEventDTO {
		t.Helper()
		p, err := e.svc.ListImportedEvents(ctx, anon, q)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]ingest.ImportedEventDTO, len(p.Items))
		for i, v := range p.Items {
			out[i] = ingest.EventDTOForTest(v)
		}
		return out
	}
	if got := list(ingest.EventQuery{}); len(got) != 2 {
		t.Fatalf("public list = %d items, want 2 (pending_review is not public)", len(got))
	}
	if got := list(ingest.EventQuery{Q: "yapay zeka"}); len(got) != 1 || got[0].ID != web.ID {
		t.Fatalf("q = %+v, want the published web event only", got)
	}
	if got := list(ingest.EventQuery{Q: "iha", Category: "competition"}); len(got) != 1 || got[0].ID != ig.ID {
		t.Fatalf("q + category = %+v", got)
	}
	if got := list(ingest.EventQuery{Category: "talk"}); len(got) != 0 {
		t.Fatalf("category talk = %+v, want none (its only event waits for review)", got)
	}

	w := list(ingest.EventQuery{Category: "workshop"})[0]
	if w.SourceKind != "web" || w.SourceHandle != "skylab.ytu.edu.tr" || w.SourceHost != "skylab.ytu.edu.tr" ||
		w.SourcePublishedAt != nil || w.RegistrationURL != "" || w.ImageURL != "" || !w.FirstSeenAt.Equal(t0) {
		t.Fatalf("web card = %+v", w)
	}
	i := list(ingest.EventQuery{Category: "competition"})[0]
	if i.SourceKind != "instagram" || i.SourceHandle != handle || i.SourcePublishedAt == nil || !i.SourcePublishedAt.Equal(posted) ||
		i.RegistrationURL != form || i.ImageURL != media[poster] || i.SourceHost != "www.instagram.com" {
		t.Fatalf("instagram card = %+v", i)
	}
	if v, err := e.svc.GetImportedEvent(ctx, anon, ig.ID); err != nil || ingest.EventDTOForTest(v).ImageURL != media[poster] {
		t.Fatalf("detail = %+v %v", v, err)
	}
	// The public shape carries no review fact (BE-233's review_reasons,
	// evidence, confidence stay on the admin surface).
	raw, err := json.Marshal(i)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"review_reasons", "reject_reason", "evidence", "evidence_missing", "confidence", "status"} {
		if strings.Contains(string(raw), `"`+k+`"`) {
			t.Errorf("public card has %q: %s", k, raw)
		}
	}

	// A file files refuses (still scanning) and no Media at all: no image.
	review, _ := e.svc.AdminListImportedEvents(ctx, admin(t), ingest.AdminEventQuery{
		Filter: ingest.EventFilter{Statuses: []ingest.Status{ingest.StatusPendingReview}}})
	if len(review.Items) != 1 || review.Items[0].ImageURL != "" {
		t.Fatalf("refused poster = %+v", review.Items)
	}
	bare := newEnv(t, ingest.Config{})
	if err := bare.store.InsertEvent(ctx, ig); err != nil {
		t.Fatal(err)
	}
	if v, err := bare.svc.GetImportedEvent(ctx, anon, ig.ID); err != nil || v.ImageURL != "" {
		t.Fatalf("without media = %+v %v", v, err)
	}

	for _, c := range []struct {
		q     ingest.EventQuery
		field string
	}{
		{ingest.EventQuery{Category: "party"}, "query.category"},
		{ingest.EventQuery{Q: "a"}, "query.q"},
		{ingest.EventQuery{Q: "ya\u202epay"}, "query.q"},
	} {
		_, err := e.svc.ListImportedEvents(ctx, anon, c.q)
		problemtest.WantProblem(t, err, 422, "validation_failed")
		if pe, ok := errors.AsType[*problem.Error](err); !ok || len(pe.Fields()) != 1 || pe.Fields()[0].Location != c.field {
			t.Fatalf("%+v: error = %v, want a field error on %s", c.q, err, c.field)
		}
	}
}

// TestPublic_EventDTO_RegistrationURLOnlyHTTP (BE-230): a sign-up link that
// is not http(s), or that is a messaging or social profile (a person's
// number or account), never reaches a page, whatever the row holds.
func TestPublic_EventDTO_RegistrationURLOnlyHTTP(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"https://forms.example.org/a": "https://forms.example.org/a",
		"http://kayit.example.org":    "http://kayit.example.org",
		"javascript:alert(1)":         "",
		"data:text/html,x":            "",
		"//forms.example.org/a":       "",
		"https://user:pw@example.org": "",
		"HTTPS://forms.example.org":   "",
		"https://a.example.org/ x":    "",
		"https://wa.me/905551112233":  "",
		"https://t.me/someone":        "",
		"https://forms.gle/AbC123":    "https://forms.gle/AbC123",
	} {
		v := ingest.EventView{Event: importedEvent(uuid.NewV7(), nil, t0)}
		v.Event.RegistrationURL = &raw
		if got := ingest.EventDTOForTest(v).RegistrationURL; got != want {
			t.Errorf("%q: got %q, want %q", raw, got, want)
		}
	}
	if got := ingest.EventDTOForTest(ingest.EventView{Event: importedEvent(uuid.NewV7(), nil, t0)}); got.SourceKind != "web" {
		t.Errorf("an event without a kind = %q, want web", got.SourceKind)
	}
}
