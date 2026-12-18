package billing_test

import (
	"context"
	"testing"

	"koro/internal/audit"
	"koro/internal/audit/audittest"
	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/billing"
)

// TestInvoice_PartyIsNoEye (BE-229, Q-77; T-445): a finance admin who belongs
// to the issuing or to the receiving org of an invoice neither uploads its
// document as finance (the first eye), verifies it (the second) nor cancels
// it: 403 forbidden, recorded as denied under the org they belong to. The
// issuer's club_admin who is finance too still uploads, as the seller, and
// does not verify.
func TestInvoice_PartyIsNoEye(t *testing.T) {
	t.Parallel()
	fin := actor(t, "finance_admin")
	for _, side := range []struct {
		org  string
		role authz.MemberRole
	}{{"club_a", authz.MemberMember}, {"company_a", authz.MemberRecruiter}} {
		t.Run(side.org, func(t *testing.T) {
			t.Parallel()
			e, scope := newEnv(t), authztest.ID(side.org)
			inv, party := e.planned(t), authztest.Join(fin, side.org, side.role)
			want := audit.Event{OrgID: &scope, ResourceType: authz.TypeInvoice, ResourceID: &inv.ID}
			upload := func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.UploadInvoice(ctx, a, inv.ID, billing.UploadInput{InvoiceNo: "VKF2026000000777", IssueDate: "2026-10-13",
					DocumentType: billing.DocEArsiv, PDFFileID: e.files.put("finance_admin", nil)})
				return err
			}
			replace := func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.ReplaceInvoicePDF(ctx, a, inv.ID, e.files.put("finance_admin", nil))
				return err
			}
			audittest.RefusesParty(t, e.audit, authz.BillingInvoiceUpload, party, want, upload)
			e.mustUpload(t, "finance_admin_2", inv.ID, "VKF2026000000778")
			audittest.RefusesParty(t, e.audit, authz.BillingInvoiceVerify, party, want, func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.AdminVerifyInvoice(ctx, a, inv.ID, billing.VerifyInput{Result: billing.StatusIssued})
				return err
			})
			e.infected(*e.invoice(t, inv.ID).PDFFileID)
			audittest.RefusesParty(t, e.audit, authz.BillingInvoiceUpload, party, want, replace)
			audittest.RefusesParty(t, e.audit, authz.BillingInvoiceCancel, party, want, func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.AdminCancelInvoice(ctx, a, inv.ID, "Hatalı kesildi")
				return err
			})
			if got := e.invoice(t, inv.ID); got.Status != billing.StatusPlanned || got.VerifiedBy != nil {
				t.Fatalf("after the refusals = %+v", got)
			}
		})
	}

	e, club := newEnv(t), authztest.ID("club_a")
	inv, seller := e.planned(t), authztest.Join(fin, "club_a", authz.MemberClubAdmin)
	if _, err := e.svc.UploadInvoice(ctxOf(t, seller), seller, inv.ID, billing.UploadInput{InvoiceNo: "VKF2026000000779", IssueDate: "2026-10-13",
		DocumentType: billing.DocEArsiv, PDFFileID: e.files.put("finance_admin", &club)}); err != nil {
		t.Fatalf("the seller's club_admin uploads: %v", err)
	}
	if _, err := e.verify(t, "finance_admin_2", inv.ID, billing.StatusIssued, ""); err != nil {
		t.Fatalf("finance of neither org verifies: %v", err)
	}
}
