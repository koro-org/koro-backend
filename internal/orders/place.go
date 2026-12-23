package orders

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/catalog"
	"koro/internal/entitlements"
	"koro/internal/orgs"
	"koro/internal/parties"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/problem"
)

// Limits of one createOrder request.
const (
	maxLines     = 20   // lines of one request (all models together)
	maxQuantity  = 1000 // units of one line
	maxRefDraws  = 5    // reference codes drawn before giving up (40 random bits each)
	currencyTRY  = "TRY"
	orgKindBuyer = "company"
	grantDays    = 365 // validity of a platform-native right whose template has no valid_days
	maxGrantSpan = 3 * 366 * 24 * time.Hour
)

// CreateOrder implements Service (04 §2.15, §C.2; 01 §6.3 "Sipariş
// verme"): authz (cma S of the buying company), the company's state and
// its verified buyer party (k25), then — in one transaction with the
// Idempotency-Key — the checkout of every offering, the policy in effect,
// the payee, the stock, the server-side amounts, one order per model
// (T-12), the pending rights of platform-native lines and order.placed (O).
// The lines are the buyer's cart (Q-25, BE-131): every line is placed, or
// none, and every refused line is named in the problem (atLine,
// refusedCart; BE-139). checkout,
// cart and orderOf are QuoteOrder's too (BE-136).
func (s *service) CreateOrder(ctx context.Context, a authz.Actor, orgID uuid.UUID, in CreateInput) ([]OrderView, error) {
	org, party, err := s.checkout(ctx, a, authz.OrdersOrderCreate, orgID, in)
	if err != nil {
		return nil, err
	}
	hash, err := idempotency.Hash(struct {
		Op    string
		Org   uuid.UUID
		Party uuid.UUID
		Lines []LineInput
	}{"create_order", org.ID, party.ID, in.Lines})
	if err != nil {
		return nil, err
	}
	ids, _, err := idempotency.Do(ctx, s.d.Idempotency, hash, func(ctx context.Context) ([]uuid.UUID, error) {
		return s.place(ctx, a, org, party, in.Lines)
	})
	if err != nil {
		return nil, err
	}
	out := make([]OrderView, 0, len(ids))
	for _, id := range ids {
		v, err := s.fullView(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// checkout is what createOrder and quoteOrder (act) check before any
// offering is read, in this order: the buying company (404), authz (cma
// S), the company's state and the shape of the body, the billed party
// (k25). quoteOrder refuses a cart exactly as createOrder does.
func (s *service) checkout(ctx context.Context, a authz.Actor, act authz.Action, orgID uuid.UUID, in CreateInput) (orgs.OrgSummary, parties.LegalParty, error) {
	org, err := s.org(ctx, orgID)
	if err != nil {
		return orgs.OrgSummary{}, parties.LegalParty{}, err
	}
	if err := authz.Can(ctx, a, act, authz.OrgResource(org.ID, string(org.Kind), string(org.Status))); err != nil {
		return orgs.OrgSummary{}, parties.LegalParty{}, err
	}
	if err := buyerOrgUsable(org); err != nil {
		return orgs.OrgSummary{}, parties.LegalParty{}, err
	}
	if err := checkCreate(in); err != nil {
		return orgs.OrgSummary{}, parties.LegalParty{}, err
	}
	party, err := s.buyerParty(ctx, org.ID, in.BuyerPartyID)
	if err != nil {
		return orgs.OrgSummary{}, parties.LegalParty{}, err
	}
	return org, party, nil
}

// buyerOrgUsable is 03 §2.3 for the buying company: only an active company
// orders (a pending_review one is not verified yet, a suspended one is
// blocked, a closed one takes nothing).
func buyerOrgUsable(o orgs.OrgSummary) error {
	if o.Kind != orgs.KindCompany {
		return ErrNotFound
	}
	switch o.Status {
	case orgs.StatusActive:
		return nil
	case orgs.StatusPendingReview:
		return orgs.ErrOrgNotVerified
	case orgs.StatusSuspended:
		return orgs.ErrOrgSuspended
	}
	return orgs.ErrInvalidState
}

// checkCreate validates the shape of a createOrder body (huma checks the
// JSON schema; the service checks again for in-process callers).
func checkCreate(in CreateInput) error {
	switch {
	case in.BuyerPartyID == uuid.Nil():
		return problem.Field("body.buyer_party_id", "is required")
	case len(in.Lines) == 0 || len(in.Lines) > maxLines:
		return problem.Field("body.lines", fmt.Sprintf("must have 1-%d lines", maxLines))
	}
	seen := map[uuid.UUID]bool{}
	for i, l := range in.Lines {
		loc := fmt.Sprintf("body.lines[%d]", i)
		switch {
		case l.OfferingID == uuid.Nil():
			return problem.Field(loc+".offering_id", "is required")
		case seen[l.OfferingID]:
			// One line per offering: the per-buyer limit of catalog.Reserve
			// counts the buyer's committed lines, not a second line of the
			// same request.
			return problem.Field(loc+".offering_id", "appears in another line: one line per offering")
		case l.Quantity < 1 || l.Quantity > maxQuantity:
			return problem.Field(loc+".quantity", fmt.Sprintf("must be 1-%d", maxQuantity))
		}
		seen[l.OfferingID] = true
	}
	return nil
}

// buyerParty is 03 k25: the billed party is a verified buyer_company party
// of the buying company (anything else, another company's party included,
// is 422 orders.buyer_party_required).
func (s *service) buyerParty(ctx context.Context, orgID, partyID uuid.UUID) (parties.LegalParty, error) {
	p, err := s.d.Parties.Get(ctx, partyID)
	switch {
	case errors.Is(err, parties.ErrNotFound):
		return parties.LegalParty{}, ErrBuyerPartyRequired
	case err != nil:
		return parties.LegalParty{}, err
	case p.Kind != parties.KindBuyerCompany || p.OrgID == nil || *p.OrgID != orgID || p.Status != parties.StatusVerified:
		return parties.LegalParty{}, ErrBuyerPartyRequired
	}
	return p, nil
}

// snapshotOf is the billed party as it is now (orders.buyer_snapshot).
func snapshotOf(p parties.LegalParty) BuyerSnapshot {
	str := func(v *string) string {
		if v == nil {
			return ""
		}
		return *v
	}
	return BuyerSnapshot{
		Title: p.Title, TaxOffice: str(p.TaxOffice), TaxNo: str(p.TaxNo), Email: str(p.Email),
		Address: SnapshotAddress{Line1: p.Address.Line1, District: p.Address.District, City: p.Address.City,
			PostalCode: p.Address.PostalCode, Country: p.Address.Country},
	}
}

// pricedLine is one request line after checkout and pricing.
type pricedLine struct {
	at     int // the line's index in the request
	in     LineInput
	offer  catalog.CheckoutOffering
	policy catalog.CommercePolicy
	payee  *uuid.UUID
	amount lineAmounts
	grant  *rightTemplate // platform-native lines only
}

// rightTemplate is services.entitlement_template (catalog validates it):
// the right one unit of a platform-native offering grants.
type rightTemplate struct {
	Feature         string `json:"feature"`
	Kind            string `json:"kind"`
	QuantityPerUnit int    `json:"quantity_per_unit"`
	ValidDays       int    `json:"valid_days"`
}

// place runs in the idempotent transaction: it returns the IDs of the
// orders it wrote, in the order of their first line. The stock of every
// line is reserved under each offering's row lock (the per-buyer limit
// reads the buyer's committed lines through BuyerHeld); a refusal of any
// line rolls the whole placement back: no line of the cart stays reserved
// (BE-131), the other lines' reservations included (cart goes on past a
// refused line to name every refusal, BE-139).
func (s *service) place(ctx context.Context, a authz.Actor, org orgs.OrgSummary, party parties.LegalParty, in []LineInput) ([]uuid.UUID, error) {
	now := s.now()
	drafts, err := s.cart(ctx, in, now, func(ctx context.Context, p pricedLine) error {
		return s.d.Offerings.Reserve(ctx, p.offer.ID, p.in.Quantity, org.ID)
	})
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	ids := make([]uuid.UUID, 0, len(drafts))
	for _, d := range drafts {
		id, err := s.writeOrder(ctx, a, org, party, d, now, used)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// orderDraft is one order of a priced cart: the lines of one money model
// and collection method (T-12), in request order, and their totals.
type orderDraft struct {
	model, method string
	lines         []pricedLine
	totals        orderTotals
}

// cart is the one code path of createOrder and quoteOrder (BE-136): every
// line is checked out and priced in request order (priceRequestLine), then
// stock takes or checks each priced line's units in offering ID order
// (lockOrder: the order catalog locks offering rows in), then the lines are
// grouped one order per model in the order of their first line and each
// order is summed (totalsOf). Only stock differs between the two:
// createOrder reserves, quoteOrder reads. A refused line does not stop the
// cart: every line is checked and every refusal is returned at once
// (refusedCart, BE-139), so the buyer fixes the cart in one go; a server
// error stops at once. createOrder's transaction then rolls back whatever
// the other lines reserved.
func (s *service) cart(ctx context.Context, in []LineInput, now time.Time, stock func(context.Context, pricedLine) error) ([]orderDraft, error) {
	priced := make([]pricedLine, 0, len(in))
	var refused []*problem.Error
	refuse := func(i int, err error) error {
		pe, ok := errors.AsType[*problem.Error](atLine(i, err))
		if !ok || !problem.IsClientError(pe) {
			return err
		}
		refused = append(refused, pe)
		return nil
	}
	direct := map[uuid.UUID]error{}
	for i, li := range in {
		p, err := s.priceRequestLine(ctx, i, li, now, direct)
		if err != nil {
			if err := refuse(i, err); err != nil {
				return nil, err
			}
			continue
		}
		priced = append(priced, p)
	}
	for _, k := range lockOrder(len(priced), func(k int) uuid.UUID { return priced[k].offer.ID }) {
		if err := stock(ctx, priced[k]); err != nil {
			if err := refuse(priced[k].at, err); err != nil {
				return nil, err
			}
		}
	}
	if len(refused) > 0 {
		return nil, refusedCart(refused)
	}
	var drafts []*orderDraft
	for _, p := range priced {
		model, method := string(p.policy.ModelCode), string(p.policy.CollectionMethod)
		var d *orderDraft
		for _, x := range drafts {
			if x.model == model && x.method == method {
				d = x
			}
		}
		if d == nil {
			d = &orderDraft{model: model, method: method}
			drafts = append(drafts, d)
		}
		d.lines = append(d.lines, p)
	}
	out := make([]orderDraft, len(drafts))
	for i, d := range drafts {
		amounts := make([]lineAmounts, len(d.lines))
		for j, p := range d.lines {
			amounts[j] = p.amount
		}
		t, err := totalsOf(d.model, amounts)
		if err != nil {
			return nil, err
		}
		d.totals = t
		out[i] = *d
	}
	return out, nil
}

// priceRequestLine checks out one offering and prices its line. direct
// holds the model C payees the cart has already checked (payeeFor).
func (s *service) priceRequestLine(ctx context.Context, i int, li LineInput, now time.Time, direct map[uuid.UUID]error) (pricedLine, error) {
	co, err := s.d.Offerings.ForCheckout(ctx, li.OfferingID)
	switch {
	case errors.Is(err, catalog.ErrNotFound):
		return pricedLine{}, problem.Field(lineLoc(i), "is not an offering")
	case err != nil:
		return pricedLine{}, err
	case co.Currency != currencyTRY:
		return pricedLine{}, fmt.Errorf("orders: offering %s is priced in %q", co.ID, co.Currency)
	}
	pol, err := s.d.Offerings.ResolvePolicy(ctx, co.ID, now)
	if err != nil {
		return pricedLine{}, err // catalog.ErrNoPolicy: 409 catalog.no_commerce_policy (T-10)
	}
	payee, err := s.payeeFor(ctx, co, pol.ModelCode, direct)
	if err != nil {
		return pricedLine{}, err
	}
	if pol.ModelCode == catalog.ModelC && payee == nil {
		return pricedLine{}, problem.Field(lineLoc(i), "model C requires a direct payee; platform products use model A")
	}
	amt, err := priceLine(priceInput{
		Quantity: li.Quantity, UnitPriceAmount: co.UnitPriceAmount, VATRateBP: co.VATRateBP, VATClass: co.VATClass,
		WithholdingNum: co.VATWithholdingNum, WithholdingDen: co.VATWithholdingDen, Policy: pol,
	})
	if err != nil {
		return pricedLine{}, err
	}
	p := pricedLine{at: i, in: li, offer: co, policy: pol, payee: payee, amount: amt}
	if co.FulfillmentType == catalog.FulfillPlatformNative {
		if p.grant, err = templateOf(co); err != nil {
			return pricedLine{}, err
		}
	}
	return p, nil
}

// payeeFor is the payee frozen on a line (01 §6.3: Payees.DefaultFor /
// IsActive): the offering's payee, or the seller's default one; it must
// be active now (409 catalog.payee_not_active). A payee the buyer pays
// directly (model C) must also be payable now, by the rule of the payment
// instructions (directPayee; BE-328), read once per payee of the cart
// (direct); when Koro collects, its account may be approved later. A
// platform offering has no payee.
func (s *service) payeeFor(ctx context.Context, co catalog.CheckoutOffering, model catalog.ModelCode, direct map[uuid.UUID]error) (*uuid.UUID, error) {
	if co.SellerKind == catalog.SellerPlatform {
		return nil, nil
	}
	var id uuid.UUID
	if co.DefaultPayeeID != nil {
		id = *co.DefaultPayeeID
	} else {
		p, found, err := s.d.Payees.DefaultFor(ctx, co.SellerOrgID)
		switch {
		case err != nil:
			return nil, err
		case !found || p.OrgID != co.SellerOrgID:
			return nil, catalog.ErrPayeeNotActive
		}
		id = p.ID
	}
	if model == catalog.ModelC {
		err, checked := direct[id]
		if !checked {
			if _, _, err = s.directPayee(ctx, id); errors.Is(err, parties.ErrNotFound) {
				err = catalog.ErrPayeeNotActive
			}
			direct[id] = err
		}
		if err != nil {
			return nil, err
		}
		return &id, nil
	}
	ok, err := s.d.Payees.IsActive(ctx, id)
	switch {
	case errors.Is(err, parties.ErrNotFound):
		return nil, catalog.ErrPayeeNotActive
	case err != nil:
		return nil, err
	case !ok:
		return nil, catalog.ErrPayeeNotActive
	}
	return &id, nil
}

// templateOf reads the entitlement template of a platform-native offering.
func templateOf(co catalog.CheckoutOffering) (*rightTemplate, error) {
	var t rightTemplate
	if err := json.Unmarshal(co.EntitlementTemplate, &t); err != nil {
		return nil, fmt.Errorf("orders: entitlement template of service %s: %w", co.ServiceID, err)
	}
	f := entitlements.Feature(t.Feature)
	if !f.Valid() || t.QuantityPerUnit < 1 || t.ValidDays < 0 {
		return nil, fmt.Errorf("orders: entitlement template of service %s is not a known right", co.ServiceID)
	}
	return &t, nil
}

// orderOf is the order of a draft with its lines, as placed at now by a
// for org, billed to party: createOrder writes it (with a reference code),
// quoteOrder shows its amounts.
func (s *service) orderOf(a authz.Actor, org orgs.OrgSummary, party parties.LegalParty, d orderDraft, now time.Time) (Order, []Line) {
	o := Order{
		ID: uuid.NewV7(), OrgID: org.ID, OrgKind: orgKindBuyer, PlacedByUserID: a.UserID, BuyerPartyID: party.ID,
		BuyerSnapshot: snapshotOf(party), ModelCode: d.model, CollectionMethod: d.method, Status: StatusAwaitingPayment,
		Currency: currencyTRY, ExpiresAt: now.Add(s.d.Config.PaymentWindow), PlacedAt: now,
	}.withTotals(d.totals)
	lines := make([]Line, len(d.lines))
	for i, p := range d.lines {
		lines[i] = lineOf(o, p, now)
	}
	return o, lines
}

// writeOrder writes one order of one model with its lines, the pending
// rights of its platform-native lines, its audit record and order.placed.
func (s *service) writeOrder(ctx context.Context, a authz.Actor, org orgs.OrgSummary, party parties.LegalParty, d orderDraft,
	now time.Time, used map[string]bool) (uuid.UUID, error) {
	no, err := s.newOrderNo(ctx, used)
	if err != nil {
		return uuid.Nil(), err
	}
	o, lines := s.orderOf(a, org, party, d, now)
	o.OrderNo = no
	if err := s.d.Store.InsertOrder(ctx, o, lines); err != nil {
		return uuid.Nil(), err
	}
	for i, p := range d.lines {
		if p.grant == nil {
			continue
		}
		if err := s.grantPending(ctx, o, lines[i], *p.grant, now); err != nil {
			return uuid.Nil(), err
		}
	}
	if err := s.d.Audit.Log(ctx, orderEvent(a, authz.OrdersOrderCreate, o, "", map[string]any{
		"order_no": o.OrderNo, "model_code": o.ModelCode, "lines": len(lines), "payable_amount": o.PayableAmount,
	})); err != nil {
		return uuid.Nil(), err
	}
	if err := s.emitOutbox(ctx, auditOrder, o.ID, domainevent.OrderPlaced{OrderID: o.ID, OrgID: o.OrgID, ModelCode: o.ModelCode}); err != nil {
		return uuid.Nil(), err
	}
	return o.ID, nil
}

// lineOf builds the frozen line of a priced request line.
func lineOf(o Order, p pricedLine, now time.Time) Line {
	a := p.amount
	status := FulfillPending
	if p.grant != nil {
		status = FulfillNotApplicable
	}
	deliverables := make(Deliverables, len(p.offer.Deliverables))
	for i, d := range p.offer.Deliverables {
		deliverables[i] = Deliverable{Key: d.Key, Label: d.Label}
	}
	return Line{
		ID: uuid.NewV7(), OrderID: o.ID, OrgID: o.OrgID, SellerOrgID: p.offer.SellerOrgID, PayeeID: p.payee,
		OfferingID: p.offer.ID, ServiceID: p.offer.ServiceID, EventID: p.offer.EventID, CommercePolicyID: p.policy.ID,
		TitleSnapshot: p.offer.Title, DeliverablesSnapshot: deliverables, Quantity: p.in.Quantity,
		UnitPriceAmount: p.offer.UnitPriceAmount, NetAmount: a.Net, VATRateBP: a.VATRateBP, VATAmount: a.VAT,
		VATWithholdingNum: a.WithholdingNum, VATWithholdingDen: a.WithholdingDen, VATWithheldAmount: a.VATWithheld,
		GrossAmount: a.Gross, CommissionRateBP: a.CommissionRateBP, CommissionBasis: a.CommissionBasis,
		CommissionPayer: a.CommissionPayer, CommissionAmount: a.Commission, CommissionVATRateBP: a.CommissionVATRateBP,
		CommissionVATAmount: a.CommissionVAT, DisputeWindowDays: p.policy.DisputeWindowDays, PayoutHoldDays: p.policy.PayoutHoldDays,
		BuyerFeeAmount: a.BuyerFee, SellerNetAmount: a.SellerNet, PayableAmount: a.Payable, FulfillmentStatus: status,
	}
}

// grantPending writes the pending right of a platform-native line (01
// §6.3): quantity_per_unit × quantity units (quota) or an access right,
// valid from now for valid_days (365 when the template has none) counted
// from the end of the payment window, so a late payment loses no day; at
// most three years (entitlements' limit).
func (s *service) grantPending(ctx context.Context, o Order, l Line, t rightTemplate, now time.Time) error {
	f := entitlements.Feature(t.Feature)
	days := t.ValidDays
	if days == 0 {
		days = grantDays
	}
	validTo := o.ExpiresAt.AddDate(0, 0, days)
	if validTo.Sub(now) > maxGrantSpan {
		validTo = now.Add(maxGrantSpan)
	}
	src := l.ID
	in := entitlements.GrantInput{
		OrgID: o.OrgID, Feature: f, ValidFrom: now, ValidTo: validTo, Status: entitlements.StatusPending,
		SourceType: entitlements.SourceOrderLine, SourceID: &src,
	}
	if f.Kind() == entitlements.KindQuota {
		q := t.QuantityPerUnit * l.Quantity
		in.Quantity = &q
	}
	if _, err := s.d.Entitlements.Grant(ctx, in); err != nil {
		return fmt.Errorf("orders: pending right of line %s: %w", l.ID, err)
	}
	return nil
}

// newOrderNo draws a reference code that no order (and no other order of
// this request) has.
func (s *service) newOrderNo(ctx context.Context, used map[string]bool) (string, error) {
	for range maxRefDraws {
		no, err := newReference()
		if err != nil {
			return "", err
		}
		if used[no] {
			continue
		}
		taken, err := s.d.Store.OrderNoTaken(ctx, no)
		if err != nil {
			return "", err
		}
		if !taken {
			used[no] = true
			return no, nil
		}
	}
	return "", errors.New("orders: no free reference code after several draws")
}
