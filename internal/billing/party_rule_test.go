package billing_test

import (
	"context"
	"testing"
	"uuid"

	"koro/internal/audit"
	"koro/internal/audit/audittest"
	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/billing"
)

// paidThrough makes org the legal side of club_a's payee: the club's invoices
// are issued by it and Koro's commission invoices to the club are sent to it.
func (e *env) paidThrough(org string) *env {
	id := authztest.ID(org)
	e.parties.mu.Lock()
	defer e.parties.mu.Unlock()
	lp := e.parties.parties[e.payeeParty]
	lp.OrgID = &id
	e.parties.parties[e.payeeParty] = lp
	return e
}

// TestInvoice_PartyIsNoEye (BE-229, Q-77; T-445): a finance admin who belongs
// to the issuing or to the receiving org of an invoice, or to the one that is
// the issuer's legal party (BE-256), neither uploads its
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
	}{{"club_a", authz.MemberMember}, {"company_a", authz.MemberRecruiter}, {"uni_a", authz.MemberCareerStaff}} {
		t.Run(side.org, func(t *testing.T) {
			t.Parallel()
			e, scope := newEnv(t).paidThrough("uni_a"), authztest.ID(side.org)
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

	e, club := newEnv(t).paidThrough("uni_a"), authztest.ID("club_a")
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
	e := newEnv(t).paidThrough("uni_a")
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

// TestInvoice_LegalSideWithoutOrg (BE-256): a legal side that is no org's (a
// foundation, a person, Koro itself) makes nobody a party: a finance admin who
// works at the university uploads, verifies and cancels the club's invoice as
// before. Koro's commission invoice to the club names the recipient's legal
// side too once that is the university.
func TestInvoice_LegalSideWithoutOrg(t *testing.T) {
	t.Parallel()
	e, uni := newEnv(t), authztest.ID("uni_a")
	first := authztest.Join(actor(t, "finance_admin"), "uni_a", authz.MemberCareerStaff)
	second := authztest.Join(actor(t, "finance_admin_2"), "uni_a", authz.MemberCareerStaff)
	inv := e.planned(t)
	if _, err := e.svc.UploadInvoice(ctxOf(t, first), first, inv.ID, billing.UploadInput{InvoiceNo: "VKF2026000000781", IssueDate: "2026-10-13",
		DocumentType: billing.DocEArsiv, PDFFileID: e.files.put("finance_admin", nil)}); err != nil {
		t.Fatalf("upload: %v", err)
	}
	if _, err := e.svc.AdminVerifyInvoice(ctxOf(t, second), second, inv.ID, billing.VerifyInput{Result: billing.StatusIssued}); err != nil {
		t.Fatalf("verify: %v", err)
	}
	res, err := e.svc.AdminCancelInvoice(ctxOf(t, second), second, inv.ID, "Hatalı kesildi")
	if err != nil || res.CreditNote == nil {
		t.Fatalf("cancel = %+v, %v", res, err)
	}

	commission := inv
	commission.ID, commission.Kind, commission.IssuingMode, commission.IdempotencyKey = uuid.NewV7(), billing.KindCommission, billing.ModeManualUpload, "test:commission"
	commission.IssuerPartyID, commission.IssuerOrgID, commission.RecipientPartyID, commission.RecipientOrgID = e.koro, nil, e.payeeParty, inv.IssuerOrgID
	if _, _, err := e.store.InsertInvoice(t.Context(), commission, nil); err != nil {
		t.Fatal(err)
	}
	e.paidThrough("uni_a")
	audittest.RefusesParty(t, e.audit, authz.BillingInvoiceCancel, first, audit.Event{OrgID: &uni, ResourceType: authz.TypeInvoice,
		ResourceID: &commission.ID}, func(ctx context.Context, a authz.Actor) error {
		_, err := e.svc.AdminCancelInvoice(ctx, a, commission.ID, "Hatalı kesildi")
		return err
	})
}
