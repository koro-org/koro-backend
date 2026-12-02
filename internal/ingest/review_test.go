package ingest_test

import (
	"errors"
	"slices"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/ingest"
	"koro/internal/platform/problem"
	"koro/internal/platform/problem/problemtest"
)

// The review queue (Q-82, DOC-004 Ç-2, BE-233).

// queueOf lists the review queue of a university (oldest first).
func queueOf(t *testing.T, e *env, uni uuid.UUID) []ingest.EventView {
	t.Helper()
	p, err := e.svc.AdminListImportedEvents(t.Context(), admin(t), ingest.AdminEventQuery{Filter: ingest.EventFilter{
		Statuses: []ingest.Status{ingest.StatusPendingReview}, UniversityID: &uni}})
	if err != nil {
		t.Fatal(err)
	}
	return p.Items
}

// byTitle finds an event of the admin list by its title.
func byTitle(t *testing.T, e *env, title string) ingest.ImportedEvent {
	t.Helper()
	p, err := e.svc.AdminListImportedEvents(t.Context(), admin(t), ingest.AdminEventQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range p.Items {
		if v.Event.Title == title {
			return v.Event
		}
	}
	t.Fatalf("no event %q", title)
	return ingest.ImportedEvent{}
}

func reasons(rs ...ingest.ReviewReason) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = string(r)
	}
	return out
}

// TestReview_UniversityPageHoldsDoubtfulEvents: of a university page's
// valid candidates only the one nothing holds back is public (its club
// named on the page: a verified match); one whose place is nowhere on the
// page waits (evidence_incomplete), and one under the threshold whose
// quote lacks its title and whose organizer the page does not write waits
// with all three reasons. The queue lists them oldest first with the
// fields their quote does not show; none is public.
func TestReview_UniversityPageHoldsDoubtfulEvents(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{MinConfidence: 0.6})
	ctx := t.Context()
	uni := e.university(t, "ODTUR", "Orta Doğu Teknik Üniversitesi", "odtur.example.org")
	importClub := func(name string) uuid.UUID {
		t.Helper()
		id, _, err := e.dir.ImportClub(ctx, directory.ImportedClub{UniversityID: uni.ID, Name: name,
			Category: directory.CategoryArts, Job: "test"})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.store.UpsertImportedClub(ctx, ingest.ImportedClub{ClubOrgID: id, UniversityID: uni.ID,
			NameKey: directory.ClubNameKey(name), FirstSeenAt: t0, LastSeenAt: t0}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	sinema := importClub("Sinema Topluluğu")
	tiyatro := importClub("ODTÜ Tiyatro Kulübü")
	e.ext.script = func(ingest.ExtractRequest) (ingest.Extraction, error) {
		return ingest.Extraction{Candidates: []ingest.Candidate{
			{Doc: 0, Title: "Film Gösterimi", StartDate: "2026-11-11", StartTime: "18:00", EndTime: "21:30", YearStated: true,
				Location: "Fizik U-2", Organizer: "Sinema Topluluğu",
				Evidence: "Film Gösterimi 11 Kasım 2026 18:00-21:30, yer Fizik U-2", Confidence: 0.9},
			{Doc: 0, Title: "Bilişim ve İnovasyon Günleri", StartDate: "2026-11-15", StartTime: "09:00", YearStated: true,
				Location: "Rektörlük Konferans Salonu",
				Evidence: "Bilişim ve İnovasyon Günleri 15 Kasım 2026 09:00-15:00", Confidence: 0.95},
			{Doc: 0, Title: "Güz Tiyatro Şenliği", StartDate: "2026-11-28", EndDate: "2026-11-29", StartTime: "19:00",
				YearStated: true, Organizer: "ODTÜ Tiyatro Kulübü", Evidence: "28 - 29 Kasım 2026 19:00-22:00 saatleri arasında",
				Confidence: 0.7},
		}}, nil
	}
	// A page in prose (no structured reader finds its events: the
	// extractor reads it).
	const page = "https://duyuru.example.edu.tr/etkinlikler"
	src := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage, URL: page,
		UniversityID: uni.ID})
	e.fetch.Set(page, ingest.Page{ContentType: "text/html", Body: []byte(`<html><body><main><h1>Duyurular</h1>
<p>Sinema Topluluğu bu dönem de gösterimlere devam ediyor: Film Gösterimi 11 Kasım 2026 18:00-21:30, yer Fizik U-2.
Herkesi bekliyoruz.</p>
<p>Bilişim ve İnovasyon Günleri 15 Kasım 2026 09:00-15:00 tarihinde öğrencilerle buluşuyor; ayrıntılar kayıt sayfasında.</p>
<p>Güz döneminin sahne şöleni 28 - 29 Kasım 2026 19:00-22:00 saatleri arasında yapılacak, oyun listesi yakında.</p>
</main></body></html>`)})
	e.run(t)
	if r := e.runs(t, src.ID); len(r) != 1 || r[0].Created != 3 || r[0].Rejected != 0 {
		t.Fatalf("run = %+v", r)
	}
	public, _ := e.svc.ListImportedEvents(ctx, authz.Anonymous(), ingest.EventQuery{})
	if len(public.Items) != 1 || public.Items[0].Event.Title != "Film Gösterimi" || public.Items[0].Club == nil ||
		public.Items[0].Club.ID != sinema {
		t.Fatalf("public list = %+v", public.Items)
	}
	if f := byTitle(t, e, "Film Gösterimi"); len(f.ReviewReasons) != 0 {
		t.Fatalf("public event reasons = %v", f.ReviewReasons)
	}
	queue := queueOf(t, e, uni.ID)
	if len(queue) != 2 || queue[0].Event.Title != "Bilişim ve İnovasyon Günleri" || queue[1].Event.Title != "Güz Tiyatro Şenliği" {
		t.Fatalf("queue = %+v", queue)
	}
	if got := []string(queue[0].Event.ReviewReasons); !slices.Equal(got, reasons(ingest.ReviewEvidenceIncomplete)) {
		t.Fatalf("made-up place: reasons %v", got)
	}
	if got := queue[0].EvidenceGaps; !slices.Equal(got, []string{"location_text"}) {
		t.Fatalf("made-up place: gaps %v", got)
	}
	g := queue[1].Event
	if !slices.Equal([]string(g.ReviewReasons), reasons(ingest.ReviewLowConfidence, ingest.ReviewEvidenceIncomplete,
		ingest.ReviewUnverifiedClub)) || g.ClubOrgID == nil || *g.ClubOrgID != tiyatro {
		t.Fatalf("doubtful event = %+v", g)
	}
	if got := queue[1].EvidenceGaps; !slices.Equal(got, []string{"title"}) {
		t.Fatalf("doubtful event: gaps %v", got)
	}
	for _, v := range queue {
		if _, err := e.svc.GetImportedEvent(ctx, authz.Anonymous(), v.Event.ID); err == nil {
			t.Fatalf("%q of the queue is public", v.Event.Title)
		}
	}
	if n, err := e.store.CountReviewQueue(ctx, e.clk.Now()); err != nil || n != 2 {
		t.Fatalf("queue size = %d %v", n, err)
	}
	if !hasCounter(e.mod.Counters(), "items", "event_queued", 2) {
		t.Fatalf("counters = %+v", e.mod.Counters())
	}
}

// clubSite is a club's own page with one event line.
func clubSite(name, line, extra string) []byte {
	return []byte("<html><head><title>" + name + "</title></head><body><header>" + name + "</header><main><p>" + line +
		"</p>" + extra + "</main></body></html>")
}

// TestReview_ClubRulesHoldEvents (DOC-004 Ç-2): an event of a club's own
// site is held, whatever its confidence, when the club is sensitive, when
// its category still waits for a review, when the source's match to the
// club is not verified (a source found some other way than by an admin or
// the official list) and when the page carries gambling spam; the event of
// an ordinary club through a verified source is public at once. (Dates by
// month name: the development extractor reads a time out of "24.11.2026".)
func TestReview_ClubRulesHoldEvents(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{})
	ctx := t.Context()
	uni := e.university(t, "ODTUK", "Orta Doğu Teknik Üniversitesi", "odtuk.example.org")
	type club struct {
		name, host, line, extra string
		want                    []string
		id                      uuid.UUID
	}
	clubs := []*club{
		{name: "Dans Topluluğu (DNT)", host: "dnt.example.org", line: "Dans Gecesi 20 Kasım 2026 19:00"},
		{name: "Düşünce Topluluğu (DT)", host: "dt.example.org", line: "Düşünce Söyleşisi 21 Kasım 2026 18:00",
			want: reasons(ingest.ReviewSensitiveClub)},
		{name: "Kültür Topluluğu (KT)", host: "kt.example.org", line: "Kültür Gezisi 22 Kasım 2026 10:00",
			want: reasons(ingest.ReviewClubUnreviewed)},
		{name: "Robotik Topluluğu (RT)", host: "rt.example.org", line: "Robot Yarışması 23 Kasım 2026 13:00",
			want: reasons(ingest.ReviewUnverifiedClub)},
		{name: "Satranç Topluluğu (ST)", host: "st.example.org", line: "Satranç Turnuvası 24 Kasım 2026 14:00",
			extra: "<div>deneme bonusu veren bahis siteleri, canlı casino</div>", want: reasons(ingest.ReviewSiteSuspect)},
	}
	for i, c := range clubs {
		id, _, err := e.dir.ImportClub(ctx, directory.ImportedClub{UniversityID: uni.ID, Name: c.name,
			Category: directory.CategoryArts, Job: "test"})
		if err != nil {
			t.Fatal(err)
		}
		c.id = id
		url := "https://" + c.host + "/"
		e.fetch.Set(url, ingest.Page{ContentType: "text/html", Body: clubSite(c.name, c.line, c.extra)})
		switch i {
		case 1:
			dc, err := e.dirMem.GetClub(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			reason, at := directory.SensitiveReason("philosophical_belief"), t0
			dc.IsSensitive, dc.SensitiveReason, dc.SensitivitySetAt = true, &reason, &at
			if _, err := e.dirMem.UpdateClub(ctx, dc); err != nil {
				t.Fatal(err)
			}
		case 2:
			if err := e.store.UpsertImportedClub(ctx, ingest.ImportedClub{ClubOrgID: id, UniversityID: uni.ID,
				NameKey: directory.ClubNameKey(c.name), NeedsReview: true, FirstSeenAt: t0, LastSeenAt: t0}); err != nil {
				t.Fatal(err)
			}
		case 3: // found some other way (BE-223's discovery): unverified
			now := e.clk.Now()
			if _, _, err := e.store.InsertSource(ctx, ingest.Source{ID: uuid.NewV7(), Kind: ingest.KindEvents,
				Adapter: ingest.AdapterHTMLPage, URL: url, Host: c.host, Label: c.name, UniversityID: uni.ID,
				ClubOrgID: &id, IntervalSeconds: 6 * 3600, Enabled: true, NextRunAt: &now}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		s := e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage, URL: url,
			Label: c.name, UniversityID: uni.ID, ClubOrgID: &id})
		if !s.ClubVerified {
			t.Fatalf("an admin's club source is unverified: %+v", s)
		}
	}
	e.run(t)
	for _, c := range clubs {
		p, err := e.svc.AdminListImportedEvents(ctx, admin(t), ingest.AdminEventQuery{Filter: ingest.EventFilter{ClubOrgID: &c.id}})
		if err != nil || len(p.Items) != 1 {
			t.Fatalf("%s: events = %+v %v", c.name, p.Items, err)
		}
		ev := p.Items[0].Event
		wantStatus := ingest.StatusPendingReview
		if c.want == nil {
			wantStatus = ingest.StatusImported
		}
		if ev.Status != wantStatus || !slices.Equal([]string(ev.ReviewReasons), c.want) {
			t.Errorf("%s: status %s reasons %v, want %s %v", c.name, ev.Status, ev.ReviewReasons, wantStatus, c.want)
		}
	}
	public, _ := e.svc.ListImportedEvents(ctx, authz.Anonymous(), ingest.EventQuery{UniversityID: &uni.ID})
	if len(public.Items) != 1 || public.Items[0].Event.Title != "Dans Gecesi" {
		t.Fatalf("public list = %+v", public.Items)
	}
}

// TestReview_ApproveRejectAndQueueOrder: the queue lists the events
// waiting for review that have not ended, oldest first, page by page; a
// platform admin approves one (public, audited with its reasons) and
// rejects another with a ready-made reason (audited, never public), and
// may still approve the rejected one; an event public, hidden or decided
// by its club is 409, an unknown reason 422, a missing event 404 and
// anyone but a platform admin 403.
func TestReview_ApproveRejectAndQueueOrder(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{})
	ctx := t.Context()
	uni := e.university(t, "ITUQ", "İstanbul Teknik Üniversitesi", "ituq.example.org")
	club, _, err := e.dir.ImportClub(ctx, directory.ImportedClub{UniversityID: uni.ID, Name: "Robotik Kulübü",
		Category: directory.CategoryTechnology, Job: "test"})
	if err != nil {
		t.Fatal(err)
	}
	seed := func(st ingest.Status, start time.Time, rs ...ingest.ReviewReason) ingest.ImportedEvent {
		t.Helper()
		ev := importedEvent(uni.ID, &club, start)
		ev.Status, ev.ReviewReasons = st, reasons(rs...)
		if st == ingest.StatusHidden {
			r := ingest.HiddenByAdmin
			ev.HiddenReason = &r
		}
		if err := e.store.InsertEvent(ctx, ev); err != nil {
			t.Fatal(err)
		}
		return ev
	}
	first := seed(ingest.StatusPendingReview, t0.Add(96*time.Hour), ingest.ReviewLowConfidence)
	ended := seed(ingest.StatusPendingReview, t0.Add(-48*time.Hour), ingest.ReviewSiteSuspect)
	second := seed(ingest.StatusPendingReview, t0.Add(24*time.Hour), ingest.ReviewSensitiveClub)
	public := seed(ingest.StatusImported, t0.Add(24*time.Hour))
	hidden := seed(ingest.StatusHidden, t0.Add(24*time.Hour))
	byClub := seed(ingest.StatusRejected, t0.Add(24*time.Hour))

	q := ingest.AdminEventQuery{Filter: ingest.EventFilter{Statuses: []ingest.Status{ingest.StatusPendingReview}}, Limit: 1}
	p1, err := e.svc.AdminListImportedEvents(ctx, admin(t), q)
	if err != nil || len(p1.Items) != 1 || p1.Items[0].Event.ID != first.ID || p1.Next == nil {
		t.Fatalf("queue page 1 = %+v %v", p1, err)
	}
	q.After = p1.Next
	p2, _ := e.svc.AdminListImportedEvents(ctx, admin(t), q)
	if len(p2.Items) != 1 || p2.Items[0].Event.ID != second.ID || p2.Next != nil {
		t.Fatalf("queue page 2 = %+v (the ended event %s stays out)", p2, ended.ID)
	}
	if n, _ := e.store.CountReviewQueue(ctx, e.clk.Now()); n != 2 {
		t.Fatalf("queue size = %d", n)
	}

	v, err := e.svc.AdminApproveImportedEvent(ctx, admin(t), first.ID)
	if err != nil || v.Event.Status != ingest.StatusImported ||
		!slices.Equal([]string(v.Event.ReviewReasons), reasons(ingest.ReviewLowConfidence)) {
		t.Fatalf("approve = %+v %v", v.Event, err)
	}
	if _, err := e.svc.GetImportedEvent(ctx, authz.Anonymous(), first.ID); err != nil {
		t.Fatalf("an approved event is not public: %v", err)
	}
	r, err := e.svc.AdminRejectImportedEvent(ctx, admin(t), second.ID, ingest.RejectDuplicate)
	if err != nil || r.Event.Status != ingest.StatusRejected || r.Event.RejectReason == nil ||
		*r.Event.RejectReason != ingest.RejectDuplicate {
		t.Fatalf("reject = %+v %v", r.Event, err)
	}
	if _, err := e.svc.GetImportedEvent(ctx, authz.Anonymous(), second.ID); err == nil {
		t.Fatal("a rejected event is public")
	}
	logs := e.audit.Of(authz.IngestImportedEventModerate)
	if len(logs) != 2 || logs[0].ActorUserID == nil || logs[0].Metadata["decision"] != "approve" ||
		logs[0].Metadata["from"] != "pending_review" || logs[1].Metadata["decision"] != "reject" || logs[1].Reason != "duplicate" {
		t.Fatalf("audit = %+v", logs)
	}
	if got, _ := logs[0].Metadata["review_reasons"].([]string); !slices.Equal(got, reasons(ingest.ReviewLowConfidence)) {
		t.Fatalf("audited reasons = %#v", logs[0].Metadata["review_reasons"])
	}
	if n, _ := e.store.CountReviewQueue(ctx, e.clk.Now()); n != 0 {
		t.Fatalf("queue size after the decisions = %d", n)
	}

	for name, id := range map[string]uuid.UUID{"public": public.ID, "hidden": hidden.ID, "the club's own rejection": byClub.ID} {
		if _, err := e.svc.AdminApproveImportedEvent(ctx, admin(t), id); !errors.Is(err, ingest.ErrInvalidState) {
			t.Errorf("approve %s = %v", name, err)
		}
	}
	if _, err := e.svc.AdminRejectImportedEvent(ctx, admin(t), second.ID, ingest.RejectOther); !errors.Is(err, ingest.ErrInvalidState) {
		t.Fatalf("reject twice = %v", err)
	}
	if _, err := e.svc.AdminRejectImportedEvent(ctx, admin(t), public.ID, "boring"); !errors.Is(err, problem.ErrValidation) {
		t.Fatalf("unknown reason = %v", err)
	}
	_, err = e.svc.AdminApproveImportedEvent(ctx, admin(t), uuid.NewV7())
	problemtest.WantErr(t, err, ingest.ErrNotFound)
	_, err = e.svc.AdminApproveImportedEvent(ctx, clubAdmin(club), public.ID)
	problemtest.WantErr(t, err, authz.ErrForbidden)

	// The admin changes its mind: the rejected event is published.
	back, err := e.svc.AdminApproveImportedEvent(ctx, admin(t), second.ID)
	if err != nil || back.Event.Status != ingest.StatusImported || back.Event.RejectReason != nil {
		t.Fatalf("approve the rejected = %+v %v", back.Event, err)
	}
	if got := e.audit.Last(); got.Outcome != audit.Success || got.Metadata["from"] != "rejected" {
		t.Fatalf("last audit = %+v", got)
	}
}

// TestReview_StructuredEventsMeetTheSameRules (BE-217's road): the events
// a structured reader reads from fields (ODTÜ KİM's lines, confidence
// 0.95, no extractor call) still wait for review when their club is
// sensitive or its category unreviewed; the ordinary club's is public.
func TestReview_StructuredEventsMeetTheSameRules(t *testing.T) {
	t.Parallel()
	e := newEnv(t, ingest.Config{})
	ctx := t.Context()
	uni := e.university(t, "ODTUS", "Orta Doğu Teknik Üniversitesi", "odtus.example.org")
	importClub := func(name string, review bool) uuid.UUID {
		t.Helper()
		id, _, err := e.dir.ImportClub(ctx, directory.ImportedClub{UniversityID: uni.ID, Name: name,
			Category: directory.CategoryArts, Job: "test"})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.store.UpsertImportedClub(ctx, ingest.ImportedClub{ClubOrgID: id, UniversityID: uni.ID,
			NameKey: directory.ClubNameKey(name), NeedsReview: review, FirstSeenAt: t0, LastSeenAt: t0}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	sinema := importClub("Sinema Topluluğu", false)
	isletme := importClub("İşletme Topluluğu", true)
	tiyatro := importClub("Tiyatro Topluluğu", false)
	dc, err := e.dirMem.GetClub(ctx, sinema)
	if err != nil {
		t.Fatal(err)
	}
	reason, at := directory.SensitiveReason("other"), t0
	dc.IsSensitive, dc.SensitiveReason, dc.SensitivitySetAt = true, &reason, &at
	if _, err := e.dirMem.UpdateClub(ctx, dc); err != nil {
		t.Fatal(err)
	}
	e.source(t, ingest.SourceInput{Kind: ingest.KindEvents, Adapter: ingest.AdapterHTMLPage, URL: metuEvents, UniversityID: uni.ID})
	e.fixture(t, metuEvents, "metu_events.html", "text/html")
	e.run(t)
	if e.ext.count() != 0 {
		t.Fatalf("extractor calls = %d, want none (structured)", e.ext.count())
	}
	for club, want := range map[uuid.UUID][]string{
		sinema: reasons(ingest.ReviewSensitiveClub), isletme: reasons(ingest.ReviewClubUnreviewed), tiyatro: nil,
	} {
		p, err := e.svc.AdminListImportedEvents(ctx, admin(t), ingest.AdminEventQuery{Filter: ingest.EventFilter{ClubOrgID: &club}})
		if err != nil || len(p.Items) != 1 {
			t.Fatalf("club %s: events = %+v %v", club, p.Items, err)
		}
		ev := p.Items[0].Event
		wantStatus := ingest.StatusPendingReview
		if want == nil {
			wantStatus = ingest.StatusImported
		}
		if ev.Confidence != 0.95 || ev.Status != wantStatus || !slices.Equal([]string(ev.ReviewReasons), want) {
			t.Errorf("%q: confidence %v status %s reasons %v, want %s %v", ev.Title, ev.Confidence, ev.Status,
				ev.ReviewReasons, wantStatus, want)
		}
	}
}
