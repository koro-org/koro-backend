package consent_test

import (
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/consent"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/httpx"
	"koro/internal/platform/problem/problemtest"
)

// withdrawUnproven runs WithdrawUnproven and checks how many it withdrew.
func (e *env) withdrawUnproven(t *testing.T, user uuid.UUID, want int) {
	t.Helper()
	n, err := e.svc.WithdrawUnproven(t.Context(), user)
	if err != nil || n != want {
		t.Fatalf("WithdrawUnproven = %d, %v; want %d", n, err, want)
	}
}

// TestWithdrawUnproven_EndsTheConsentsWithoutIYS (BE-269, T-469): every
// consent of the registration is followed by a withdrawal of channel
// system whose record names the grant and the reason; the grants stay. İYS
// hears nothing: the approval that waited for the address is cancelled,
// the withdrawal's own submission is written cancelled, and the verified
// address releases neither. A consent the owner gives later is a new act
// that goes to İYS as always.
func TestWithdrawUnproven_EndsTheConsentsWithoutIYS(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	email := e.consentText(t, consent.PurposeCommercialEmail, "2026.10.01")
	profile := e.consentText(t, consent.PurposeDiscoveryProfile, "2026.10.01")
	user, other := uuid.NewV7(), uuid.NewV7()
	e.recipients.set(user, consent.RecipientUnverified)
	e.recipients.set(other, consent.RecipientUnverified)
	grantID := e.record(t, grant(user, email, consent.ChannelWeb))
	e.record(t, grant(user, profile, consent.ChannelWeb))
	otherID := e.record(t, grant(other, email, consent.ChannelWeb))

	// The request that opens the account is not the withdrawal's: its
	// network and client stay out of the ledger.
	ctx = httpx.WithUserAgent(httpx.WithClientIP(ctx, "203.0.113.9"), "Koro/1.0")
	if n, err := e.svc.WithdrawUnproven(ctx, user); err != nil || n != 2 {
		t.Fatalf("WithdrawUnproven = %d, %v; want 2", n, err)
	}
	for _, p := range []consent.Purpose{consent.PurposeCommercialEmail, consent.PurposeDiscoveryProfile} {
		if c := e.latestOf(t, user, p); c.Action != consent.Withdrawn || c.Channel != consent.ChannelSystem || c.NoticeVersionID != nil || c.IP != "" || c.UserAgent != "" {
			t.Fatalf("%s = %+v, want withdrawn by the system, without the request's network and client", p, c)
		}
		if ok, err := e.svc.HasActive(ctx, user, p, nil); err != nil || ok {
			t.Fatalf("%s still in force: %v, %v", p, ok, err)
		}
	}
	rows, err := e.store.AllOf(ctx, user)
	if err != nil || len(rows) != 4 || rows[0].ID != grantID || rows[0].Action != consent.Granted {
		t.Fatalf("ledger = %+v, %v; want the grants and a withdrawal each", rows, err)
	}
	withdrawal := e.latestOf(t, user, consent.PurposeCommercialEmail)
	var record *audit.Event
	for _, ev := range e.audit.of(string(authz.ConsentRecordCreate)) {
		if *ev.ResourceID == withdrawal.ID {
			record = &ev
		}
	}
	if record == nil || record.SystemJob != consent.WithdrawUnprovenJob || record.Metadata["withdrawal_reason"] != "unproven_registration" ||
		record.Metadata["grant_consent_id"] != grantID.String() || record.Metadata[audit.MetaSubjectUserID] != user.String() {
		t.Fatalf("record of the withdrawal = %+v", record)
	}
	for what, id := range map[string]uuid.UUID{"approval": grantID, "withdrawal": withdrawal.ID} {
		sub := e.submission(t, id)
		if sub.Status != consent.SubmissionCancelled || sub.LastError == nil || !strings.Contains(*sub.LastError, "BE-269") || sub.Attempts != 0 {
			t.Fatalf("submission of the %s = %+v, want cancelled with the reason", what, sub)
		}
	}

	// The address is verified and the worker runs: nothing is sent.
	e.verified(t, user)
	for _, err := range e.deliverAll(t) {
		if err != nil {
			t.Fatalf("consent.submit_iys of a cancelled submission: %v", err)
		}
	}
	e.clk.Advance(consent.ReconcileGrace + time.Hour)
	if err := e.job(t, consent.ReconcileJobName).Handle(ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.deliverReleased(t); n != 0 || len(e.iys.Sent()) != 0 {
		t.Fatalf("%d releases, İYS got %+v; want nothing", n, e.iys.Sent())
	}
	if sub := e.submission(t, otherID); sub.Status != consent.SubmissionHeld {
		t.Fatalf("another account's submission = %+v, want held", sub)
	}

	// Again: nothing left to withdraw. The owner's own grant goes to İYS.
	e.withdrawUnproven(t, user, 0)
	own := e.record(t, grant(user, email, consent.ChannelWeb))
	_ = e.deliverAll(t)
	if sent := e.iys.Sent(); len(sent) != 1 || sent[0].ConsentID != own || sent[0].Action != consent.Granted {
		t.Fatalf("İYS got %+v, want the owner's approval alone", sent)
	}
}

// TestWithdrawUnproven_RefusalOnlyWhereOwed (BE-269): an approval that may
// have reached İYS (sent, or on its way) is followed by a refusal there;
// one that never did is not.
func TestWithdrawUnproven_RefusalOnlyWhereOwed(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		sent bool
		want int // refusals İYS gets
	}{"sent": {true, 1}, "on its way": {false, 1}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			text := e.consentText(t, consent.PurposeCommercialEmail, "2026.10.01")
			user := uuid.NewV7() // the address counts as verified
			e.record(t, grant(user, text, consent.ChannelWeb))
			if c.sent {
				_ = e.deliverAll(t)
			}
			e.withdrawUnproven(t, user, 1)
			if sub := e.submission(t, e.latestOf(t, user, consent.PurposeCommercialEmail).ID); sub.Status != consent.SubmissionPending {
				t.Fatalf("submission of the withdrawal = %+v, want pending", sub)
			}
			_ = e.deliverAll(t)
			refusals := 0
			for _, r := range e.iys.Sent() {
				if r.Action == consent.Withdrawn {
					refusals++
				}
			}
			if refusals != c.want {
				t.Fatalf("İYS got %d refusals, want %d (%+v)", refusals, c.want, e.iys.Sent())
			}
		})
	}
}

// TestWithdrawUnproven_EventsAndChannel (BE-269): every withdrawal is
// announced like any other (consent.recorded: the consumers of the purpose
// act on it); the channel never grants.
func TestWithdrawUnproven_EventsAndChannel(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	text := e.consentText(t, consent.PurposeCommercialEmail, "2026.10.01")
	user := uuid.NewV7()
	e.recipients.set(user, consent.RecipientUnverified)
	e.record(t, grant(user, text, consent.ChannelWeb))
	e.withdrawUnproven(t, user, 1)
	evs := e.out.Events()
	p, err := domainevent.Decode[domainevent.ConsentRecorded](evs[len(evs)-1])
	if err != nil || p.UserID != user || p.Action != string(consent.Withdrawn) {
		t.Fatalf("last event = %+v, %v; want the withdrawal", p, err)
	}
	_, err = e.svc.Record(t.Context(), grant(user, text, consent.ChannelSystem))
	problemtest.WantErr(t, err, consent.ErrChannelNotAllowed)
	if _, err := e.svc.WithdrawUnproven(t.Context(), uuid.Nil()); err == nil {
		t.Fatal("the consents of nobody were withdrawn")
	}
}

// TestWithdrawUnproven_LateGrantNeedsNoRenewal (BE-269, BE-271): the owner
// takes the account over after İYS's time to register the registration's
// approval passed. The approval had lapsed, but it was not the owner's to
// renew: once withdrawn, listMyConsents asks for nothing, it counts for no
// commercial message and İYS gets no refusal. A grant of the owner counts.
func TestWithdrawUnproven_LateGrantNeedsNoRenewal(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	text := e.consentText(t, consent.PurposeCommercialEmail, "2026.10.01")
	user := actor(t, "student").UserID
	e.recipients.set(user, consent.RecipientUnverified)
	e.record(t, grant(user, text, consent.ChannelWeb))
	e.clk.Advance(6 * 24 * time.Hour)
	if got := e.renewals(t, "student"); len(got) != 1 {
		t.Fatalf("renewals before the owner change = %v, want the lapsed approval", got)
	}
	e.withdrawUnproven(t, user, 1)
	e.verified(t, user)
	_, _ = e.deliverAll(t), e.deliverReleased(t)
	if got := e.renewals(t, "student"); len(got) != 0 || e.commercial(t, user) || len(e.iys.Sent()) != 0 {
		t.Fatalf("after the withdrawal: renewals %v, İYS got %+v; want nothing", got, e.iys.Sent())
	}
	e.clk.Advance(time.Minute)
	e.record(t, grant(user, text, consent.ChannelWeb))
	if got := e.renewals(t, "student"); len(got) != 0 || !e.commercial(t, user) {
		t.Fatalf("the owner's own grant: renewals %v, counts %v", got, e.commercial(t, user))
	}
}
