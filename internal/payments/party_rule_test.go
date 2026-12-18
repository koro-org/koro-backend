package payments_test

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
	"koro/internal/payments"
)

// moneySides are a finance admin as a member of the buying and of the
// selling org of the tests' orders (company_a buys from club_a).
func moneySides(t *testing.T) map[string]authz.Actor {
	t.Helper()
	fin := actor(t, "finance_admin")
	return map[string]authz.Actor{
		"company_a": authztest.Join(fin, "company_a", authz.MemberRecruiter),
		"club_a":    authztest.Join(fin, "club_a", authz.MemberMember),
	}
}

func opMeta(op string) map[string]any { return map[string]any{"operation": op} }

// refuses wants the party rule's refusal of act (audittest.RefusesParty).
func (e *env) refuses(t *testing.T, party authz.Actor, act authz.Action, want audit.Event, call func(ctx context.Context, a authz.Actor) error) {
	t.Helper()
	audittest.RefusesParty(t, e.audit, act, party, want, call)
}

// TestRefund_PartyIsNoEye (BE-229, Q-77; T-445): a finance admin who belongs
// to the buying or to the selling org decides no refund request, asks for no
// refund (the first eye), approves, rejects, closes, completes none (the
// second) and does not see its IBAN: 403 forbidden before the proof,
// recorded as denied; the request under the org they belong to. Others run
// the same flow with its four eyes.
func TestRefund_PartyIsNoEye(t *testing.T) {
	t.Parallel()
	for name, party := range moneySides(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, scope := newEnv(t), id(name)
			po := e.paid(t, e.activeAccount(t, ibanKoro, true), orderSpec{platformLine: true}, 0)
			v, err := e.askRefund(t, "company_admin", po.order.ID, po.lines[0].ID, 100_000, nil)
			if err != nil {
				t.Fatal(err)
			}
			onRequest := audit.Event{OrgID: &scope, ResourceType: authz.TypeRefundRequest, ResourceID: &v.Request.ID}
			e.refuses(t, party, authz.PaymentsRefundRequestReview, onRequest, func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.ReviewRefundRequest(ctx, a, v.Request.ID)
				return err
			})
			e.refuses(t, party, authz.PaymentsRefundRequestReject, onRequest, func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.RejectRefundRequest(ctx, a, v.Request.ID, "Teslim edildi")
				return err
			})
			e.refuses(t, party, authz.PaymentsRefundRequestAccept, onRequest, func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.AcceptRefundRequest(ctx, a, v.Request.ID, payments.AcceptInput{TargetIBAN: ibanSender})
				return err
			})
			if got, err := e.store.GetRefundRequest(t.Context(), v.Request.ID, false); err != nil || got.Status != payments.RequestOpen {
				t.Fatalf("the request after the refusals = %+v, %v", got, err)
			}
			e.refuses(t, party, authz.PaymentsRefundCreate, audit.Event{ResourceType: authz.TypeRefund,
				Metadata: map[string]any{"payment_id": po.payment.ID.String()}}, func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.CreateRefund(ctx, a, lineRefund(po.payment.ID, po.lines[0].ID, 100_000))
				return err
			})

			acc, err := e.acceptAs(t, "finance_admin_2", v.Request.ID, payments.AcceptInput{})
			if err != nil {
				t.Fatal(err)
			}
			rid := acc.Refund.ID
			onRefund := func(op string) audit.Event {
				ev := audit.Event{ResourceType: authz.TypeRefund, ResourceID: &rid}
				if op != "" {
					ev.Metadata = opMeta(op)
				}
				return ev
			}
			closeAs := func(failed bool) func(ctx context.Context, a authz.Actor) error {
				return func(ctx context.Context, a authz.Actor) error {
					_, err := e.svc.CloseRefund(ctx, a, rid, failed, "Banka reddetti", identity.ReauthProof{})
					return err
				}
			}
			receipt := func() payments.RefundReceipt {
				return payments.RefundReceipt{BankReference: "EFT-TARAF", ReceiptFileID: e.files.add(files.PurposeRefundReceipt)}
			}
			e.refuses(t, party, authz.PaymentsRefundApprove, onRefund(""), func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.ApproveRefund(ctx, a, rid, identity.ReauthProof{}) // never asked for
				return err
			})
			e.refuses(t, party, authz.PaymentsRefundReject, onRefund(""), func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.RejectRefund(ctx, a, rid, "Gerek yok")
				return err
			})
			e.refuses(t, party, authz.PaymentsIbanReveal, onRefund(""), func(ctx context.Context, a authz.Actor) error {
				number, err := e.svc.RevealRefundIBAN(ctx, a, rid, "İade EFT'si için gerekli")
				if number != "" {
					t.Errorf("the IBAN left: %q", number)
				}
				return err
			})
			if _, err := e.approve(t, "finance_admin", rid); err != nil {
				t.Fatal(err)
			}
			e.refuses(t, party, authz.PaymentsRefundCancel, onRefund(""), closeAs(false))
			e.refuses(t, party, authz.PaymentsRefundMarkFailed, onRefund(""), closeAs(true))
			e.refuses(t, party, authz.PaymentsRefundComplete, onRefund("complete"), func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.CompleteRefund(ctx, a, rid, receipt())
				return err
			})
			done, err := e.completeAs(t, "finance_admin", rid)
			if err != nil {
				t.Fatal(err)
			}
			e.reject(*done.Refund.ReceiptFileID)
			e.refuses(t, party, authz.PaymentsRefundComplete, onRefund("replace_receipt"), func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.AdminReplaceRefundReceipt(ctx, a, rid, e.files.add(files.PurposeRefundReceipt))
				return err
			})
		})
	}
}

// TestRefund_PlatformLineIsNotTheClubs (BE-229): a refund of one line names
// that line's seller only: Koro's own line of a mixed order is open to a
// finance admin who belongs to the club that sold the other line, not to
// one of the buyer.
func TestRefund_PlatformLineIsNotTheClubs(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	po := e.paid(t, e.activeAccount(t, ibanKoro, true), orderSpec{platformLine: true}, 0)
	sides := moneySides(t)
	in := lineRefund(po.payment.ID, po.lines[1].ID, 10_000)
	seller := sides["club_a"]
	if _, err := e.svc.CreateRefund(ctxOf(t, seller), seller, in); err != nil {
		t.Fatalf("a member of the other line's seller: %v", err)
	}
	e.refuses(t, sides["company_a"], authz.PaymentsRefundCreate, audit.Event{ResourceType: authz.TypeRefund,
		Metadata: map[string]any{"payment_id": po.payment.ID.String()}}, func(ctx context.Context, a authz.Actor) error {
		_, err := e.svc.CreateRefund(ctx, a, in)
		return err
	})
}

// TestTransfer_PartyMatchesNothing (BE-229): a finance admin who belongs to
// the order's buying or selling org neither matches a transfer to it nor
// confirms its direct payment or replaces the evidence, and once a transfer
// paid the order sees neither its sender's IBAN nor its receipt; while it
// pays nothing it names no org.
func TestTransfer_PartyMatchesNothing(t *testing.T) {
	t.Parallel()
	for name, party := range moneySides(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			acct := e.activeAccount(t, ibanKoro, true)
			p := e.order(t, orderSpec{})
			tr := e.transfer(t, acct, p.order.PayableAmount, p.order.OrderNo, true)
			reveal := func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.RevealTransferIBAN(ctx, a, tr.ID, payments.TransferIBANSender, "İade hesabı kontrolü")
				return err
			}
			if err := reveal(ctxOf(t, party), party); err != nil {
				t.Fatalf("an unmatched transfer names no org: %v", err)
			}
			e.refuses(t, party, authz.PaymentsTransferMatch, audit.Event{ResourceType: authz.TypeIncomingTransfer, ResourceID: &tr.ID,
				Metadata: map[string]any{"operation": "match", "order_id": p.order.ID.String()}}, func(ctx context.Context, a authz.Actor) error {
				_, err := e.matchCtx(ctx, tr, p, "")
				return err
			})
			if got, err := e.store.GetTransfer(t.Context(), tr.ID, false); err != nil || got.Status != payments.TransferUnmatched {
				t.Fatalf("the transfer after the refusal = %+v, %v", got, err)
			}
			// An unknown order has no parties: the operation answers it (422).
			if _, err := e.svc.MatchTransfer(ctxOf(t, party), party, tr.ID, payments.MatchInput{OrderID: uuid.NewV7(),
				ExpectedOrderNo: p.order.OrderNo}); problemtestStatus(t, err) != 422 {
				t.Fatalf("match to an unknown order = %v", err)
			}
			if _, err := e.match(t, tr, p, ""); err != nil {
				t.Fatal(err)
			}
			onTransfer := audit.Event{ResourceType: authz.TypeIncomingTransfer, ResourceID: &tr.ID}
			e.refuses(t, party, authz.PaymentsIbanReveal, onTransfer, reveal)
			onTransfer.Metadata = opMeta("download_receipt")
			e.refuses(t, party, authz.PaymentsTransferRead, onTransfer, func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.TransferReceipt(ctx, a, tr.ID)
				return err
			})
			onTransfer.Metadata = opMeta("replace_receipt")
			e.refuses(t, party, authz.PaymentsTransferCreate, onTransfer, func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.AdminReplaceTransferReceipt(ctx, a, tr.ID, e.files.add(files.PurposeTransferReceipt))
				return err
			})

			direct := e.order(t, orderSpec{modelC: true})
			in := payments.DirectInput{OrderID: direct.order.ID, ExpectedOrderNo: direct.order.OrderNo}
			confirm := func(ctx context.Context, a authz.Actor) error {
				in.EvidenceFileID = e.files.add(files.PurposeTransferReceipt)
				_, err := e.svc.ConfirmDirectPayment(ctx, a, in)
				return err
			}
			e.refuses(t, party, authz.PaymentsTransferMatch, audit.Event{ResourceType: authz.TypePayment,
				Metadata: map[string]any{"operation": "confirm_direct", "order_id": direct.order.ID.String()}}, confirm)
			in.EvidenceFileID = e.files.add(files.PurposeTransferReceipt)
			fin := actor(t, "finance_admin")
			res, err := e.svc.ConfirmDirectPayment(ctxOf(t, fin), fin, in)
			if err != nil {
				t.Fatal(err)
			}
			e.reject(in.EvidenceFileID)
			e.refuses(t, party, authz.PaymentsTransferMatch, audit.Event{ResourceType: authz.TypePayment, ResourceID: &res.Payment.PaymentID,
				Metadata: opMeta("replace_evidence")}, func(ctx context.Context, a authz.Actor) error {
				_, err := e.svc.AdminReplacePaymentEvidence(ctx, a, res.Payment.PaymentID, e.files.add(files.PurposeTransferReceipt))
				return err
			})
		})
	}
}

// TestCollection_PartyIsNoEye (BE-229): the debt of a club's payee is
// claimed, approved and rejected by finance admins who do not belong to the
// club; the transfer that pays it names the club too. The buyer of the
// refunded line has no stake in it.
func TestCollection_PartyIsNoEye(t *testing.T) {
	t.Parallel()
	w := &collectionLine{}
	e := newEnv(t, withOrders(func(o payments.Orders) payments.Orders { w.Orders = o; return w }))
	_, acct := collectionDebt(t, e, w)
	tr := e.collectionSource(t, acct, 540_000)
	sides, club := moneySides(t), id("club_a")
	party, buyer := sides["club_a"], sides["company_a"]
	in := payments.CollectionInput{IncomingTransferID: tr.ID, OrderLineID: w.line}
	e.refuses(t, party, authz.PaymentsReceivableCreate, audit.Event{OrgID: &club, ResourceType: authz.TypeReceivableCollection,
		Metadata: map[string]any{"order_line_id": w.line.String()}}, func(ctx context.Context, a authz.Actor) error {
		_, err := e.svc.CreateCollection(ctx, a, in)
		return err
	})
	c, err := e.svc.CreateCollection(ctxOf(t, buyer), buyer, in)
	if err != nil {
		t.Fatalf("a member of the buying company claims the debt: %v", err)
	}
	on := audit.Event{OrgID: &club, ResourceType: authz.TypeReceivableCollection, ResourceID: &c.ID}
	e.refuses(t, party, authz.PaymentsReceivableApprove, on, func(ctx context.Context, a authz.Actor) error {
		_, err := e.svc.ApproveCollection(ctx, a, c.ID, identity.ReauthProof{})
		return err
	})
	e.refuses(t, party, authz.PaymentsReceivableReject, on, func(ctx context.Context, a authz.Actor) error {
		_, err := e.svc.RejectCollection(ctx, a, c.ID, "Tutar yanlış")
		return err
	})
	e.refuses(t, party, authz.PaymentsTransferRead, audit.Event{ResourceType: authz.TypeIncomingTransfer, ResourceID: &tr.ID,
		Metadata: opMeta("download_receipt")}, func(ctx context.Context, a authz.Actor) error {
		_, err := e.svc.TransferReceipt(ctx, a, tr.ID)
		return err
	})
	// Once rejected, the claim is gone and the transfer names no org again.
	fin2 := actor(t, "finance_admin_2")
	if _, err := e.svc.RejectCollection(ctxOf(t, fin2), fin2, c.ID, "Tutar yanlış"); err != nil {
		t.Fatal(err)
	}
	if _, found, err := e.store.CollectionOfTransfer(t.Context(), tr.ID); err != nil || found {
		t.Fatalf("CollectionOfTransfer after the rejection = %v, %v", found, err)
	}
	if _, err := e.svc.TransferReceipt(ctxOf(t, party), party, tr.ID); err != nil {
		t.Fatalf("after the rejection: %v", err)
	}
}

// TestCollection_TransferOfTheMoneysAccount (BE-254): the transfer that pays
// a debt of a club paid through its university came from the university's
// account, so its sender IBAN and its receipt show the university's: a
// finance admin who works there neither reveals the one nor downloads (or
// replaces) the other, recorded as denied; the detail stays readable, and a
// finance admin of another university opens them.
func TestCollection_TransferOfTheMoneysAccount(t *testing.T) {
	t.Parallel()
	w := &collectionLine{}
	e := newEnv(t, withOrders(func(o payments.Orders) payments.Orders { w.Orders = o; return w }))
	uni := id("uni_a")
	e.payees.paidInto = &uni
	_, acct := collectionDebt(t, e, w)
	tr := e.collectionSource(t, acct, 540_000)
	fin := actor(t, "finance_admin")
	if _, err := e.svc.CreateCollection(ctxOf(t, fin), fin, payments.CollectionInput{IncomingTransferID: tr.ID, OrderLineID: w.line}); err != nil {
		t.Fatal(err)
	}
	on := func(op string) audit.Event {
		ev := audit.Event{ResourceType: authz.TypeIncomingTransfer, ResourceID: &tr.ID}
		if op != "" {
			ev.Metadata = opMeta(op)
		}
		return ev
	}
	party := authztest.Join(fin, "uni_a", authz.MemberCareerStaff)
	e.refuses(t, party, authz.PaymentsIbanReveal, on(""), func(ctx context.Context, a authz.Actor) error {
		number, err := e.svc.RevealTransferIBAN(ctx, a, tr.ID, payments.TransferIBANSender, "Alacak hesabı kontrolü")
		if number != "" {
			t.Errorf("the IBAN left: %q", number)
		}
		return err
	})
	e.refuses(t, party, authz.PaymentsTransferRead, on("download_receipt"), func(ctx context.Context, a authz.Actor) error {
		d, err := e.svc.TransferReceipt(ctx, a, tr.ID)
		if d.URL != "" {
			t.Errorf("the receipt left: %q", d.URL)
		}
		return err
	})
	e.refuses(t, party, authz.PaymentsTransferCreate, on("replace_receipt"), func(ctx context.Context, a authz.Actor) error {
		_, err := e.svc.AdminReplaceTransferReceipt(ctx, a, tr.ID, e.files.add(files.PurposeTransferReceipt))
		return err
	})
	if _, err := e.svc.GetTransfer(ctxOf(t, party), party, tr.ID); err != nil {
		t.Fatalf("the detail stays readable: %v", err)
	}
	elsewhere := authztest.Join(fin, "uni_b", authz.MemberCareerStaff)
	if d, err := e.svc.TransferReceipt(ctxOf(t, elsewhere), elsewhere, tr.ID); err != nil || d.URL == "" {
		t.Fatalf("a finance admin of another university = %+v, %v", d, err)
	}
}

// TestRefundRequest_PartyOpensNoEvidence (BE-254): a finance or platform
// admin who belongs to the buying or the selling org of a refund request
// without a role that opens its evidence is refused the download (403,
// recorded as denied under their org) and still reads the request; the
// seller's club_admin and the buyer's admin who are finance too open it with
// the membership.
func TestRefundRequest_PartyOpensNoEvidence(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	po := e.paid(t, e.activeAccount(t, ibanKoro, true), orderSpec{}, 0)
	ev := e.files.addOrg(files.PurposeRefundRequestEvidence, id("company_a"))
	v, err := e.askRefund(t, "company_admin", po.order.ID, po.lines[0].ID, 1_000, func(in *payments.RefundRequestInput) { in.EvidenceFileID = &ev })
	if err != nil {
		t.Fatal(err)
	}
	for name, party := range moneySides(t) {
		scope := id(name)
		e.refuses(t, party, authz.PaymentsRefundRequestReadEvidence, audit.Event{OrgID: &scope, ResourceType: authz.TypeRefundRequest,
			ResourceID: &v.Request.ID, Metadata: opMeta("download_evidence")}, func(ctx context.Context, a authz.Actor) error {
			d, err := e.svc.RefundRequestEvidence(ctx, a, v.Request.ID)
			if d.URL != "" {
				t.Errorf("%s: the evidence left: %q", name, d.URL)
			}
			return err
		})
		if _, err := e.svc.GetRefundRequest(ctxOf(t, party), party, v.Request.ID); err != nil {
			t.Errorf("%s: the request stays readable: %v", name, err)
		}
	}
	fin := actor(t, "finance_admin")
	for name, a := range map[string]authz.Actor{
		"the seller's admin":      authztest.Join(fin, "club_a", authz.MemberClubAdmin),
		"the buyer's admin":       authztest.Join(fin, "company_a", authz.MemberCompanyAdmin),
		"finance of another club": authztest.Join(fin, "club_b", authz.MemberClubAdmin),
	} {
		if d, err := e.svc.RefundRequestEvidence(ctxOf(t, a), a, v.Request.ID); err != nil || d.URL == "" {
			t.Errorf("%s: evidence = %+v, %v", name, d, err)
		}
	}
}

// TestRefund_PartyRefusalMustBeRecorded (BE-229): a refusal that cannot be
// written down fails the request with the audit's error, not a bare 403.
func TestRefund_PartyRefusalMustBeRecorded(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	po := e.paid(t, e.activeAccount(t, ibanKoro, true), orderSpec{}, 0)
	down := errors.New("audit is down")
	e.audit.FailOn(authz.PaymentsRefundCreate, down)
	party := moneySides(t)["club_a"]
	_, err := e.svc.CreateRefund(ctxOf(t, party), party, lineRefund(po.payment.ID, po.lines[0].ID, 1_000))
	wantErrIs(t, err, down)
}
