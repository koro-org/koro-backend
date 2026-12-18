package ledger_test

import (
	"context"
	"errors"
	"testing"
	"uuid"

	"koro/internal/audit"
	"koro/internal/audit/audittest"
	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/files"
	"koro/internal/identity"
	"koro/internal/ledger"
	"koro/internal/platform/problem/problemtest"
)

// TestPayout_PartyIsNoEye (BE-229, Q-77; T-445): a finance admin who belongs
// to the payee's club (any role) neither creates its payout (the first eye)
// nor approves it (the second), records its transfer or its receipt, ends it
// nor reads its IBAN: 403 forbidden before the proof, recorded as denied
// (org_member, the club's scope), the payout unchanged. A finance admin of
// no club of it runs the same flow.
func TestPayout_PartyIsNoEye(t *testing.T) {
	t.Parallel()
	for _, role := range []authz.MemberRole{authz.MemberMember, authz.MemberClubAdmin} {
		t.Run(string(role), func(t *testing.T) {
			t.Parallel()
			e := newPayoutEnv(t)
			club, payee := authztest.ID("club_a"), e.seller(t, "club_a")
			e.payable(t, payee)
			party := authztest.Join(actor(t, "finance_admin"), "club_a", role)

			audittest.RefusesParty(t, e.audit, authz.LedgerPayoutCreate, party, audit.Event{OrgID: &club, ResourceType: authz.TypePayout,
				Metadata: map[string]any{"payee_id": payee.String()}}, func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.AdminCreatePayout(ctx, a, ledger.CreatePayoutInput{PayeeID: payee})
				return err
			})
			p := e.create(t, "finance_admin_2", payee)
			refuse := func(act authz.Action, op string, call func(ctx context.Context, a authz.Actor) error) {
				t.Helper()
				want := audit.Event{OrgID: &club, ResourceType: authz.TypePayout, ResourceID: &p.ID}
				if op != "" {
					want.Metadata = map[string]any{"operation": op}
				}
				before, err := e.mod.Service.AdminGetPayout(ctxOf(t, party), party, p.ID) // the detail stays readable
				if err != nil {
					t.Fatal(err)
				}
				audittest.RefusesParty(t, e.audit, act, party, want, call)
				if after, err := e.svc.AdminGetPayout(ctxOf(t, party), party, p.ID); err != nil || after.Status != before.Status || len(after.Items) != len(before.Items) {
					t.Fatalf("%s by a party left the payout %+v, %v", act, after.Payout, err)
				}
			}
			cancel := func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.AdminCancelPayout(ctx, a, p.ID, "Vazgeçildi")
				return err
			}
			receipt := func() *uuid.UUID { id := e.files.put(files.PurposePayoutReceipt); return &id }
			refuse(authz.LedgerPayoutApprove, "", func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.AdminApprovePayout(ctx, a, p.ID, identity.ReauthProof{}) // never asked for
				return err
			})
			refuse(authz.LedgerPayoutCancel, "", cancel)
			refuse(authz.LedgerIbanReveal, "", func(ctx context.Context, a authz.Actor) error {
				number, err := e.svc.AdminRevealPayoutIBAN(ctx, a, p.ID, "EFT girişi için gerekli")
				if number != "" {
					t.Errorf("the IBAN left: %q", number)
				}
				return err
			})

			e.approve(t, "finance_admin", p.ID)
			refuse(authz.LedgerPayoutMarkPaid, "mark_paid", func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.AdminMarkPayoutPaid(ctx, a, p.ID, ledger.MarkPaidInput{BankReference: "EFT-9", ReceiptFileID: receipt()})
				return err
			})
			refuse(authz.LedgerPayoutMarkFailed, "", func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.AdminMarkPayoutFailed(ctx, a, p.ID, "Banka reddetti")
				return err
			})
			paid := e.markPaid(t, "finance_admin", p.ID)
			e.files.reject(*paid.ReceiptFileID, files.RejectInfected)
			refuse(authz.LedgerPayoutMarkPaid, "replace_receipt", func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.AdminReplacePayoutReceipt(ctx, a, p.ID, *receipt())
				return err
			})
		})
	}
}

// TestPayout_PartyOfTheMoneysDestination (BE-229): a club paid through its
// university: the money lands in the university's account, so a finance
// admin who works there is a party too, recorded under the university; one
// of another university is not.
func TestPayout_PartyOfTheMoneysDestination(t *testing.T) {
	t.Parallel()
	e := newPayoutEnv(t)
	uni, payee := authztest.ID("uni_a"), e.seller(t, "club_a")
	e.payees.payInto(payee, uni)
	e.payable(t, payee)

	party := authztest.Join(actor(t, "finance_admin"), "uni_a", authz.MemberCareerStaff)
	audittest.RefusesParty(t, e.audit, authz.LedgerPayoutCreate, party, audit.Event{OrgID: &uni, ResourceType: authz.TypePayout,
		Metadata: map[string]any{"payee_id": payee.String()}}, func(ctx context.Context, a authz.Actor) error {
		_, err := e.svc.AdminCreatePayout(ctx, a, ledger.CreatePayoutInput{PayeeID: payee})
		return err
	})
	p := e.create(t, "finance_admin_2", payee)
	audittest.RefusesParty(t, e.audit, authz.LedgerPayoutApprove, party, audit.Event{OrgID: &uni, ResourceType: authz.TypePayout, ResourceID: &p.ID},
		func(ctx context.Context, a authz.Actor) error {
			_, err := e.svc.AdminApprovePayout(ctx, a, p.ID, identity.ReauthProof{})
			return err
		})
	elsewhere := authztest.Join(actor(t, "finance_admin"), "uni_b", authz.MemberCareerStaff)
	if _, err := e.svc.AdminApprovePayout(ctxOf(t, elsewhere), elsewhere, p.ID, identity.ReauthProof{Password: reauthPassword}); err != nil {
		t.Fatalf("a finance admin of another university approves: %v", err)
	}
	// An unknown payout is 404 for a party as for anyone.
	_, err := e.svc.AdminApprovePayout(ctxOf(t, party), party, uuid.NewV7(), identity.ReauthProof{})
	problemtest.WantErr(t, err, ledger.ErrNotFound)
}

// TestAdminGetPayout_PartyReadsNoReceipt (BE-248): a finance or platform
// admin who belongs to an org with a stake in a paid payout (the seller
// club, or the university whose account the money lands in; any role) reads
// its detail, the receipt's state included, without the link to the receipt
// (the bank's document may show the IBAN): no 403, no denied record, no URL
// signed. One of another org, or of the platform org, gets the link, and so
// does the club's admin on the org surface.
func TestAdminGetPayout_PartyReadsNoReceipt(t *testing.T) {
	t.Parallel()
	e := newPayoutEnv(t)
	payee := e.seller(t, "club_a")
	e.payees.payInto(payee, authztest.ID("uni_a"))
	e.payable(t, payee)
	p := e.create(t, "finance_admin_2", payee)
	e.approve(t, "finance_admin", p.ID)
	e.markPaid(t, "finance_admin", p.ID)

	fin, pad := actor(t, "finance_admin"), actor(t, "platform_admin")
	for _, tc := range []struct {
		name string
		a    authz.Actor
		link bool
	}{
		{"finance admin of no org", fin, true},
		{"platform admin of no org", pad, true},
		{"member of another club", authztest.Join(fin, "club_b", authz.MemberClubAdmin), true},
		{"member of the platform org", authztest.Join(pad, "platform_org", authz.MemberMember), true},
		{"member of the club", authztest.Join(fin, "club_a", authz.MemberMember), false},
		{"platform admin of the club", authztest.Join(pad, "club_a", authz.MemberClubAdmin), false},
		{"staff of the university paid", authztest.Join(fin, "uni_a", authz.MemberCareerStaff), false},
	} {
		records := len(e.audit.All())
		v, err := e.svc.AdminGetPayout(ctxOf(t, tc.a), tc.a, p.ID)
		if err != nil || v.Status != ledger.StatusPaid || len(v.Items) == 0 || v.ReceiptFileID == nil || v.ReceiptState != files.StateClean {
			t.Fatalf("%s: payout = %+v, %v", tc.name, v, err)
		}
		if (v.ReceiptURL != "") != tc.link || (v.ReceiptExp != nil) != tc.link {
			t.Errorf("%s: receipt link = %q until %v, want a link: %v", tc.name, v.ReceiptURL, v.ReceiptExp, tc.link)
		}
		if n := len(e.audit.All()); n != records {
			t.Errorf("%s: the read wrote %d audit records", tc.name, n-records)
		}
	}
	club := actor(t, "club_admin")
	if v, err := e.svc.GetOrgPayout(ctxOf(t, club), club, authztest.ID("club_a"), p.ID); err != nil || v.ReceiptURL == "" {
		t.Fatalf("the club's admin on the org surface = %+v, %v", v, err)
	}
}

// TestOrgPayoutReceipt_PartyOfTheMoney (BE-254): the club's own surface
// opens no back door to the receipt of money that lands in another org's
// account. A finance or platform admin who works at the university a club is
// paid through reads the payout there without the link (no 403, no denied
// record, as on the admin surface: BE-248) and downloads no receipt: 403
// forbidden, recorded as denied under the university. The club's admin, also
// one who is staff too, and the staff of neither org keep both; a plain
// member of the club who is staff has the membership's answer (BE-214: 403).
func TestOrgPayoutReceipt_PartyOfTheMoney(t *testing.T) {
	t.Parallel()
	e := newPayoutEnv(t)
	club, uni, payee := authztest.ID("club_a"), authztest.ID("uni_a"), e.seller(t, "club_a")
	e.payees.payInto(payee, uni)
	e.payable(t, payee)
	p := e.create(t, "finance_admin_2", payee)
	fin, pad := actor(t, "finance_admin"), actor(t, "platform_admin")
	denied := audit.Event{OrgID: &uni, ResourceType: authz.TypePayout, ResourceID: &p.ID, Metadata: map[string]any{"operation": "download_receipt"}}
	receipt := func(ctx context.Context, a authz.Actor) error {
		d, err := e.svc.OrgPayoutReceipt(ctx, a, club, p.ID)
		if err != nil && d.URL != "" {
			t.Errorf("the refused download left a URL: %q", d.URL)
		}
		return err
	}
	// The party is refused whatever the payout's state (403 before 409).
	audittest.RefusesParty(t, e.audit, authz.LedgerPayoutRead, authztest.Join(fin, "uni_a", authz.MemberCareerStaff), denied, receipt)
	e.approve(t, "finance_admin", p.ID)
	e.markPaid(t, "finance_admin", p.ID)

	for _, tc := range []struct {
		name string
		a    authz.Actor
	}{
		{"finance admin, career staff of the university paid", authztest.Join(fin, "uni_a", authz.MemberCareerStaff)},
		{"platform admin, rep of the university paid", authztest.Join(pad, "uni_a", authz.MemberUniversityRep)},
	} {
		records := len(e.audit.All())
		v, err := e.svc.GetOrgPayout(ctxOf(t, tc.a), tc.a, club, p.ID)
		if err != nil || v.Status != ledger.StatusPaid || len(v.Items) == 0 || v.ReceiptState != files.StateClean {
			t.Fatalf("%s: payout = %+v, %v", tc.name, v, err)
		}
		if v.ReceiptURL != "" || v.ReceiptExp != nil {
			t.Errorf("%s: receipt link = %q until %v, want none", tc.name, v.ReceiptURL, v.ReceiptExp)
		}
		if n := len(e.audit.All()); n != records {
			t.Errorf("%s: the read wrote %d audit records", tc.name, n-records)
		}
		audittest.RefusesParty(t, e.audit, authz.LedgerPayoutRead, tc.a, denied, receipt)
	}
	for _, tc := range []struct {
		name string
		a    authz.Actor
	}{
		{"the club's admin", actor(t, "club_admin")},
		{"the club's admin, finance too", authztest.Join(fin, "club_a", authz.MemberClubAdmin)},
		{"the club's admin at the university too", authztest.Join(authztest.Join(fin, "club_a", authz.MemberClubAdmin), "uni_a", authz.MemberCareerStaff)},
		{"finance admin of no org", fin},
		{"platform admin of no org", pad},
		{"finance admin of another university", authztest.Join(fin, "uni_b", authz.MemberCareerStaff)},
		{"platform admin of the platform org", authztest.Join(pad, "platform_org", authz.MemberStaff)},
	} {
		if v, err := e.svc.GetOrgPayout(ctxOf(t, tc.a), tc.a, club, p.ID); err != nil || v.ReceiptURL == "" || v.ReceiptExp == nil {
			t.Errorf("%s: payout = %+v, %v; want the receipt link", tc.name, v, err)
		}
		if d, err := e.svc.OrgPayoutReceipt(ctxOf(t, tc.a), tc.a, club, p.ID); err != nil || d.URL == "" {
			t.Errorf("%s: receipt = %+v, %v", tc.name, d, err)
		}
	}
	member, before := authztest.Join(fin, "club_a", authz.MemberMember), len(e.audit.All())
	if _, err := e.svc.GetOrgPayout(ctxOf(t, member), member, club, p.ID); !errors.Is(err, authz.ErrForbidden) {
		t.Errorf("a member of the club who is staff reads the payout: %v", err)
	}
	if err := receipt(ctxOf(t, member), member); !errors.Is(err, authz.ErrForbidden) || len(e.audit.All()) != before {
		t.Errorf("a member of the club who is staff downloads: %v, %d records", err, len(e.audit.All())-before)
	}

	// The question is the staff's alone: the club's own people never depend on
	// the payee's legal side being read, the staff are refused without it.
	e.payees.mu.Lock()
	clear(e.payees.parties)
	e.payees.mu.Unlock()
	admin := actor(t, "club_admin")
	if v, err := e.svc.GetOrgPayout(ctxOf(t, admin), admin, club, p.ID); err != nil || v.ReceiptURL == "" {
		t.Errorf("the club's admin without the legal side = %+v, %v", v, err)
	}
	if err := receipt(ctxOf(t, admin), admin); err != nil {
		t.Errorf("the club's admin downloads without the legal side: %v", err)
	}
	if v, err := e.svc.GetOrgPayout(ctxOf(t, fin), fin, club, p.ID); err == nil || v.ReceiptURL != "" {
		t.Errorf("staff without the legal side = %+v, %v; want an error", v, err)
	}
	if err := receipt(ctxOf(t, fin), fin); err == nil {
		t.Error("staff download without the legal side")
	}
}
