//go:build integration

package migrations_test

import (
	"testing"
	"uuid"

	"koro/internal/platform/db"
	"koro/internal/platform/testutil"
)

// TestSchema_IngestInstagram (BE-226, migration 000219): a connected Instagram
// account is a social source with the account's ID, beside its public page; its
// connection has a token while it is active and none once it ended; a club and an
// account have one active connection each. A withdrawn account is a digest, a
// deletion request under way has its account and a finished one does not, and the
// retention of both is seeded. The down migration drops the connections with their
// tokens and sources, and leaves the public page paused.
func TestSchema_IngestInstagram(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	owner := testutil.OwnerConn(t, w.d)
	uni, _ := w.university()
	club, other := w.club(uni), w.club(uni)
	const source = `INSERT INTO ingest_sources (id, kind, adapter, url, host, label, university_id, club_org_id,
		interval_seconds, enabled, paused_reason, handle, platform_account_id)
		VALUES ($1, $2, $3, $4, 'instagram.com', 'Hesap', $5, $6, 21600, false, $7, $8, $9)`
	name := "kulup_" + w.n()
	const account, account2 = "17841400000000001", "17841400000000002"
	public, first, second := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	url := func(host, n string) string { return "https://" + host + "/" + n + "/" }
	expectOK(t, w.d.Pool, []p1aCase{
		{name: "the public page", sql: source, args: []any{public, "social", "instagram_public", url("www.instagram.com", name), uni, club,
			"connected", name, nil}},
		{name: "the connected account", sql: source, args: []any{first, "social", "instagram_graph", url("instagram.com", name), uni, club,
			nil, name, account}},
		{name: "another club's", sql: source, args: []any{second, "social", "instagram_graph", url("instagram.com", name+"2"), uni, other,
			"disconnected", name + "2", account2}},
	})
	chk := db.CodeCheckViolation
	expectFail(t, w.d.Pool, []p1aCase{
		{name: "an events source", sql: source, args: []any{uuid.NewV7(), "events", "instagram_graph", url("instagram.com", "a"+name), uni,
			club, nil, nil, nil}, state: chk, constraint: "ingest_sources_instagram_graph_chk"},
		{name: "without the account's ID", sql: source, args: []any{uuid.NewV7(), "social", "instagram_graph", url("instagram.com", "b"+name),
			uni, club, nil, "b" + name, nil}, state: chk, constraint: "ingest_sources_instagram_graph_chk"},
		{name: "an unknown pause", sql: source, args: []any{uuid.NewV7(), "social", "instagram_public", url("www.instagram.com", "c"+name),
			uni, club, "broken", "c" + name, nil}, state: chk, constraint: "ingest_sources_paused_reason_chk"},
	})

	const connection = `INSERT INTO ingest_instagram_connections (source_id, club_org_id, account_id, scoped_id, username, status,
		ended_reason, access_token_enc, token_expires_at, token_renewed_at, connected_at, ended_at)
		VALUES ($1, $2, $3, '26000000000000001', $4, $5, $6, $7, now() + $8::interval, now() + $9::interval, now(), now() + $10::interval)`
	day, sealed := "1 day", []byte{1, 2, 3}
	active := func(src, club uuid.UUID, account string) []any {
		return []any{src, club, account, name, "active", nil, sealed, day, day, nil}
	}
	expectOK(t, w.d.Pool, []p1aCase{{name: "active", sql: connection, args: active(first, club, account)}})
	expectFail(t, w.d.Pool, []p1aCase{
		{name: "the club's second", sql: connection, args: active(second, club, account2), state: db.CodeUniqueViolation,
			constraint: "ingest_instagram_connections_club_uq"},
		{name: "the account's second", sql: connection, args: active(second, other, account), state: db.CodeUniqueViolation,
			constraint: "ingest_instagram_connections_account_uq"},
		{name: "active without a token", sql: connection, args: []any{second, other, account2, name, "active", nil, nil, day, day, nil},
			state: chk, constraint: "ingest_instagram_connections_active_chk"},
		{name: "active without an expiry", sql: connection, args: []any{second, other, account2, name, "active", nil, sealed, nil, day, nil},
			state: chk, constraint: "ingest_instagram_connections_active_chk"},
		{name: "active but ended", sql: connection, args: []any{second, other, account2, name, "active", nil, sealed, day, day, day},
			state: chk, constraint: "ingest_instagram_connections_active_chk"},
		{name: "ended with its token", sql: connection, args: []any{second, other, account2, name, "ended", "refused", sealed, nil, nil, day},
			state: chk, constraint: "ingest_instagram_connections_ended_chk"},
		{name: "ended without a reason", sql: connection, args: []any{second, other, account2, name, "ended", nil, nil, nil, nil, day},
			state: chk, constraint: "ingest_instagram_connections_ended_chk"},
		{name: "ended without a time", sql: connection, args: []any{second, other, account2, name, "ended", "refused", nil, nil, nil, nil},
			state: chk, constraint: "ingest_instagram_connections_ended_chk"},
		{name: "ended but idle", sql: `UPDATE ingest_instagram_connections SET status = 'ended', ended_reason = 'idle', ended_at = now(),
			access_token_enc = NULL, token_expires_at = NULL, token_renewed_at = NULL, idle_since = now() WHERE source_id = $1`,
			args: []any{first}, state: chk, constraint: "ingest_instagram_connections_ended_chk"},
		{name: "an unknown reason", sql: connection, args: []any{second, other, account2, name, "ended", "bored", nil, nil, nil, day},
			state: chk, constraint: "ingest_instagram_connections_ended_reason_chk"},
		{name: "an ID that is text", sql: connection, args: active(second, other, "x1"), state: chk,
			constraint: "ingest_instagram_connections_account_id_chk"},
		{name: "a state that is no hash", sql: `INSERT INTO ingest_instagram_states (state_hash, expires_at) VALUES ($1, now())`,
			args: []any{[]byte("raw")}, state: chk, constraint: "ingest_instagram_states_state_hash_chk"},
	})
	const deletion = `INSERT INTO ingest_instagram_deletions (code, account_id, signed_at, received_at, done_at)
		VALUES ($1, $2, now(), now(), now() + $3::interval)`
	expectFail(t, w.d.Pool, []p1aCase{
		{name: "a name as a digest", sql: `INSERT INTO ingest_instagram_withdrawals (account_key) VALUES ($1)`, args: []any{[]byte(name)},
			state: chk, constraint: "ingest_instagram_withdrawals_account_key_chk"},
		{name: "a deletion under way without its account", sql: deletion, args: []any{"2123456789abcdef0123456789abcdef", nil, nil},
			state: chk, constraint: "ingest_instagram_deletions_pending_chk"},
		{name: "a deletion done that keeps the account", sql: deletion, args: []any{"3123456789abcdef0123456789abcdef", account, day},
			state: chk, constraint: "ingest_instagram_deletions_done_chk"},
		{name: "a code that is none", sql: deletion, args: []any{"kod", account, nil}, state: chk,
			constraint: "ingest_instagram_deletions_code_chk"},
	})
	if n := w.count(`SELECT count(*) FROM retention_policies WHERE code = 'instagram_connection' AND retention = interval '200 days' AND enabled`); n != 1 {
		t.Errorf("retention policy rows = %d", n)
	}
	expectOK(t, w.d.Pool, []p1aCase{
		{name: "ended", sql: connection, args: []any{second, other, account2, name, "ended", "refused", nil, nil, nil, day}},
		{name: "moved to another club", sql: `UPDATE ingest_instagram_connections SET ended_reason = 'moved', ended_at = now()
			WHERE source_id = $1`, args: []any{second}},
		{name: "not read for a while", sql: `UPDATE ingest_instagram_connections SET idle_since = now() WHERE source_id = $1`,
			args: []any{first}},
		{name: "a withdrawn account", sql: `INSERT INTO ingest_instagram_withdrawals (account_key, final) VALUES ($1, true)`,
			args: []any{bytes32(w.n())}},
		{name: "a deletion under way", sql: deletion, args: []any{"0123456789abcdef0123456789abcdef", account, nil}},
		{name: "a deletion done", sql: deletion, args: []any{"1123456789abcdef0123456789abcdef", nil, day}},
		{name: "a state", sql: `INSERT INTO ingest_instagram_states (state_hash, expires_at) VALUES ($1, now())`, args: []any{bytes32(w.n())}},
	})

	if _, err := owner.Exec(t.Context(), mustRead(t, "000219_ingest_instagram_connections.down.sql")); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM ingest_sources WHERE adapter = 'instagram_graph'`); n != 0 {
		t.Fatalf("connected sources after down = %d", n)
	}
	if n := w.count(`SELECT count(*) FROM ingest_sources WHERE handle = '` + name + `' AND paused_reason = 'admin' AND NOT enabled`); n != 1 {
		t.Fatalf("the public page after down = %d, want it paused", n)
	}
	if _, err := owner.Exec(t.Context(), mustRead(t, "000219_ingest_instagram_connections.up.sql")); err != nil {
		t.Fatal(err)
	}
	expectOK(t, w.d.Pool, []p1aCase{{name: "connected after up", sql: source, args: []any{uuid.NewV7(), "social", "instagram_graph",
		url("instagram.com", name), uni, club, nil, name, account}}})
}
