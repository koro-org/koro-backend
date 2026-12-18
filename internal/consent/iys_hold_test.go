package consent_test

import (
	"errors"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/consent"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/outbox"
	"koro/internal/platform/queue"
)

// handler returns the module's subscription of topic named name.
func (e *env) handler(t *testing.T, topic, name string) outbox.Subscription {
	t.Helper()
	r := outbox.NewRegistry()
	e.mod.Subscribe(r)
	if err := r.Err(); err != nil {
		t.Fatal(err)
	}
	for _, s := range r.For(topic) {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no subscription %s of %s", name, topic)
	return outbox.Subscription{}
}

// verified hands identity's user.email_verified of userID to
// consent.release_iys twice (at-least-once delivery).
func (e *env) verified(t *testing.T, userID uuid.UUID) {
	t.Helper()
	e.recipients.set(userID, consent.RecipientVerified)
	ev, err := domainevent.New(domainevent.UserEmailVerified{UserID: userID}, "user", userID)
	if err != nil {
		t.Fatal(err)
	}
	sub := e.handler(t, consent.TopicEmailVerified, consent.ReleaseIYSTaskName)
	for range 2 {
		if err := sub.Handle(t.Context(), ev); err != nil {
			t.Fatalf("%s: %v", sub.Name, err)
		}
	}
}

// deliverReleased hands every committed consent.submission_released event to
// consent.submit_released_iys (again on every call: at-least-once).
func (e *env) deliverReleased(t *testing.T) int {
	t.Helper()
	sub := e.handler(t, consent.TopicSubmissionReleased, consent.SubmitReleasedIYSTaskName)
	n := 0
	for _, ev := range e.out.Events() {
		if ev.Topic != domainevent.TopicConsentSubmissionReleased {
			continue
		}
		n++
		if err := sub.Handle(t.Context(), ev); err != nil {
			t.Fatalf("%s: %v", sub.Name, err)
		}
	}
	return n
}

func (e *env) submission(t *testing.T, consentID uuid.UUID) consent.Submission {
	t.Helper()
	sub, err := e.store.SubmissionOf(t.Context(), consentID)
	if err != nil {
		t.Fatalf("submission of %s: %v", consentID, err)
	}
	return sub
}

// TestIYSHold_UnverifiedRecipientIsNotSent (BE-267, T-465): the commercial
// consent of an account whose address nobody proved is recorded as always,
// but its İYS submission is held: neither consent.submit_iys nor
// consent.iys_reconcile sends it, and it counts for no commercial message
// until the address is verified (BE-271).
func TestIYSHold_UnverifiedRecipientIsNotSent(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	text := e.consentText(t, consent.PurposeCommercialEmail, "2026.10.01")
	user := uuid.NewV7()
	e.recipients.set(user, consent.RecipientUnverified)
	id := e.record(t, grant(user, text, consent.ChannelWeb))

	if c := e.latestOf(t, user, consent.PurposeCommercialEmail); c.ID != id || c.Action != consent.Granted {
		t.Fatalf("the ledger did not record the grant: %+v", c)
	}
	if ok, err := e.svc.HasActive(ctx, user, consent.PurposeCommercialEmail, nil); err != nil || ok {
		t.Fatalf("HasActive of an unverified address = %v, %v; want no commercial message yet", ok, err)
	}
	if sub := e.submission(t, id); sub.Status != consent.SubmissionHeld || sub.Attempts != 0 || sub.SentAt != nil {
		t.Fatalf("submission = %+v, want held", sub)
	}
	for _, err := range e.deliverAll(t) {
		if err != nil {
			t.Fatalf("consent.submit_iys of a held submission: %v", err)
		}
	}
	e.clk.Advance(consent.ReconcileGrace + time.Hour)
	if err := e.job(t, consent.ReconcileJobName).Handle(ctx); err != nil {
		t.Fatal(err)
	}
	if sent := e.iys.Sent(); len(sent) != 0 {
		t.Fatalf("İYS got %+v for an unverified address", sent)
	}
	if sub := e.submission(t, id); sub.Status != consent.SubmissionHeld {
		t.Fatalf("submission after the reconciliation = %+v, want still held", sub)
	}
}

// TestIYSHold_VerifiedAddressSendsOnce (BE-267): user.email_verified
// releases the held submission (held → pending and consent.submission_released in
// one transaction) and consent.submit_released_iys delivers it exactly
// once, however often either event arrives; the consent date stays the act's.
func TestIYSHold_VerifiedAddressSendsOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	text := e.consentText(t, consent.PurposeCommercialEmail, "2026.10.01")
	user := uuid.NewV7()
	e.recipients.set(user, consent.RecipientUnverified)
	id := e.record(t, grant(user, text, consent.ChannelWeb))
	c, err := e.store.ConsentByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(2 * time.Hour)

	e.verified(t, user)
	if sub := e.submission(t, id); sub.Status != consent.SubmissionPending {
		t.Fatalf("released submission = %+v, want pending", sub)
	}
	for range 2 {
		if n := e.deliverReleased(t); n != 1 {
			t.Fatalf("%d consent.submission_released events, want 1 (one release per submission)", n)
		}
	}
	sent := e.iys.Sent()
	if len(sent) != 1 || sent[0].ConsentID != id || sent[0].UserID != user || sent[0].Action != consent.Granted ||
		!sent[0].OccurredAt.Equal(c.OccurredAt) {
		t.Fatalf("İYS got %+v, want the grant once with its own date", sent)
	}
	if sub := e.submission(t, id); sub.Status != consent.SubmissionSent || sub.Attempts != 1 {
		t.Fatalf("submission = %+v, want sent after one attempt", sub)
	}

	// Neither consent.submit_iys nor the reconciliation sends it again.
	_ = e.deliverAll(t)
	e.clk.Advance(consent.ReconcileGrace + time.Hour)
	if err := e.job(t, consent.ReconcileJobName).Handle(ctx); err != nil {
		t.Fatal(err)
	}
	if got := len(e.iys.Sent()); got != 1 {
		t.Fatalf("İYS got %d records, want 1", got)
	}
}

// TestIYSHold_ErasedBeforeVerificationIsCancelled (BE-267): an account
// erased before it verified the address (BE-265's cleanup) never reaches
// İYS: consent.iys_reconcile cancels its held submissions, no refusal is
// sent, and the ledger keeps the act (proof).
func TestIYSHold_ErasedBeforeVerificationIsCancelled(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	text := e.consentText(t, consent.PurposeCommercialEmail, "2026.10.01")
	user, waiting := uuid.NewV7(), uuid.NewV7()
	e.recipients.set(user, consent.RecipientUnverified)
	e.recipients.set(waiting, consent.RecipientUnverified)
	id := e.record(t, grant(user, text, consent.ChannelWeb))
	other := e.record(t, grant(waiting, text, consent.ChannelWeb))

	e.recipients.set(user, consent.RecipientGone) // the tombstone
	if err := e.job(t, consent.ReconcileJobName).Handle(ctx); err != nil {
		t.Fatal(err)
	}
	sub := e.submission(t, id)
	if sub.Status != consent.SubmissionCancelled || sub.LastError == nil || !strings.Contains(*sub.LastError, "erased") ||
		sub.SentAt != nil || sub.Attempts != 0 {
		t.Fatalf("submission = %+v, want cancelled", sub)
	}
	if got := e.submission(t, other); got.Status != consent.SubmissionHeld {
		t.Fatalf("submission of an account still waiting = %+v, want held", got)
	}
	if sent := e.iys.Sent(); len(sent) != 0 {
		t.Fatalf("İYS got %+v: nothing was approved, so nothing is withdrawn", sent)
	}
	rows, err := e.store.AllOf(ctx, user)
	if err != nil || len(rows) != 1 || rows[0].Action != consent.Granted {
		t.Fatalf("ledger = %+v, %v; want the grant unchanged", rows, err)
	}
	if n := e.deliverReleased(t); n != 0 {
		t.Fatalf("%d releases of a cancelled submission", n)
	}
}

// TestIYSHold_CancelHeldIYS (BE-267): the cancellation port of identity's
// cleanup cancels exactly the held submissions of the given accounts, in
// the caller's transaction, idempotently; a delivered or pending one is
// not touched.
func TestIYSHold_CancelHeldIYS(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	text := e.consentText(t, consent.PurposeCommercialEmail, "2026.10.01")
	bot, waiting, live := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	e.recipients.set(bot, consent.RecipientUnverified)
	e.recipients.set(waiting, consent.RecipientUnverified)
	grantID := e.record(t, grant(bot, text, consent.ChannelWeb))
	withdrawID := e.record(t, withdraw(bot, consent.PurposeCommercialEmail))
	waitingID := e.record(t, grant(waiting, text, consent.ChannelWeb))
	liveID := e.record(t, grant(live, text, consent.ChannelWeb))

	n, err := e.svc.CancelHeldIYS(ctx, []uuid.UUID{bot, live})
	if err != nil || n != 2 {
		t.Fatalf("CancelHeldIYS = %d, %v; want the bot's 2 held submissions", n, err)
	}
	for _, id := range []uuid.UUID{grantID, withdrawID} {
		if sub := e.submission(t, id); sub.Status != consent.SubmissionCancelled {
			t.Fatalf("bot submission = %+v, want cancelled", sub)
		}
	}
	if sub := e.submission(t, waitingID); sub.Status != consent.SubmissionHeld {
		t.Fatalf("another account's submission = %+v, want held", sub)
	}
	if sub := e.submission(t, liveID); sub.Status != consent.SubmissionPending {
		t.Fatalf("a verified account's submission = %+v, want pending", sub)
	}
	if n, err := e.svc.CancelHeldIYS(ctx, []uuid.UUID{bot}); err != nil || n != 0 {
		t.Fatalf("second CancelHeldIYS = %d, %v; want 0", n, err)
	}
	if n, err := e.svc.CancelHeldIYS(ctx, nil); err != nil || n != 0 {
		t.Fatalf("CancelHeldIYS of nobody = %d, %v", n, err)
	}
}

// TestIYSHold_SupersededBeforeVerification (BE-267): only the latest act of
// a consent chain reaches İYS once the address is verified: an approval
// withdrawn before the verification is cancelled, the withdrawal goes.
func TestIYSHold_SupersededBeforeVerification(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	text := e.consentText(t, consent.PurposeCommercialEmail, "2026.10.01")
	user := uuid.NewV7()
	e.recipients.set(user, consent.RecipientUnverified)
	grantID := e.record(t, grant(user, text, consent.ChannelWeb))
	withdrawID := e.record(t, withdraw(user, consent.PurposeCommercialEmail))

	e.verified(t, user)
	if sub := e.submission(t, grantID); sub.Status != consent.SubmissionCancelled || sub.LastError == nil ||
		!strings.Contains(*sub.LastError, "superseded") {
		t.Fatalf("superseded grant = %+v, want cancelled", sub)
	}
	if n := e.deliverReleased(t); n != 1 {
		t.Fatalf("%d releases, want the withdrawal only", n)
	}
	sent := e.iys.Sent()
	if len(sent) != 1 || sent[0].ConsentID != withdrawID || sent[0].Action != consent.Withdrawn {
		t.Fatalf("İYS got %+v, want the withdrawal only", sent)
	}
}

// TestIYSHold_DeliverHoldsUnverified (BE-267, second line): a pending
// submission whose recipient turns out unverified at delivery is held, not
// sent, and goes once the address is verified.
func TestIYSHold_DeliverHoldsUnverified(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	text := e.consentText(t, consent.PurposeCommercialEmail, "2026.10.01")
	user := uuid.NewV7()
	id := e.record(t, grant(user, text, consent.ChannelWeb))
	if sub := e.submission(t, id); sub.Status != consent.SubmissionPending {
		t.Fatalf("submission of a verified address = %+v, want pending", sub)
	}
	e.recipients.set(user, consent.RecipientUnverified)
	for _, err := range e.deliverAll(t) {
		if err != nil {
			t.Fatalf("consent.submit_iys: %v", err)
		}
	}
	if sub := e.submission(t, id); sub.Status != consent.SubmissionHeld || len(e.iys.Sent()) != 0 {
		t.Fatalf("submission = %+v, sent %d; want held, nothing sent", sub, len(e.iys.Sent()))
	}
	e.verified(t, user)
	e.deliverReleased(t)
	if sent := e.iys.Sent(); len(sent) != 1 || sent[0].ConsentID != id {
		t.Fatalf("İYS got %+v, want the grant once", sent)
	}
}

// TestIYSHold_ReconcileReleasesVerified (BE-267): a held submission whose
// recipient is verified without the event reaching consent (the operator's
// bootstrap, a lost race) is released by consent.iys_reconcile and
// delivered once.
func TestIYSHold_ReconcileReleasesVerified(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	text := e.consentText(t, consent.PurposeCommercialEmail, "2026.10.01")
	user := uuid.NewV7()
	e.recipients.set(user, consent.RecipientUnverified)
	id := e.record(t, grant(user, text, consent.ChannelWeb))
	e.recipients.set(user, consent.RecipientVerified)

	reconcile := e.job(t, consent.ReconcileJobName)
	for range 2 {
		if err := reconcile.Handle(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := e.deliverReleased(t); n != 1 {
		t.Fatalf("%d releases, want 1", n)
	}
	if sent := e.iys.Sent(); len(sent) != 1 || sent[0].ConsentID != id {
		t.Fatalf("İYS got %+v, want the grant once", sent)
	}
}

// TestIYSHold_RecipientsUnavailable (BE-267): without identity's answer
// nothing is released or sent: the release is retried, the hold stays.
// Without the port at all no address counts as verified.
func TestIYSHold_RecipientsUnavailable(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	text := e.consentText(t, consent.PurposeCommercialEmail, "2026.10.01")
	user := uuid.NewV7()
	e.recipients.set(user, consent.RecipientUnverified)
	id := e.record(t, grant(user, text, consent.ChannelWeb))

	down := errors.New("identity: connection refused")
	e.recipients.mu.Lock()
	e.recipients.fail = down
	e.recipients.mu.Unlock()
	ev, err := domainevent.New(domainevent.UserEmailVerified{UserID: user}, "user", user)
	if err != nil {
		t.Fatal(err)
	}
	err = e.handler(t, consent.TopicEmailVerified, consent.ReleaseIYSTaskName).Handle(t.Context(), ev)
	if !errors.Is(err, down) || queue.IsPermanent(err) {
		t.Fatalf("release while identity is down = %v, want a retryable error", err)
	}
	if sub := e.submission(t, id); sub.Status != consent.SubmissionHeld || len(e.iys.Sent()) != 0 {
		t.Fatalf("submission = %+v, want held and nothing sent", sub)
	}

	bare := newEnv(t, func(d *consent.Deps) { d.Recipients = nil })
	text = bare.consentText(t, consent.PurposeCommercialEmail, "2026.10.01")
	id = bare.record(t, grant(uuid.NewV7(), text, consent.ChannelWeb))
	if sub := bare.submission(t, id); sub.Status != consent.SubmissionHeld {
		t.Fatalf("submission without the recipient port = %+v, want held", sub)
	}
}

// TestIYSHold_Subscriptions (BE-267, 01 §6.2): both hold steps run on the
// critical queue, like consent.submit_iys.
func TestIYSHold_Subscriptions(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for topic, name := range map[string]string{
		domainevent.TopicUserEmailVerified:         consent.ReleaseIYSTaskName,
		domainevent.TopicConsentSubmissionReleased: consent.SubmitReleasedIYSTaskName,
	} {
		if sub := e.handler(t, topic, name); sub.Queue != queue.Critical {
			t.Errorf("%s on queue %q, want critical", name, sub.Queue)
		}
	}
}
