package payments_test

import (
	"errors"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/payments"
	"koro/internal/platform/civil"
)

// contractWorld creates the parent rows a store needs (FKs in PostgreSQL;
// plain IDs in memory): users, Koro's own party and an order of a buyer
// with one line.
type contractWorld struct {
	user  func(t *testing.T) uuid.UUID
	party uuid.UUID
	order func(t *testing.T) contractOrder
	file  func(t *testing.T) uuid.UUID // a files row (PostgreSQL FKs); nil in memory
}

// contractOrder is an order of the world: its buyer org, one line, the
// line's seller and the order's number.
type contractOrder struct {
	id, org, line, seller uuid.UUID
	no                    string
}

func memContractWorld() contractWorld {
	return contractWorld{
		user:  func(*testing.T) uuid.UUID { return uuid.NewV7() },
		party: uuid.NewV7(),
		order: func(*testing.T) contractOrder {
			return contractOrder{id: uuid.NewV7(), org: uuid.NewV7(), line: uuid.NewV7(), seller: uuid.NewV7(), no: "KR0000AB12"}
		},
	}
}

func TestStore_Contract_Mem(t *testing.T) {
	t.Parallel()
	storeContract(t, func(t *testing.T) (payments.Store, contractWorld) {
		return payments.NewMemStore(func() time.Time { return t0 }), memContractWorld()
	})
}

// stale is a caller's timestamp the stores ignore: created_at and updated_at
// come from one clock, the database's (02 §0.1 [ts], BE-069).
var stale = time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)

// stampedOnInsert fails unless the store stamped a new row itself: both
// columns at once, not the caller's value (BE-069).
func stampedOnInsert(t *testing.T, what string, created, updated time.Time) {
	t.Helper()
	if created.IsZero() || created.Equal(stale) || !updated.Equal(created) {
		t.Fatalf("%s: insert stamps created_at %v, updated_at %v; want one store stamp", what, created, updated)
	}
}

// stampedOnUpdate fails unless an update kept created_at and stamped
// updated_at no earlier (BE-069).
func stampedOnUpdate(t *testing.T, what string, before, created, updated time.Time) {
	t.Helper()
	if !created.Equal(before) || updated.Before(created) {
		t.Fatalf("%s: update has created_at %v (was %v), updated_at %v", what, created, before, updated)
	}
}

// storeContract pins the rules both stores apply (05 §13.2): the status
// guard of the targeted updates, the uniqueness rules and the four-eyes
// CHECKs of 000103/000105, the list order and the payment's ties.
func storeContract(t *testing.T, mk func(t *testing.T) (payments.Store, contractWorld)) {
	t.Run("accounts", func(t *testing.T) {
		t.Parallel()
		s, w := mk(t)
		ctx := t.Context()
		creator, approver := w.user(t), w.user(t)
		at := t0
		newAcct := func(number string) payments.CollectionAccount {
			return payments.CollectionAccount{ID: uuid.NewV7(), Label: "Ana", LegalPartyID: w.party, IBAN: number, HolderName: "Koro Teknoloji A.Ş.",
				BankName: "Örnek Bank", Status: payments.AccountPending, CreatedBy: creator, CreatedAt: stale, UpdatedAt: stale}
		}
		a, err := s.InsertAccount(ctx, newAcct(ibanKoro))
		if err != nil || a.Status != payments.AccountPending || a.PartyKind != payments.PartyKindPlatform {
			t.Fatalf("insert = %+v, %v", a, err)
		}
		stampedOnInsert(t, "account", a.CreatedAt, a.UpdatedAt)
		inserted := a.CreatedAt
		if _, err := s.InsertAccount(ctx, newAcct(ibanKoro)); !errors.Is(err, payments.ErrIBANInUse) {
			t.Fatalf("same open IBAN = %v", err)
		}
		self := a
		self.Status, self.ApprovedBy, self.ApprovedAt = payments.AccountActive, &creator, &at
		if _, err := s.UpdateAccount(ctx, self, payments.AccountPending); !errors.Is(err, authz.ErrFourEyes) {
			t.Fatalf("self approval = %v", err)
		}
		next := a
		next.Status, next.ApprovedBy, next.ApprovedAt, next.IsDefault = payments.AccountActive, &approver, &at, true
		if _, err := s.UpdateAccount(ctx, next, payments.AccountRejected); !errors.Is(err, payments.ErrInvalidState) {
			t.Fatalf("wrong from = %v", err)
		}
		missing := next
		missing.ID = uuid.NewV7()
		if _, err := s.UpdateAccount(ctx, missing, payments.AccountPending); !errors.Is(err, payments.ErrNotFound) {
			t.Fatalf("missing row = %v", err)
		}
		a, err = s.UpdateAccount(ctx, next, payments.AccountPending)
		if err != nil || a.Status != payments.AccountActive || !a.IsDefault || a.ApprovedBy == nil || *a.ApprovedBy != approver {
			t.Fatalf("approve = %+v, %v", a, err)
		}
		stampedOnUpdate(t, "account", inserted, a.CreatedAt, a.UpdatedAt)
		// A second active default is refused (collection_accounts_default_uq).
		b, err := s.InsertAccount(ctx, newAcct(ibanKoro2))
		if err != nil {
			t.Fatal(err)
		}
		bn := b
		bn.Status, bn.ApprovedBy, bn.ApprovedAt, bn.IsDefault = payments.AccountActive, &approver, &at, true
		if _, err := s.UpdateAccount(ctx, bn, payments.AccountPending); !errors.Is(err, payments.ErrInvalidState) {
			t.Fatalf("second default = %v", err)
		}
		bn.IsDefault = false
		if _, err := s.UpdateAccount(ctx, bn, payments.AccountPending); err != nil {
			t.Fatal(err)
		}
		def, found, err := s.DefaultAccount(ctx)
		if err != nil || !found || def.ID != a.ID {
			t.Fatalf("default = %+v, %v, %v", def, found, err)
		}
		// Retired: no longer the default; its IBAN may be opened again.
		r := a
		r.Status, r.RetiredAt, r.IsDefault = payments.AccountRetired, &at, false
		if _, err := s.UpdateAccount(ctx, r, payments.AccountActive); err != nil {
			t.Fatal(err)
		}
		if _, found, _ := s.DefaultAccount(ctx); found {
			t.Fatal("a retired default")
		}
		if _, err := s.InsertAccount(ctx, newAcct(ibanKoro)); err != nil {
			t.Fatalf("IBAN of a retired account = %v", err)
		}
		list, err := s.ListAccounts(ctx)
		if err != nil || len(list) != 3 {
			t.Fatalf("list = %d, %v", len(list), err)
		}
		if got, err := s.GetAccount(ctx, a.ID, true); err != nil || got.Status != payments.AccountRetired {
			t.Fatalf("get = %+v, %v", got, err)
		}
		if _, err := s.GetAccount(ctx, uuid.NewV7(), false); !errors.Is(err, payments.ErrNotFound) {
			t.Fatalf("get missing = %v", err)
		}
	})

	t.Run("transfers", func(t *testing.T) {
		t.Parallel()
		s, w := mk(t)
		ctx := t.Context()
		acct := contractAccount(t, s, w, ibanKoro)
		acct2 := contractAccount(t, s, w, ibanKoro2)
		by := w.user(t)
		day := civil.From(t0)
		mkT := func(a payments.CollectionAccount, ref string, d civil.Date) payments.IncomingTransfer {
			return payments.IncomingTransfer{ID: uuid.NewV7(), CollectionAccountID: a.ID, ValueDate: d, Amount: 1000, Currency: "TRY",
				Description: "ödeme " + ref, BankReference: ref, Status: payments.TransferUnmatched, EntryMethod: payments.EntryManual,
				EnteredBy: by, CreatedAt: stale, UpdatedAt: stale}
		}
		t1, ok, err := s.InsertTransfer(ctx, mkT(acct, "R-1", day.AddDays(-2)))
		if err != nil || !ok || t1.Status != payments.TransferUnmatched {
			t.Fatalf("insert = %+v, %v, %v", t1, ok, err)
		}
		stampedOnInsert(t, "transfer", t1.CreatedAt, t1.UpdatedAt)
		if _, ok, err := s.InsertTransfer(ctx, mkT(acct, "R-1", day)); err != nil || ok {
			t.Fatalf("same reference = %v, %v", ok, err)
		}
		t2, ok, err := s.InsertTransfer(ctx, mkT(acct2, "R-1", day))
		if err != nil || !ok {
			t.Fatalf("same reference on another account = %v, %v", ok, err)
		}
		t3, _, _ := s.InsertTransfer(ctx, mkT(acct, "R-3", day))
		ref := "KR7Q2M9TXA"
		t4 := mkT(acct, "R-4", day.AddDays(-1))
		t4.ExtractedOrderNo, t4.SenderName = &ref, ptr("ÖRNEK A.Ş.")
		if t4, _, err = s.InsertTransfer(ctx, t4); err != nil {
			t.Fatal(err)
		}
		// Order: value date DESC, id DESC; the cursor continues after a row.
		all, err := s.ListTransfers(ctx, payments.TransferFilter{}, nil, 10)
		if err != nil || len(all) != 4 {
			t.Fatalf("list = %d, %v", len(all), err)
		}
		for i := 1; i < len(all); i++ {
			p, c := all[i-1], all[i]
			if c.ValueDate.After(p.ValueDate) || c.ValueDate == p.ValueDate && string(c.ID[:]) > string(p.ID[:]) {
				t.Fatalf("order broken at %d: %v/%s after %v/%s", i, p.ValueDate, p.ID, c.ValueDate, c.ID)
			}
		}
		rest, err := s.ListTransfers(ctx, payments.TransferFilter{}, &payments.TransferCursor{ValueDate: all[1].ValueDate, ID: all[1].ID}, 10)
		if err != nil || len(rest) != 2 || rest[0].ID != all[2].ID {
			t.Fatalf("after cursor = %+v, %v", rest, err)
		}
		from := day.AddDays(-1)
		for name, c := range map[string]struct {
			f    payments.TransferFilter
			want int
		}{
			"q description": {payments.TransferFilter{Q: "eme r-3"}, 1},
			"q sender":      {payments.TransferFilter{Q: "rnek a"}, 1},
			"q reference":   {payments.TransferFilter{Q: "kr7q2m9txa", QRef: ref}, 1},
			"q like chars":  {payments.TransferFilter{Q: "%"}, 0},
			"from":          {payments.TransferFilter{ValueFrom: &from}, 3},
			"to":            {payments.TransferFilter{ValueTo: &from}, 2},
			"status":        {payments.TransferFilter{Status: payments.TransferMatched}, 0},
		} {
			got, err := s.ListTransfers(ctx, c.f, nil, 10)
			if err != nil || len(got) != c.want {
				t.Errorf("%s: %d rows, %v; want %d", name, len(got), err, c.want)
			}
		}
		// Ignore, guard, return four eyes, reject clears, returned is final.
		ig := t3
		ig.Status, ig.IgnoreReason = payments.TransferIgnored, ptr("faiz")
		if _, err := s.UpdateTransfer(ctx, ig, payments.TransferMatched); !errors.Is(err, payments.ErrInvalidState) {
			t.Fatalf("wrong from = %v", err)
		}
		if _, err := s.UpdateTransfer(ctx, ig, payments.TransferUnmatched); err != nil {
			t.Fatal(err)
		}
		requester, approver, at := w.user(t), w.user(t), t0
		req := t1
		req.Status, req.ReturnRequestedBy, req.ReturnRequestedAt, req.ReturnReason, req.ReturnTargetIBAN =
			payments.TransferReturnRequested, &requester, &at, ptr("iade"), ptr(ibanSender)
		inserted := t1.CreatedAt
		if t1, err = s.UpdateTransfer(ctx, req, payments.TransferUnmatched); err != nil {
			t.Fatal(err)
		}
		stampedOnUpdate(t, "transfer", inserted, t1.CreatedAt, t1.UpdatedAt)
		self := t1
		self.Status, self.ReturnApprovedBy, self.ReturnApprovedAt = payments.TransferReturnApproved, &requester, &at
		if _, err := s.UpdateTransfer(ctx, self, payments.TransferReturnRequested); !errors.Is(err, authz.ErrFourEyes) {
			t.Fatalf("self approval = %v", err)
		}
		rej := t1
		rej.Status = payments.TransferUnmatched
		rej.ReturnRequestedBy, rej.ReturnRequestedAt, rej.ReturnReason, rej.ReturnTargetIBAN = nil, nil, nil, nil
		if t1, err = s.UpdateTransfer(ctx, rej, payments.TransferReturnRequested); err != nil || t1.ReturnRequestedBy != nil {
			t.Fatalf("reject = %+v, %v", t1, err)
		}
		if t1, err = s.UpdateTransfer(ctx, req, payments.TransferUnmatched); err != nil {
			t.Fatal(err)
		}
		ok2 := t1
		ok2.Status, ok2.ReturnApprovedBy, ok2.ReturnApprovedAt = payments.TransferReturnApproved, &approver, &at
		if t1, err = s.UpdateTransfer(ctx, ok2, payments.TransferReturnRequested); err != nil {
			t.Fatal(err)
		}
		moved := t1
		moved.ReturnTargetIBAN = ptr(ibanOther)
		if _, err := s.UpdateTransfer(ctx, moved, payments.TransferReturnApproved); err == nil {
			t.Fatal("the target IBAN of an approved return changed")
		}
		if got, _ := s.GetTransfer(ctx, t1.ID, true); *got.ReturnTargetIBAN != ibanSender {
			t.Fatal("a refused update changed the row")
		}
		// Unmatched before a cutoff, by the store's created_at: t2 and t4
		// (t3 is ignored, t1 is in a return).
		oldest, newest := t2.CreatedAt, t4.CreatedAt
		if newest.Before(oldest) {
			oldest, newest = newest, oldest
		}
		sum, err := s.UnmatchedBefore(ctx, oldest)
		if err != nil || sum.Count != 0 {
			t.Fatalf("unmatched = %+v, %v", sum, err)
		}
		sum, err = s.UnmatchedBefore(ctx, newest.Add(time.Microsecond))
		if err != nil || sum.Count != 2 || !sum.OldestAt.Equal(oldest) {
			t.Fatalf("unmatched = %+v, %v", sum, err)
		}
		mine, err := s.TransfersOfUser(ctx, requester)
		if err != nil || len(mine) != 1 || mine[0].ID != t1.ID {
			t.Fatalf("transfers of the requester = %+v, %v", mine, err)
		}
		if mine, _ := s.TransfersOfUser(ctx, by); len(mine) != 4 {
			t.Fatalf("transfers of the recorder = %d", len(mine))
		}
	})

	t.Run("payments", func(t *testing.T) {
		t.Parallel()
		s, w := mk(t)
		ctx := t.Context()
		acct := contractAccount(t, s, w, ibanKoro)
		o := w.order(t)
		by, at := w.user(t), t0
		tr, _, err := s.InsertTransfer(ctx, payments.IncomingTransfer{ID: uuid.NewV7(), CollectionAccountID: acct.ID, ValueDate: civil.From(t0),
			Amount: 1_500_000, Currency: "TRY", Description: "x", BankReference: "P-1", Status: payments.TransferUnmatched,
			EntryMethod: payments.EntryManual, EnteredBy: by})
		if err != nil {
			t.Fatal(err)
		}
		pay := payments.Payment{ID: uuid.NewV7(), OrderID: o.id, OrgID: o.org, Provider: payments.ProviderBankTransfer, IncomingTransferID: &tr.ID,
			Amount: tr.Amount, Currency: "TRY", Status: payments.PaymentCaptured, CapturedAt: &at, CapturedBy: &by, CreatedAt: stale, UpdatedAt: stale}
		if err := s.InsertPayment(ctx, pay); err == nil {
			t.Fatal("a payment of an unmatched transfer (payments_incoming_transfer_id_order_id_fkey)")
		}
		m := tr
		m.Status, m.MatchedOrderID, m.MatchedBy, m.MatchedAt = payments.TransferMatched, &o.id, &by, &at
		if _, err := s.UpdateTransfer(ctx, m, payments.TransferUnmatched); err != nil {
			t.Fatal(err)
		}
		if err := s.InsertPayment(ctx, pay); err != nil {
			t.Fatal(err)
		}
		again := pay
		again.ID = uuid.NewV7()
		if err := s.InsertPayment(ctx, again); !errors.Is(err, payments.ErrTransferAlreadyMatched) {
			t.Fatalf("second payment of the transfer = %v", err)
		}
		got, err := s.GetPayment(ctx, pay.ID, false)
		if err != nil || got.Amount != 1_500_000 || got.IncomingTransferID == nil || *got.IncomingTransferID != tr.ID {
			t.Fatalf("get = %+v, %v", got, err)
		}
		stampedOnInsert(t, "payment", got.CreatedAt, got.UpdatedAt)
		if _, err := s.GetPayment(ctx, uuid.NewV7(), false); !errors.Is(err, payments.ErrNotFound) {
			t.Fatalf("missing payment = %v", err)
		}
		sp := payments.Split{ID: uuid.NewV7(), PaymentID: pay.ID, OrderID: o.id, OrderLineID: o.line, SellerAmount: 1_080_000,
			PlatformAmount: 120_000, Status: payments.SplitReleased, CreatedAt: stale, UpdatedAt: stale}
		if err := s.InsertSplits(ctx, []payments.Split{sp}); err != nil {
			t.Fatal(err)
		}
		ss, err := s.SplitsOf(ctx, pay.ID)
		if err != nil || len(ss) != 1 || ss[0].SellerAmount != 1_080_000 {
			t.Fatalf("splits = %+v, %v", ss, err)
		}
		stampedOnInsert(t, "split", ss[0].CreatedAt, ss[0].UpdatedAt)
		dup := sp
		dup.ID = uuid.NewV7()
		if err := s.InsertSplits(ctx, []payments.Split{dup}); err == nil {
			t.Fatal("a second split of the line")
		}
		if err := s.InsertRefund(ctx, payments.Refund{ID: uuid.NewV7(), PaymentID: pay.ID, OrderID: o.id, Amount: 300_000,
			Reason: payments.RefundReasonOverpayment, Status: payments.RefundStatusRequested, RequestedBy: by, Method: payments.RefundMethodBankEFT,
			TargetIBAN: ptr(ibanSender)}); err != nil {
			t.Fatal(err)
		}
		if err := s.InsertRefund(ctx, payments.Refund{ID: uuid.NewV7(), PaymentID: pay.ID, OrderID: o.id, Amount: 1,
			Reason: payments.RefundReasonOverpayment, Status: payments.RefundStatusRequested, RequestedBy: by, Method: payments.RefundMethodBankEFT,
		}); err == nil {
			t.Fatal("a bank EFT refund without a target IBAN")
		}
		if ps, err := s.PaymentsCapturedBy(ctx, by); err != nil || len(ps) != 1 {
			t.Fatalf("captured by = %+v, %v", ps, err)
		}
	})

	t.Run("refund requests", func(t *testing.T) {
		t.Parallel()
		refundRequestContract(t, mk)
	})
	t.Run("refunds in flight (BE-135)", func(t *testing.T) {
		t.Parallel()
		refundsInFlightContract(t, mk)
	})
	t.Run("refunds", func(t *testing.T) {
		t.Parallel()
		s, w := mk(t)
		ctx := t.Context()
		acct := contractAccount(t, s, w, ibanKoro2)
		o := w.order(t)
		fin, fin2 := w.user(t), w.user(t)
		at := t0
		pay := contractPayment(t, s, acct, o, fin, 1_500_000, "R-1")
		newRefund := func(amount int64, line *uuid.UUID, reason string) payments.Refund {
			r := payments.Refund{ID: uuid.NewV7(), PaymentID: pay.ID, OrderID: o.id, OrderLineID: line, Amount: amount, Reason: reason,
				Status: payments.RefundStatusRequested, RequestedBy: fin, Method: payments.RefundMethodBankEFT, TargetIBAN: ptr(ibanSender),
				CreatedAt: stale, UpdatedAt: stale}
			if err := s.InsertRefund(ctx, r); err != nil {
				t.Fatal(err)
			}
			got, err := s.GetRefund(ctx, r.ID, true)
			if err != nil || got.Status != payments.RefundStatusRequested || got.Amount != amount {
				t.Fatalf("get = %+v, %v", got, err)
			}
			stampedOnInsert(t, "refund", got.CreatedAt, got.UpdatedAt)
			return got
		}
		r1 := newRefund(1_200_000, &o.line, payments.RefundReasonGoodwill)
		r2 := newRefund(300_000, nil, payments.RefundReasonOverpayment)
		if _, err := s.GetRefund(ctx, uuid.NewV7(), false); !errors.Is(err, payments.ErrNotFound) {
			t.Fatalf("missing refund = %v", err)
		}

		// Four eyes (refunds_four_eyes_chk) and the status guard.
		self := r1
		self.Status, self.ApprovedBy, self.ApprovedAt = payments.RefundStatusApproved, &fin, &at
		if _, err := s.UpdateRefund(ctx, self, payments.RefundStatusRequested); !errors.Is(err, authz.ErrFourEyes) {
			t.Fatalf("approval by the requester = %v", err)
		}
		ok := r1
		ok.Status, ok.ApprovedBy, ok.ApprovedAt = payments.RefundStatusApproved, &fin2, &at
		if _, err := s.UpdateRefund(ctx, ok, payments.RefundStatusApproved); !errors.Is(err, payments.ErrInvalidState) {
			t.Fatalf("wrong from = %v", err)
		}
		inserted := r1.CreatedAt
		r1, err := s.UpdateRefund(ctx, ok, payments.RefundStatusRequested)
		if err != nil || r1.Status != payments.RefundStatusApproved || r1.ApprovedBy == nil || *r1.ApprovedBy != fin2 {
			t.Fatalf("approve = %+v, %v", r1, err)
		}
		stampedOnUpdate(t, "refund", inserted, r1.CreatedAt, r1.UpdatedAt)
		// A completed refund carries its receipt and bank reference
		// (refunds_completed_chk).
		half := r1
		half.Status, half.CompletedAt = payments.RefundStatusCompleted, &at
		if _, err := s.UpdateRefund(ctx, half, payments.RefundStatusApproved); err == nil {
			t.Fatal("a completed refund without its receipt")
		}
		// A rejection carries who and when (refunds_rejected_chk).
		rej := r2
		why := "Hatalı"
		rej.Status, rej.RejectedBy, rej.RejectedAt, rej.RejectionReason = payments.RefundStatusRejected, &fin2, &at, &why
		if r2, err = s.UpdateRefund(ctx, rej, payments.RefundStatusRequested); err != nil || r2.Status != payments.RefundStatusRejected {
			t.Fatalf("reject = %+v, %v", r2, err)
		}

		// The payment's refunded amount: partially, then fully; never more
		// (payments_refunded_limit_chk).
		got, err := s.AddPaymentRefund(ctx, pay.ID, 1_200_000)
		if err != nil || got.Status != payments.PaymentPartiallyRefunded || got.RefundedAmount != 1_200_000 {
			t.Fatalf("partial = %+v, %v", got, err)
		}
		stampedOnUpdate(t, "payment", pay.CreatedAt, got.CreatedAt, got.UpdatedAt)
		if _, err := s.AddPaymentRefund(ctx, pay.ID, 300_001); !errors.Is(err, payments.ErrRefundExceedsPaid) {
			t.Fatalf("beyond the payment = %v", err)
		}
		if got, err = s.AddPaymentRefund(ctx, pay.ID, 300_000); err != nil || got.Status != payments.PaymentRefunded {
			t.Fatalf("full = %+v, %v", got, err)
		}
		if _, err := s.AddPaymentRefund(ctx, pay.ID, 1); !errors.Is(err, payments.ErrInvalidState) {
			t.Fatalf("a refunded payment = %v", err)
		}
		if _, err := s.AddPaymentRefund(ctx, uuid.NewV7(), 1); !errors.Is(err, payments.ErrNotFound) {
			t.Fatalf("missing payment = %v", err)
		}

		receipt, ref := uuid.NewV7(), "EFT-9"
		if w.file != nil {
			receipt = w.file(t)
		}
		done := r1
		done.Status, done.CompletedAt, done.ReceiptFileID, done.BankReference = payments.RefundStatusCompleted, &at, &receipt, &ref
		if r1, err = s.UpdateRefund(ctx, done, payments.RefundStatusApproved); err != nil || r1.Status != payments.RefundStatusCompleted {
			t.Fatalf("complete = %+v, %v", r1, err)
		}
		again := r1
		again.Status = payments.RefundStatusFailed
		why2 := "x"
		again.FailureReason = &why2
		if _, err := s.UpdateRefund(ctx, again, payments.RefundStatusCompleted); err == nil {
			t.Fatal("a completed refund changed")
		}

		// Reads: the order's refunds oldest first, the list newest first
		// with filters and pages, the payments of the order, the staff
		// references of a user.
		rs, err := s.RefundsOfOrder(ctx, o.id)
		if err != nil || len(rs) != 2 || rs[0].ID != r1.ID || rs[1].ID != r2.ID {
			t.Fatalf("refunds of order = %+v, %v", rs, err)
		}
		page1, err := s.ListRefunds(ctx, payments.RefundFilter{}, nil, 1)
		if err != nil || len(page1) != 1 || page1[0].ID != r2.ID {
			t.Fatalf("page 1 = %+v, %v", page1, err)
		}
		page2, err := s.ListRefunds(ctx, payments.RefundFilter{}, &payments.TimeCursor{CreatedAt: page1[0].CreatedAt, ID: page1[0].ID}, 5)
		if err != nil || len(page2) != 1 || page2[0].ID != r1.ID {
			t.Fatalf("page 2 = %+v, %v", page2, err)
		}
		if f, _ := s.ListRefunds(ctx, payments.RefundFilter{Status: payments.RefundStatusRejected, OrderID: &o.id, PaymentID: &pay.ID}, nil, 5); len(f) != 1 ||
			f[0].ID != r2.ID {
			t.Fatalf("filtered = %+v", f)
		}
		if ps, err := s.PaymentsOfOrder(ctx, o.id); err != nil || len(ps) != 1 || ps[0].ID != pay.ID {
			t.Fatalf("payments of order = %+v, %v", ps, err)
		}
		if ps, err := s.ListPayments(ctx, payments.PaymentFilter{OrderID: &o.id, Status: payments.PaymentRefunded}, nil, 5); err != nil || len(ps) != 1 {
			t.Fatalf("list payments = %+v, %v", ps, err)
		}
		if ps, _ := s.ListPayments(ctx, payments.PaymentFilter{Status: payments.PaymentCaptured}, nil, 5); len(ps) != 0 {
			t.Fatalf("captured payments = %+v", ps)
		}
		if rs, err := s.RefundsOfUser(ctx, fin2); err != nil || len(rs) != 2 {
			t.Fatalf("refunds of user = %+v, %v", rs, err)
		}
	})
}

// contractPayment records a transfer of amount on acct, matches it to o
// and captures its payment.
func contractPayment(t *testing.T, s payments.Store, acct payments.CollectionAccount, o contractOrder, by uuid.UUID, amount int64,
	ref string) payments.Payment {
	t.Helper()
	ctx := t.Context()
	at := t0
	tr, _, err := s.InsertTransfer(ctx, payments.IncomingTransfer{ID: uuid.NewV7(), CollectionAccountID: acct.ID, ValueDate: civil.From(t0),
		Amount: amount, Currency: "TRY", Description: "x", BankReference: ref, Status: payments.TransferUnmatched,
		EntryMethod: payments.EntryManual, EnteredBy: by})
	if err != nil {
		t.Fatal(err)
	}
	m := tr
	m.Status, m.MatchedOrderID, m.MatchedBy, m.MatchedAt = payments.TransferMatched, &o.id, &by, &at
	if _, err := s.UpdateTransfer(ctx, m, payments.TransferUnmatched); err != nil {
		t.Fatal(err)
	}
	pay := payments.Payment{ID: uuid.NewV7(), OrderID: o.id, OrgID: o.org, Provider: payments.ProviderBankTransfer, IncomingTransferID: &tr.ID,
		Amount: amount, Currency: "TRY", Status: payments.PaymentCaptured, CapturedAt: &at, CapturedBy: &by}
	if err := s.InsertPayment(ctx, pay); err != nil {
		t.Fatal(err)
	}
	stored, err := s.GetPayment(ctx, pay.ID, false) // the store's created_at and updated_at
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

// contractAccount inserts an active account of the world's party.
func contractAccount(t *testing.T, s payments.Store, w contractWorld, number string) payments.CollectionAccount {
	t.Helper()
	ctx := t.Context()
	c, err := s.InsertAccount(ctx, payments.CollectionAccount{ID: uuid.NewV7(), Label: "Ana", LegalPartyID: w.party, IBAN: number,
		HolderName: "Koro Teknoloji A.Ş.", BankName: "Örnek Bank", Status: payments.AccountPending, CreatedBy: w.user(t)})
	if err != nil {
		t.Fatal(err)
	}
	by, at := w.user(t), t0
	c.Status, c.ApprovedBy, c.ApprovedAt = payments.AccountActive, &by, &at
	if c, err = s.UpdateAccount(ctx, c, payments.AccountPending); err != nil {
		t.Fatal(err)
	}
	return c
}

func ptr[T any](v T) *T { return &v }

// refundRequestContract pins 000156 on both stores (BE-132): the initial
// status and the store's stamps, one waiting request per line, the TR IBAN,
// the eyes, the status guard, one CHECK per state, the final states, the
// lists (newest or oldest first, the filters, the cursor) and the KVKK read.
func refundRequestContract(t *testing.T, mk func(t *testing.T) (payments.Store, contractWorld)) {
	s, w := mk(t)
	ctx := t.Context()
	o, o2 := w.order(t), w.order(t)
	buyer, fin := w.user(t), w.user(t)
	at := t0
	draft := func(o contractOrder, amount int64) payments.RefundRequest {
		return payments.RefundRequest{ID: uuid.NewV7(), OrderID: o.id, OrderLineID: o.line, OrgID: o.org, SellerOrgID: o.seller,
			OrderNo: o.no, LineTitle: "Stant", Amount: amount, Reason: payments.RefundReasonNotFulfilled,
			Explanation: "Stant kurulmadı, alan boştu.", TargetIBAN: ibanSender, Status: payments.RequestOpen, RequestedBy: buyer,
			CreatedAt: stale, UpdatedAt: stale}
	}
	insert := func(r payments.RefundRequest) payments.RefundRequest {
		t.Helper()
		if err := s.InsertRefundRequest(ctx, r); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetRefundRequest(ctx, r.ID, true)
		if err != nil || got.Status != payments.RequestOpen || got.Currency != payments.Currency || got.Amount != r.Amount {
			t.Fatalf("get = %+v, %v", got, err)
		}
		stampedOnInsert(t, "refund request", got.CreatedAt, got.UpdatedAt)
		return got
	}
	update := func(next payments.RefundRequest, from payments.RefundRequestStatus) (payments.RefundRequest, error) {
		return s.UpdateRefundRequest(ctx, next, from)
	}
	r1 := insert(draft(o, 100_000))
	if _, err := s.GetRefundRequest(ctx, uuid.NewV7(), false); !errors.Is(err, payments.ErrNotFound) {
		t.Fatalf("missing request = %v", err)
	}
	// One waiting request per line (refund_requests_line_pending_uq); a TR IBAN only.
	if err := s.InsertRefundRequest(ctx, draft(o, 1)); !errors.Is(err, payments.ErrRefundRequestOpen) {
		t.Fatalf("second waiting request = %v", err)
	}
	bad := draft(o2, 1)
	bad.TargetIBAN = "TR000000000000000000000000"
	if err := s.InsertRefundRequest(ctx, bad); !errors.Is(err, payments.ErrIBANInvalid) {
		t.Fatalf("bad IBAN = %v", err)
	}
	// The requester never reviews (refund_requests_review_eyes_chk); the status guard.
	self := r1
	self.Status, self.ReviewedBy, self.ReviewedAt = payments.RequestInReview, &buyer, &at
	if _, err := update(self, payments.RequestOpen); !errors.Is(err, authz.ErrFourEyes) {
		t.Fatalf("review by the requester = %v", err)
	}
	rev := r1
	rev.Status, rev.ReviewedBy, rev.ReviewedAt = payments.RequestInReview, &fin, &at
	if _, err := update(rev, payments.RequestInReview); !errors.Is(err, payments.ErrInvalidState) {
		t.Fatalf("wrong from = %v", err)
	}
	inserted := r1.CreatedAt
	r1, err := update(rev, payments.RequestOpen)
	if err != nil || r1.Status != payments.RequestInReview || r1.ReviewedBy == nil || *r1.ReviewedBy != fin {
		t.Fatalf("review = %+v, %v", r1, err)
	}
	stampedOnUpdate(t, "refund request", inserted, r1.CreatedAt, r1.UpdatedAt)
	back := r1
	back.Status, back.ReviewedBy, back.ReviewedAt = payments.RequestOpen, nil, nil
	if _, err := update(back, payments.RequestInReview); err == nil {
		t.Fatal("a review was undone")
	}
	// A rejection carries its reason (refund_requests_rejected_chk); a decision is final.
	rej := r1
	rej.Status, rej.DecidedBy, rej.DecidedAt = payments.RequestRejected, &fin, &at
	if _, err := update(rej, payments.RequestInReview); err == nil {
		t.Fatal("a rejection without its reason")
	}
	why := "Kanıt yok"
	rej.RejectionReason = &why
	if r1, err = update(rej, payments.RequestInReview); err != nil || r1.Status != payments.RequestRejected {
		t.Fatalf("reject = %+v, %v", r1, err)
	}
	wd := r1
	wd.Status, wd.WithdrawnBy, wd.WithdrawnAt, wd.DecidedBy, wd.DecidedAt, wd.RejectionReason = payments.RequestWithdrawn, &buyer, &at, nil, nil, nil
	if _, err := update(wd, payments.RequestRejected); err == nil {
		t.Fatal("a rejected request was withdrawn")
	}
	// The line is free again: a new waiting request, withdrawn by the buyer.
	r2 := insert(draft(o, 50_000))
	wd = r2
	wd.Status, wd.WithdrawnBy, wd.WithdrawnAt = payments.RequestWithdrawn, &buyer, &at
	if r2, err = update(wd, payments.RequestOpen); err != nil || r2.Status != payments.RequestWithdrawn {
		t.Fatalf("withdraw = %+v, %v", r2, err)
	}
	// An accepted request names its refund (refund_requests_accepted_chk).
	acct := contractAccount(t, s, w, ibanKoro3)
	pay := contractPayment(t, s, acct, o2, fin, 1_200_000, "RR-1")
	ref := payments.Refund{ID: uuid.NewV7(), PaymentID: pay.ID, OrderID: o2.id, OrderLineID: &o2.line, Amount: 70_000,
		Reason: payments.RefundReasonNotFulfilled, Status: payments.RefundStatusRequested, RequestedBy: fin,
		Method: payments.RefundMethodBankEFT, TargetIBAN: ptr(ibanSender)}
	if err := s.InsertRefund(ctx, ref); err != nil {
		t.Fatal(err)
	}
	r3 := insert(draft(o2, 70_000))
	acc := r3
	acc.Status, acc.DecidedBy, acc.DecidedAt = payments.RequestAccepted, &fin, &at
	if _, err := update(acc, payments.RequestOpen); err == nil {
		t.Fatal("an acceptance without its refund")
	}
	acc.RefundID = &ref.ID
	if r3, err = update(acc, payments.RequestOpen); err != nil || r3.Status != payments.RequestAccepted || r3.RefundID == nil {
		t.Fatalf("accept = %+v, %v", r3, err)
	}
	// The lists.
	ids := func(rs []payments.RefundRequest, err error) []uuid.UUID {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		out := make([]uuid.UUID, len(rs))
		for i, r := range rs {
			out[i] = r.ID
		}
		return out
	}
	eq := func(name string, got []uuid.UUID, want ...uuid.UUID) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s = %v, want %v", name, got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("%s = %v, want %v", name, got, want)
			}
		}
	}
	eq("newest first", ids(s.ListRefundRequests(ctx, payments.RefundRequestFilter{OrderID: &o.id}, nil, 10)), r2.ID, r1.ID)
	eq("oldest first", ids(s.ListRefundRequests(ctx, payments.RefundRequestFilter{OrderID: &o.id, Oldest: true}, nil, 10)), r1.ID, r2.ID)
	eq("after the oldest", ids(s.ListRefundRequests(ctx, payments.RefundRequestFilter{OrderID: &o.id, Oldest: true},
		&payments.TimeCursor{CreatedAt: r1.CreatedAt, ID: r1.ID}, 10)), r2.ID)
	eq("after the newest", ids(s.ListRefundRequests(ctx, payments.RefundRequestFilter{OrderID: &o.id},
		&payments.TimeCursor{CreatedAt: r2.CreatedAt, ID: r2.ID}, 10)), r1.ID)
	eq("the seller's", ids(s.ListRefundRequests(ctx, payments.RefundRequestFilter{SellerOrgID: &o2.seller, OrderID: &o2.id}, nil, 10)), r3.ID)
	eq("the buyer's accepted", ids(s.ListRefundRequests(ctx, payments.RefundRequestFilter{OrgID: &o2.org, Statuses: []payments.RefundRequestStatus{payments.RequestAccepted}}, nil, 10)), r3.ID)
	// Several statuses (BE-243). By order: both orders have one buyer in the PostgreSQL world.
	closed := []payments.RefundRequestStatus{payments.RequestRejected, payments.RequestWithdrawn}
	eq("rejected or withdrawn", ids(s.ListRefundRequests(ctx, payments.RefundRequestFilter{OrderID: &o.id, Statuses: closed}, nil, 10)), r2.ID, r1.ID)
	eq("rejected or withdrawn of the accepted one's order", ids(s.ListRefundRequests(ctx, payments.RefundRequestFilter{OrderID: &o2.id, Statuses: closed}, nil, 10)))
	eq("the buyer's open or accepted", ids(s.ListRefundRequests(ctx, payments.RefundRequestFilter{OrgID: &o2.org,
		Statuses: []payments.RefundRequestStatus{payments.RequestOpen, payments.RequestAccepted}}, nil, 10)), r3.ID)
	eq("pending", ids(s.ListRefundRequests(ctx, payments.RefundRequestFilter{OrderID: &o2.id, Pending: true}, nil, 10)))
	eq("of the order", ids(s.RefundRequestsOfOrder(ctx, o.id)), r1.ID, r2.ID)
	if got := ids(s.RefundRequestsOfUser(ctx, buyer)); len(got) != 3 {
		t.Fatalf("the buyer's = %v", got)
	}
	if got := ids(s.RefundRequestsOfUser(ctx, fin)); len(got) != 2 {
		t.Fatalf("the finance admin's = %v", got)
	}
}

// refundsInFlightContract pins RefundsInFlightOf on both stores (BE-135): an
// open refund of one of the buyer's payments (requested, approved) and a
// waiting request of its own (open, in review) name their order, once; a
// rejected refund and a withdrawn request do not; another org has none.
func refundsInFlightContract(t *testing.T, mk func(t *testing.T) (payments.Store, contractWorld)) {
	s, w := mk(t)
	ctx := t.Context()
	o := w.order(t)
	fin, fin2, buyer := w.user(t), w.user(t), w.user(t)
	at := t0
	inFlight := func(step string, org uuid.UUID, want ...uuid.UUID) {
		t.Helper()
		got, err := s.RefundsInFlightOf(ctx, org)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if len(got) != len(want) {
			t.Fatalf("%s: in flight %v, want %v", step, got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("%s: in flight %v, want %v", step, got, want)
			}
		}
	}
	inFlight("nothing asked", o.org)
	pay := contractPayment(t, s, contractAccount(t, s, w, ibanKoro2), o, fin, 1_200_000, "F-1")
	r := payments.Refund{ID: uuid.NewV7(), PaymentID: pay.ID, OrderID: o.id, OrderLineID: &o.line, Amount: 10_000,
		Reason: payments.RefundReasonGoodwill, Status: payments.RefundStatusRequested, RequestedBy: fin,
		Method: payments.RefundMethodBankEFT, TargetIBAN: ptr(ibanSender)}
	if err := s.InsertRefund(ctx, r); err != nil {
		t.Fatal(err)
	}
	inFlight("a requested refund", o.org, o.id)
	q := payments.RefundRequest{ID: uuid.NewV7(), OrderID: o.id, OrderLineID: o.line, OrgID: o.org, SellerOrgID: o.seller,
		OrderNo: o.no, LineTitle: "Stant", Amount: 5_000, Reason: payments.RefundReasonNotFulfilled,
		Explanation: "Stant kurulmadı, alan boştu.", TargetIBAN: ibanSender, Status: payments.RequestOpen, RequestedBy: buyer}
	if err := s.InsertRefundRequest(ctx, q); err != nil {
		t.Fatal(err)
	}
	inFlight("a refund and a request of one order", o.org, o.id)
	inFlight("another org", uuid.NewV7())
	rej := r
	why := "Hatalı"
	rej.Status, rej.RejectedBy, rej.RejectedAt, rej.RejectionReason = payments.RefundStatusRejected, &fin2, &at, &why
	if _, err := s.UpdateRefund(ctx, rej, payments.RefundStatusRequested); err != nil {
		t.Fatal(err)
	}
	inFlight("the request alone", o.org, o.id)
	rev := q
	rev.Status, rev.ReviewedBy, rev.ReviewedAt = payments.RequestInReview, &fin, &at
	rev, err := s.UpdateRefundRequest(ctx, rev, payments.RequestOpen)
	if err != nil {
		t.Fatal(err)
	}
	inFlight("a request in review", o.org, o.id)
	wd := rev
	wd.Status, wd.WithdrawnBy, wd.WithdrawnAt = payments.RequestWithdrawn, &buyer, &at
	if _, err := s.UpdateRefundRequest(ctx, wd, payments.RequestInReview); err != nil {
		t.Fatal(err)
	}
	inFlight("rejected and withdrawn", o.org)
	a := r
	a.ID = uuid.NewV7()
	if err := s.InsertRefund(ctx, a); err != nil {
		t.Fatal(err)
	}
	a.Status, a.ApprovedBy, a.ApprovedAt = payments.RefundStatusApproved, &fin2, &at
	if _, err := s.UpdateRefund(ctx, a, payments.RefundStatusRequested); err != nil {
		t.Fatal(err)
	}
	inFlight("an approved refund", o.org, o.id)
}
