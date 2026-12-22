//go:build integration

package main

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"
	"uuid"

	"koro/internal/ingest"
	"koro/internal/parties"
	"koro/internal/platform/clock"
	"koro/internal/platform/config"
	"koro/internal/platform/crypto/reindex"
	"koro/internal/platform/obs"
	"koro/internal/platform/testutil"
)

// TestKeys_StatusAndReindex (BE-313) runs a change of the blind index key over
// the real tables: crypto.reindex moves the national ID by its sealed column
// and the suppressed address by the account that has it, the withdrawn Instagram
// account nobody lists stays, and `koro keys status` shows both.
func TestKeys_StatusAndReindex(t *testing.T) {
	t.Parallel()
	d := testutil.NewDB(t)
	environ := seedEnviron(t, d)
	second := make([]byte, 32)
	if _, err := rand.Read(second); err != nil {
		t.Fatal(err)
	}
	cfg := config.Crypto{BlindIndexKey: config.NewSecret(environ["CRYPTO_BLIND_INDEX_KEY"])}
	one, err := sharedIndexer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	environ["CRYPTO_BLIND_INDEX_KEYS"] = "x2:" + base64.StdEncoding.EncodeToString(second)
	environ["CRYPTO_BLIND_INDEX_ACTIVE"] = "x2"
	cfg.BlindIndexKeys, cfg.BlindIndexActive = config.NewSecret(environ["CRYPTO_BLIND_INDEX_KEYS"]), "x2"
	both, err := sharedIndexer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := newTestContainer(t)
	c.infra.platform.Crypto = config.Crypto{KEKs: config.NewSecret(environ["CRYPTO_KEKS"])}
	if err := c.keys.build(c); err != nil {
		t.Fatal(err)
	}
	env, err := c.keys.envelope()
	if err != nil {
		t.Fatal(err)
	}

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := d.Pool.Exec(t.Context(), sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	const email, tckn, handle = "ayşe@example.test", "10000000146", "eski_kulup"
	exec(`INSERT INTO users (id, status, email, email_normalized, first_name, last_name, signup_persona)
		VALUES ($1, 'active', $2, $2, 'Ada', 'Yılmaz', 'company')`, uuid.NewV7(), email)
	exec(`INSERT INTO email_suppressions (email_bidx, reason, source) VALUES ($1, 'complaint', 'provider_webhook')`,
		blindIndexer{x: one}.Index(email).Sum)
	party := uuid.NewV7()
	sealed, err := env.Seal(t.Context(), parties.TCKNSealPurposePrefix+party.String(), []byte(tckn))
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO legal_parties (id, kind, legal_type, title, tckn_enc, tckn_bidx) VALUES ($1, 'payee', 'individual', 'Ali Veli', $2, $3)`,
		party, sealed, one.BlindIndex(parties.TCKNIndexPurpose, []byte(tckn)).Sum)
	exec(`INSERT INTO ingest_instagram_withdrawals (account_key) VALUES ($1)`, one.BlindIndex(ingest.WithdrawalIndexPurpose, []byte(handle)).Sum)

	j, err := reindex.New(reindex.Deps{ORM: d.ORM, Indexer: both, Opener: env, Columns: blindIndexColumns(), Clock: clock.Real(), Log: obs.Discard()})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := j.Run(t.Context()); err != nil || got != (reindex.Result{Moved: 2, Left: 1, Complete: true}) {
		t.Fatalf("run = %+v, %v; want the address and the national ID moved", got, err)
	}
	for _, q := range []struct {
		sql string
		sum []byte
	}{
		{`SELECT count(*) FROM email_suppressions WHERE email_bidx = $1 AND email_bidx_key = 'x2'`, blindIndexer{x: both}.Index(email).Sum},
		{`SELECT count(*) FROM legal_parties WHERE tckn_bidx = $1 AND tckn_bidx_key = 'x2'`, both.BlindIndex(parties.TCKNIndexPurpose, []byte(tckn)).Sum},
	} {
		var n int
		if err := d.Pool.QueryRow(t.Context(), q.sql, q.sum).Scan(&n); err != nil || n != 1 {
			t.Errorf("%s = %d, %v; want 1", q.sql, n, err)
		}
	}

	var stdout, stderr bytes.Buffer
	if code := run([]string{"keys", "status"}, environ, &stdout, &stderr); code != 0 {
		t.Fatalf("koro keys status: exit %d: %s", code, stderr.String())
	}
	var lines []string
	for l := range strings.Lines(stdout.String()) {
		lines = append(lines, strings.Join(strings.Fields(l), " "))
	}
	for _, want := range []string{
		"passwords (no ID) 0 active",
		"notify.email_suppressions.email_bidx (no ID) 0 searches only",
		"notify.email_suppressions.email_bidx x2 1 active",
		"parties.legal_parties.tckn_bidx x2 1 active",
		"ingest.instagram_withdrawals.account_key (no ID) 1 searches only",
		"ingest.instagram_withdrawals.account_key x2 0 active",
	} {
		if !strings.Contains("\n"+strings.Join(lines, "\n")+"\n", "\n"+want+"\n") {
			t.Errorf("no line %q in\n%s", want, stdout.String())
		}
	}
	if strings.Contains(stdout.String(), email) || strings.Contains(stdout.String(), tckn) || strings.Contains(stdout.String(), handle) {
		t.Error("the status shows a value")
	}
}
