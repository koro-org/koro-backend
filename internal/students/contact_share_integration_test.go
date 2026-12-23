//go:build integration

package students_test

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"koro/internal/consent"
	"koro/internal/platform/db"
	"koro/internal/platform/testutil"
	"koro/internal/students"
)

// TestStore_GrantContacts_Gorm: the per-company sharing store calls on
// PostgreSQL (migration 000136, profile_access_grants_contact_shared_chk).
func TestStore_GrantContacts_Gorm(t *testing.T) {
	t.Parallel()
	d := testutil.NewDB(t)
	grantContactsContract(t, students.NewGormStore(d.ORM), pgWorld(d))
}

// contactText publishes the current contact_info_share text and returns it
// as the student was shown it.
func (e *pgEnv) contactText(t *testing.T) students.ConsentProof {
	t.Helper()
	body := "# İletişim\n\nİletişim talebini kabul ettiğim şirketin e-posta adresimi görmesine izin veriyorum.\n"
	purpose := consent.PurposeContactInfoShare
	n := consent.Notice{ID: uuid.NewV7(), Kind: consent.KindConsentText, PurposeCode: &purpose, Audience: consent.Audience("student"),
		Locale: consent.LocaleTR, Version: "2026.10.23", Title: "İletişim paylaşımı rızası", BodyMD: body,
		BodySHA256: consent.BodyDigest(body), CreatedAt: t0.Add(-time.Hour)}
	cstore := consent.NewGormStore(e.d.ORM)
	if err := cstore.InsertNotice(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	if err := cstore.Publish(t.Context(), n.ID, t0.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	return students.ConsentProof{NoticeVersionID: n.ID, TextSHA256: n.BodySHA256}
}

// TestShareContactWithCompany_ConsentFailureRollsBack_Postgres (T-345, 01
// §6.3; BE-089): over PostgreSQL and the real consent module, inside the
// caller's transaction (messaging's acceptance): a text that is not the
// current contact_info_share text (422 consent.text_mismatch) leaves no
// share, no consent row and no setting; a caller's transaction that fails
// after the sharing takes the share and the consent back; the current
// text shares with the grant's company alone, the consent in force.
func TestShareContactWithCompany_ConsentFailureRollsBack_Postgres(t *testing.T) {
	t.Parallel()
	e := newPgEnv(t)
	ctx := t.Context()
	a := e.pgStudent(t)
	orgA, orgB := pgWorld(e.d).company(t), pgWorld(e.d).company(t)
	for _, org := range []uuid.UUID{orgA, orgB} {
		if err := e.svc.Grant(ctx, a.UserID, org, students.SourceContactRequest, uuid.NewV7()); err != nil {
			t.Fatal(err)
		}
	}
	shown := e.contactText(t)
	count := func(sql string) int {
		t.Helper()
		var c int
		if err := e.d.Pool.QueryRow(ctx, sql, a.UserID).Scan(&c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	consents := func() int {
		return count(`SELECT count(*) FROM consents WHERE user_id = $1 AND purpose_code = 'contact_info_share'`)
	}
	shares := func() int {
		return count(`SELECT count(*) FROM profile_access_grants WHERE student_user_id = $1 AND contact_shared_at IS NOT NULL`)
	}
	wrong := students.ConsentProof{NoticeVersionID: shown.NoticeVersionID, TextSHA256: make([]byte, 32)}
	gs := students.NewGormStore(e.d.ORM)

	err := e.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		return e.svc.ShareContactWithCompany(ctx, a, orgA, wrong, consent.ChannelWeb, uuid.NewV7())
	})
	wantCode(t, err, "consent.text_mismatch")
	if _, err := gs.GetPrivacy(ctx, a.UserID); !errors.Is(err, students.ErrNotFound) || consents() != 0 || shares() != 0 {
		t.Fatalf("a refused sharing wrote: settings %v, consents %d, shares %d", err, consents(), shares())
	}

	boom := errors.New("acceptance failed later")
	err = e.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		if err := e.svc.ShareContactWithCompany(ctx, a, orgA, shown, consent.ChannelWeb, uuid.NewV7()); err != nil {
			return err
		}
		if !db.InTx(ctx) {
			return errors.New("not in a transaction")
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("rolled back sharing = %v", err)
	}
	if consents() != 0 || shares() != 0 {
		t.Fatalf("the sharing outlived its transaction: consents %d, shares %d", consents(), shares())
	}

	if err := e.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		return e.svc.ShareContactWithCompany(ctx, a, orgA, shown, consent.ChannelWeb, uuid.NewV7())
	}); err != nil {
		t.Fatal(err)
	}
	if consents() != 1 || shares() != 1 ||
		count(`SELECT count(*) FROM profile_access_grants WHERE student_user_id = $1 AND contact_shared_at IS NOT NULL
			AND company_org_id = '`+orgA.String()+`'`) != 1 {
		t.Fatalf("shared: consents %d, shares %d (company A alone)", consents(), shares())
	}
	if ok, err := e.consent.HasActive(ctx, a.UserID, consent.PurposeContactInfoShare, nil); err != nil || !ok {
		t.Fatalf("consent not in force: %v %v", ok, err)
	}
	if p, err := gs.GetPrivacy(ctx, a.UserID); err != nil || !p.ShowContactOnGrant {
		t.Fatalf("setting = %+v, %v (mirrors the consent)", p, err)
	}
}

// TestShareContact_NewConsent_Postgres (BE-324): over PostgreSQL and the real
// consent module, with no task run. The consent and the share of one
// acceptance (one transaction, one instant, a clock finer than the database)
// share the e-mail; the consent withdrawn and given again closes every
// earlier share; sharing again opens it to that company alone. The student's
// list and the conversation line run the same number of statements for one
// company and for six.
func TestShareContact_NewConsent_Postgres(t *testing.T) {
	t.Parallel()
	e := newPgEnv(t)
	ctx := t.Context()
	shown := e.contactText(t)
	a := e.pgStudent(t)
	e.clk.Advance(1234567 * time.Nanosecond)
	var companies []uuid.UUID
	accept := func(org uuid.UUID) {
		t.Helper()
		if err := e.d.Tx.WithTx(ctx, func(ctx context.Context) error {
			if err := e.svc.Grant(ctx, a.UserID, org, students.SourceContactRequest, uuid.NewV7()); err != nil {
				return err
			}
			return e.svc.ShareContactWithCompany(ctx, a, org, shown, consent.ChannelWeb, uuid.NewV7())
		}); err != nil {
			t.Fatal(err)
		}
	}
	// reads returns how many companies see the e-mail and the statements of
	// both reads.
	reads := func() (seen, statements int) {
		t.Helper()
		qc := testutil.NewQueryCounter()
		since, err := e.svc.ContactSharedSince(qc.Context(ctx), a.UserID, companies)
		if err != nil {
			t.Fatal(err)
		}
		mine, err := e.svc.ListMyAccessGrants(qc.Context(ctx), a, nil, 50)
		if err != nil || len(mine.Items) != len(companies) {
			t.Fatalf("my grants = %d, %v; want %d", len(mine.Items), err, len(companies))
		}
		for _, v := range mine.Items {
			if _, ok := since[v.Grant.CompanyOrgID]; ok != (v.Grant.ContactSharedAt != nil) {
				t.Fatalf("company %s: conversation %v, my grants %v", v.Grant.CompanyOrgID, ok, v.Grant.ContactSharedAt)
			}
		}
		return len(since), qc.Count()
	}
	record := func(action consent.Action) {
		t.Helper()
		e.clk.Advance(time.Second)
		in := consent.MyConsent{Purpose: consent.PurposeContactInfoShare, Action: action, Channel: consent.ChannelWeb}
		if action == consent.Granted {
			in.NoticeVersionID, in.TextSHA256 = &shown.NoticeVersionID, shown.TextSHA256
		}
		if _, err := e.consent.RecordMine(ctx, a, in); err != nil {
			t.Fatal(err)
		}
	}

	companies = append(companies, pgWorld(e.d).company(t))
	accept(companies[0])
	seen, one := reads()
	if seen != 1 {
		t.Fatal("the consent and the share of one acceptance do not share the e-mail")
	}
	for range 5 {
		org := pgWorld(e.d).company(t)
		companies = append(companies, org)
		accept(org)
	}
	if seen, many := reads(); seen != 6 || many != one {
		t.Fatalf("%d companies see the e-mail, want 6; %d statements, for one company %d", seen, many, one)
	}
	record(consent.Granted) // repeated: the same consent
	if seen, _ := reads(); seen != 6 {
		t.Fatalf("a repeated consent left %d of 6 shares", seen)
	}
	record(consent.Withdrawn)
	if seen, _ := reads(); seen != 0 {
		t.Fatalf("%d companies see the e-mail without the consent", seen)
	}
	record(consent.Granted)
	if seen, _ := reads(); seen != 0 {
		t.Fatalf("a new consent gave the e-mail back to %d companies", seen)
	}
	e.clk.Advance(time.Second)
	accept(companies[2])
	if since, err := e.svc.ContactSharedSince(ctx, a.UserID, companies); err != nil || len(since) != 1 ||
		!since[companies[2]].Equal(e.clk.Now().Truncate(time.Microsecond)) {
		t.Fatalf("shared again = %v, %v; want company %s alone", since, err, companies[2])
	}
	var stale int
	if err := e.d.Pool.QueryRow(ctx, `SELECT count(*) FROM profile_access_grants WHERE student_user_id = $1 AND contact_shared_at IS NOT NULL`,
		a.UserID).Scan(&stale); err != nil || stale != 1 {
		t.Fatalf("stored shares = %d, %v; sharing again must clear the earlier ones", stale, err)
	}
}
