//go:build integration

package reindex_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/platform/clock"
	"koro/internal/platform/crypto"
	"koro/internal/platform/crypto/reindex"
	"koro/internal/platform/db"
	"koro/internal/platform/testutil"
)

func TestMain(m *testing.M) { os.Exit(testutil.Run(m)) }

type fixture struct {
	d   *db.DB
	env *crypto.Envelope
	clk *clock.Fake
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{d: testutil.NewDB(t), env: envelope(t), clk: clock.NewFake(time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC))}
	if _, err := testutil.OwnerConn(t, f.d).Exec(t.Context(), `
		CREATE TABLE reindex_rows (id uuid PRIMARY KEY, value_enc bytea, value_bidx bytea UNIQUE, value_bidx_key text);
		CREATE TABLE reindex_marks (value_bidx bytea PRIMARY KEY, value_bidx_key text);
		CREATE TABLE reindex_people (id uuid PRIMARY KEY, value text);
		GRANT SELECT, INSERT, UPDATE ON reindex_rows, reindex_marks, reindex_people TO app_rw`); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.d.Pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// row stores v sealed, with its index under the active key of x.
func (f *fixture) row(t *testing.T, x *crypto.Indexer, v string) uuid.UUID {
	t.Helper()
	id := uuid.NewV7()
	sealed, err := f.env.Seal(t.Context(), sealPurpose+id.String(), []byte(v))
	if err != nil {
		t.Fatal(err)
	}
	idx := x.BlindIndex(purpose, []byte(v))
	f.exec(t, `INSERT INTO reindex_rows (id, value_enc, value_bidx, value_bidx_key) VALUES ($1, $2, $3, $4)`, id, sealed, idx.Sum, idx.KeyID)
	return id
}

func (f *fixture) index(t *testing.T, id uuid.UUID) []byte {
	t.Helper()
	var out []byte
	if err := f.d.Pool.QueryRow(t.Context(), `SELECT value_bidx FROM reindex_rows WHERE id = $1`, id).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *fixture) counts(t *testing.T, c reindex.Column, want map[string]int) {
	t.Helper()
	got, err := reindex.Count(t.Context(), f.d.ORM, c)
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("%s by key = %v, %v; want %v", c.Name, got, err, want)
	}
}

func (f *fixture) run(t *testing.T, x *crypto.Indexer, op reindex.Opener, log *slog.Logger, cols ...reindex.Column) (reindex.Result, error) {
	t.Helper()
	j, err := reindex.New(reindex.Deps{ORM: f.d.ORM, Indexer: x, Opener: op, Columns: cols, Clock: f.clk, Log: log,
		BatchSize: 10, Budget: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return j.Run(t.Context())
}

// slowOpener takes a second for a value (so a run hits its 10 s budget after a
// batch) and calls before with the row's purpose.
type slowOpener struct {
	*crypto.Envelope
	clk    *clock.Fake
	before func(purpose string)
	err    error
}

func (s slowOpener) Open(ctx context.Context, purpose string, sealed []byte) ([]byte, error) {
	s.clk.Advance(time.Second)
	if s.before != nil {
		s.before(purpose)
	}
	if s.err != nil {
		return nil, s.err
	}
	return s.Envelope.Open(ctx, purpose, sealed)
}

// TestReindex_SealedValues: the rows with a sealed value move batch by batch,
// a run that ran out of time is taken up by the next one, every row is found by
// the value's indexes at any moment, and changing the active key back moves
// them back.
func TestReindex_SealedValues(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	one, both, back := indexer(t, "", ""), indexer(t, "x2", "", "x2"), indexer(t, "", "", "x2")
	ids := map[string]uuid.UUID{}
	for i := range 25 {
		v := fmt.Sprintf("value-%02d", i)
		ids[v] = f.row(t, one, v)
	}
	f.exec(t, `INSERT INTO reindex_rows (id) VALUES ($1)`, uuid.NewV7()) // no value
	found := func(step string, x *crypto.Indexer) {
		t.Helper()
		for v, id := range ids {
			if !x.BlindIndex(purpose, []byte(v)).Has(f.index(t, id)) {
				t.Fatalf("%s: %s is not found", step, v)
			}
		}
	}

	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, nil))
	slow := slowOpener{Envelope: f.env, clk: f.clk}
	for i, want := range []reindex.Result{{Moved: 10, Left: 15}, {Moved: 10, Left: 5}, {Moved: 5, Complete: true}, {Complete: true}} {
		got, err := f.run(t, both, slow, log, rows)
		if err != nil || got != want {
			t.Fatalf("run %d = %+v, %v; want %+v", i+1, got, err, want)
		}
		found(fmt.Sprintf("after run %d", i+1), both)
	}
	f.counts(t, rows, map[string]int{"x2": 25})
	if strings.Contains(logs.String(), "value-0") {
		t.Error("a value was logged")
	}

	if got, err := f.run(t, back, f.env, log, rows); err != nil || got != (reindex.Result{Moved: 25, Complete: true}) {
		t.Fatalf("back = %+v, %v", got, err)
	}
	f.counts(t, rows, map[string]int{"": 25})
	found("back", one)
}

// TestReindex_LeavesWhatItCannotMove: a value that cannot be opened stays and
// is reported; a row that got another value meanwhile keeps that one's index;
// without the key service nothing moves and the run fails.
func TestReindex_LeavesWhatItCannotMove(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	one, both := indexer(t, "", ""), indexer(t, "x2", "", "x2")
	good, corrupt, changed := f.row(t, one, "good"), f.row(t, one, "corrupt"), f.row(t, one, "changed")
	f.exec(t, `UPDATE reindex_rows SET value_enc = '\x0102' WHERE id = $1`, corrupt)

	down := slowOpener{Envelope: f.env, clk: f.clk, err: crypto.ErrUnavailable}
	if got, err := f.run(t, both, down, slog.New(slog.DiscardHandler), rows); !errors.Is(err, crypto.ErrUnavailable) || got.Moved != 0 {
		t.Fatalf("without the key service = %+v, %v", got, err)
	}
	f.counts(t, rows, map[string]int{"": 3})

	other := one.BlindIndex(purpose, []byte("another value"))
	race := slowOpener{Envelope: f.env, clk: f.clk, before: func(p string) {
		if p == sealPurpose+changed.String() {
			f.exec(t, `UPDATE reindex_rows SET value_bidx = $1 WHERE id = $2`, other.Sum, changed)
		}
	}}
	var logs bytes.Buffer
	got, err := f.run(t, both, race, slog.New(slog.NewJSONHandler(&logs, nil)), rows)
	if err != nil || got != (reindex.Result{Moved: 1, Failed: 1, Left: 2, Complete: true}) {
		t.Fatalf("run = %+v, %v", got, err)
	}
	if !strings.Contains(logs.String(), corrupt.String()) || !strings.Contains(logs.String(), `"alarm":true`) {
		t.Errorf("the row that cannot be opened is not reported: %s", logs.String())
	}
	if !bytes.Equal(f.index(t, good), both.BlindIndex(purpose, []byte("good")).Sum) || !bytes.Equal(f.index(t, changed), other.Sum) {
		t.Error("the good row did not move, or the changed one lost its index")
	}
}

// TestReindex_KnownValues: rows without a value move when another table has it;
// the rest stays under its key and is counted. A value stored under both keys
// is reported, not merged.
func TestReindex_KnownValues(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	one, both := indexer(t, "", ""), indexer(t, "x2", "", "x2")
	mark := func(x *crypto.Indexer, v string) {
		idx := x.BlindIndex(purpose, []byte(v))
		f.exec(t, `INSERT INTO reindex_marks (value_bidx, value_bidx_key) VALUES ($1, $2)`, idx.Sum, idx.KeyID)
	}
	for i := range 25 {
		v := fmt.Sprintf("person-%02d", i)
		f.exec(t, `INSERT INTO reindex_people (id, value) VALUES ($1, $2)`, uuid.NewV7(), v)
		if i%2 == 0 {
			mark(one, v)
		}
	}
	f.exec(t, `INSERT INTO reindex_people (id) VALUES ($1)`, uuid.NewV7()) // an erased person
	mark(one, "nobody-1")
	mark(one, "nobody-2")
	log := slog.New(slog.DiscardHandler)
	if got, err := f.run(t, both, nil, log, marks); err != nil || got != (reindex.Result{Moved: 13, Left: 2, Complete: true}) {
		t.Fatalf("run = %+v, %v", got, err)
	}
	f.counts(t, marks, map[string]int{"": 2, "x2": 13})

	mark(one, "person-00") // a writer that did not know the second key
	if got, err := f.run(t, both, nil, log, marks); err != nil || got != (reindex.Result{Failed: 1, Left: 3, Complete: true}) {
		t.Fatalf("with a value under both keys = %+v, %v", got, err)
	}
}
