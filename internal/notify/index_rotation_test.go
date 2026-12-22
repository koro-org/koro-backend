package notify_test

import (
	"bytes"
	"errors"
	"testing"

	"koro/internal/notify"
	"koro/internal/platform/crypto"
)

// rotatingIndexer is crypto.Indexer under the keys of one step of a rotation
// ("" is the key without an ID, "x2" the one that takes its place).
type rotatingIndexer struct{ x *crypto.Indexer }

func (r *rotatingIndexer) Index(email string) crypto.Index {
	return r.x.BlindIndex("notify.email", []byte(email))
}

func (r *rotatingIndexer) use(t *testing.T, active string, ids ...string) {
	t.Helper()
	keys := make([]crypto.Key, len(ids))
	for i, id := range ids {
		keys[i] = crypto.Key{ID: id, Secret: bytes.Repeat([]byte{byte(1 + len(id))}, crypto.MinMACKeySize)}
	}
	x, err := crypto.NewRotatingIndexer(keys, active)
	if err != nil {
		t.Fatal(err)
	}
	r.x = x
}

// TestSuppression_IndexKeyRotation (BE-313): a suppressed address stays
// suppressed, once, through every step of a change of the blind index key and
// back; a retry that carries an index of the key before is judged by its
// address; what still names the removed key is not found any more, which is
// why `koro keys status` counts it.
func TestSuppression_IndexKeyRotation(t *testing.T) {
	t.Parallel()
	idx := &rotatingIndexer{}
	idx.use(t, "", "")
	w := newWebhookFixture(t, func(d *notify.Deps) { d.Recipients = idx })
	events := 0
	complain := func(email string) {
		t.Helper()
		events++
		b := []byte(`{"type":"email.complained","data":{"email_id":"re_1","to":["` + email + `"]}}`)
		if err := w.svc.ReceiveEmailWebhook(t.Context(), notify.WebhookResend, resendHeaders("msg_r"+string(rune('a'+events)), t0, b), b); err != nil {
			t.Fatal(err)
		}
		w.process(t)
	}
	sends := 0
	send := func(step, email string, want notify.Status) {
		t.Helper()
		sends++
		m := testMessage("rotation-" + string(rune('a'+sends)))
		m.ToEmail = email
		id, err := w.svc.Send(workerCtx(t), m)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if d := mustGet(t, w.store, id); d.Status != want {
			t.Errorf("%s: an e-mail to %s is %s, want %s", step, email, d.Status, want)
		}
	}
	rows := func(step string, want int) []notify.Suppression {
		t.Helper()
		got, err := w.store.ListSuppressions(t.Context(), nil, 10)
		if err != nil || len(got) != want {
			t.Fatalf("%s: %d suppressions, %v; want %d", step, len(got), err, want)
		}
		return got
	}

	const moved, quiet, later = "moved@koro.test", "quiet@koro.test", "later@koro.test"
	complain(moved)
	complain(quiet)
	// The first attempt to write to later fails: its delivery keeps an index of
	// the first key and is retried after the switch.
	retry := testMessage("rotation-retry")
	retry.ToEmail = later
	w.tr.FailWith(errors.New("connection refused"))
	if _, err := w.svc.Send(workerCtx(t), retry); err == nil {
		t.Fatal("the transport did not fail")
	}
	w.tr.FailWith(nil)

	idx.use(t, "", "", "x2")
	send("both keys known", moved, notify.StatusSuppressed)

	idx.use(t, "x2", "", "x2")
	send("switched", moved, notify.StatusSuppressed)
	send("switched", quiet, notify.StatusSuppressed)
	complain(moved)
	complain(later)
	named := map[bool]int{}
	for _, s := range rows("a complaint about a known and a new address", 3) {
		named[s.KeyID != nil]++
	}
	if named[true] != 2 || named[false] != 1 {
		t.Errorf("rows by key = %v, want the two the webhook met under x2", named)
	}
	pad, access := persona(t, "platform_admin"), notify.Access{Reason: "User fixed the mailbox, ticket 99"}
	for _, email := range []string{moved, quiet} {
		if p, err := w.svc.AdminListSuppressions(t.Context(), pad, access, notify.SuppressionQuery{Email: email}); err != nil || len(p.Items) != 1 {
			t.Errorf("the admin looks for %s: %+v, %v", email, p, err)
		}
	}
	id, err := w.svc.Send(workerCtx(t), retry)
	if err != nil {
		t.Fatal(err)
	}
	if d := mustGet(t, w.store, id); d.Status != notify.StatusSuppressed {
		t.Errorf("the retry is %s, want suppressed", d.Status)
	}

	idx.use(t, "", "", "x2")
	for _, email := range []string{moved, quiet, later} {
		send("undone", email, notify.StatusSuppressed)
	}

	idx.use(t, "x2", "x2")
	send("the first key removed", moved, notify.StatusSuppressed)
	send("the first key removed", quiet, notify.StatusSent) // nobody moved it
	if len(w.tr.Sent()) != 1 {
		t.Errorf("%d e-mails went out, want the last one alone", len(w.tr.Sent()))
	}
}
