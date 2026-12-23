package consent_test

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/consent"
	"koro/internal/platform/db"
	"koro/internal/platform/problem"
)

// storeWorld is one fresh store with its transaction manager; user creates
// a row the consents/notice FKs may point to (users belong to identity).
type storeWorld struct {
	s    consent.Store
	tx   db.TxManager
	user func(t *testing.T) uuid.UUID
}

// storeContract is the contract both stores pass (05 §13.3): the in-memory
// one here, the GORM one against PostgreSQL in store_integration_test.go.
func storeContract(t *testing.T, newWorld func(t *testing.T) storeWorld) {
	t.Helper()
	base := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	stale := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC) // a caller's timestamp the stores ignore (BE-069)
	email := consent.PurposeCommercialEmail

	notice := func(kind consent.NoticeKind, purpose *consent.Purpose, aud consent.Audience, version string) consent.Notice {
		body := "Metin " + version + " " + string(kind)
		return consent.Notice{ID: uuid.NewV7(), Kind: kind, PurposeCode: purpose, Audience: aud, Locale: consent.LocaleTR,
			Version: version, Title: "Başlık", BodyMD: body, BodySHA256: consent.BodyDigest(body), CreatedAt: base}
	}

	t.Run("purposes are the 000011 seed", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		ctx := t.Context()
		got, err := w.s.Purposes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var codes []consent.Purpose
		for _, p := range got {
			codes = append(codes, p.Code)
		}
		want := []consent.Purpose{"activity_ranking", "commercial_email", "commercial_push", "commercial_sms",
			"contact_info_share", "discovery_profile", "event_sponsor_share"}
		if !slices.Equal(codes, want) {
			t.Fatalf("purposes = %v, want %v", codes, want)
		}
		p, err := w.s.Purpose(ctx, email)
		if err != nil || !p.RequiresIYS || p.IYSChannel == nil || *p.IYSChannel != consent.IYSEmail ||
			p.LegalBasis != consent.BasisExplicitConsent || p.ScopeType != consent.ScopeNone || !p.Active || p.DescriptionTR == "" {
			t.Fatalf("commercial_email = %+v, %v", p, err)
		}
		if p, _ := w.s.Purpose(ctx, consent.PurposeEventSponsor); p.ScopeType != consent.ScopeRegistration || p.RequiresIYS {
			t.Fatalf("event_sponsor_share = %+v", p)
		}
		if p, _ := w.s.Purpose(ctx, consent.PurposeActivityRanking); p.Active {
			t.Fatal("activity_ranking must start passive (T-32)")
		}
		if _, err := w.s.Purpose(ctx, "selfie_share"); !errors.Is(err, consent.ErrUnknownPurpose) {
			t.Fatalf("unknown purpose = %v", err)
		}
		err = w.tx.WithTx(ctx, func(ctx context.Context) error {
			p, err := w.s.LockPurpose(ctx, consent.PurposeCommercialPush)
			if err != nil {
				return err
			}
			p.Active, p.DescriptionTR = false, "Yeni açıklama"
			return w.s.UpdatePurpose(ctx, p)
		})
		if err != nil {
			t.Fatal(err)
		}
		if p, _ := w.s.Purpose(ctx, consent.PurposeCommercialPush); p.Active || p.DescriptionTR != "Yeni açıklama" || p.RequiresIYS {
			t.Fatalf("after update = %+v", p)
		}
		if err := w.s.UpdatePurpose(ctx, consent.PurposeDef{Code: "selfie_share"}); !errors.Is(err, consent.ErrUnknownPurpose) {
			t.Fatalf("update of an unknown purpose = %v", err)
		}
	})

	t.Run("notice lifecycle", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		ctx := t.Context()
		dpo := w.user(t)
		v1 := notice(consent.KindConsentText, &email, consent.AudienceAll, "2026.10.01")
		v1.CreatedBy = &dpo
		if err := w.s.InsertNotice(ctx, v1); err != nil {
			t.Fatal(err)
		}
		got, err := w.s.Notice(ctx, v1.ID)
		if err != nil || got.Status() != consent.StatusDraft || !bytes.Equal(got.BodySHA256, v1.BodySHA256) ||
			*got.PurposeCode != email || *got.CreatedBy != dpo || got.BodyMD != v1.BodyMD || !got.CreatedAt.Equal(base) {
			t.Fatalf("Notice = %+v, %v", got, err)
		}
		if _, err := w.s.Notice(ctx, uuid.NewV7()); !errors.Is(err, consent.ErrNotFound) {
			t.Fatalf("missing notice = %v", err)
		}
		dup := notice(consent.KindConsentText, &email, consent.AudienceAll, "2026.10.01")
		if err := w.s.InsertNotice(ctx, dup); !errors.Is(err, consent.ErrNoticeVersionTaken) {
			t.Fatalf("duplicate version = %v", err)
		}
		bad := []consent.Notice{
			notice(consent.KindConsentText, nil, consent.AudienceAll, "2026.10.02"),          // consent text without purpose
			notice(consent.KindPrivacyNotice, &email, consent.AudienceAll, "2026.10.02"),     // privacy notice with purpose
			notice(consent.KindPrivacyNotice, nil, consent.AudienceAll, "v2"),                // version format
			notice(consent.KindPrivacyNotice, nil, consent.Audience("guests"), "2026.10.02"), // audience
		}
		for i, n := range bad {
			if err := w.s.InsertNotice(ctx, n); !errors.Is(err, problem.ErrValidation) {
				t.Fatalf("bad notice %d = %v, want 422", i, err)
			}
		}
		unknown := consent.Purpose("selfie_share")
		if err := w.s.InsertNotice(ctx, notice(consent.KindConsentText, &unknown, consent.AudienceAll, "2026.10.02")); !errors.Is(err, consent.ErrUnknownPurpose) {
			t.Fatalf("unknown purpose = %v", err)
		}

		// Draft → published → retired; a second version takes the key.
		if _, found, _ := w.s.LockCurrent(ctx, v1.Key()); found {
			t.Fatal("a draft is current")
		}
		if err := w.s.Retire(ctx, v1.ID, base); !errors.Is(err, consent.ErrNoticeState) {
			t.Fatalf("retire of a draft = %v", err)
		}
		if err := w.s.Publish(ctx, v1.ID, base.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := w.s.Publish(ctx, v1.ID, base.Add(time.Hour)); !errors.Is(err, consent.ErrNoticeState) {
			t.Fatalf("second publish = %v", err)
		}
		v2 := notice(consent.KindConsentText, &email, consent.AudienceAll, "2026.10.02")
		if err := w.s.InsertNotice(ctx, v2); err != nil {
			t.Fatal(err)
		}
		if err := w.s.Publish(ctx, v2.ID, base.Add(2*time.Hour)); !errors.Is(err, consent.ErrNoticeState) {
			t.Fatalf("publish while another version is current = %v, want notice_versions_current_uq", err)
		}
		err = w.tx.WithTx(ctx, func(ctx context.Context) error {
			cur, found, err := w.s.LockCurrent(ctx, v2.Key())
			if err != nil || !found || cur.ID != v1.ID {
				t.Fatalf("LockCurrent = %v %v %v", cur.ID, found, err)
			}
			if err := w.s.Retire(ctx, cur.ID, base.Add(2*time.Hour)); err != nil {
				return err
			}
			return w.s.Publish(ctx, v2.ID, base.Add(2*time.Hour))
		})
		if err != nil {
			t.Fatal(err)
		}
		old, _ := w.s.Notice(ctx, v1.ID)
		if old.Status() != consent.StatusRetired || !old.RetiredAt.Equal(base.Add(2*time.Hour)) || !old.PublishedAt.Equal(base.Add(time.Hour)) {
			t.Fatalf("v1 = %+v", old)
		}
		if err := w.s.Retire(ctx, v1.ID, base.Add(3*time.Hour)); !errors.Is(err, consent.ErrNoticeState) {
			t.Fatalf("second retire = %v", err)
		}

		// CurrentNotices filters and orders by kind, purpose, audience, locale.
		priv := notice(consent.KindPrivacyNotice, nil, consent.AudienceStudent, "2026.10.01")
		terms := notice(consent.KindTermsOfUse, nil, consent.AudienceAll, "2026.10.01")
		for _, n := range []consent.Notice{priv, terms} {
			if err := w.s.InsertNotice(ctx, n); err != nil {
				t.Fatal(err)
			}
			if err := w.s.Publish(ctx, n.ID, base); err != nil {
				t.Fatal(err)
			}
		}
		all, err := w.s.CurrentNotices(ctx, consent.CurrentQuery{})
		if err != nil {
			t.Fatal(err)
		}
		var ids []uuid.UUID
		for _, n := range all {
			ids = append(ids, n.ID)
		}
		if !slices.Equal(ids, []uuid.UUID{v2.ID, priv.ID, terms.ID}) {
			t.Fatalf("CurrentNotices = %v, want consent_text, privacy_notice, terms_of_use", ids)
		}
		kind := consent.KindPrivacyNotice
		some, _ := w.s.CurrentNotices(ctx, consent.CurrentQuery{Kind: &kind, Audiences: []consent.Audience{consent.AudienceAll}})
		if len(some) != 0 {
			t.Fatalf("filtered CurrentNotices = %v", some)
		}
		some, _ = w.s.CurrentNotices(ctx, consent.CurrentQuery{Purpose: &email, Locales: []string{consent.LocaleTR}})
		if len(some) != 1 || some[0].ID != v2.ID {
			t.Fatalf("CurrentNotices by purpose = %v", some)
		}

		// ListNotices (BE-129): every version — drafts and the retired too —
		// newest first, filtered, a page at a time.
		d := notice(consent.KindPrivacyNotice, nil, consent.AudienceAll, "2026.10.03")
		if err := w.s.InsertNotice(ctx, d); err != nil {
			t.Fatal(err)
		}
		draft, published, retired := consent.StatusDraft, consent.StatusPublished, consent.StatusRetired
		consentText, student, en, tr := consent.KindConsentText, consent.AudienceStudent, consent.LocaleEN, consent.LocaleTR
		for name, c := range map[string]struct {
			f    consent.NoticeListFilter
			want []uuid.UUID
		}{
			"every version":     {consent.NoticeListFilter{}, []uuid.UUID{d.ID, terms.ID, priv.ID, v2.ID, v1.ID}},
			"drafts":            {consent.NoticeListFilter{Status: &draft}, []uuid.UUID{d.ID}},
			"published":         {consent.NoticeListFilter{Status: &published}, []uuid.UUID{terms.ID, priv.ID, v2.ID}},
			"retired":           {consent.NoticeListFilter{Status: &retired}, []uuid.UUID{v1.ID}},
			"kind":              {consent.NoticeListFilter{Kind: &consentText}, []uuid.UUID{v2.ID, v1.ID}},
			"purpose":           {consent.NoticeListFilter{Purpose: &email, Status: &retired}, []uuid.UUID{v1.ID}},
			"audience":          {consent.NoticeListFilter{Audience: &student}, []uuid.UUID{priv.ID}},
			"locale":            {consent.NoticeListFilter{Locale: &tr, Kind: &kind}, []uuid.UUID{d.ID, priv.ID}},
			"locale of nothing": {consent.NoticeListFilter{Locale: &en}, nil},
		} {
			got, err := w.s.ListNotices(ctx, c.f, nil, 10)
			var gotIDs []uuid.UUID
			for _, n := range got {
				gotIDs = append(gotIDs, n.ID)
			}
			if err != nil || !slices.Equal(gotIDs, c.want) {
				t.Errorf("ListNotices %s = %v, %v; want %v", name, gotIDs, err, c.want)
			}
		}
		page, err := w.s.ListNotices(ctx, consent.NoticeListFilter{}, &terms.ID, 2)
		if err != nil || len(page) != 2 || page[0].ID != priv.ID || page[1].ID != v2.ID || page[1].BodyMD == "" {
			t.Fatalf("ListNotices after terms = %+v, %v", page, err)
		}
	})

	t.Run("subject lock (BE-062)", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		u := w.user(t)
		err := w.tx.WithTx(t.Context(), func(ctx context.Context) error {
			for range 2 { // re-entrant within the transaction
				if err := w.s.LockSubject(ctx, u, email); err != nil {
					return err
				}
			}
			if err := w.s.LockSubject(ctx, u, consent.PurposeCommercialPush); err != nil {
				return err
			}
			_, found, err := w.s.Latest(ctx, u, email, nil)
			if err == nil && found {
				err = errors.New("a fresh user has a consent")
			}
			return err
		})
		if err != nil {
			t.Fatalf("LockSubject: %v", err)
		}
	})

	t.Run("consent ledger", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		ctx := t.Context()
		u1, u2, u3 := w.user(t), w.user(t), w.user(t)
		text := notice(consent.KindConsentText, &email, consent.AudienceAll, "2026.10.01")
		if err := w.s.InsertNotice(ctx, text); err != nil {
			t.Fatal(err)
		}
		at := func(m int) time.Time { return base.Add(time.Duration(m) * time.Minute) }
		row := func(u uuid.UUID, p consent.Purpose, a consent.Action, m int) consent.Consent {
			c := consent.Consent{ID: uuid.NewV7(), UserID: u, PurposeCode: p, Action: a, ScopeType: consent.ScopeNone,
				Channel: consent.ChannelWeb, OccurredAt: at(m)}
			if a == consent.Granted {
				c.NoticeVersionID, c.TextSHA256 = &text.ID, text.BodySHA256
			}
			return c
		}
		g1 := row(u1, email, consent.Granted, 1)
		g1.IP, g1.UserAgent = "2001:db8::7", "Koro/1.0"
		rows := []consent.Consent{
			g1, row(u1, email, consent.Withdrawn, 2), row(u1, email, consent.Granted, 3),
			row(u2, email, consent.Granted, 1), row(u2, email, consent.Withdrawn, 5),
			row(u3, email, consent.Withdrawn, 1), row(u1, consent.PurposeCommercialPush, consent.Withdrawn, 4),
		}
		for _, c := range rows {
			if err := w.s.InsertConsent(ctx, c); err != nil {
				t.Fatalf("InsertConsent: %v", err)
			}
		}
		reg := uuid.NewV7()
		scoped := row(u1, consent.PurposeEventSponsor, consent.Withdrawn, 6)
		scoped.ScopeType, scoped.ScopeID = consent.ScopeRegistration, &reg
		if err := w.s.InsertConsent(ctx, scoped); err != nil {
			t.Fatal(err)
		}

		got, err := w.s.ConsentByID(ctx, g1.ID)
		if err != nil || got.IP != "2001:db8::7" || got.UserAgent != "Koro/1.0" || !bytes.Equal(got.TextSHA256, text.BodySHA256) ||
			!got.OccurredAt.Equal(at(1)) || got.Channel != consent.ChannelWeb {
			t.Fatalf("ConsentByID = %+v, %v", got, err)
		}
		if _, err := w.s.ConsentByID(ctx, uuid.NewV7()); !errors.Is(err, consent.ErrNotFound) {
			t.Fatalf("missing consent = %v", err)
		}

		latest, found, err := w.s.Latest(ctx, u1, email, nil)
		if err != nil || !found || latest.ID != rows[2].ID {
			t.Fatalf("Latest(u1) = %v %v %v", latest.ID, found, err)
		}
		if _, found, _ := w.s.Latest(ctx, u3, consent.PurposeCommercialPush, nil); found {
			t.Fatal("Latest without rows found one")
		}
		if l, found, _ := w.s.Latest(ctx, u1, consent.PurposeEventSponsor, &reg); !found || l.ID != scoped.ID {
			t.Fatalf("Latest(scoped) = %v %v", l.ID, found)
		}
		if _, found, _ := w.s.Latest(ctx, u1, consent.PurposeEventSponsor, nil); found {
			t.Fatal("the unscoped Latest found a scoped row")
		}

		cur, err := w.s.CurrentOf(ctx, u1)
		if err != nil {
			t.Fatal(err)
		}
		var curIDs []uuid.UUID
		for _, c := range cur {
			curIDs = append(curIDs, c.ID)
		}
		if !slices.Equal(curIDs, []uuid.UUID{rows[2].ID, rows[6].ID, scoped.ID}) {
			t.Fatalf("CurrentOf(u1) = %v", curIDs)
		}

		granted, err := w.s.GrantedAmong(ctx, email, []uuid.UUID{u3, u2, u1, u1, uuid.NewV7()})
		if err != nil || !slices.Equal(granted, []uuid.UUID{u1}) {
			t.Fatalf("GrantedAmong = %v, %v", granted, err)
		}

		// Since when (BE-324): the first grant after the latest withdrawal.
		since := func(p consent.Purpose, want map[uuid.UUID]time.Time) {
			t.Helper()
			got, err := w.s.GrantedSince(ctx, p, []uuid.UUID{u3, u2, u1, u1, uuid.NewV7()})
			if err != nil || !maps.EqualFunc(got, want, time.Time.Equal) {
				t.Fatalf("GrantedSince(%s) = %v, %v; want %v", p, got, err, want)
			}
		}
		since(email, map[uuid.UUID]time.Time{u1: at(3)})
		since(consent.PurposeCommercialPush, nil) // withdrawn only
		since(consent.PurposeEventSponsor, nil)   // scoped rows never count
		if got, err := w.s.GrantedSince(ctx, email, nil); err != nil || len(got) != 0 {
			t.Fatalf("GrantedSince(nobody) = %v, %v", got, err)
		}

		// Keyset pages, newest first.
		page1, err := w.s.ListConsents(ctx, consent.ListQuery{UserID: u1, Limit: 2})
		if err != nil || len(page1) != 2 || page1[0].ID != scoped.ID || page1[1].ID != rows[6].ID {
			t.Fatalf("page 1 = %v", page1)
		}
		last := page1[1]
		page2, _ := w.s.ListConsents(ctx, consent.ListQuery{UserID: u1, Limit: 10, After: &consent.After{At: last.OccurredAt, ID: last.ID}})
		if len(page2) != 3 || page2[0].ID != rows[2].ID || page2[2].ID != g1.ID {
			t.Fatalf("page 2 = %v", page2)
		}
		only, _ := w.s.ListConsents(ctx, consent.ListQuery{UserID: u1, Purpose: &email})
		if len(only) != 3 {
			t.Fatalf("filtered list = %d rows, want 3", len(only))
		}
		all, _ := w.s.AllOf(ctx, u1)
		if len(all) != 5 || all[0].ID != g1.ID || all[4].ID != scoped.ID {
			t.Fatalf("AllOf = %v", all)
		}

		// The CHECK constraints of 02 §4.3.
		noProof := row(u1, email, consent.Granted, 9)
		noProof.TextSHA256 = nil
		noScope := row(u1, consent.PurposeEventSponsor, consent.Withdrawn, 9)
		noScope.ScopeType = consent.ScopeRegistration
		strayScope := row(u1, email, consent.Withdrawn, 9)
		strayScope.ScopeID = &reg
		badChannel := row(u1, email, consent.Withdrawn, 9)
		badChannel.Channel = "pigeon"
		for i, c := range []consent.Consent{noProof, noScope, strayScope, badChannel} {
			if err := w.s.InsertConsent(ctx, c); !errors.Is(err, problem.ErrValidation) {
				t.Fatalf("bad consent %d = %v, want 422", i, err)
			}
		}
		unknown := row(u1, "selfie_share", consent.Withdrawn, 9)
		if err := w.s.InsertConsent(ctx, unknown); !errors.Is(err, problem.ErrConflict) {
			t.Fatalf("unknown purpose = %v, want 409 (FK)", err)
		}
	})

	t.Run("the consent in force began (BE-324)", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		ctx := t.Context()
		contact := consent.PurposeContactInfoShare
		text := notice(consent.KindConsentText, &contact, consent.AudienceAll, "2026.12.01")
		if err := w.s.InsertNotice(ctx, text); err != nil {
			t.Fatal(err)
		}
		u := w.user(t)
		add := func(id uuid.UUID, a consent.Action, at time.Time) {
			t.Helper()
			c := consent.Consent{ID: id, UserID: u, PurposeCode: contact, Action: a, ScopeType: consent.ScopeNone,
				Channel: consent.ChannelWeb, OccurredAt: at}
			if a == consent.Granted {
				c.NoticeVersionID, c.TextSHA256 = &text.ID, text.BodySHA256
			}
			if err := w.s.InsertConsent(ctx, c); err != nil {
				t.Fatal(err)
			}
		}
		want := func(step string, at ...time.Time) {
			t.Helper()
			got, err := w.s.GrantedSince(ctx, contact, []uuid.UUID{u})
			if err != nil || len(got) != len(at) || (len(at) == 1 && !got[u].Equal(at[0])) {
				t.Fatalf("%s: since %v, %v; want %v", step, got, err, at)
			}
		}
		at := func(us int) time.Time { return base.Add(time.Duration(us) * time.Microsecond) }
		want("no consent")
		add(uuid.NewV7(), consent.Granted, at(10))
		want("granted", at(10))
		add(uuid.NewV7(), consent.Granted, at(20))
		want("repeated", at(10))
		add(uuid.NewV7(), consent.Withdrawn, at(30))
		want("withdrawn")
		add(uuid.NewV7(), consent.Withdrawn, at(40))
		add(uuid.NewV7(), consent.Granted, at(41))
		add(uuid.NewV7(), consent.Granted, at(50))
		want("given again", at(41))
		// The same instant: the ID orders the acts, as in Latest.
		ids := []uuid.UUID{uuid.NewV7(), uuid.NewV7(), uuid.NewV7()}
		slices.SortFunc(ids, uuid.UUID.Compare)
		add(ids[2], consent.Granted, at(60))
		add(ids[1], consent.Withdrawn, at(60))
		add(ids[0], consent.Granted, at(60))
		want("one instant", at(60))
		if c, _, err := w.s.Latest(ctx, u, contact, nil); err != nil || c.ID != ids[2] {
			t.Fatalf("Latest = %v, %v", c.ID, err)
		}
	})

	t.Run("proof retention (BE-057)", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		ctx := t.Context()
		text := notice(consent.KindConsentText, &email, consent.AudienceAll, "2020.01.01")
		if err := w.s.InsertNotice(ctx, text); err != nil {
			t.Fatal(err)
		}
		add := func(u uuid.UUID, a consent.Action, at time.Time) consent.Consent {
			t.Helper()
			c := consent.Consent{ID: uuid.NewV7(), UserID: u, PurposeCode: email, Action: a, ScopeType: consent.ScopeNone,
				Channel: consent.ChannelWeb, OccurredAt: at}
			if a == consent.Granted {
				c.NoticeVersionID, c.TextSHA256 = &text.ID, text.BodySHA256
			}
			if err := w.s.InsertConsent(ctx, c); err != nil {
				t.Fatal(err)
			}
			return c
		}
		long := base.AddDate(-6, 0, 0)
		gone, kept, live := w.user(t), w.user(t), w.user(t)
		g := add(gone, consent.Granted, long)
		add(gone, consent.Withdrawn, long.AddDate(0, 1, 0)) // withdrawn ~6 years ago: the chain goes
		sub := consent.Submission{ID: uuid.NewV7(), ConsentID: g.ID, Channel: consent.IYSEmail, Status: consent.SubmissionPending}
		if err := w.s.InsertSubmission(ctx, sub); err != nil {
			t.Fatal(err)
		}
		add(kept, consent.Withdrawn, base.AddDate(-1, 0, 0)) // withdrawn a year ago: kept
		add(live, consent.Granted, long)                     // still granted: the proof in force
		cutoff := base.AddDate(-4, 0, 0)
		if n, err := w.s.PurgeProof(ctx, cutoff, 1000, true); err != nil || n != 2 {
			t.Fatalf("dry run = %d, %v; want the 2 rows of the withdrawn chain", n, err)
		}
		if rows, _ := w.s.AllOf(ctx, gone); len(rows) != 2 {
			t.Fatalf("a dry run deleted: %d rows left", len(rows))
		}
		if _, err := w.s.SubmissionOf(ctx, g.ID); err != nil {
			t.Fatalf("a dry run deleted the submission: %v", err)
		}
	})

	t.Run("terms acceptances (BE-118)", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		ctx := t.Context()
		terms := notice(consent.KindTermsOfUse, nil, consent.AudienceAll, "2026.10.01")
		later := notice(consent.KindTermsOfUse, nil, consent.AudienceStudent, "2026.10.02")
		privacyNotice := notice(consent.KindPrivacyNotice, nil, consent.AudienceAll, "2026.10.01")
		for _, n := range []consent.Notice{terms, later, privacyNotice} {
			if err := w.s.InsertNotice(ctx, n); err != nil {
				t.Fatal(err)
			}
			if err := w.s.Publish(ctx, n.ID, base); err != nil {
				t.Fatal(err)
			}
		}
		u, other := w.user(t), w.user(t)
		row := func(user uuid.UUID, n consent.Notice, m int) consent.TermsAcceptance {
			return consent.TermsAcceptance{ID: uuid.NewV7(), UserID: user, NoticeVersionID: n.ID, TextSHA256: n.BodySHA256,
				Channel: consent.ChannelWeb, RequestID: "req-BE118-" + strconv.Itoa(m), AcceptedAt: base.Add(time.Duration(m) * time.Minute),
				CreatedAt: stale}
		}
		second, first := row(u, later, 2), row(u, terms, 1)
		for _, a := range []consent.TermsAcceptance{second, first, row(other, terms, 3)} {
			if ok, err := w.s.InsertTermsAcceptance(ctx, a); err != nil || !ok {
				t.Fatalf("insert %+v = %v, %v", a, ok, err)
			}
		}
		// The same version again: nothing inserted, no error.
		dup := row(u, terms, 9)
		if ok, err := w.s.InsertTermsAcceptance(ctx, dup); err != nil || ok {
			t.Fatalf("second acceptance of a version = %v, %v; want a no-op", ok, err)
		}
		// After an owner change (BE-269, 000217) the same version is accepted
		// once more, in a row of its own.
		taken := w.user(t)
		before, after, repeated := row(taken, terms, 1), row(taken, terms, 2), row(taken, terms, 3)
		after.AfterOwnerChange, repeated.AfterOwnerChange = true, true
		for _, c := range []struct {
			a    consent.TermsAcceptance
			want bool
		}{{before, true}, {after, true}, {repeated, false}} {
			if ok, err := w.s.InsertTermsAcceptance(ctx, c.a); err != nil || ok != c.want {
				t.Fatalf("acceptance around an owner change (%v) = %v, %v; want %v", c.a.AfterOwnerChange, ok, err, c.want)
			}
		}
		if rows, err := w.s.TermsAcceptancesOf(ctx, taken); err != nil || len(rows) != 2 || rows[0].ID != before.ID || rows[0].AfterOwnerChange ||
			rows[1].ID != after.ID || !rows[1].AfterOwnerChange {
			t.Fatalf("acceptances around an owner change = %+v, %v", rows, err)
		}
		got, err := w.s.TermsAcceptancesOf(ctx, u)
		if err != nil || len(got) != 2 || got[0].ID != first.ID || got[1].ID != second.ID {
			t.Fatalf("TermsAcceptancesOf = %+v, %v; want oldest first", got, err)
		}
		g := got[0]
		if g.UserID != u || g.NoticeVersionID != terms.ID || !bytes.Equal(g.TextSHA256, terms.BodySHA256) || g.Channel != consent.ChannelWeb ||
			g.RequestID != "req-BE118-1" || !g.AcceptedAt.Equal(first.AcceptedAt) || g.CreatedAt.IsZero() || g.CreatedAt.Equal(stale) {
			t.Fatalf("stored acceptance = %+v", g)
		}
		if none, err := w.s.TermsAcceptancesOf(ctx, uuid.NewV7()); err != nil || len(none) != 0 {
			t.Fatalf("acceptances of nobody = %+v, %v", none, err)
		}
		with := func(a consent.TermsAcceptance, f func(*consent.TermsAcceptance)) consent.TermsAcceptance {
			f(&a)
			return a
		}
		// terms_acceptances_notice_fkey: a terms of use with this very digest.
		for name, bad := range map[string]consent.TermsAcceptance{
			"privacy notice": row(other, privacyNotice, 4),
			"other digest":   with(row(other, later, 5), func(a *consent.TermsAcceptance) { a.TextSHA256 = privacyNotice.BodySHA256 }),
			"unknown notice": with(row(other, later, 6), func(a *consent.TermsAcceptance) { a.NoticeVersionID = uuid.NewV7() }),
		} {
			if _, err := w.s.InsertTermsAcceptance(ctx, bad); !errors.Is(err, problem.ErrConflict) {
				t.Errorf("%s = %v, want 409", name, err)
			}
		}
		for name, bad := range map[string]consent.TermsAcceptance{
			"channel":    with(row(other, later, 7), func(a *consent.TermsAcceptance) { a.Channel = consent.ChannelAdmin }),
			"request id": with(row(other, later, 8), func(a *consent.TermsAcceptance) { a.RequestID = "has space" }),
			"digest":     with(row(other, later, 9), func(a *consent.TermsAcceptance) { a.TextSHA256 = []byte("short") }),
		} {
			if _, err := w.s.InsertTermsAcceptance(ctx, bad); !errors.Is(err, problem.ErrValidation) {
				t.Errorf("%s = %v, want 422", name, err)
			}
		}
		// Live accounts are never purged.
		if n, err := w.s.PurgeTerms(ctx, base.AddDate(10, 0, 0), 1000, true); err != nil || n != 0 {
			t.Fatalf("dry run over live accounts = %d, %v", n, err)
		}
	})

	t.Run("iys status sync (BE-103)", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		ctx := t.Context()
		text := notice(consent.KindConsentText, &email, consent.AudienceAll, "2026.10.01")
		if err := w.s.InsertNotice(ctx, text); err != nil {
			t.Fatal(err)
		}
		users := []uuid.UUID{w.user(t), w.user(t), w.user(t), w.user(t), w.user(t)}
		slices.SortFunc(users, uuid.UUID.Compare)
		at := func(m int) time.Time { return base.Add(time.Duration(m) * time.Minute) }
		row := func(u uuid.UUID, p consent.Purpose, a consent.Action, ch consent.Channel, m int) consent.Consent {
			c := consent.Consent{ID: uuid.NewV7(), UserID: u, PurposeCode: p, Action: a, ScopeType: consent.ScopeNone,
				Channel: ch, OccurredAt: at(m)}
			if a == consent.Granted {
				c.NoticeVersionID, c.TextSHA256 = &text.ID, text.BodySHA256
			}
			return c
		}
		// users[0]: granted · [1]: granted, withdrawn through İYS (000143)
		// · [2]: withdrawn, granted again · [3]: granted · [4]: only push.
		var latest []consent.Consent
		for _, c := range []consent.Consent{
			row(users[0], email, consent.Granted, consent.ChannelWeb, 1),
			row(users[1], email, consent.Granted, consent.ChannelWeb, 1),
			row(users[1], email, consent.Withdrawn, consent.ChannelIYS, 2),
			row(users[1], email, consent.Withdrawn, consent.ChannelSystem, 3), // 000217
			row(users[2], email, consent.Granted, consent.ChannelWeb, 1),
			row(users[2], email, consent.Withdrawn, consent.ChannelEmailLink, 2),
			row(users[2], email, consent.Granted, consent.ChannelMobile, 3),
			row(users[3], email, consent.Granted, consent.ChannelWeb, 1),
			row(users[4], consent.PurposeCommercialPush, consent.Withdrawn, consent.ChannelWeb, 1),
		} {
			if err := w.s.InsertConsent(ctx, c); err != nil {
				t.Fatalf("InsertConsent(%s): %v", c.Channel, err)
			}
			if c.UserID != users[1] && c.UserID != users[4] {
				latest = append(latest, c)
			}
		}
		latest = slices.DeleteFunc(latest, func(c consent.Consent) bool { return c.UserID == users[2] && c.Channel != consent.ChannelMobile })
		if err := w.s.InsertConsent(ctx, row(users[0], email, consent.Withdrawn, "carrier_pigeon", 9)); !errors.Is(err, problem.ErrValidation) {
			t.Fatalf("unknown channel = %v, want 422", err)
		}
		ids := func(cs []consent.Consent) []uuid.UUID {
			out := make([]uuid.UUID, len(cs))
			for i, c := range cs {
				out[i] = c.ID
			}
			return out
		}
		got, err := w.s.GrantedChains(ctx, email, uuid.Nil(), 10)
		if err != nil || !slices.Equal(ids(got), ids(latest)) || got[1].Channel != consent.ChannelMobile || !got[0].OccurredAt.Equal(at(1)) {
			t.Fatalf("GrantedChains = %+v, %v; want the current grants of users 0, 2, 3", got, err)
		}
		page, _ := w.s.GrantedChains(ctx, email, uuid.Nil(), 2)
		rest, _ := w.s.GrantedChains(ctx, email, page[1].UserID, 2)
		if !slices.Equal(ids(append(page, rest...)), ids(latest)) {
			t.Fatalf("GrantedChains pages = %v + %v", ids(page), ids(rest))
		}
		if push, _ := w.s.GrantedChains(ctx, consent.PurposeCommercialPush, uuid.Nil(), 10); len(push) != 0 {
			t.Fatalf("withdrawn push chain listed: %+v", push)
		}

		if _, ok, err := w.s.IYSSync(ctx, consent.IYSEmail); ok || err != nil {
			t.Fatalf("IYSSync before any run = %v, %v", ok, err)
		}
		first := consent.IYSSync{Channel: consent.IYSEmail, SyncedAt: at(10), Checked: 3, Withdrawn: 1, UpdatedAt: stale}
		if err := w.s.SaveIYSSync(ctx, first); err != nil {
			t.Fatal(err)
		}
		st, ok, err := w.s.IYSSync(ctx, consent.IYSEmail)
		if err != nil || !ok || !st.SyncedAt.Equal(at(10)) || st.Checked != 3 || st.Withdrawn != 1 || st.UpdatedAt.IsZero() ||
			st.UpdatedAt.Equal(stale) {
			t.Fatalf("IYSSync = %+v, %v, %v", st, ok, err)
		}
		// A late run never moves the state back; a newer one replaces it.
		if err := w.s.SaveIYSSync(ctx, consent.IYSSync{Channel: consent.IYSEmail, SyncedAt: at(5), Checked: 9}); err != nil {
			t.Fatal(err)
		}
		if st, _, _ := w.s.IYSSync(ctx, consent.IYSEmail); !st.SyncedAt.Equal(at(10)) || st.Checked != 3 {
			t.Fatalf("an older run overwrote the state: %+v", st)
		}
		if err := w.s.SaveIYSSync(ctx, consent.IYSSync{Channel: consent.IYSEmail, SyncedAt: at(70), Checked: 2}); err != nil {
			t.Fatal(err)
		}
		if st, _, _ := w.s.IYSSync(ctx, consent.IYSEmail); !st.SyncedAt.Equal(at(70)) || st.Checked != 2 || st.Withdrawn != 0 {
			t.Fatalf("newer run = %+v", st)
		}
		if _, ok, _ := w.s.IYSSync(ctx, consent.IYSSMS); ok {
			t.Fatal("state of another channel")
		}
		for name, bad := range map[string]consent.IYSSync{
			"unknown channel":        {Channel: "fax", SyncedAt: at(80)},
			"more withdrawn":         {Channel: consent.IYSSMS, SyncedAt: at(80), Checked: 1, Withdrawn: 2},
			"negative checked count": {Channel: consent.IYSSMS, SyncedAt: at(80), Checked: -1},
		} {
			if err := w.s.SaveIYSSync(ctx, bad); !errors.Is(err, problem.ErrValidation) {
				t.Errorf("%s = %v, want 422", name, err)
			}
		}
	})

	t.Run("iys change feeds (BE-105)", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		ctx := t.Context()
		at := func(min int) time.Time { return base.Add(time.Duration(min) * time.Minute) }
		const feed = "iys:700123/700124"
		if _, ok, err := w.s.IYSFeed(ctx, feed); ok || err != nil {
			t.Fatalf("IYSFeed before any run = %v, %v", ok, err)
		}
		// A first read marks the full reconciliation due before any page.
		if err := w.s.MarkIYSSweep(ctx, feed, at(0)); err != nil {
			t.Fatal(err)
		}
		st, ok, err := w.s.IYSFeed(ctx, feed)
		if err != nil || !ok || st.Horizon != nil || st.Cursor != "" || st.SweepDueAt == nil || !st.SweepDueAt.Equal(at(0)) {
			t.Fatalf("after the mark = %+v, %v, %v", st, ok, err)
		}
		if err := w.s.AdvanceIYSFeed(ctx, feed, "1597740617_632cc155", at(10)); err != nil {
			t.Fatal(err)
		}
		st, _, _ = w.s.IYSFeed(ctx, feed)
		if st.Cursor != "1597740617_632cc155" || st.Horizon == nil || !st.Horizon.Equal(at(10)) || st.SweepDueAt == nil || st.UpdatedAt.IsZero() {
			t.Fatalf("after a page = %+v", st)
		}
		// A late run never moves the feed back; a newer page moves it on.
		if err := w.s.AdvanceIYSFeed(ctx, feed, "1597740000_older", at(5)); err != nil {
			t.Fatal(err)
		}
		if st, _, _ := w.s.IYSFeed(ctx, feed); st.Cursor != "1597740617_632cc155" || !st.Horizon.Equal(at(10)) {
			t.Fatalf("an older page moved the feed: %+v", st)
		}
		if err := w.s.AdvanceIYSFeed(ctx, feed, "1597744217_7a1b", at(70)); err != nil {
			t.Fatal(err)
		}
		// A later mark wins; a reconciliation that started before it does not clear it.
		if err := w.s.MarkIYSSweep(ctx, feed, at(80)); err != nil {
			t.Fatal(err)
		}
		if err := w.s.MarkIYSSweep(ctx, feed, at(20)); err != nil {
			t.Fatal(err)
		}
		if err := w.s.ClearIYSSweep(ctx, feed, at(75)); err != nil {
			t.Fatal(err)
		}
		if st, _, _ := w.s.IYSFeed(ctx, feed); st.SweepDueAt == nil || !st.SweepDueAt.Equal(at(80)) ||
			st.Cursor != "1597744217_7a1b" || !st.Horizon.Equal(at(70)) {
			t.Fatalf("after a clear older than the mark = %+v", st)
		}
		if err := w.s.ClearIYSSweep(ctx, feed, at(81)); err != nil {
			t.Fatal(err)
		}
		if st, _, _ := w.s.IYSFeed(ctx, feed); st.SweepDueAt != nil {
			t.Fatalf("after the reconciliation = %+v", st)
		}
		if err := w.s.ClearIYSSweep(ctx, "fake", at(90)); err != nil {
			t.Fatalf("clear of an unknown feed: %v", err)
		}
		if _, ok, _ := w.s.IYSFeed(ctx, "fake"); ok {
			t.Fatal("a clear created a feed")
		}
		for name, bad := range map[string]func() error{
			"feed name":      func() error { return w.s.AdvanceIYSFeed(ctx, "IYS FEED", "x", at(90)) },
			"cursor":         func() error { return w.s.AdvanceIYSFeed(ctx, feed, "has space", at(90)) },
			"long cursor":    func() error { return w.s.AdvanceIYSFeed(ctx, feed, strings.Repeat("a", 1001), at(90)) },
			"mark of a name": func() error { return w.s.MarkIYSSweep(ctx, "", at(90)) },
		} {
			if err := bad(); !errors.Is(err, problem.ErrValidation) {
				t.Errorf("%s = %v, want 422", name, err)
			}
		}
	})

	t.Run("iys submissions", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		ctx := t.Context()
		u := w.user(t)
		var subs []consent.Submission
		for range 3 {
			c := consent.Consent{ID: uuid.NewV7(), UserID: u, PurposeCode: email, Action: consent.Withdrawn,
				ScopeType: consent.ScopeNone, Channel: consent.ChannelEmailLink, OccurredAt: base}
			if err := w.s.InsertConsent(ctx, c); err != nil {
				t.Fatal(err)
			}
			// A caller's timestamps are ignored: the store stamps both
			// columns, from one clock (02 §0.1 [ts], BE-069).
			n := consent.Submission{ID: uuid.NewV7(), ConsentID: c.ID, Channel: consent.IYSEmail, Status: consent.SubmissionPending,
				CreatedAt: stale, UpdatedAt: stale}
			if err := w.s.InsertSubmission(ctx, n); err != nil {
				t.Fatal(err)
			}
			subs = append(subs, n)
		}
		dup := subs[0]
		dup.ID = uuid.NewV7()
		if err := w.s.InsertSubmission(ctx, dup); !errors.Is(err, problem.ErrConflict) {
			t.Fatalf("second submission of a consent = %v, want 409", err)
		}
		got, err := w.s.SubmissionOf(ctx, subs[0].ConsentID)
		if err != nil || got.ID != subs[0].ID || got.Status != consent.SubmissionPending || got.Attempts != 0 ||
			got.CreatedAt.IsZero() || got.CreatedAt.Equal(stale) || !got.UpdatedAt.Equal(got.CreatedAt) {
			t.Fatalf("SubmissionOf = %+v, %v", got, err)
		}
		if _, err := w.s.SubmissionOf(ctx, uuid.NewV7()); !errors.Is(err, consent.ErrNotFound) {
			t.Fatalf("missing submission = %v", err)
		}

		sentAt, tx, msg := base.Add(time.Minute), "iys-tx-1", "timeout"
		err = w.tx.WithTx(ctx, func(ctx context.Context) error {
			s0, err := w.s.LockSubmission(ctx, subs[0].ID)
			if err != nil {
				return err
			}
			s0.Status, s0.SentAt, s0.IYSTransactionID, s0.Attempts = consent.SubmissionSent, &sentAt, &tx, 1
			if err := w.s.UpdateSubmission(ctx, s0); err != nil {
				return err
			}
			s1, _ := w.s.LockSubmission(ctx, subs[1].ID)
			s1.Status, s1.LastError, s1.Attempts = consent.SubmissionFailed, &msg, 1
			return w.s.UpdateSubmission(ctx, s1)
		})
		if err != nil {
			t.Fatal(err)
		}
		s0, _ := w.s.SubmissionOf(ctx, subs[0].ConsentID)
		if s0.Status != consent.SubmissionSent || !s0.SentAt.Equal(sentAt) || *s0.IYSTransactionID != tx ||
			!s0.CreatedAt.Equal(got.CreatedAt) || s0.UpdatedAt.Before(s0.CreatedAt) {
			t.Fatalf("sent = %+v", s0)
		}
		bad := s0
		bad.SentAt = nil // iys_submissions_sent_chk
		if err := w.s.UpdateSubmission(ctx, bad); !errors.Is(err, problem.ErrValidation) {
			t.Fatalf("sent without sent_at = %v, want 422", err)
		}

		// Due = pending or failed, updated before the cutoff, in ID order.
		due, err := w.s.DueSubmissions(ctx, time.Now().Add(time.Hour), uuid.Nil(), 10)
		if err != nil || len(due) != 2 || due[0].ID != subs[1].ID || due[1].ID != subs[2].ID {
			t.Fatalf("DueSubmissions = %+v, %v", due, err)
		}
		next, _ := w.s.DueSubmissions(ctx, time.Now().Add(time.Hour), due[0].ID, 10)
		if len(next) != 1 || next[0].ID != subs[2].ID {
			t.Fatalf("DueSubmissions after = %+v", next)
		}
		if early, _ := w.s.DueSubmissions(ctx, base.Add(-time.Hour), uuid.Nil(), 10); len(early) != 0 {
			t.Fatalf("DueSubmissions before any update = %+v", early)
		}
	})

	t.Run("iys grants (BE-271)", func(t *testing.T) {
		t.Parallel()
		iysGrantsContract(t, newWorld)
	})

	// BE-267: held submissions wait for a verified address; they are paged
	// with their consent's user, released through Lock/Update and
	// cancelled per user. Neither held nor cancelled carries İYS's answer.
	t.Run("held iys submissions", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		ctx := t.Context()
		u1, u2 := w.user(t), w.user(t)
		held := func(u uuid.UUID, status consent.SubmissionStatus) consent.Submission {
			t.Helper()
			c := consent.Consent{ID: uuid.NewV7(), UserID: u, PurposeCode: email, Action: consent.Withdrawn,
				ScopeType: consent.ScopeNone, Channel: consent.ChannelEmailLink, OccurredAt: base}
			if err := w.s.InsertConsent(ctx, c); err != nil {
				t.Fatal(err)
			}
			n := consent.Submission{ID: uuid.NewV7(), ConsentID: c.ID, Channel: consent.IYSEmail, Status: status}
			if err := w.s.InsertSubmission(ctx, n); err != nil {
				t.Fatalf("insert %s: %v", status, err)
			}
			return n
		}
		a, b, c, open := held(u1, consent.SubmissionHeld), held(u2, consent.SubmissionHeld), held(u1, consent.SubmissionHeld),
			held(u1, consent.SubmissionPending)

		all, err := w.s.HeldSubmissions(ctx, consent.HeldQuery{Limit: 10})
		if err != nil || len(all) != 3 || all[0].ID != a.ID || all[1].ID != b.ID || all[2].ID != c.ID ||
			all[0].UserID != u1 || all[1].UserID != u2 || all[0].Status != consent.SubmissionHeld || all[0].CreatedAt.IsZero() {
			t.Fatalf("HeldSubmissions = %+v, %v", all, err)
		}
		page, _ := w.s.HeldSubmissions(ctx, consent.HeldQuery{After: a.ID, Limit: 1})
		if len(page) != 1 || page[0].ID != b.ID {
			t.Fatalf("HeldSubmissions after the first, limit 1 = %+v", page)
		}
		mine, _ := w.s.HeldSubmissions(ctx, consent.HeldQuery{UserID: &u1, Limit: 10})
		if len(mine) != 2 || mine[0].ID != a.ID || mine[1].ID != c.ID {
			t.Fatalf("HeldSubmissions of one user = %+v", mine)
		}
		if due, _ := w.s.DueSubmissions(ctx, time.Now().Add(time.Hour), uuid.Nil(), 10); len(due) != 1 || due[0].ID != open.ID {
			t.Fatalf("DueSubmissions = %+v: a held submission is never due", due)
		}

		// Release: held → pending under the row lock.
		err = w.tx.WithTx(ctx, func(ctx context.Context) error {
			n, err := w.s.LockSubmission(ctx, c.ID)
			if err != nil {
				return err
			}
			n.Status = consent.SubmissionPending
			return w.s.UpdateSubmission(ctx, n)
		})
		if err != nil {
			t.Fatal(err)
		}
		tx, sentAt := "iys-tx-9", base
		for name, bad := range map[string]consent.Submission{
			"held with a transaction":  {ID: a.ID, ConsentID: a.ConsentID, Channel: consent.IYSEmail, Status: consent.SubmissionHeld, IYSTransactionID: &tx},
			"held with sent_at":        {ID: a.ID, ConsentID: a.ConsentID, Channel: consent.IYSEmail, Status: consent.SubmissionHeld, SentAt: &sentAt},
			"cancelled with sent_at":   {ID: a.ID, ConsentID: a.ConsentID, Channel: consent.IYSEmail, Status: consent.SubmissionCancelled, SentAt: &sentAt},
			"cancelled with a receipt": {ID: a.ID, ConsentID: a.ConsentID, Channel: consent.IYSEmail, Status: consent.SubmissionCancelled, IYSTransactionID: &tx},
		} {
			if err := w.s.UpdateSubmission(ctx, bad); !errors.Is(err, problem.ErrValidation) {
				t.Errorf("%s = %v, want 422 (iys_submissions_held_chk / iys_submissions_cancelled_chk)", name, err)
			}
		}

		n, err := w.s.CancelHeld(ctx, []uuid.UUID{u1, u1, uuid.NewV7()}, "cancelled: test")
		if err != nil || n != 1 {
			t.Fatalf("CancelHeld = %d, %v; want u1's one held submission", n, err)
		}
		got, _ := w.s.SubmissionOf(ctx, a.ConsentID)
		if got.Status != consent.SubmissionCancelled || got.LastError == nil || *got.LastError != "cancelled: test" ||
			got.UpdatedAt.Before(got.CreatedAt) {
			t.Fatalf("cancelled = %+v", got)
		}
		for _, n := range []consent.Submission{b, c, open} {
			cur, _ := w.s.SubmissionOf(ctx, n.ConsentID)
			if want := map[uuid.UUID]consent.SubmissionStatus{b.ID: consent.SubmissionHeld, c.ID: consent.SubmissionPending,
				open.ID: consent.SubmissionPending}[n.ID]; cur.Status != want {
				t.Fatalf("submission %s = %s, want %s", n.ID, cur.Status, want)
			}
		}
		if n, err := w.s.CancelHeld(ctx, []uuid.UUID{u1}, "cancelled: test"); err != nil || n != 0 {
			t.Fatalf("second CancelHeld = %d, %v", n, err)
		}
		if rest, _ := w.s.HeldSubmissions(ctx, consent.HeldQuery{Limit: 10}); len(rest) != 1 || rest[0].ID != b.ID {
			t.Fatalf("held after the cancellation = %+v", rest)
		}
	})
}

// iysGrantsContract (BE-271) is the store contract of IYSGrants and of
// what GrantedChains leaves out: the newest unscoped grant of each user
// with the status of its submission.
func iysGrantsContract(t *testing.T, newWorld func(t *testing.T) storeWorld) {
	t.Helper()
	base := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	email, push := consent.PurposeCommercialEmail, consent.PurposeCommercialPush
	w := newWorld(t)
	ctx := t.Context()
	body := "Rıza metni\n"
	text := consent.Notice{ID: uuid.NewV7(), Kind: consent.KindConsentText, PurposeCode: &email, Audience: consent.AudienceAll,
		Locale: consent.LocaleTR, Version: "2026.10.01", Title: "Rıza", BodyMD: body, BodySHA256: consent.BodyDigest(body), CreatedAt: base}
	if err := w.s.InsertNotice(ctx, text); err != nil {
		t.Fatal(err)
	}
	act := func(u uuid.UUID, p consent.Purpose, a consent.Action, minute int, st consent.SubmissionStatus) {
		t.Helper()
		c := consent.Consent{ID: uuid.NewV7(), UserID: u, PurposeCode: p, Action: a, ScopeType: consent.ScopeNone,
			Channel: consent.ChannelWeb, OccurredAt: base.Add(time.Duration(minute) * time.Minute)}
		if a == consent.Granted {
			c.NoticeVersionID, c.TextSHA256 = &text.ID, text.BodySHA256
		}
		if err := w.s.InsertConsent(ctx, c); err != nil {
			t.Fatal(err)
		}
		if st == "" {
			return
		}
		n := consent.Submission{ID: uuid.NewV7(), ConsentID: c.ID, Channel: consent.IYSEmail, Status: st}
		if st == consent.SubmissionSent {
			n.SentAt = &c.OccurredAt
		}
		if err := w.s.InsertSubmission(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	users := make([]uuid.UUID, 8)
	for i := range users {
		users[i] = w.user(t)
	}
	slices.SortFunc(users, uuid.UUID.Compare)
	act(users[0], email, consent.Granted, 1, consent.SubmissionSent)
	act(users[1], email, consent.Granted, 2, consent.SubmissionHeld)
	act(users[2], email, consent.Granted, 3, consent.SubmissionCancelled)
	act(users[3], email, consent.Granted, 1, consent.SubmissionCancelled) // lapsed, then given again
	act(users[3], email, consent.Granted, 4, consent.SubmissionPending)
	act(users[4], email, consent.Granted, 1, consent.SubmissionSent)
	act(users[4], email, consent.Withdrawn, 5, consent.SubmissionFailed)
	act(users[5], email, consent.Granted, 6, "")
	act(users[6], push, consent.Granted, 1, "") // another purpose
	act(users[7], email, consent.Granted, 7, consent.SubmissionFailed)

	asked := append([]uuid.UUID{users[7], uuid.NewV7(), users[0]}, users[:7]...) // unordered, with duplicates
	got, err := w.s.IYSGrants(ctx, email, asked)
	if err != nil {
		t.Fatal(err)
	}
	want := []consent.IYSGrant{
		{UserID: users[0], OccurredAt: base.Add(1 * time.Minute), Status: consent.SubmissionSent},
		{UserID: users[1], OccurredAt: base.Add(2 * time.Minute), Status: consent.SubmissionHeld},
		{UserID: users[2], OccurredAt: base.Add(3 * time.Minute), Status: consent.SubmissionCancelled},
		{UserID: users[3], OccurredAt: base.Add(4 * time.Minute), Status: consent.SubmissionPending},
		{UserID: users[5], OccurredAt: base.Add(6 * time.Minute)},
		{UserID: users[7], OccurredAt: base.Add(7 * time.Minute), Status: consent.SubmissionFailed},
	}
	if !slices.EqualFunc(got, want, func(a, b consent.IYSGrant) bool {
		return a.UserID == b.UserID && a.OccurredAt.Equal(b.OccurredAt) && a.Status == b.Status
	}) {
		t.Fatalf("IYSGrants = %+v\nwant %+v", got, want)
	}
	if none, err := w.s.IYSGrants(ctx, email, nil); err != nil || len(none) != 0 {
		t.Fatalf("IYSGrants of nobody = %+v, %v", none, err)
	}

	// The grants İYS never got are not the reconciliation's.
	chains, err := w.s.GrantedChains(ctx, email, uuid.Nil(), 10)
	if err != nil {
		t.Fatal(err)
	}
	in := make([]uuid.UUID, len(chains))
	for i, c := range chains {
		in[i] = c.UserID
	}
	if !slices.Equal(in, []uuid.UUID{users[0], users[3], users[5], users[7]}) {
		t.Fatalf("GrantedChains = %v, want users 0, 3, 5 and 7 of %v", in, users)
	}
	if page, _ := w.s.GrantedChains(ctx, email, users[0], 1); len(page) != 1 || page[0].UserID != users[3] {
		t.Fatalf("GrantedChains after user 0, limit 1 = %+v", page)
	}
}

func TestStore_Contract_Mem(t *testing.T) {
	t.Parallel()
	storeContract(t, func(*testing.T) storeWorld {
		return storeWorld{
			s: consent.NewMemStore(time.Now), tx: db.NopTx{},
			user: func(*testing.T) uuid.UUID { return uuid.NewV7() },
		}
	})
}
