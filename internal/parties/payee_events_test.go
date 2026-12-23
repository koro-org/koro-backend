package parties_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"uuid"

	"koro/internal/identity"
	"koro/internal/notify"
	"koro/internal/parties"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/outbox"
	"koro/internal/platform/problem/problemtest"
)

// eventsOf returns the committed events of a topic.
func (e *env) eventsOf(topic string) []domainevent.Envelope {
	var out []domainevent.Envelope
	for _, ev := range e.outbox.Events() {
		if ev.Topic == topic {
			out = append(out, ev)
		}
	}
	return out
}

// TestBankAccountRevoked_Event (BE-323): a revocation writes one
// payee_bank_account.revoked with the account and the payee, never the
// reason or the IBAN; a refused one writes nothing.
func TestBankAccountRevoked_Event(t *testing.T) {
	t.Parallel()
	const reason = "Vakıf hesabın kapandığını bildirdi"
	e := newEnv(t)
	py := e.payee(t, vknC)
	b := e.approved(t, py.Payee.ID, ibanA)
	pad := actor(t, "platform_admin")
	_, err := e.svc.AdminRevokeBankAccount(ctxOf(t, pad), pad, b.Account.ID, reason, identity.ReauthProof{Password: "wrong"})
	problemtest.WantErr(t, err, identity.ErrReauthFailed)
	if n := len(e.eventsOf(domainevent.TopicPayeeBankAccountRevoked)); n != 0 {
		t.Fatalf("a refused revocation wrote %d events", n)
	}
	if _, err := e.svc.AdminRevokeBankAccount(ctxOf(t, pad), pad, b.Account.ID, reason, proof()); err != nil {
		t.Fatal(err)
	}
	_, err = e.svc.AdminRevokeBankAccount(ctxOf(t, pad), pad, b.Account.ID, reason, proof())
	problemtest.WantErr(t, err, parties.ErrInvalidState)
	evs := e.eventsOf(domainevent.TopicPayeeBankAccountRevoked)
	if len(evs) != 1 {
		t.Fatalf("revoked events = %d, want 1", len(evs))
	}
	p, err := domainevent.Decode[domainevent.PayeeBankAccountRevoked](evs[0])
	if err != nil || p.BankAccountID != b.Account.ID || p.PayeeID != py.Payee.ID || evs[0].AggregateID != b.Account.ID {
		t.Fatalf("event = %+v (%+v), %v", evs[0], p, err)
	}
	if raw := string(evs[0].Payload); strings.Contains(raw, reason) || strings.Contains(raw, ibanA) {
		t.Fatalf("the event carries more than IDs: %s", raw)
	}
}

// TestPayeeDeactivated_Event (BE-323): only the end of an active payee
// (suspended or closed) writes payee.deactivated, once per change.
func TestPayeeDeactivated_Event(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	pad := actor(t, "platform_admin")
	ctx := ctxOf(t, pad)
	cur := e.payee(t, vknC)
	patch := func(pt parties.PayeePatch) {
		t.Helper()
		v, err := e.svc.AdminUpdatePayee(ctx, pad, cur.Payee.ID, cur.ETag, pt)
		if err != nil {
			t.Fatal(err)
		}
		cur = v
	}
	want := func(step string, n int) {
		t.Helper()
		evs := e.eventsOf(domainevent.TopicPayeeDeactivated)
		if len(evs) != n {
			t.Fatalf("%s: %d payee.deactivated events, want %d", step, len(evs), n)
		}
		if n == 0 {
			return
		}
		p, err := domainevent.Decode[domainevent.PayeeDeactivated](evs[n-1])
		if err != nil || p.PayeeID != cur.Payee.ID {
			t.Fatalf("%s: event %+v, %v", step, p, err)
		}
	}
	patch(parties.PayeePatch{IsDefault: ptr(false)})
	want("another field", 0)
	patch(parties.PayeePatch{Status: ptr(parties.PayeeSuspended)})
	want("suspended", 1)
	v, err := e.svc.AdminVerifyPayee(ctx, pad, cur.Payee.ID, cur.ETag)
	if err != nil {
		t.Fatal(err)
	}
	cur = v
	want("reactivated", 1)
	patch(parties.PayeePatch{Status: ptr(parties.PayeeSuspended)})
	want("suspended again", 2)
	patch(parties.PayeePatch{Status: ptr(parties.PayeeClosed)})
	want("suspended, then closed", 2)

	cur = e.payee(t, vknD)
	patch(parties.PayeePatch{Status: ptr(parties.PayeeClosed)})
	want("active, then closed", 3)
}

// TestPayeeReactivated_Event (BE-327): only the end of a suspension writes
// payee.reactivated, once per change; the first activation and a refused one
// write nothing.
func TestPayeeReactivated_Event(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	pad := actor(t, "platform_admin")
	ctx := ctxOf(t, pad)
	cur := e.payee(t, vknC)
	if n := len(e.eventsOf(domainevent.TopicPayeeReactivated)); n != 0 {
		t.Fatalf("the first activation wrote %d events", n)
	}
	for want := 1; want <= 2; want++ {
		v, err := e.svc.AdminUpdatePayee(ctx, pad, cur.Payee.ID, cur.ETag, parties.PayeePatch{Status: ptr(parties.PayeeSuspended)})
		if err != nil {
			t.Fatal(err)
		}
		if n := len(e.eventsOf(domainevent.TopicPayeeReactivated)); n != want-1 {
			t.Fatalf("a suspension wrote payee.reactivated: %d events, want %d", n, want-1)
		}
		if cur, err = e.svc.AdminVerifyPayee(ctx, pad, v.Payee.ID, v.ETag); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.AdminVerifyPayee(ctx, pad, cur.Payee.ID, cur.ETag); !errors.Is(err, parties.ErrInvalidState) {
			t.Fatalf("verifying an active payee: %v", err)
		}
		evs := e.eventsOf(domainevent.TopicPayeeReactivated)
		if len(evs) != want {
			t.Fatalf("payee.reactivated events = %d, want %d", len(evs), want)
		}
		p, err := domainevent.Decode[domainevent.PayeeReactivated](evs[want-1])
		if err != nil || p.PayeeID != cur.Payee.ID || evs[want-1].AggregateID != cur.Payee.ID {
			t.Fatalf("event = %+v (%+v), %v", evs[want-1], p, err)
		}
	}
}

// TestRevokedNotice_NamesOpenDirectOrders (BE-323): the finance admins'
// e-mail about a revoked account names the open orders whose buyers pay the
// payee directly; the payee org's admins and the in-app notices do not.
// Without such an order the e-mail says nothing about orders.
func TestRevokedNotice_NamesOpenDirectOrders(t *testing.T) {
	t.Parallel()
	finance := personaIDs("finance_admin", "finance_admin_2")
	tmpls, err := notify.EmbeddedTemplates()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		opt  envOpt
		nos  []string
	}{
		{"two orders", nil, []string{"KR0000000A", "KR0000000B"}},
		{"no order", nil, nil},
		{"not wired", func(d *parties.Deps) { d.OpenDirectOrders = nil }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var asked []uuid.UUID
			opts := []envOpt{func(d *parties.Deps) {
				d.OpenDirectOrders = func(_ context.Context, payee uuid.UUID) ([]string, error) {
					asked = append(asked, payee)
					return tc.nos, nil
				}
			}}
			if tc.opt != nil {
				opts = append(opts, tc.opt)
			}
			e := newEnv(t, opts...)
			py := e.payee(t, vknC)
			b := e.approved(t, py.Payee.ID, ibanA)
			pad := actor(t, "platform_admin")
			if _, err := e.svc.AdminRevokeBankAccount(ctxOf(t, pad), pad, b.Account.ID, "Hesap kapandı", proof()); err != nil {
				t.Fatal(err)
			}
			e.handle(t)
			if tc.opt == nil && !slices.Equal(asked, []uuid.UUID{py.Payee.ID}) {
				t.Fatalf("asked for the orders of %v, want the payee once", asked)
			}
			mails := 0
			for _, m := range e.sender.all() {
				if m.Template != "parties.bank_account_revoked" {
					continue
				}
				if m.Channel == notify.ChannelInApp {
					if len(m.Data) != 2 {
						t.Errorf("in-app data = %v, want the two IDs", m.Data)
					}
					continue
				}
				mails++
				named := slices.Contains(finance, *m.UserID) && len(tc.nos) != 0
				for loc, count := range map[string]string{"tr": "açık siparişler (2): KR0000000A, KR0000000B", "en": "directly (2): KR0000000A, KR0000000B"} {
					r, err := tmpls.Render(m.Template, loc, notify.RenderInput{Data: m.Data})
					if err != nil {
						t.Fatal(err)
					}
					if strings.Contains(r.Text, count) != named || strings.Contains(r.HTML, count) != named {
						t.Errorf("%s e-mail to %s: names the orders %v, want %v:\n%s", loc, m.ToEmail, !named, named, r.Text)
					}
					if !named && strings.Contains(r.Text, "KR0") {
						t.Errorf("%s e-mail to %s names an order:\n%s", loc, m.ToEmail, r.Text)
					}
				}
			}
			if mails != 3 { // two finance admins and the club's admin
				t.Errorf("revocation e-mails = %d, want 3", mails)
			}
		})
	}
}

// TestRevokedNotice_OrderLookupIsRetried (BE-323): when the orders cannot be
// read the notice task fails and sends nothing, so its retry sends the
// complete notice once.
func TestRevokedNotice_OrderLookupIsRetried(t *testing.T) {
	t.Parallel()
	down := errors.New("orders are not readable")
	fail := true
	e := newEnv(t, func(d *parties.Deps) {
		d.OpenDirectOrders = func(context.Context, uuid.UUID) ([]string, error) {
			if fail {
				return nil, down
			}
			return []string{"KR0000000A"}, nil
		}
	})
	b := e.approved(t, e.payee(t, vknC).Payee.ID, ibanA)
	pad := actor(t, "platform_admin")
	if _, err := e.svc.AdminRevokeBankAccount(ctxOf(t, pad), pad, b.Account.ID, "Hesap kapandı", proof()); err != nil {
		t.Fatal(err)
	}
	r := outbox.NewRegistry()
	e.mod.Subscribe(r)
	ev := e.eventsOf(domainevent.TopicPayeeBankAccountRevoked)[0]
	sub := r.For(ev.Topic)[0]
	if err := sub.Handle(t.Context(), ev); !errors.Is(err, down) {
		t.Fatalf("Handle = %v, want the lookup error", err)
	}
	if n := len(recipients(e.sender.all(), "parties.bank_account_revoked", notify.ChannelEmail)); n != 0 {
		t.Fatalf("%d incomplete notices sent", n)
	}
	fail = false
	if err := sub.Handle(t.Context(), ev); err != nil {
		t.Fatal(err)
	}
	if n := len(recipients(e.sender.all(), "parties.bank_account_revoked", notify.ChannelEmail)); n != 3 {
		t.Fatalf("notices after the retry = %d, want 3", n)
	}
}
