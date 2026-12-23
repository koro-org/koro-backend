package orders_test

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"uuid"

	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/catalog"
	"koro/internal/notify"
	"koro/internal/orders"
	"koro/internal/parties"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/outbox"
)

const tmplInvalidAccount = "orders.payee_account_invalid"

// payeeEvent is an event of the parties module about a payee.
func payeeEvent(t *testing.T, p domainevent.Payload, aggregate string, id uuid.UUID) domainevent.Envelope {
	t.Helper()
	env, err := domainevent.New(p, aggregate, id)
	if err != nil {
		t.Fatal(err)
	}
	env.ID = uuid.NewV7() // as the outbox does
	return env
}

func revokedEvent(t *testing.T, payee uuid.UUID) domainevent.Envelope {
	t.Helper()
	acct := uuid.NewV7()
	return payeeEvent(t, domainevent.PayeeBankAccountRevoked{BankAccountID: acct, PayeeID: payee}, "payee_bank_account", acct)
}

func deactivatedEvent(t *testing.T, payee uuid.UUID) domainevent.Envelope {
	t.Helper()
	return payeeEvent(t, domainevent.PayeeDeactivated{PayeeID: payee}, "payee", payee)
}

// receive hands an event to the orders subscriptions of its topic (the
// worker); at least one must exist.
func (e *env) receive(ctx context.Context, t *testing.T, ev domainevent.Envelope) error {
	t.Helper()
	r := outbox.NewRegistry()
	e.mod.Subscribe(r)
	subs := r.For(ev.Topic)
	if len(subs) == 0 {
		t.Fatalf("orders does not consume %s", ev.Topic)
	}
	var errs []error
	for _, s := range subs {
		errs = append(errs, s.Handle(ctx, ev))
	}
	return errors.Join(errs...)
}

// warnings returns the warnings sent on a channel by user.
func (e *env) warnings(ch notify.Channel) map[uuid.UUID][]notify.Message {
	out := map[uuid.UUID][]notify.Message{}
	for _, m := range e.sender.all() {
		if m.Template == tmplInvalidAccount && m.Channel == ch {
			out[*m.UserID] = append(out[*m.UserID], m)
		}
	}
	return out
}

// directOffering is an offering of the club sold under model C to the payee.
func (e *env) directOffering(t *testing.T, club string, payee uuid.UUID) uuid.UUID {
	t.Helper()
	id := e.offering(t, func(o *catalog.Offering) { o.OrgID, o.DefaultPayeeID = org(club), &payee })
	e.addPolicy(t, catalog.ScopeOffering, &id, modelCPolicy)
	return id
}

// placeAs orders one unit of an offering for the company as its admin.
func (e *env) placeAs(t *testing.T, who, company string, offering uuid.UUID) orders.Order {
	t.Helper()
	a := actor(t, who)
	vs, err := e.svc.CreateOrder(ctxOf(t, a), a, org(company), orders.CreateInput{
		BuyerPartyID: e.parties.add(buyerParty(company, parties.StatusVerified)), Lines: []orders.LineInput{line(offering, 1)}})
	if err != nil {
		t.Fatalf("CreateOrder(%s): %v", who, err)
	}
	return vs[0].Order
}

// TestPayeeAccountInvalid_WarnsBuyerAdmins (BE-323): the revocation of a
// payee's account and the suspension or closure of the payee tell every
// administrator of a company that still pays the payee directly, once,
// naming all of its open orders. Nobody else is told: not a recruiter, not
// the seller, not a company whose order is closed or paid to another payee.
func TestPayeeAccountInvalid_WarnsBuyerAdmins(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		event func(t *testing.T, e *env) domainevent.Envelope
	}{
		{"account revoked", func(t *testing.T, e *env) domainevent.Envelope { return revokedEvent(t, e.payeeA) }},
		{"payee suspended", func(t *testing.T, e *env) domainevent.Envelope {
			e.payees.set(e.payeeA, parties.PayeeSuspended)
			return deactivatedEvent(t, e.payeeA)
		}},
		{"payee closed", func(t *testing.T, e *env) domainevent.Envelope {
			e.payees.set(e.payeeA, parties.PayeeClosed)
			return deactivatedEvent(t, e.payeeA)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			payeeB := e.payees.add("club_b", parties.PayeeActive)
			offA, offB := e.directOffering(t, "club_a", e.payeeA), e.directOffering(t, "club_b", payeeB)
			first := e.place(t, line(offA, 1), line(offB, 1))[0].Order // both payees: a mixed order counts
			second := e.placeAs(t, "company_owner_a", "company_a", offA)
			otherPayee := e.placeAs(t, "company_admin", "company_a", offB)
			modelA := e.placeAs(t, "company_admin", "company_a", e.offering(t, nil))
			cancelled := e.placeAs(t, "other_company_member", "company_b", offA)
			other := actor(t, "other_company_member")
			if _, err := e.svc.CancelOrder(ctxOf(t, other), other, cancelled.ID, "not needed"); err != nil {
				t.Fatal(err)
			}

			ev := tc.event(t, e)
			for range 2 { // the outbox delivers at least once
				if err := e.receive(t.Context(), t, ev); err != nil {
					t.Fatal(err)
				}
			}
			mails, inApp := e.warnings(notify.ChannelEmail), e.warnings(notify.ChannelInApp)
			if len(mails) != 2 || len(inApp) != 2 {
				t.Fatalf("warned %d people by e-mail and %d in-app, want the two administrators of the company", len(mails), len(inApp))
			}
			for _, name := range []string{"company_admin", "company_owner_a"} {
				u := authztest.ID(name)
				if len(mails[u]) != 1 || len(inApp[u]) != 1 {
					t.Fatalf("%s: %d e-mails, %d in-app, want one each", name, len(mails[u]), len(inApp[u]))
				}
				m, n := mails[u][0], inApp[u][0]
				if m.Data["reference_codes"] != first.OrderNo+", "+second.OrderNo || m.Data["seller_name"] != "Org club_a" ||
					m.Data["name"] != name || len(m.Data) != 3 || m.ToEmail != name+"@koro.test" || *m.SourceOrgID != org("company_a") {
					t.Errorf("%s e-mail = %+v", name, m)
				}
				for _, no := range []string{otherPayee.OrderNo, modelA.OrderNo, cancelled.OrderNo} {
					if strings.Contains(m.Data["reference_codes"].(string), no) {
						t.Errorf("%s: order %s is not affected", name, no)
					}
				}
				if n.LinkPath != notify.OrgOrderLink(first.OrgID, first.ID) || len(n.Data) != 1 || n.Data["order_id"] != first.ID.String() {
					t.Errorf("%s in-app = %+v", name, n)
				}
			}
			// Money and orders are untouched.
			for _, o := range []orders.Order{first, second} {
				if got := e.order(t, o.ID); got.Status != orders.StatusAwaitingPayment || !got.ExpiresAt.Equal(o.ExpiresAt) || got.PaidAmount != 0 {
					t.Errorf("order %s changed: %+v", o.OrderNo, got)
				}
			}
			// A later event is a new warning.
			if err := e.receive(t.Context(), t, revokedEvent(t, e.payeeA)); err != nil {
				t.Fatal(err)
			}
			if n := len(e.warnings(notify.ChannelEmail)[authztest.ID("company_admin")]); n != 2 {
				t.Errorf("warnings after a second event = %d, want 2", n)
			}
		})
	}
}

// companyBAdmin makes one more user an administrator of company_b.
type companyBAdmin struct {
	orders.Orgs
	user uuid.UUID
}

func (o companyBAdmin) ActiveMemberIDs(ctx context.Context, orgID uuid.UUID) ([]uuid.UUID, error) {
	ids, err := o.Orgs.ActiveMemberIDs(ctx, orgID)
	if err == nil && orgID == org("company_b") {
		ids = append(ids, o.user)
	}
	return ids, err
}

func (o companyBAdmin) HasRole(ctx context.Context, orgID, userID uuid.UUID, roles ...authz.MemberRole) (bool, error) {
	if orgID == org("company_b") && userID == o.user {
		return slices.Contains(roles, authz.MemberCompanyAdmin), nil
	}
	return o.Orgs.HasRole(ctx, orgID, userID, roles...)
}

// TestPayeeAccountInvalid_OneNoticePerPerson (BE-323): someone who
// administers two buying companies gets one notice with the orders of both;
// the other company's own administrator sees only its order.
func TestPayeeAccountInvalid_OneNoticePerPerson(t *testing.T) {
	t.Parallel()
	both := authztest.ID("company_admin")
	e := newEnv(t, func(d *orders.Deps) { d.Orgs = companyBAdmin{Orgs: d.Orgs, user: both} })
	off := e.directOffering(t, "club_a", e.payeeA)
	a := e.placeAs(t, "company_admin", "company_a", off)
	b := e.placeAs(t, "other_company_member", "company_b", off)
	if err := e.receive(t.Context(), t, revokedEvent(t, e.payeeA)); err != nil {
		t.Fatal(err)
	}
	mails := e.warnings(notify.ChannelEmail)
	if got := mails[both]; len(got) != 1 || got[0].Data["reference_codes"] != a.OrderNo+", "+b.OrderNo {
		t.Errorf("administrator of both companies: %+v", got)
	}
	if got := mails[authztest.ID("other_company_member")]; len(got) != 1 || got[0].Data["reference_codes"] != b.OrderNo {
		t.Errorf("administrator of company_b: %+v", got)
	}
	if n := len(e.warnings(notify.ChannelInApp)[both]); n != 1 {
		t.Errorf("in-app notices = %d, want 1", n)
	}
}

// TestPayeeAccountInvalid_NothingToWarn (BE-323): a payee that is active
// again when the task runs, and a payee nobody has to pay directly.
func TestPayeeAccountInvalid_NothingToWarn(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.placeAs(t, "company_admin", "company_a", e.directOffering(t, "club_a", e.payeeA))
	if err := e.receive(t.Context(), t, deactivatedEvent(t, e.payeeA)); err != nil { // still active: reactivated since
		t.Fatal(err)
	}
	idle := e.payees.add("club_b", parties.PayeeSuspended)
	for _, ev := range []domainevent.Envelope{revokedEvent(t, idle), deactivatedEvent(t, idle)} {
		if err := e.receive(t.Context(), t, ev); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(e.warnings(notify.ChannelEmail)) + len(e.warnings(notify.ChannelInApp)); n != 0 {
		t.Fatalf("%d people warned, want none", n)
	}
}

// onceFailing fails the first message to user u.
type onceFailing struct {
	next orders.Sender
	u    uuid.UUID
	mu   sync.Mutex
	done bool
}

func (f *onceFailing) Send(ctx context.Context, m notify.Message) (uuid.UUID, error) {
	f.mu.Lock()
	fail := !f.done && *m.UserID == f.u
	f.done = f.done || fail
	f.mu.Unlock()
	if fail {
		return uuid.Nil(), errors.New("transport down")
	}
	return f.next.Send(ctx, m)
}

// TestPayeeAccountInvalid_RetryCompletes (BE-323): a delivery failure to
// one administrator does not hold back the others, and the retried task
// sends only what is missing.
func TestPayeeAccountInvalid_RetryCompletes(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(d *orders.Deps) { d.Sender = &onceFailing{next: d.Sender, u: authztest.ID("company_admin")} })
	e.placeAs(t, "company_admin", "company_a", e.directOffering(t, "club_a", e.payeeA))
	ev := revokedEvent(t, e.payeeA)
	if err := e.receive(t.Context(), t, ev); err == nil {
		t.Fatal("a failed delivery is not retried")
	}
	if n := len(e.warnings(notify.ChannelEmail)[authztest.ID("company_owner_a")]); n != 1 {
		t.Fatalf("the other administrator got %d e-mails, want 1", n)
	}
	if err := e.receive(t.Context(), t, ev); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"company_admin", "company_owner_a"} {
		for _, ch := range []notify.Channel{notify.ChannelEmail, notify.ChannelInApp} {
			if n := len(e.warnings(ch)[authztest.ID(name)]); n != 1 {
				t.Errorf("%s got %d on %s, want 1", name, n, ch)
			}
		}
	}
}

// TestPayeeAccountInvalid_Templates (BE-323): the notice cannot be switched
// off, warns in both languages, names the orders and the seller, and holds
// no account number.
func TestPayeeAccountInvalid_Templates(t *testing.T) {
	t.Parallel()
	tpl, err := notify.EmbeddedTemplates()
	if err != nil {
		t.Fatal(err)
	}
	meta, ok := tpl.Meta(tmplInvalidAccount)
	if !ok || meta.Category != notify.CategoryTransactional || meta.Preference != notify.PrefSecurity ||
		!meta.Supports(notify.ChannelEmail) || !meta.Supports(notify.ChannelInApp) {
		t.Fatalf("meta = %+v, %v", meta, ok)
	}
	iban := regexp.MustCompile(`TR\d{2}`)
	data := map[string]any{"name": "Ada", "seller_name": "Örnek Kulüp", "reference_codes": "KR0000000A, KR0000000B"}
	for loc, warn := range map[string][2]string{
		"tr": {"o hesaba havale yapma", "Bu hesaba havale yapma"},
		"en": {"do not transfer to that account", "Do not transfer to it"},
	} {
		r, err := tpl.Render(tmplInvalidAccount, loc, notify.RenderInput{Data: data})
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{warn[0], "KR0000000A, KR0000000B", "Örnek Kulüp"} {
			if !strings.Contains(r.Text, s) || !strings.Contains(r.HTML, s) {
				t.Errorf("%s e-mail misses %q:\n%s", loc, s, r.Text)
			}
		}
		n, ok := tpl.Notice(tmplInvalidAccount, loc)
		if !ok || !strings.Contains(n.Body, warn[1]) {
			t.Errorf("%s notice = %+v", loc, n)
		}
		if iban.MatchString(r.Subject + r.Text + r.HTML + n.Title + n.Body) {
			t.Errorf("%s texts carry an account number", loc)
		}
	}
}
