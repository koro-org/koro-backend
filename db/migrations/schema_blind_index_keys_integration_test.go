//go:build integration

package migrations_test

import (
	"strings"
	"testing"
	"uuid"

	"koro/internal/platform/db"
	"koro/internal/platform/testutil"
)

// TestSchema_BlindIndexKeyIDs (BE-313, migration 000230): a blind index may
// name its key; a row of the release before names none. The down migration
// refuses while a row names one and keeps the rows otherwise; the up one brings
// the columns back.
func TestSchema_BlindIndexKeyIDs(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	sum := func(b byte) []byte { s := make([]byte, 32); s[0] = b; return s }
	const (
		suppression = `INSERT INTO email_suppressions (email_bidx, email_bidx_key, reason, source) VALUES ($1, $2, 'complaint', 'provider_webhook')`
		party       = `INSERT INTO legal_parties (id, kind, legal_type, title, tckn_enc, tckn_bidx, tckn_bidx_key)
			VALUES ($1, 'payee', 'individual', 'Ali Veli', '\x01', $2, $3)`
		company    = `INSERT INTO legal_parties (id, kind, legal_type, title, tckn_bidx_key) VALUES ($1, 'payee', 'foundation', 'Vakıf', $2)`
		withdrawal = `INSERT INTO ingest_instagram_withdrawals (account_key, account_key_id) VALUES ($1, $2)`
	)
	check := func(t *testing.T, n byte) {
		t.Helper()
		expectOK(t, w.d.Pool, []p1aCase{
			{name: "a suppression that names no key", sql: suppression, args: []any{sum(n), nil}},
			{name: "a suppression that names one", sql: suppression, args: []any{sum(n + 1), "x2"}},
			{name: "a party that names no key", sql: party, args: []any{uuid.NewV7(), sum(n), nil}},
			{name: "a party that names one", sql: party, args: []any{uuid.NewV7(), sum(n + 1), "2027.a_b-c"}},
			{name: "a withdrawal that names no key", sql: withdrawal, args: []any{sum(n), nil}},
			{name: "a withdrawal that names one", sql: withdrawal, args: []any{sum(n + 1), "x2"}},
		})
		expectFail(t, w.d.Pool, []p1aCase{
			{name: "an empty key ID", sql: suppression, args: []any{sum(n + 2), ""}, state: db.CodeCheckViolation,
				constraint: "email_suppressions_email_bidx_key_chk"},
			{name: "a key ID with a space", sql: party, args: []any{uuid.NewV7(), sum(n + 2), "x 2"}, state: db.CodeCheckViolation,
				constraint: "legal_parties_tckn_bidx_key_chk"},
			{name: "a key ID without an index", sql: company, args: []any{uuid.NewV7(), "x2"}, state: db.CodeCheckViolation,
				constraint: "legal_parties_tckn_bidx_key_chk"},
			{name: "a long key ID", sql: withdrawal, args: []any{sum(n + 2), strings.Repeat("x", 65)}, state: db.CodeCheckViolation,
				constraint: "ingest_instagram_withdrawals_account_key_id_chk"},
		})
	}
	check(t, 1)

	for _, table := range []string{"email_suppressions SET email_bidx_key = NULL", "legal_parties SET tckn_bidx_key = NULL",
		"ingest_instagram_withdrawals SET account_key_id = NULL"} {
		// A connection each: the refused migration leaves its transaction open.
		_, err := testutil.OwnerConn(t, w.d).Exec(t.Context(), mustRead(t, "000230_blind_index_key_ids.down.sql"))
		if err == nil || db.SQLState(err) != "23001" {
			t.Fatalf("down with an index of a named key = %v, want restrict_violation", err)
		}
		w.exec(`UPDATE ` + table)
	}
	owner := testutil.OwnerConn(t, w.d)
	if _, err := owner.Exec(t.Context(), mustRead(t, "000230_blind_index_key_ids.down.sql")); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"email_suppressions", "legal_parties", "ingest_instagram_withdrawals"} {
		if n := w.count(`SELECT count(*) FROM ` + table); n != 2 {
			t.Errorf("%d rows in %s after down, want 2", n, table)
		}
	}
	if _, err := owner.Exec(t.Context(), mustRead(t, "000230_blind_index_key_ids.up.sql")); err != nil {
		t.Fatal(err)
	}
	check(t, 10)
}
