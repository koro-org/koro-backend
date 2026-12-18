package ledger_test

import (
	"context"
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
	e.payees.mu.Lock()
	lp := e.payees.parties[e.payees.payees[payee].LegalPartyID]
	lp.OrgID = &uni
	e.payees.parties[lp.ID] = lp
	e.payees.mu.Unlock()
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
