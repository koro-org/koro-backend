package audit_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/platform/clock"
	"koro/internal/platform/db"
	"koro/internal/platform/db/dbtest"
	"koro/internal/platform/idempotency"
	"koro/internal/platform/obs"
	"koro/internal/platform/problem"
)

// provenEnv runs an R operation's write over a proof whose check answers
// over, both ways: Proven.WithTx and DoProven with an Idempotency-Key.
type provenEnv struct {
	tx   dbtest.SpyTx
	keys *idempotency.MemStore
	log  *txLogger
	ran  []int // the transaction of every check (negative) and write
	over []error
}

// txLogger keeps the transaction every record was written in (0: none).
type txLogger struct {
	recordingLogger
	txs []int
}

func (l *txLogger) Log(ctx context.Context, e audit.Event) error {
	l.txs = append(l.txs, dbtest.TxOf(ctx))
	return l.recordingLogger.Log(ctx, e)
}

func newProvenEnv() *provenEnv { return &provenEnv{keys: idempotency.NewMemStore(), log: &txLogger{}} }

// check answers the next of e.over (nil once they ran out).
func (e *provenEnv) check(ctx context.Context) error {
	e.ran = append(e.ran, -dbtest.TxOf(ctx))
	if len(e.over) == 0 {
		return nil
	}
	err := e.over[0]
	e.over = e.over[1:]
	return err
}

func (e *provenEnv) write(ctx context.Context) error {
	e.ran = append(e.ran, dbtest.TxOf(ctx))
	return nil
}

// proof is the accepted proof of the payout approval by a finance admin.
func (e *provenEnv) proof() audit.Proven {
	a := finance()
	return audit.NewProven(a.UserID, "totp", e.check).DeniedAs(e.log, obs.Discard(), approval().By(a))
}

func finance() authz.Actor {
	fin, _ := authztest.Get("finance_admin")
	return fin.Actor
}

// approval is the denied record of the payout approval, without its actor.
func approval() audit.Event {
	return audit.Event{Action: "ledger.payout.approve", ResourceType: "payout"}
}

// ways are the two ways to write with a proof.
var ways = map[string]func(ctx context.Context, e *provenEnv, p audit.Proven) error{
	"WithTx": func(ctx context.Context, e *provenEnv, p audit.Proven) error { return p.WithTx(ctx, &e.tx, e.write) },
	"DoProven": func(ctx context.Context, e *provenEnv, p audit.Proven) error {
		hash, err := idempotency.Hash("approve")
		if err != nil {
			return err
		}
		k := idempotency.New(idempotency.Deps{Tx: &e.tx, Store: e.keys, Clock: clock.Real(), Log: obs.Discard()})
		ctx = idempotency.WithKey(ctx, idempotency.Key{Scope: "fin:POST payouts", Value: "approve-1", Status: 200})
		out, _, err := audit.DoProven(ctx, p, k, hash, func(ctx context.Context) (string, error) { return "approved", e.write(ctx) })
		if err == nil && out != "approved" {
			err = errors.New("answer " + out)
		}
		return err
	},
}

// TestProven_ChecksFirstInTheWritingTransaction (BE-277): the proof is
// checked in the transaction that writes, before the write, and leaves no
// record of its own. A replay of the Idempotency-Key writes nothing and asks
// for no check.
func TestProven_ChecksFirstInTheWritingTransaction(t *testing.T) {
	t.Parallel()
	for name, write := range ways {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newProvenEnv()
			p := e.proof()
			if p.Kind() != "totp" {
				t.Fatalf("Kind = %q", p.Kind())
			}
			if err := write(t.Context(), e, p); err != nil {
				t.Fatal(err)
			}
			if len(e.ran) != 2 || e.ran[0] != -1 || e.ran[1] != 1 || len(e.log.rows) != 0 {
				t.Fatalf("ran %v with %d records, want the check, then the write, in transaction 1", e.ran, len(e.log.rows))
			}
			if name != "DoProven" {
				return
			}
			e.over = []error{problem.ErrForbidden}
			if err := write(t.Context(), e, p); err != nil || len(e.ran) != 2 || len(e.log.rows) != 0 {
				t.Fatalf("replay: %v, ran %v, %d records", err, e.ran, len(e.log.rows))
			}
		})
	}
}

// TestProven_OverBeforeTheWrite (BE-277): a proof that is over writes
// nothing and answers the refusal of a refused proof, whose one denied record
// is written after the transaction rolled back, also when the client has hung
// up (BE-276); the Idempotency-Key is not consumed. An error of the check
// without a verdict, and the 401 of an ended session (BE-322), leave no record.
func TestProven_OverBeforeTheWrite(t *testing.T) {
	t.Parallel()
	changed := problem.ErrForbidden.Wrap(errors.New("fake reauth: the account changed"))
	for name, write := range ways {
		for _, tc := range []struct {
			name    string
			err     error
			records int
		}{
			{"account changed", changed, 1},
			{"account locked out", problem.ErrRateLimited, 1},
			{"session ended", problem.ErrUnauthenticated, 0},
			{"store down", errors.New("driver: bad connection"), 0},
			{"request over", context.DeadlineExceeded, 0},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				e := newProvenEnv()
				e.over = []error{tc.err}
				ctx, hangUp := context.WithCancel(t.Context())
				p := e.proof()
				hangUp()
				if err := write(ctx, e, p); !errors.Is(err, tc.err) {
					t.Fatalf("err = %v, want %v", err, tc.err)
				}
				if len(e.ran) != 1 {
					t.Fatalf("ran %v: the write ran after the refusal", e.ran)
				}
				if len(e.log.rows) != tc.records {
					t.Fatalf("%d records, want %d: %+v", len(e.log.rows), tc.records, e.log.rows)
				}
				for i, r := range e.log.rows {
					if r.Outcome != audit.Denied || r.Reason != audit.ReasonReauthFailed || r.Action != "ledger.payout.approve" || r.ActorUserID == nil {
						t.Fatalf("record = %+v", r)
					}
					if e.log.txs[i] != 0 {
						t.Fatal("the denied record was written in the transaction that rolled back")
					}
				}
				if err := write(t.Context(), e, p); err != nil || len(e.ran) != 3 {
					t.Fatalf("the next request with the same key: %v, ran %v", err, e.ran)
				}
			})
		}
	}
}

// TestProven_RetriedTransactionChecksAgain: every attempt of a serializable
// transaction checks the proof; one that is over on the second attempt is
// recorded once, and one whose first attempt failed for another reason is
// not.
func TestProven_RetriedTransactionChecksAgain(t *testing.T) {
	t.Parallel()
	serialization := errors.New("40001")
	twice := db.TxFunc(func(ctx context.Context, fn func(context.Context) error) error {
		var tx dbtest.SpyTx
		if err := tx.WithTx(ctx, fn); !errors.Is(err, serialization) {
			return err
		}
		return tx.WithTx(ctx, fn)
	})
	for _, tc := range []struct {
		name    string
		over    []error
		want    error
		records int
	}{
		{"over on the second attempt", []error{nil, problem.ErrForbidden}, problem.ErrForbidden, 1},
		{"conflict in the check, then good", []error{serialization, nil}, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newProvenEnv()
			e.over = tc.over
			writes := 0
			err := e.proof().WithTx(t.Context(), twice, func(context.Context) error {
				writes++
				if writes == 1 && tc.want != nil {
					return serialization
				}
				return nil
			})
			if !errors.Is(err, tc.want) || writes != 1 || len(e.log.rows) != tc.records {
				t.Fatalf("err = %v after %d writes, %d records; want %v, 1, %d", err, writes, len(e.log.rows), tc.want, tc.records)
			}
		})
	}
}

// TestProven_OfAnotherAccount: a proof stands for the account it was accepted
// for. An operation of another actor, or of none, writes nothing and is
// refused like one with a refused proof: 403 and one denied record that names
// who tried, logged at ERROR since only a programming error gets there.
func TestProven_OfAnotherAccount(t *testing.T) {
	t.Parallel()
	for name, write := range ways {
		for what, denied := range map[string]audit.Event{
			"another actor": approval().By(finance()),
			"no actor":      approval(),
		} {
			t.Run(name+"/"+what, func(t *testing.T) {
				t.Parallel()
				e, logs := newProvenEnv(), &bytes.Buffer{}
				p := audit.NewProven(uuid.NewV7(), "password", e.check).
					DeniedAs(e.log, obs.NewLogger(logs, obs.LoggerOptions{Level: slog.LevelDebug}), denied)
				err := write(t.Context(), e, p)
				if !errors.Is(err, problem.ErrForbidden) || len(e.ran) != 0 {
					t.Fatalf("err = %v, ran %v; want 403 and nothing", err, e.ran)
				}
				if len(e.log.rows) != 1 || e.log.rows[0].Outcome != audit.Denied || e.log.rows[0].ActorUserID != denied.ActorUserID {
					t.Fatalf("records = %+v, want the operation's one denied record", e.log.rows)
				}
				if !strings.Contains(logs.String(), `"level":"ERROR","msg":"re-authentication proof of another account refused"`) {
					t.Fatalf("logs = %s", logs)
				}
				if err := write(t.Context(), e, e.proof()); err != nil {
					t.Fatalf("the actor's own proof with the same key: %v", err)
				}
			})
		}
	}
}

// TestProven_FailsClosed: without an accepted proof, or with one that names
// no denied record, nothing is written, nor inside an outer transaction (the
// denied record would roll back with it). NoProof writes unchecked.
func TestProven_FailsClosed(t *testing.T) {
	t.Parallel()
	for name, write := range ways {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newProvenEnv()
			for what, p := range map[string]audit.Proven{"no proof": {}, "no denied record": audit.NewProven(finance().UserID, "password", e.check),
				"no check": audit.Proven{}.DeniedAs(e.log, obs.Discard(), approval().By(finance()))} {
				if err := write(t.Context(), e, p); err == nil || problem.IsClientError(err) {
					t.Errorf("%s: err = %v, want a server fault", what, err)
				}
			}
			if err := (db.NopTx{}).WithTx(t.Context(), func(ctx context.Context) error { return write(ctx, e, e.proof()) }); err == nil {
				t.Error("a proof was accepted inside an outer transaction")
			}
			if len(e.ran) != 0 || len(e.log.rows) != 0 {
				t.Fatalf("ran %v, %d records", e.ran, len(e.log.rows))
			}
			if err := write(t.Context(), e, audit.NoProof()); err != nil || len(e.ran) != 1 || e.ran[0] != 1 || audit.NoProof().Kind() != "" {
				t.Fatalf("NoProof: %v, ran %v", err, e.ran)
			}
		})
	}
}
