package main

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/identity"
	"koro/internal/notify"
	"koro/internal/orders"
	"koro/internal/orgs"
	"koro/internal/parties"
	"koro/internal/platform/httpx"
	"koro/internal/platform/outbox"
	"koro/internal/platform/queue"
	"koro/internal/platform/token"
)

// payeeNoticeIBAN is the approved account of the payee (a shared test
// vector of platform/iban; never a real account).
const payeeNoticeIBAN = "TR330006100519786457841326"

// payeeNoticeEnv is the wired application with a payee of club_a, its
// approved bank account and the people the notices may reach.
type payeeNoticeEnv struct {
	c              *container
	payee, account uuid.UUID
}

func newPayeeNoticeEnv(t *testing.T) *payeeNoticeEnv {
	t.Helper()
	c := newTestContainer(t)
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	now := c.infra.clock.Now().UTC().Truncate(time.Microsecond)
	for _, name := range []string{"platform_admin", "finance_admin", "finance_admin_2", "club_admin", "company_admin", "company_owner_a",
		"company_member", "other_company_member"} {
		email := matrixEmail(name)
		if err := c.identity.store.InsertUser(ctx, identity.User{ID: authztest.ID(name), Status: identity.StatusActive, Email: email,
			EmailNormalized: email, EmailVerifiedAt: &now, PasswordHash: testPasswordHash(), FirstName: "Ayla", LastName: name,
			Persona: identity.PersonaPlatform, Locale: identity.LocaleTR, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	staff, _ := authztest.Get("platform_admin")
	if err := insertMatrixSession(ctx, c.identity.store, staff.Actor.SessionID, staff.User(), token.Hash(staff.Token), now); err != nil {
		t.Fatal(err)
	}
	for name, role := range map[string]authz.PlatformRole{"platform_admin": authz.PlatformAdmin, "finance_admin": authz.PlatformFinanceAdmin,
		"finance_admin_2": authz.PlatformFinanceAdmin} {
		if err := c.identity.store.InsertRoleAssignment(ctx, identity.RoleAssignment{ID: uuid.NewV7(), UserID: authztest.ID(name), Role: role,
			Reason: "bootstrap", Status: identity.RoleActive, RequestedAt: now, GrantedAt: &now}); err != nil {
			t.Fatal(err)
		}
	}
	for name, kind := range map[string]orgs.Kind{"club_a": orgs.KindClub, "company_a": orgs.KindCompany, "company_b": orgs.KindCompany} {
		if _, ok, err := c.orgs.store.InsertOrg(ctx, orgs.Org{ID: authztest.ID(name), Kind: kind, Name: "Kurum " + name,
			Slug: strings.ReplaceAll(name, "_", "-"), Status: orgs.StatusActive, VerifiedAt: &now}); err != nil || !ok {
			t.Fatalf("org %s: %v %v", name, ok, err)
		}
	}
	for _, m := range []struct {
		org, user string
		role      authz.MemberRole
	}{
		{"club_a", "club_admin", authz.MemberClubAdmin}, {"company_a", "company_admin", authz.MemberCompanyAdmin},
		{"company_a", "company_owner_a", authz.MemberCompanyOwner}, {"company_a", "company_member", authz.MemberRecruiter},
		{"company_b", "other_company_member", authz.MemberCompanyAdmin},
	} {
		if _, err := c.orgs.store.InsertMember(ctx, orgs.Membership{ID: uuid.NewV7(), OrgID: authztest.ID(m.org), UserID: authztest.ID(m.user),
			Role: m.role, Status: orgs.MemberActive, Source: orgs.SourceJoinRequest, JoinedAt: &now}); err != nil {
			t.Fatal(err)
		}
	}

	e := &payeeNoticeEnv{c: c, payee: uuid.NewV7(), account: uuid.NewV7()}
	store := c.parties.store.(*parties.MemStore)
	if err := store.SeedAt(now, func() error {
		party := parties.LegalParty{ID: uuid.NewV7(), Kind: parties.KindPayee, LegalType: parties.LegalFoundation, Title: "Bildirim Vakfı",
			VATStatus: parties.VATUnknown, Status: parties.StatusPendingVerification}
		if _, err := store.InsertParty(ctx, party); err != nil {
			return err
		}
		store.LinkPayee(e.payee, authztest.ID("club_a"), party.ID, "active")
		b, err := store.InsertBankAccount(ctx, parties.BankAccount{ID: e.account, PayeeID: e.payee, OrgID: authztest.ID("club_a"),
			IBAN: payeeNoticeIBAN, HolderName: "Bildirim Vakfı", EvidenceFileID: uuid.NewV7(), Status: parties.AccountPendingApproval,
			SubmittedBy: authztest.ID("finance_admin_2"), SubmittedByAdmin: true})
		if err != nil {
			return err
		}
		by := authztest.ID("platform_admin")
		b.Status, b.ApprovedBy, b.ApprovedAt = parties.AccountApproved, &by, &now
		_, err = store.TransitionBankAccount(ctx, b, parties.AccountPendingApproval)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return e
}

// order stores an unpaid model C order of the company to the payee.
func (e *payeeNoticeEnv) order(t *testing.T, company, placer string, payee uuid.UUID, no string, mut func(*orders.Order)) orders.Order {
	t.Helper()
	now := e.c.infra.clock.Now().UTC().Truncate(time.Microsecond)
	o := orders.Order{ID: uuid.NewV7(), OrderNo: no, OrgID: authztest.ID(company), OrgKind: "company", PlacedByUserID: authztest.ID(placer),
		BuyerPartyID: uuid.NewV7(), BuyerSnapshot: orders.BuyerSnapshot{Title: "Alıcı A.Ş.", TaxNo: "1234567890"}, ModelCode: orders.ModelC,
		CollectionMethod: orders.CollectDirectToPayee, Status: orders.StatusAwaitingPayment, Currency: "TRY", SubtotalAmount: 1_000_000,
		VATAmount: 200_000, BuyerFeeAmount: 120_000, TotalAmount: 1_320_000, PayableAmount: 1_320_000, KoroCollectAmount: 120_000,
		DirectToPayeeAmount: 1_200_000, ExpiresAt: now.Add(orders.DefaultPaymentWindow), PlacedAt: now}
	if mut != nil {
		mut(&o)
	}
	l := orders.Line{ID: uuid.NewV7(), OrderID: o.ID, OrgID: o.OrgID, SellerOrgID: authztest.ID("club_a"), PayeeID: &payee, OfferingID: uuid.NewV7(),
		ServiceID: uuid.NewV7(), CommercePolicyID: uuid.NewV7(), TitleSnapshot: "Stant paketi", Quantity: 1, UnitPriceAmount: 1_000_000,
		NetAmount: 1_000_000, VATRateBP: 2000, VATAmount: 200_000, GrossAmount: 1_200_000, CommissionRateBP: 1000,
		CommissionBasis: "net_excl_vat", CommissionPayer: "buyer", CommissionAmount: 100_000, CommissionVATRateBP: 2000,
		CommissionVATAmount: 20_000, DisputeWindowDays: 7, SellerNetAmount: 1_200_000, BuyerFeeAmount: 120_000, PayableAmount: 1_320_000,
		FulfillmentStatus: orders.FulfillPending}
	if err := e.c.orders.built.InsertOrder(t.Context(), o, []orders.Line{l}); err != nil {
		t.Fatal(err)
	}
	return o
}

// work relays the outbox to the queue and runs every queued task (the ones
// of an earlier call too) through the worker's handlers.
func (e *payeeNoticeEnv) work(t *testing.T) {
	t.Helper()
	if _, err := e.c.infra.outbox.NewRelay(outbox.RelayConfig{}).Once(workerContext(t)); err != nil {
		t.Fatal(err)
	}
	handlers := map[string]func(context.Context, []byte) error{}
	for _, s := range e.c.infra.subs.All() {
		handlers[s.Name] = s.HandleTask
	}
	for _, task := range e.c.infra.jobs.Tasks() {
		handlers[task.Name] = task.Handle
	}
	for _, x := range e.c.infra.queue.(*queue.Mem).Tasks() {
		h, ok := handlers[x.Type]
		if !ok {
			t.Fatalf("no handler of task %s", x.Type)
		}
		if err := h(workerContext(t), x.Payload); err != nil {
			t.Fatalf("%s: %v", x.Type, err)
		}
	}
}

// mails returns the e-mails by recipient persona.
func (e *payeeNoticeEnv) mails() map[string][]notify.Email {
	out := map[string][]notify.Email{}
	for _, m := range e.c.notify.transport.(*notify.MemTransport).Sent() {
		name, _, _ := strings.Cut(m.To, "@")
		out[name] = append(out[name], m)
	}
	return out
}

// inApp returns the kinds of the in-app notices of a persona.
func (e *payeeNoticeEnv) inApp(t *testing.T, name string) []string {
	t.Helper()
	rows, err := e.c.notify.store.ListInApp(t.Context(), authztest.ID(name), false, nil, 50)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		out = append(out, r.Kind)
	}
	return out
}

func payeeNoticeStaff(t *testing.T) (context.Context, authz.Actor) {
	t.Helper()
	p, _ := authztest.Get("platform_admin")
	return authz.WithActor(t.Context(), p.Actor), p.Actor
}

// TestWire_InvalidPayeeAccountReachesBuyers (BE-323) runs the whole path
// through the wired services and the worker's handlers: the account of a
// payee is revoked, or the payee suspended, and the administrators of the
// companies with an open direct order to it get one notice each naming
// their orders; the finance admins' revocation notice names them too.
func TestWire_InvalidPayeeAccountReachesBuyers(t *testing.T) {
	t.Parallel()
	const reason = "Vakıf hesabın kapandığını bildirdi"
	for _, tc := range []struct {
		name string
		act  func(t *testing.T, e *payeeNoticeEnv)
		// finance: the finance admins' and the club's own notice of the act ("" none).
		finance string
	}{
		{"account revoked", func(t *testing.T, e *payeeNoticeEnv) {
			ctx, a := payeeNoticeStaff(t)
			if _, err := e.c.parties.svc.AdminRevokeBankAccount(ctx, a, e.account, reason,
				identity.ReauthProof{Password: matrixReauthPassword}); err != nil {
				t.Fatal(err)
			}
		}, "parties.bank_account_revoked"},
		{"payee suspended", func(t *testing.T, e *payeeNoticeEnv) {
			ctx, a := payeeNoticeStaff(t)
			py, err := e.c.parties.payees.Get(ctx, e.payee)
			if err != nil {
				t.Fatal(err)
			}
			st := parties.PayeeSuspended
			if _, err := e.c.parties.svc.AdminUpdatePayee(ctx, a, e.payee, httpx.ETag(py.UpdatedAt), parties.PayeePatch{Status: &st}); err != nil {
				t.Fatal(err)
			}
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newPayeeNoticeEnv(t)
			o1 := e.order(t, "company_a", "company_admin", e.payee, "KR0000000A", nil)
			o2 := e.order(t, "company_a", "company_member", e.payee, "KR0000000B", nil)
			other := e.order(t, "company_a", "company_admin", uuid.NewV7(), "KR0000000C", nil)
			closed := e.order(t, "company_b", "other_company_member", e.payee, "KR0000000D", func(o *orders.Order) { o.Status = orders.StatusExpired })
			tc.act(t, e)
			e.work(t)
			e.work(t) // the same tasks again: no second notice

			mails := e.mails()
			for _, name := range []string{"company_admin", "company_owner_a"} {
				got := mails[name]
				if len(got) != 1 {
					t.Errorf("%s got %d e-mails, want one", name, len(got))
					continue
				}
				body := got[0].Subject + got[0].Text + got[0].HTML
				if !strings.Contains(got[0].Text, o1.OrderNo) || !strings.Contains(got[0].Text, o2.OrderNo) {
					t.Errorf("%s: the e-mail misses an order:\n%s", name, got[0].Text)
				}
				for _, s := range []string{other.OrderNo, closed.OrderNo, payeeNoticeIBAN, "TR33", reason} {
					if strings.Contains(body, s) {
						t.Errorf("%s: the e-mail carries %q:\n%s", name, s, got[0].Text)
					}
				}
				if kinds := e.inApp(t, name); len(kinds) != 1 {
					t.Errorf("%s in-app notices = %v, want one", name, kinds)
				}
			}
			for _, name := range []string{"company_member", "other_company_member"} {
				if len(mails[name]) != 0 || len(e.inApp(t, name)) != 0 {
					t.Errorf("%s got a notice: %d e-mails, in-app %v", name, len(mails[name]), e.inApp(t, name))
				}
			}
			for _, name := range []string{"finance_admin", "finance_admin_2", "club_admin"} {
				if tc.finance == "" {
					if len(mails[name]) != 0 || len(e.inApp(t, name)) != 0 {
						t.Errorf("%s got a notice of a suspension", name)
					}
					continue
				}
				if kinds := e.inApp(t, name); !slices.Equal(kinds, []string{tc.finance}) || len(mails[name]) != 1 {
					t.Errorf("%s: in-app %v, %d e-mails", name, kinds, len(mails[name]))
					continue
				}
				text := mails[name][0].Text
				named := strings.Contains(text, o1.OrderNo) && strings.Contains(text, o2.OrderNo)
				if want := name != "club_admin"; named != want || strings.Contains(text, closed.OrderNo) || strings.Contains(text, other.OrderNo) {
					t.Errorf("%s: names the open orders %v, want %v:\n%s", name, named, want, text)
				}
			}
		})
	}
}
