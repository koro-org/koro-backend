package main

import (
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz/authztest"
	"koro/internal/consent"
	"koro/internal/entitlements"
	"koro/internal/events"
	"koro/internal/feed"
	"koro/internal/notify"
	"koro/internal/orgs"
	"koro/internal/outreach"
	"koro/internal/platform/civil"
	"koro/internal/platform/clock"
	"koro/internal/platform/domainevent"
	"koro/internal/students"
)

// TestWire_LateCommercialGrantCountsNowhere (BE-271, T-471) runs the real
// modules in memory (consent, identity, students, events, feed, outreach,
// notify) over every path that reads a commercial consent. Twelve students
// granted commercial e-mail; two of them proved the address only a week
// later, so İYS never got their approvals. One of the two granted it again.
//   - outreach: a company's commercial e-mail reaches the ten and the one
//     who renewed, never the other;
//   - notify: a commercial message addressed to the late one directly is
//     skipped (no consent), with no e-mail;
//   - students: the events the late one took part in are no audience keys
//     (Q-39), those of the one who renewed are.
func TestWire_LateCommercialGrantCountsNowhere(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	c.infra.cfg.Identity.LinkBaseURL = "https://app.koro.test" // the links of outreach's e-mails
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	ctx, purpose := workerContext(t), consent.PurposeCommercialEmail
	clk := c.infra.clock.(*clock.Fake)
	uni := authztest.UniversityID("uni_a")
	adult, err := civil.New(2000, time.January, 1)
	if err != nil {
		t.Fatal(err)
	}
	text := publishNotice(t, c, consent.KindConsentText, &purpose, "Ticari elektronik ileti izni\n")
	grant := func(u uuid.UUID) uuid.UUID {
		t.Helper()
		id, err := c.consent.svc.Record(ctx, consent.RecordInput{UserID: u, Purpose: purpose, Action: consent.Granted,
			NoticeVersionID: &text.ID, TextSHA256: text.BodySHA256, Channel: consent.ChannelWeb})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	status := func(consentID uuid.UUID) consent.SubmissionStatus {
		t.Helper()
		sub, err := c.consent.store.SubmissionOf(ctx, consentID)
		if err != nil {
			t.Fatal(err)
		}
		return sub.Status
	}
	var users []uuid.UUID
	for range 12 {
		users = append(users, seedStudent(t, c, uni, adult, 3))
	}
	onTime, late, renewed := users[:10], users[10], users[11]
	for _, u := range onTime {
		grant(u)
	}
	// The two registered with the box ticked and proved the address today:
	// their submissions waited (held, as TestWire_ConsentIYSHoldsUnverifiedAddress
	// shows) since the registration a week ago.
	var lateGrants []uuid.UUID
	for _, u := range []uuid.UUID{late, renewed} {
		id := grant(u)
		sub, err := c.consent.store.SubmissionOf(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		sub.Status = consent.SubmissionHeld
		if err := c.consent.store.UpdateSubmission(ctx, sub); err != nil {
			t.Fatal(err)
		}
		lateGrants = append(lateGrants, id)
	}
	drain(t, c)
	clk.Advance(7 * 24 * time.Hour)
	for _, u := range []uuid.UUID{late, renewed} {
		ev, err := domainevent.New(domainevent.UserEmailVerified{UserID: u}, "user", u)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range c.infra.subs.For(ev.Topic) {
			if err := s.Handle(ctx, ev); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, id := range lateGrants {
		if st := status(id); st != consent.SubmissionCancelled {
			t.Fatalf("late submission = %s, want cancelled", st)
		}
	}
	again := grant(renewed)
	drain(t, c)
	if st := status(again); st != consent.SubmissionSent {
		t.Fatalf("renewed submission = %s, want sent", st)
	}
	fake := c.consent.iys.(*consent.FakeIYS)
	if sent := fake.Sent(); len(sent) != 11 || slices.ContainsFunc(sent, func(r consent.IYSRecord) bool { return r.UserID == late }) {
		t.Fatalf("İYS got %d records, want the ten and the renewal", len(sent))
	}

	// students: the event dimension.
	now := clk.Now().UTC()
	club, company := authztest.ID("club_a"), authztest.ID("company_a")
	for id, kind := range map[uuid.UUID]orgs.Kind{club: orgs.KindClub, company: orgs.KindCompany} {
		if _, ok, err := c.orgs.store.InsertOrg(ctx, orgs.Org{ID: id, Kind: kind, Name: "Geç izin " + string(kind),
			Slug: "gec-izin-" + string(kind), Status: orgs.StatusActive, VerifiedAt: &now, CreatedAt: now, UpdatedAt: now}); err != nil || !ok {
			t.Fatalf("org %s: %v %v", kind, ok, err)
		}
	}
	mem, start := c.events.built.(*events.MemStore), now.Add(48*time.Hour)
	fair := events.Event{
		ID: uuid.NewV7(), OrgID: club, CreatedBy: uuid.NewV7(), Title: "Kariyer günü", Slug: "kariyer-gunu",
		Category: events.CategoryTalk, Format: events.FormatInPerson, StartsAt: start, EndsAt: start.Add(time.Hour),
		Visibility: events.VisibilityPublic, Status: events.StatusPublished, PublishedAt: &now, RequiresRegistration: true,
		RegistrationMode: events.ModeAuto, CreatedAt: now, UpdatedAt: now,
	}
	if err := mem.PutEvent(fair); err != nil {
		t.Fatal(err)
	}
	for _, u := range []uuid.UUID{onTime[0], late, renewed} {
		if _, err := mem.InsertRegistration(ctx, events.Registration{ID: uuid.NewV7(), EventID: fair.ID, OrgID: club, UserID: u,
			Status: events.RegConfirmed, Source: events.SourceWeb, ConfirmedAt: &now, AnswersPurgeAt: start.Add(90 * 24 * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	runJob(t, c, students.AudienceRefreshJobName)
	for u, want := range map[uuid.UUID]bool{onTime[0]: true, late: false, renewed: true} {
		p, err := c.students.store.GetProfile(ctx, u)
		if err != nil {
			t.Fatal(err)
		}
		if got := slices.Contains(p.AudienceKeys, students.EventKey(fair.ID)); got != want {
			t.Errorf("event key of the student (late %v, renewed %v) = %v, want %v", u == late, u == renewed, got, want)
		}
	}

	// outreach: a company's commercial e-mail to the university.
	fs, ok := c.feed.built.(*feed.MemStore)
	if !ok {
		t.Fatalf("feed store %T", c.feed.built)
	}
	fs.PutSettings(feed.OrgSettings{OrgID: company, TrustLevel: feed.TrustTrusted})
	by, n := authztest.ID("platform_admin"), 2
	for _, f := range []entitlements.Feature{entitlements.FeatureTargetedPost, entitlements.FeatureTargetedDispatch} {
		if _, err := c.entitlements.svc.Grant(ctx, entitlements.GrantInput{OrgID: company, Feature: f, Quantity: &n,
			ValidFrom: now.Add(-time.Hour), ValidTo: now.Add(24 * time.Hour), Status: entitlements.StatusActive,
			SourceType: entitlements.SourceAdminGrant, GrantedBy: &by}); err != nil {
			t.Fatal(err)
		}
	}
	admin, _ := authztest.Get("company_admin")
	post, err := c.feed.svc.CreateTargetedPost(ctx, admin.Actor, company, feed.TargetedInput{
		Post: feed.PostInput{Kind: feed.KindText, Title: "Yaz stajı",
			Body: []byte(`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Başvur"}]}]}`)},
		Definition: &outreach.Definition{Uni: []uuid.UUID{uni}},
		Dispatch:   &outreach.DispatchRequest{Channels: []outreach.Channel{outreach.ChannelEmail}},
	})
	if err != nil || post.DispatchID == nil {
		t.Fatalf("targeted post = %v, %v", post.DispatchID, err)
	}
	if _, err := c.feed.svc.PublishPost(ctx, admin.Actor, post.Post.ID); err != nil {
		t.Fatal(err)
	}
	drain(t, c)
	d, err := c.outreach.svc.GetDispatch(ctx, admin.Actor, company, *post.DispatchID)
	if err != nil || d.Status != outreach.DispatchCompleted || !d.Commercial {
		t.Fatalf("dispatch = %s (commercial %v), %v", d.Status, d.Commercial, err)
	}
	commercial := func(u uuid.UUID) (out []notify.Status) {
		t.Helper()
		rows, err := c.notify.store.ListOfUser(ctx, u, nil, 50)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.Category == notify.CategoryCommercial {
				out = append(out, r.Status)
			}
		}
		return out
	}
	for _, u := range append(slices.Clone(onTime), renewed) {
		if got := commercial(u); !slices.Equal(got, []notify.Status{notify.StatusSent}) {
			t.Errorf("commercial e-mail of a student whose grant counts = %v, want one sent", got)
		}
	}
	if got := commercial(late); len(got) != 0 {
		t.Errorf("the dispatch picked the student whose grant came too late: %v", got)
	}

	// notify: its own gate, whoever calls it.
	contact, err := c.identity.svc.Contact(ctx, late)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.notify.svc.Send(ctx, notify.Message{UserID: &late, ToEmail: contact.Email, Channel: notify.ChannelEmail,
		Category: notify.CategoryCommercial, Template: "outreach.commercial", Locale: "tr", DedupeKey: "be271:" + late.String(),
		UnsubscribeURL: testUnsubscribeBase + "/" + strings.Repeat("a", 43),
		Data:           map[string]any{"title": "Yaz stajı", "org_name": "Örnek A.Ş.", "url": "https://app.koro.test/posts/1"}}); err != nil {
		t.Fatal(err)
	}
	if got := commercial(late); !slices.Equal(got, []notify.Status{notify.StatusSkippedNoConsent}) {
		t.Errorf("direct commercial message = %v, want skipped without consent", got)
	}
	for _, m := range c.notify.transport.(*notify.MemTransport).Sent() {
		if m.To == contact.Email {
			t.Errorf("an e-mail reached the student whose grant came too late: %q", m.Subject)
		}
	}
}
