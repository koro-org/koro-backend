package orders_test

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"uuid"

	"koro/internal/catalog"
	"koro/internal/orders"
	"koro/internal/parties"
	"koro/internal/platform/db"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/problem/problemtest"
)

// unpayable are the payees no direct transfer can go to, with the code of
// the refusal of their line.
var unpayable = []struct {
	name, code string
	mut        func(e *env, payee uuid.UUID)
}{
	{"no approved account", "parties.no_approved_account", func(e *env, payee uuid.UUID) { e.payees.setAccount(payee, nil) }},
	{"natural person", "orders.invalid_state", (*env).naturalPerson},
	{"suspended", "catalog.payee_not_active", func(e *env, payee uuid.UUID) { e.payees.set(payee, parties.PayeeSuspended) }},
	{"unknown", "catalog.payee_not_active", func(e *env, payee uuid.UUID) { delete(e.payees.m, payee) }},
}

// rollbackKeys is an idempotency store that forgets its keys when the
// transaction fails, as the rollback on PostgreSQL does.
type rollbackKeys struct {
	idempotency.Store
	db.NopTx
}

func (k *rollbackKeys) WithTx(ctx context.Context, fn func(context.Context) error) error {
	err := k.NopTx.WithTx(ctx, fn)
	if err != nil {
		k.Store = idempotency.NewMemStore()
	}
	return err
}

// TestCreateOrder_ModelC_UnpayablePayeeRefused (BE-328): a model C line
// whose payee cannot be paid directly now is refused, by quoteOrder and
// createOrder alike, with that line alone named. Nothing is written, and the
// same Idempotency-Key places the order once the payee can be paid.
func TestCreateOrder_ModelC_UnpayablePayeeRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range unpayable {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, func(d *orders.Deps) {
				k := &rollbackKeys{Store: idempotency.NewMemStore()}
				d.Idempotency = idempotency.New(idempotency.Deps{Tx: k, Store: k, Clock: d.Clock, Log: d.Log})
			})
			b := e.payees.add("club_b", parties.PayeeActive)
			direct, viaKoro := e.directOffering(t, "club_b", b), e.platformOffering(t)
			payable, account := e.payees.m[b], e.payees.accounts[b]
			tc.mut(e, b)

			a := actor(t, "company_admin")
			ctx := idempotency.WithKey(ctxOf(t, a), idempotency.Key{Scope: a.UserID.String() + ":POST /orgs/{org_id}/orders", Value: "direct-payee-1"})
			in := orders.CreateInput{BuyerPartyID: e.partyA, Lines: []orders.LineInput{line(viaKoro, 1), line(direct, 1)}}
			_, qErr := e.svc.QuoteOrder(ctxOf(t, a), a, org("company_a"), in)
			_, pErr := e.svc.CreateOrder(ctx, a, org("company_a"), in)
			for op, err := range map[string]error{"quoteOrder": qErr, "createOrder": pErr} {
				if err == nil {
					t.Fatalf("%s accepted a line nobody can pay", op)
				}
				problemtest.WantProblem(t, err, http.StatusConflict, tc.code)
				if f, c := problemFields(t, err), problemCodes(t, err); !slices.Equal(f, []string{"body.lines[1].offering_id"}) ||
					!slices.Equal(c, []string{tc.code}) {
					t.Errorf("%s names %v %v", op, f, c)
				}
			}
			e.wroteNothing(t, direct)

			e.payees.m[b], e.payees.accounts[b] = payable, account
			vs, err := e.svc.CreateOrder(ctx, a, org("company_a"), in)
			if err != nil || len(vs) != 2 || e.sold(t, direct) != 1 {
				t.Fatalf("payable again, same key: %d orders, %v", len(vs), err)
			}
		})
	}
}

// TestCreateOrder_KoroCollects_PayeeAccountNotNeeded (BE-328): when Koro
// collects the money, the seller's account may be approved later; only an
// inactive payee is refused.
func TestCreateOrder_KoroCollects_PayeeAccountNotNeeded(t *testing.T) {
	t.Parallel()
	for _, model := range []catalog.ModelCode{catalog.ModelA, catalog.ModelB} {
		for _, tc := range unpayable {
			t.Run(string(model)+" "+tc.name, func(t *testing.T) {
				t.Parallel()
				e := newEnv(t)
				off := e.offering(t, nil)
				e.addPolicy(t, catalog.ScopeOffering, &off, func(p *catalog.CommercePolicy) { p.ModelCode = model })
				tc.mut(e, e.payeeA)
				a := actor(t, "company_admin")
				in := orders.CreateInput{BuyerPartyID: e.partyA, Lines: []orders.LineInput{line(off, 1)}}
				_, qErr := e.svc.QuoteOrder(ctxOf(t, a), a, org("company_a"), in)
				_, pErr := e.svc.CreateOrder(ctxOf(t, a), a, org("company_a"), in)
				if tc.code == "catalog.payee_not_active" {
					problemtest.WantProblem(t, qErr, http.StatusConflict, tc.code)
					problemtest.WantProblem(t, pErr, http.StatusConflict, tc.code)
					return
				}
				if qErr != nil || pErr != nil {
					t.Fatalf("quote %v, placement %v", qErr, pErr)
				}
				if e.payees.reads != 0 || len(e.events(domainevent.TopicOrderPlaced)) != 1 {
					t.Fatalf("%d account reads, %d orders placed", e.payees.reads, len(e.events(domainevent.TopicOrderPlaced)))
				}
			})
		}
	}
}

// TestCreateOrder_ModelC_PayeeReadOnce (BE-328): several lines of one payee
// read its account once, and each of them is named when it cannot be paid.
func TestCreateOrder_ModelC_PayeeReadOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	b := e.payees.add("club_b", parties.PayeeActive)
	cart := []orders.LineInput{
		line(e.directOffering(t, "club_a", e.payeeA), 1), line(e.directOffering(t, "club_b", b), 1),
		line(e.directOffering(t, "club_a", e.payeeA), 1),
	}
	if e.quote(t, cart...); e.payees.reads != 2 {
		t.Fatalf("%d account reads for two payees", e.payees.reads)
	}
	delete(e.payees.accounts, e.payeeA)
	a := actor(t, "company_admin")
	_, err := e.svc.CreateOrder(ctxOf(t, a), a, org("company_a"), orders.CreateInput{BuyerPartyID: e.partyA, Lines: cart})
	problemtest.WantProblem(t, err, http.StatusConflict, "parties.no_approved_account")
	if f := problemFields(t, err); !slices.Equal(f, []string{"body.lines[0].offering_id", "body.lines[2].offering_id"}) {
		t.Fatalf("refused lines %v", f)
	}
}
