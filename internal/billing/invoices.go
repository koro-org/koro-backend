package billing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/files"
	"koro/internal/orders"
	"koro/internal/platform/civil"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/httpx"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/outbox"
	"koro/internal/platform/page"
	"koro/internal/platform/problem"
	"koro/internal/platform/queue"
)

// Attrs of the invoice resource (03 §3.5: OrgID = issuer_org_id, Attrs
// recipient_org_id; BE-042 adds issuing_mode for 03 k29 and uploaded_by for
// the four eyes of the verification, 06 H-27).
const (
	attrRecipientOrg = "recipient_org_id"
	attrIssuingMode  = "issuing_mode"
)

// Limits of the invoice operations.
const (
	maxNoteRunes   = 500 // verify note, cancel reason
	pdfURLTTL      = 5 * time.Minute
	maxPDFBytes    = files.MaxUploadBytes // the e-mail attachment (invoice_pdf limit)
	invoiceSubject = "invoice"            // the aggregate type of invoice events
)

// invoiceNoRe is the number an upload may declare: e-Fatura/e-Arşiv numbers
// (3 letters, year, 9 digits) and paper series alike, at most 30 characters
// (invoices_invoice_no_chk).
var invoiceNoRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9/._-]{0,29}$`)

// adminSurface is the authz view of /admin/** (403 before reading; 03 §7.2-3).
var adminSurface = authz.Resource{Type: authz.TypeAdminSurface}

// ListQuery narrows the invoice lists (listOrgInvoices, adminListInvoices).
type ListQuery struct {
	Direction Direction
	Kind      Kind
	Status    Status
	OrderID   *uuid.UUID
	PayoutID  *uuid.UUID
	Limit     int
	After     *Cursor
	invalid   error // a malformed query parameter or cursor (422 after authz)
}

// InvoicePage is a page of invoices.
type InvoicePage struct {
	Items []Invoice
	Next  *Cursor
	// PDFStates are the states of the PDFs (by file ID; BE-154b).
	PDFStates map[uuid.UUID]files.State
}

// InvoiceView is an invoice with its lines and the state of its PDF (by
// file ID; BE-154b).
type InvoiceView struct {
	Invoice   Invoice
	Lines     []Line
	PDFStates map[uuid.UUID]files.State
}

// UploadInput is the body of uploadInvoice (04 §2.18).
type UploadInput struct {
	InvoiceNo    string
	IssueDate    string // YYYY-MM-DD
	DocumentType DocumentType
	PDFFileID    uuid.UUID
	ETTN         *uuid.UUID
}

// VerifyInput is the body of adminVerifyInvoice.
type VerifyInput struct {
	Result Status // issued | mismatch
	Note   string // required for mismatch
}

// CancelResult is the cancelled invoice and, for an issued one, the credit
// note planned for it.
type CancelResult struct {
	Invoice    Invoice
	CreditNote *Invoice
	PDFStates  map[uuid.UUID]files.State // BE-154b
}

// now is the service clock in the database's precision.
func (s *service) now() time.Time { return stamp(s.d.Clock.Now()) }

// invoiceResource is the authz view of one invoice; stakes are the orgs a
// staff decision on it names (stakes; none for a read).
func invoiceResource(inv Invoice, stakes ...uuid.UUID) authz.Resource {
	return authz.Resource{Type: authz.TypeInvoice, ID: inv.ID, OrgID: inv.IssuerOrgID, Attrs: map[string]string{
		attrRecipientOrg: httpx.IDStr(inv.RecipientOrgID), attrIssuingMode: string(inv.IssuingMode),
		authz.AttrUploadedBy: httpx.IDStr(inv.UploadedBy), authz.AttrPartyOrgIDs: authz.PartyOrgIDs(stakes...),
	}}
}

// stakes returns the orgs with a stake in inv for the party rule of staff:
// the issuing and the receiving org, and those that are one of its legal
// sides (a club paid through its university: the university's invoice, and
// its IBAN on it; BE-254, BE-256). A legal side without an org (a
// foundation, a person, Koro itself) adds none. A member without a platform
// role acts with the membership alone, so nothing is read for one.
func (s *service) stakes(ctx context.Context, a authz.Actor, inv Invoice) ([]uuid.UUID, error) {
	if !a.HasAnyPlatformRole() {
		return nil, nil
	}
	var out []uuid.UUID
	add := func(org *uuid.UUID) {
		if org != nil {
			out = append(out, *org)
		}
	}
	add(inv.IssuerOrgID)
	add(inv.RecipientOrgID)
	for _, id := range []uuid.UUID{inv.IssuerPartyID, inv.RecipientPartyID} {
		lp, err := s.d.Parties.Get(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("billing: legal party of invoice %s: %w", inv.ID, err)
		}
		add(lp.OrgID)
	}
	return out, nil
}

// orgInvoices is the authz view of an org's invoices as a collection: the
// org issues and receives them (authorised before anything is read).
func orgInvoices(orgID uuid.UUID) authz.Resource {
	org := orgID
	return authz.Resource{Type: authz.TypeInvoice, OrgID: &org, Attrs: map[string]string{
		attrRecipientOrg: org.String(), attrIssuingMode: "", authz.AttrUploadedBy: "",
	}}
}

// invoiceDenied is the denied record of a party's refused act on inv
// (audit.CanDecide): the invoice and nothing of it.
func invoiceDenied(inv Invoice) audit.Event {
	org := inv.IssuerOrgID
	if org == nil {
		org = inv.RecipientOrgID // Koro's own invoice
	}
	return audit.Event{OrgID: org, ResourceType: authz.TypeInvoice, ResourceID: &inv.ID}
}

// loadToUpload is load for billing.invoice.upload, the first eye: a finance
// admin who belongs to an org with a stake in the invoice (stakes, returned
// for the question on the locked row) uploads only as the seller's admin, if
// they are one (the party rule, BE-229; a refusal is recorded as denied).
func (s *service) loadToUpload(ctx context.Context, a authz.Actor, id uuid.UUID) (Invoice, []uuid.UUID, error) {
	inv, err := s.d.Store.GetInvoice(ctx, id, false)
	if err != nil {
		return Invoice{}, nil, err
	}
	stakes, err := s.stakes(ctx, a, inv)
	if err != nil {
		return Invoice{}, nil, err
	}
	return inv, stakes, audit.CanDecide(ctx, s.d.Audit, a, authz.BillingInvoiceUpload, invoiceResource(inv, stakes...), invoiceDenied(inv))
}

// load reads an invoice and authorises act on it (404 when it does not
// exist or is not visible to a).
func (s *service) load(ctx context.Context, a authz.Actor, act authz.Action, id uuid.UUID) (Invoice, error) {
	inv, err := s.d.Store.GetInvoice(ctx, id, false)
	if err != nil {
		return Invoice{}, err
	}
	if err := authz.Can(ctx, a, act, invoiceResource(inv)); err != nil {
		return Invoice{}, err
	}
	return inv, nil
}

func (s *service) view(ctx context.Context, inv Invoice) (InvoiceView, error) {
	lines, err := s.d.Store.InvoiceLines(ctx, inv.ID)
	if err != nil {
		return InvoiceView{}, err
	}
	st, err := s.pdfStates(ctx, inv)
	if err != nil {
		return InvoiceView{}, err
	}
	return InvoiceView{Invoice: inv, Lines: lines, PDFStates: st}, nil
}

// pdfStates reads the states of the invoices' PDFs (one files read).
func (s *service) pdfStates(ctx context.Context, invs ...Invoice) (map[uuid.UUID]files.State, error) {
	ids := make([]*uuid.UUID, len(invs))
	for i := range invs {
		ids[i] = invs[i].PDFFileID
	}
	return s.d.Files.States(ctx, files.IDs(ids...))
}

func (s *service) reload(ctx context.Context, id uuid.UUID) (InvoiceView, error) {
	inv, err := s.d.Store.GetInvoice(ctx, id, false)
	if err != nil {
		return InvoiceView{}, err
	}
	return s.view(ctx, inv)
}

// ---- reads

// ListOrgInvoices implements Service.
func (s *service) ListOrgInvoices(ctx context.Context, a authz.Actor, orgID uuid.UUID, q ListQuery) (InvoicePage, error) {
	if _, err := s.d.Orgs.Get(ctx, orgID); err != nil {
		return InvoicePage{}, err
	}
	if err := authz.Can(ctx, a, authz.BillingInvoiceList, orgInvoices(orgID)); err != nil {
		return InvoicePage{}, err
	}
	org := orgID
	return s.list(ctx, Filter{OrgID: &org, Direction: q.Direction}, q)
}

// AdminListInvoices implements Service.
func (s *service) AdminListInvoices(ctx context.Context, a authz.Actor, q ListQuery) (InvoicePage, error) {
	if err := authz.Can(ctx, a, authz.BillingInvoiceListAdmin, adminSurface); err != nil {
		return InvoicePage{}, err
	}
	return s.list(ctx, Filter{OrderID: q.OrderID, PayoutID: q.PayoutID}, q)
}

func (s *service) list(ctx context.Context, f Filter, q ListQuery) (InvoicePage, error) {
	switch {
	case q.invalid != nil:
		return InvoicePage{}, q.invalid
	case q.Kind != "" && !q.Kind.Valid():
		return InvoicePage{}, problem.Field("query.kind", "is not an invoice kind")
	case q.Status != "" && !q.Status.Valid():
		return InvoicePage{}, problem.Field("query.status", "is not an invoice status")
	case q.Direction != "" && q.Direction != DirectionIssued && q.Direction != DirectionReceived:
		return InvoicePage{}, problem.Field("query.direction", "must be issued or received")
	}
	f.Kind, f.Status = q.Kind, q.Status
	limit := page.ClampLimit(q.Limit)
	rows, err := s.d.Store.ListInvoices(ctx, f, q.After, limit+1)
	if err != nil {
		return InvoicePage{}, err
	}
	rows, more := page.Cut(rows, limit)
	st, err := s.pdfStates(ctx, rows...)
	if err != nil {
		return InvoicePage{}, err
	}
	out := InvoicePage{Items: rows, PDFStates: st}
	if more {
		last := rows[len(rows)-1]
		out.Next = &Cursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	return out, nil
}

// GetInvoice implements Service.
func (s *service) GetInvoice(ctx context.Context, a authz.Actor, id uuid.UUID) (InvoiceView, error) {
	inv, err := s.load(ctx, a, authz.BillingInvoiceRead, id)
	if err != nil {
		return InvoiceView{}, err
	}
	return s.view(ctx, inv)
}

// opensPDF asks the party rule of the PDF of inv (BE-254): staff who belong
// to an org with a stake in it (stakes) open it with a membership's right or
// not at all (403 forbidden, recorded as denied). Without a platform role the
// membership was the right load asked for.
func (s *service) opensPDF(ctx context.Context, a authz.Actor, inv Invoice) error {
	if !a.HasAnyPlatformRole() {
		return nil
	}
	stakes, err := s.stakes(ctx, a, inv)
	if err != nil {
		return err
	}
	r := invoiceResource(inv, stakes...)
	r.Type = authz.TypeInvoiceDocument
	denied := invoiceDenied(inv)
	denied.Metadata = map[string]any{"operation": "download_pdf"}
	return audit.CanDecide(ctx, s.d.Audit, a, authz.BillingInvoiceRead, r, denied)
}

// InvoicePDF implements Service: the invoice (404) → authz (404/403) → the
// party rule of staff (403, opensPDF) → an issued invoice's PDF for every
// reader (04 §2.18 "Yalnız issued"); before the issue only the uploader side and
// finance (billing.invoice.upload on it) see the uploaded PDF, which the
// verifier must read (409 billing.invalid_state for anyone else).
func (s *service) InvoicePDF(ctx context.Context, a authz.Actor, id uuid.UUID) (files.Download, error) {
	inv, err := s.load(ctx, a, authz.BillingInvoiceRead, id)
	if err != nil {
		return files.Download{}, err
	}
	if err := s.opensPDF(ctx, a, inv); err != nil {
		return files.Download{}, err
	}
	if inv.PDFFileID == nil {
		return files.Download{}, ErrInvalidState
	}
	if !inv.WasIssued() || inv.AwaitsReverification() {
		if err := authz.Can(ctx, a, authz.BillingInvoiceUpload, invoiceResource(inv)); err != nil {
			return files.Download{}, ErrInvalidState
		}
	}
	return s.d.Files.PresignGet(ctx, *inv.PDFFileID, pdfURLTTL)
}

// ---- upload

// UploadInvoice implements Service: authz on the invoice (404 / 403; k29)
// → the input (422) → the PDF (an active invoice_pdf PDF of the actor or of
// the issuer org: 422) → in one transaction: the invoice locked, uploadable
// (planned without a document, or mismatch: 409), authz again on the locked
// row → the PDF attached → the number, date, type, PDF and uploader
// written (the issuer's number taken: 409 billing.invoice_no_taken) →
// audit → finance is asked to verify (A).
func (s *service) UploadInvoice(ctx context.Context, a authz.Actor, id uuid.UUID, in UploadInput) (InvoiceView, error) {
	inv, stakes, err := s.loadToUpload(ctx, a, id)
	if err != nil {
		return InvoiceView{}, err
	}
	no := strings.TrimSpace(in.InvoiceNo)
	issued, derr := civil.Parse(strings.TrimSpace(in.IssueDate))
	today := civil.Today(s.d.Clock.Now())
	switch {
	case !invoiceNoRe.MatchString(no):
		return InvoiceView{}, problem.Field("body.invoice_no", "must be 1-30 letters, digits or / . _ -")
	case derr != nil:
		return InvoiceView{}, problem.Field("body.issue_date", "must be a YYYY-MM-DD date")
	case issued.After(today):
		return InvoiceView{}, problem.Field("body.issue_date", "must not be in the future")
	case !in.DocumentType.Valid():
		return InvoiceView{}, problem.Field("body.document_type", "must be e_fatura, e_arsiv or paper")
	case in.PDFFileID == uuid.Nil():
		return InvoiceView{}, problem.Field("body.pdf_file_id", "is required: an invoice_pdf upload")
	case in.ETTN != nil && *in.ETTN == uuid.Nil():
		return InvoiceView{}, problem.Field("body.ettn", "must be a UUID")
	}
	f, err := s.uploadable(ctx, a, inv, in.PDFFileID)
	if err != nil {
		return InvoiceView{}, err
	}
	hash, err := idempotency.Hash(struct {
		Op      string
		Invoice uuid.UUID
		No      string
		Date    string
		Doc     DocumentType
		File    uuid.UUID
		ETTN    *uuid.UUID
	}{"upload_invoice", id, no, issued.String(), in.DocumentType, in.PDFFileID, in.ETTN})
	if err != nil {
		return InvoiceView{}, err
	}
	_, _, err = idempotency.Do(ctx, s.d.Idempotency, hash, func(ctx context.Context) (uuid.UUID, error) {
		cur, err := s.d.Store.GetInvoice(ctx, id, true)
		if err != nil {
			return uuid.Nil(), err
		}
		if !cur.Uploadable() || !cur.IssuingMode.Uploaded() {
			return uuid.Nil(), ErrInvalidState
		}
		if err := authz.Can(ctx, a, authz.BillingInvoiceUpload, invoiceResource(cur, stakes...)); err != nil {
			return uuid.Nil(), err
		}
		if err := s.d.Files.Attach(ctx, a, f.ID, files.Owner{Module: "billing", EntityID: cur.ID, Purpose: files.PurposeInvoicePDF}); err != nil {
			return uuid.Nil(), err
		}
		by, file, doc := a.UserID, f.ID, in.DocumentType
		next := cur
		next.Status, next.DocumentType, next.InvoiceNo, next.ETTN, next.IssueDate = StatusPlanned, doc, &no, in.ETTN, &issued
		next.PDFFileID, next.PDFSHA256, next.UploadedBy = &file, nil, &by
		if len(f.SHA256) == 32 {
			next.PDFSHA256 = f.SHA256
		}
		next.VerifiedBy, next.VerifiedAt, next.LastError = nil, nil, nil
		stored, err := s.d.Store.UpdateInvoice(ctx, next, cur.Status)
		if err != nil {
			return uuid.Nil(), err
		}
		if err := s.d.Audit.Log(ctx, invoiceEvent(a, authz.BillingInvoiceUpload, stored, "", map[string]any{
			"from": string(cur.Status), "document_type": string(doc), "pdf_file_id": file.String(),
		})); err != nil {
			return uuid.Nil(), err
		}
		s.notice(ctx, stored, noticeUploaded)
		return stored.ID, nil
	})
	if err != nil {
		return InvoiceView{}, translate(err)
	}
	return s.reload(ctx, id)
}

// uploadable checks the PDF of an upload (422 unless it is an active
// invoice_pdf PDF the actor uploaded or the issuer org owns; 409 when the
// scan found it infected).
func (s *service) uploadable(ctx context.Context, a authz.Actor, inv Invoice, fileID uuid.UUID) (files.FileMeta, error) {
	const loc = "body.pdf_file_id"
	f, err := s.d.Files.Get(ctx, fileID)
	switch {
	case errors.Is(err, files.ErrNotFound):
		return files.FileMeta{}, problem.Field(loc, "must be an invoice_pdf upload")
	case err != nil:
		return files.FileMeta{}, err
	case f.Purpose != files.PurposeInvoicePDF:
		return files.FileMeta{}, problem.Field(loc, "must be an invoice_pdf upload")
	case f.Status != files.StatusActive:
		return files.FileMeta{}, problem.Field(loc, "must be a completed upload")
	case f.MIME != files.MIMEPDF:
		return files.FileMeta{}, problem.Field(loc, "must be a PDF document")
	case f.ScanStatus == files.ScanInfected:
		return files.FileMeta{}, files.ErrNotClean
	}
	mine := f.UploadedBy != nil && *f.UploadedBy == a.UserID
	issuers := inv.IssuerOrgID != nil && f.OrgID != nil && *f.OrgID == *inv.IssuerOrgID
	if !mine && !issuers {
		return files.FileMeta{}, problem.Field(loc, "must be your upload or an upload of the issuing organization")
	}
	return f, nil
}

// ---- verification (four eyes)

// AdminVerifyInvoice implements Service (03 §6.1 "Fatura doğrulama"): the
// admin surface (403 before reading) → the invoice (404), an upload waiting
// (409) → authz on it (403 forbidden for a member of an org with a stake in
// it: the party rule, BE-229, BE-256; 403 authz.four_eyes_violation for
// its uploader; fin only) → the input (422) → for issued, the PDF must not be infected (409)
// → in one transaction: the invoice locked, still waiting, the eyes again on
// the locked row → verified by, at; issued (issued_at, invoice.issued: the
// PDF e-mail) or mismatch (the note; the uploader side is told) → audit.
// The database refuses the uploader too (invoices_verifier_chk, 06 H-19).
// An issued invoice whose rejected PDF was replaced (BE-154b) is verified
// again: result issued only (a document that does not match is corrected
// with a credit note: 422), the verification is written and nothing else
// (still issued; no invoice.issued, the PDF e-mail went at the issue).
func (s *service) AdminVerifyInvoice(ctx context.Context, a authz.Actor, id uuid.UUID, in VerifyInput) (InvoiceView, error) {
	if err := authz.Can(ctx, a, authz.BillingInvoiceListAdmin, adminSurface); err != nil {
		return InvoiceView{}, err
	}
	inv, err := s.d.Store.GetInvoice(ctx, id, false)
	if err != nil {
		return InvoiceView{}, err
	}
	if !inv.AwaitsVerification() {
		return InvoiceView{}, ErrInvalidState
	}
	stakes, err := s.stakes(ctx, a, inv)
	if err != nil {
		return InvoiceView{}, err
	}
	if err := audit.CanDecide(ctx, s.d.Audit, a, authz.BillingInvoiceVerify, invoiceResource(inv, stakes...), invoiceDenied(inv)); err != nil {
		return InvoiceView{}, err
	}
	note := strings.TrimSpace(in.Note)
	switch {
	case in.Result != StatusIssued && in.Result != StatusMismatch:
		return InvoiceView{}, problem.Field("body.result", "must be issued or mismatch")
	case inv.AwaitsReverification() && in.Result != StatusIssued:
		return InvoiceView{}, problem.Field("body.result",
			"must be issued: the replaced PDF of an issued invoice is verified again; a wrong document is cancelled (credit note)")
	case utf8.RuneCountInString(note) > maxNoteRunes:
		return InvoiceView{}, problem.Field("body.note", "must be at most 500 characters")
	case in.Result == StatusMismatch && note == "":
		return InvoiceView{}, problem.Field("body.note", "is required for a mismatch: what does not match")
	}
	if in.Result == StatusIssued {
		f, err := s.d.Files.Get(ctx, *inv.PDFFileID)
		if err != nil {
			return InvoiceView{}, err
		}
		if f.Status != files.StatusActive || f.ScanStatus == files.ScanInfected || f.ScanStatus == files.ScanPending {
			return InvoiceView{}, files.ErrNotClean
		}
	}
	hash, err := idempotency.Hash(struct {
		Op      string
		Invoice uuid.UUID
		Result  Status
		Note    string
	}{"verify_invoice", id, in.Result, note})
	if err != nil {
		return InvoiceView{}, err
	}
	_, _, err = idempotency.Do(ctx, s.d.Idempotency, hash, func(ctx context.Context) (uuid.UUID, error) {
		cur, err := s.d.Store.GetInvoice(ctx, id, true)
		if err != nil {
			return uuid.Nil(), err
		}
		if !cur.AwaitsVerification() {
			return uuid.Nil(), ErrInvalidState
		}
		if err := authz.Can(ctx, a, authz.BillingInvoiceVerify, invoiceResource(cur, stakes...)); err != nil {
			return uuid.Nil(), err
		}
		reverify := cur.AwaitsReverification()
		if reverify && in.Result != StatusIssued {
			return uuid.Nil(), ErrInvalidState
		}
		now, by := s.now(), a.UserID
		next := cur
		next.VerifiedBy, next.VerifiedAt = &by, &now
		switch {
		case reverify: // still issued: the status and the issue stay (BE-154b)
		case in.Result == StatusIssued:
			next.Status, next.IssuedAt, next.LastError = in.Result, &now, nil
		default:
			next.Status, next.LastError = in.Result, &note
		}
		stored, err := s.d.Store.UpdateInvoice(ctx, next, cur.Status)
		if err != nil {
			return uuid.Nil(), err
		}
		meta := map[string]any{"from": string(cur.Status), "result": string(in.Result)}
		if reverify {
			meta["reverification"], meta["pdf_file_id"] = true, cur.PDFFileID.String()
		}
		if err := s.d.Audit.Log(ctx, invoiceEvent(a, authz.BillingInvoiceVerify, stored, note, meta)); err != nil {
			return uuid.Nil(), err
		}
		switch {
		case reverify:
			return stored.ID, nil
		case in.Result == StatusIssued:
			return stored.ID, s.emitIssued(ctx, stored)
		}
		s.notice(ctx, stored, noticeMismatch)
		return stored.ID, nil
	})
	if err != nil {
		return InvoiceView{}, translate(err)
	}
	return s.reload(ctx, id)
}

// emitIssued writes invoice.issued (O) in the transaction.
func (s *service) emitIssued(ctx context.Context, inv Invoice) error {
	return outbox.Emit(ctx, s.d.Outbox, domainevent.InvoiceIssued{InvoiceID: inv.ID}, invoiceSubject, inv.ID)
}

// ---- cancellation

// AdminCancelInvoice implements Service: authz on the admin surface (fin;
// 403 before reading) → the reason (422) → the invoice (404) and the party
// rule on the orgs with a stake in it (403, BE-229) → in one transaction: the invoice
// locked → an unissued plan is cancelled; an issued invoice is cancelled
// and a credit note of it planned; a cancelled invoice, an issued credit
// note or a document at the provider is 409 → audit.
func (s *service) AdminCancelInvoice(ctx context.Context, a authz.Actor, id uuid.UUID, reason string) (CancelResult, error) {
	if err := authz.Can(ctx, a, authz.BillingInvoiceCancel, adminSurface); err != nil {
		return CancelResult{}, err
	}
	why := strings.TrimSpace(reason)
	switch n := utf8.RuneCountInString(why); {
	case n == 0:
		return CancelResult{}, problem.Field("body.reason", "is required")
	case n > maxNoteRunes:
		return CancelResult{}, problem.Field("body.reason", "must be at most 500 characters")
	}
	read, err := s.d.Store.GetInvoice(ctx, id, false)
	if err != nil {
		return CancelResult{}, err
	}
	stakes, err := s.stakes(ctx, a, read)
	if err != nil {
		return CancelResult{}, err
	}
	if err := audit.CanDecide(ctx, s.d.Audit, a, authz.BillingInvoiceCancel, authz.DecisionResource(id, stakes...),
		invoiceDenied(read)); err != nil {
		return CancelResult{}, err
	}
	hash, err := idempotency.Hash(struct {
		Op      string
		Invoice uuid.UUID
		Reason  string
	}{"cancel_invoice", id, why})
	if err != nil {
		return CancelResult{}, err
	}
	type ids struct {
		Invoice    uuid.UUID  `json:"invoice"`
		CreditNote *uuid.UUID `json:"credit_note,omitempty"`
	}
	got, _, err := idempotency.Do(ctx, s.d.Idempotency, hash, func(ctx context.Context) (ids, error) {
		cur, err := s.d.Store.GetInvoice(ctx, id, true)
		if err != nil {
			return ids{}, err
		}
		stored, credit, err := s.cancel(ctx, a, authz.BillingInvoiceCancel, cur, why)
		if err != nil {
			return ids{}, err
		}
		out := ids{Invoice: stored.ID}
		if credit != nil {
			out.CreditNote = &credit.ID
		}
		return out, nil
	})
	if err != nil {
		return CancelResult{}, translate(err)
	}
	inv, err := s.d.Store.GetInvoice(ctx, got.Invoice, false)
	if err != nil {
		return CancelResult{}, err
	}
	res := CancelResult{Invoice: inv}
	invs := []Invoice{inv}
	if got.CreditNote != nil {
		cn, err := s.d.Store.GetInvoice(ctx, *got.CreditNote, false)
		if err != nil {
			return CancelResult{}, err
		}
		res.CreditNote, invs = &cn, append(invs, cn)
	}
	if res.PDFStates, err = s.pdfStates(ctx, invs...); err != nil {
		return CancelResult{}, err
	}
	return res, nil
}

// cancel ends a locked invoice in the caller's transaction and, when it
// was issued, plans its credit note (same parties and amounts, the issuer's
// upload mode; trigger manual).
func (s *service) cancel(ctx context.Context, a authz.Actor, act authz.Action, cur Invoice, why string) (Invoice, *Invoice, error) {
	switch {
	case cur.Status == StatusCancelled, cur.Status == StatusProviderPending:
		return Invoice{}, nil, ErrInvalidState
	case cur.Kind == KindCreditNote && cur.WasIssued():
		return Invoice{}, nil, ErrInvalidState // an issued credit note is final
	}
	next := cur
	next.Status = StatusCancelled
	stored, err := s.d.Store.UpdateInvoice(ctx, next, cur.Status)
	if err != nil {
		return Invoice{}, nil, err
	}
	meta := map[string]any{"from": string(cur.Status)}
	var credit *Invoice
	if cur.WasIssued() {
		x, err := s.creditNoteOf(ctx, cur)
		if err != nil {
			return Invoice{}, nil, err
		}
		cn, _, err := s.d.Store.InsertInvoice(ctx, x.inv, x.lines)
		if err != nil {
			return Invoice{}, nil, err
		}
		credit = &cn
		meta["credit_note_id"] = cn.ID.String()
		if err := s.d.Audit.Log(ctx, invoiceEvent(a, act, cn, why,
			map[string]any{"planned": true, "refers_to_invoice_id": cur.ID.String()})); err != nil {
			return Invoice{}, nil, err
		}
		s.notice(ctx, cn, noticePlanned)
	}
	if err := s.d.Audit.Log(ctx, invoiceEvent(a, act, stored, why, meta)); err != nil {
		return Invoice{}, nil, err
	}
	return stored, credit, nil
}

// creditNoteOf is the planned credit note of an issued invoice: the same
// issuer, recipient, scope and amounts and a mirror of its lines; Koro's
// own invoices are uploaded by finance (manual_upload), the payee's by its
// org (seller_uploaded). Who issues a credit note for a refunded service is
// MM-05's (T-300).
func (s *service) creditNoteOf(ctx context.Context, orig Invoice) (expected, error) {
	lines, err := s.d.Store.InvoiceLines(ctx, orig.ID)
	if err != nil {
		return expected{}, err
	}
	mirror := make([]Line, len(lines))
	for i, l := range lines {
		mirror[i] = Line{OrderLineID: l.OrderLineID, Description: l.Description, Quantity: l.Quantity,
			UnitPriceAmount: l.UnitPriceAmount, NetAmount: l.NetAmount, VATRateBP: l.VATRateBP, VATAmount: l.VATAmount,
			VATExemptionCode: l.VATExemptionCode, VATWithholdingCode: l.VATWithholdingCode, VATWithheldAmount: l.VATWithheldAmount}
	}
	mode := ModeManualUpload
	if orig.IssuingMode == ModeSellerUploaded {
		mode = ModeSellerUploaded
	}
	ref := orig.ID
	return s.document(Invoice{
		OrderID: orig.OrderID, PayoutID: orig.PayoutID, Kind: KindCreditNote, IssuerPartyID: orig.IssuerPartyID,
		RecipientPartyID: orig.RecipientPartyID, IssuerOrgID: orig.IssuerOrgID, RecipientOrgID: orig.RecipientOrgID,
		IssuerSnapshot: orig.IssuerSnapshot, RecipientSnapshot: orig.RecipientSnapshot, IssuingMode: mode,
		Trigger: TriggerManual, RefersToInvoiceID: &ref, IdempotencyKey: key(KindCreditNote, orig.Source(), orig.ID.String()),
	}, mirror)
}

// ---- refunds

// handlePaymentRefunded follows a refund of a whole order line (payment.
// refunded, BE-043): the line's service invoice is cancelled while
// unissued, or cancelled with a credit note once issued. A partial refund,
// an order-level refund (overpayment, a cancelled order) and the fee or
// commission invoices that span several lines are left to finance (logged;
// MM-05, T-300).
func (s *service) handlePaymentRefunded(ctx context.Context, e domainevent.Envelope) error {
	p, err := domainevent.Decode[domainevent.PaymentRefunded](e)
	if err != nil {
		return queue.Permanent(err)
	}
	if p.OrderLineID == uuid.Nil() {
		s.d.Log.LogAttrs(ctx, slog.LevelInfo, "invoice plan: order-level refund, no invoice change",
			slog.String("order_id", p.OrderID.String()), slog.String("refund_id", p.RefundID.String()))
		return nil
	}
	sys := authz.SystemActor(PlanOnRefundTaskName)
	if err := authz.Can(ctx, sys, authz.BillingInvoicePlan, planResource); err != nil {
		return queue.Permanent(err)
	}
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		o, lines, ok, err := s.billingOrder(ctx, p.OrderID)
		if err != nil || !ok {
			return err
		}
		var line *orders.Line
		for i := range lines {
			if lines[i].ID == p.OrderLineID {
				line = &lines[i]
			}
		}
		if line == nil {
			return queue.Permanent(fmt.Errorf("billing: refunded line %s is not in order %s", p.OrderLineID, p.OrderID))
		}
		if line.RefundedAmount < o.KoroHeld(*line) {
			s.d.Log.LogAttrs(ctx, slog.LevelWarn, "invoice plan: partial refund of a line, invoices left to finance (MM-05)",
				slog.String("order_line_id", line.ID.String()), slog.String("refund_id", p.RefundID.String()))
			return nil
		}
		invs, err := s.d.Store.InvoicesOfOrderLine(ctx, line.ID)
		if err != nil {
			return err
		}
		reason := "order line refunded (refund " + p.RefundID.String() + ")"
		for _, inv := range invs {
			if inv.Kind != KindServiceSale || inv.Status == StatusCancelled {
				if inv.Kind != KindServiceSale && inv.Status != StatusCancelled {
					s.d.Log.LogAttrs(ctx, slog.LevelWarn, "invoice plan: refunded line on a multi-line invoice, left to finance",
						slog.String("invoice_id", inv.ID.String()), slog.String("order_line_id", line.ID.String()))
				}
				continue
			}
			cur, err := s.d.Store.GetInvoice(ctx, inv.ID, true)
			if err != nil {
				return err
			}
			if _, _, err := s.cancel(ctx, sys, authz.BillingInvoicePlan, cur, reason); err != nil &&
				!errors.Is(err, ErrInvalidState) {
				return err
			}
		}
		return nil
	})
}

// ---- notices (A)

type noticeKind string

const (
	noticePlanned  noticeKind = "planned"
	noticeUploaded noticeKind = "uploaded"
	noticeMismatch noticeKind = "mismatch"
)

// invoiceNotice is the payload of NotifyInvoiceTaskName (IDs only).
type invoiceNotice struct {
	InvoiceID uuid.UUID  `json:"invoice_id"`
	Kind      noticeKind `json:"kind"`
}

// notice queues a notice after the commit; the dedup ID makes a repeated
// call (an idempotent replay) a no-op, a new upload a new notice.
func (s *service) notice(ctx context.Context, inv Invoice, k noticeKind) {
	dedup := "billing." + string(k) + ":" + inv.ID.String()
	if k != noticePlanned && inv.PDFFileID != nil {
		dedup += ":" + inv.PDFFileID.String()
	}
	s.d.Queue.AfterCommit(ctx, NotifyInvoiceTaskName, invoiceNotice{InvoiceID: inv.ID, Kind: k}, dedup, queue.Queue(queue.Default))
}
