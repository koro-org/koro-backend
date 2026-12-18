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

// TestInvoicePDF_PartyOpensNothing (BE-254): a finance or platform admin who
// is a plain member of the issuing club, or works at the university that is
// the issuer's legal side (its IBAN stands on the document), opens no PDF of
// the invoice, uploaded or issued: 403 forbidden, recorded as denied under
// their org; the invoice itself stays readable. The issuer's club_admin and
// the recipient's recruiter who are finance too open it with the membership;
// the staff of neither org as before.
func TestInvoicePDF_PartyOpensNothing(t *testing.T) {
	t.Parallel()
	e, uni := newEnv(t), authztest.ID("uni_a")
	e.parties.mu.Lock()
	lp := e.parties.parties[e.payeeParty]
	lp.OrgID = &uni // club_a is paid through its university
	e.parties.parties[e.payeeParty] = lp
	e.parties.mu.Unlock()
	inv := e.planned(t)
	fin, pad := actor(t, "finance_admin"), actor(t, "platform_admin")
	pdf := func(ctx context.Context, a authz.Actor) error {
		d, err := e.svc.InvoicePDF(ctx, a, inv.ID)
		if err != nil && d.URL != "" {
			t.Errorf("the refused PDF left a URL: %q", d.URL)
		}
		return err
	}
	parties := []struct {
		org string
		a   authz.Actor
	}{
		{"club_a", authztest.Join(fin, "club_a", authz.MemberMember)},
		{"uni_a", authztest.Join(fin, "uni_a", authz.MemberUniversityRep)},
		{"uni_a", authztest.Join(pad, "uni_a", authz.MemberCareerStaff)},
	}
	refused := func() {
		t.Helper()
		for _, p := range parties {
			scope := authztest.ID(p.org)
			audittest.RefusesParty(t, e.audit, authz.BillingInvoiceRead, p.a, audit.Event{OrgID: &scope, ResourceType: authz.TypeInvoice,
				ResourceID: &inv.ID, Metadata: map[string]any{"operation": "download_pdf"}}, pdf)
			if _, err := e.svc.GetInvoice(ctxOf(t, p.a), p.a, inv.ID); err != nil {
				t.Errorf("%s: the invoice stays readable: %v", p.org, err)
			}
		}
	}
	e.mustUpload(t, "club_admin", inv.ID, "VKF2026000000780")
	refused()
	if _, err := e.verify(t, "finance_admin_2", inv.ID, billing.StatusIssued, ""); err != nil {
		t.Fatal(err)
	}
	refused()
	for name, a := range map[string]authz.Actor{
		"the issuer's admin":                authztest.Join(fin, "club_a", authz.MemberClubAdmin),
		"the recipient's recruiter":         authztest.Join(fin, "company_a", authz.MemberRecruiter),
		"finance of another university":     authztest.Join(fin, "uni_b", authz.MemberCareerStaff),
		"the platform org's platform admin": authztest.Join(pad, "platform_org", authz.MemberStaff),
	} {
		if err := pdf(ctxOf(t, a), a); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
