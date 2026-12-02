//go:build integration

package migrations_test

import (
	"strconv"
	"testing"
	"uuid"

	"koro/internal/platform/db"
	"koro/internal/platform/testutil"
)

// TestSchema_IngestUsage (BE-231, migration 000193): the usage ledger.
//   - a row: a lower-case provider, a known purpose, a model of 1–100
//     characters or none, at least one call, no negative token count or cost
//     (micro-USD, bigint);
//   - source_id and run_id are free (no FK: the ledger outlives the runs);
//   - app_rw reads, inserts and deletes, never updates (append-only);
//   - the down migration drops the table, the up one brings it back.
func TestSchema_IngestUsage(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	const row = `INSERT INTO ingest_usage (occurred_at, provider, purpose, model, source_id, run_id, calls, input_tokens,
		output_tokens, cache_read_tokens, cache_write_tokens, cost_usd_micros) VALUES (now(), $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`
	check := func(t *testing.T) {
		t.Helper()
		expectOK(t, w.d.Pool, []p1aCase{
			{name: "an extraction", sql: row, args: []any{"claude", "extract", "claude-haiku-5-5", uuid.NewV7(), uuid.NewV7(), 1, 12000, 800, 1500, 0, int64(1850)}},
			{name: "a quick import", sql: row, args: []any{"claude", "quick_import", "claude-haiku-5-5", nil, nil, 1, 900, 120, 0, 0, int64(150)}},
			{name: "an Apify run", sql: row, args: []any{"apify", "social", nil, nil, nil, 3, 0, 0, 0, 0, int64(0)}},
			{name: "a large cost", sql: row, args: []any{"claude", "extract", "m", nil, nil, 1, 0, 0, 0, 0, int64(50_000_000_000)}},
		})
		chk := db.CodeCheckViolation
		expectFail(t, w.d.Pool, []p1aCase{
			{name: "an upper-case provider", sql: row, args: []any{"Claude", "extract", nil, nil, nil, 1, 0, 0, 0, 0, int64(0)},
				state: chk, constraint: "ingest_usage_provider_chk"},
			{name: "an unknown purpose", sql: row, args: []any{"claude", "chat", nil, nil, nil, 1, 0, 0, 0, 0, int64(0)},
				state: chk, constraint: "ingest_usage_purpose_chk"},
			{name: "an empty model", sql: row, args: []any{"claude", "extract", "", nil, nil, 1, 0, 0, 0, 0, int64(0)},
				state: chk, constraint: "ingest_usage_model_chk"},
			{name: "no call", sql: row, args: []any{"claude", "extract", nil, nil, nil, 0, 0, 0, 0, 0, int64(0)},
				state: chk, constraint: "ingest_usage_calls_chk"},
			{name: "negative tokens", sql: row, args: []any{"claude", "extract", nil, nil, nil, 1, -1, 0, 0, 0, int64(0)},
				state: chk, constraint: "ingest_usage_input_tokens_chk"},
			{name: "negative cache reads", sql: row, args: []any{"claude", "extract", nil, nil, nil, 1, 0, 0, -1, 0, int64(0)},
				state: chk, constraint: "ingest_usage_cache_read_tokens_chk"},
			{name: "a negative cost", sql: row, args: []any{"claude", "extract", nil, nil, nil, 1, 0, 0, 0, 0, int64(-1)},
				state: chk, constraint: "ingest_usage_cost_chk"},
		})
		for priv, want := range map[string]bool{"SELECT": true, "INSERT": true, "UPDATE": false, "DELETE": true} {
			if got := queryString(t, w.d, `SELECT has_table_privilege('app_rw', 'ingest_usage', $1)::text`, priv); got != strconv.FormatBool(want) {
				t.Errorf("app_rw %s on ingest_usage = %s, want %v", priv, got, want)
			}
		}
	}
	check(t)

	owner := testutil.OwnerConn(t, w.d)
	if _, err := owner.Exec(t.Context(), mustRead(t, "000193_create_ingest_usage.down.sql")); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM information_schema.tables WHERE table_name = 'ingest_usage'`); n != 0 {
		t.Fatal("down kept ingest_usage")
	}
	if _, err := owner.Exec(t.Context(), mustRead(t, "000193_create_ingest_usage.up.sql")); err != nil {
		t.Fatal(err)
	}
	check(t)
}
