//go:build integration

package migrations_test

import (
	"strings"
	"testing"
	"uuid"

	"koro/internal/platform/db"
	"koro/internal/platform/testutil"
)

// TestSchema_UserPhones (BE-172, migration 000177): the verified mobile
// number of an account and the one-time SMS codes:
//   - a Turkish mobile number in E.164 only, one per account, one account
//     per number (user_phones_phone_uq);
//   - an SMS code: a known purpose, a 32-byte MAC, 0–10 attempts, an
//     expiry after its creation, the users FK;
//   - app_rw reads, writes and deletes both (hard delete on erasure and on
//     removal);
//   - the down migration drops both tables and the sms_code policy, the up
//     one brings them back.
func TestSchema_UserPhones(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	check := func(t *testing.T) {
		t.Helper()
		u, v := w.user(), w.user()
		number := "+90555" + digits7(w.n())
		const phone = `INSERT INTO user_phones (user_id, phone_e164, verified_at) VALUES ($1, $2, now())`
		const code = `INSERT INTO sms_codes (id, user_id, purpose, phone_e164, key_id, code_hash, attempts, expires_at, created_at)
			VALUES ($1, $2, $3, $4, 'k1', $5, $6, now() + $7::interval, now())`
		mac := make([]byte, 32)
		expectOK(t, w.d.Pool, []p1aCase{
			{name: "a verified number", sql: phone, args: []any{u, number}},
			{name: "a sign-in code", sql: code, args: []any{uuid.NewV7(), u, "login", number, mac, 0, "5 minutes"}},
			{name: "a verification code of another number", sql: code, args: []any{uuid.NewV7(), v, "phone_verify", number, mac, 10, "10 minutes"}},
			{name: "the SMS second step on", sql: `UPDATE user_phones SET sms_mfa_enabled_at = now() WHERE user_id = $1`, args: []any{u}},
		})
		chk, fk := db.CodeCheckViolation, db.CodeForeignKeyViolation
		expectFail(t, w.d.Pool, []p1aCase{
			{name: "a second account on the number", sql: phone, args: []any{v, number}, state: db.CodeUniqueViolation,
				constraint: "user_phones_phone_uq"},
			{name: "a second number of the account", sql: phone, args: []any{u, "+905559999977"}, state: db.CodeUniqueViolation,
				constraint: "user_phones_pkey"},
			{name: "a landline", sql: phone, args: []any{v, "+902120000001"}, state: chk, constraint: "user_phones_phone_e164_chk"},
			{name: "a national form", sql: phone, args: []any{v, "05550000001"}, state: chk, constraint: "user_phones_phone_e164_chk"},
			{name: "an unknown account", sql: phone, args: []any{uuid.NewV7(), "+905559999978"}, state: fk, constraint: "user_phones_user_id_fkey"},
			{name: "an unknown purpose", sql: code, args: []any{uuid.NewV7(), u, "email", number, mac, 0, "5 minutes"}, state: chk,
				constraint: "sms_codes_purpose_chk"},
			{name: "a short MAC", sql: code, args: []any{uuid.NewV7(), u, "login", number, make([]byte, 16), 0, "5 minutes"}, state: chk,
				constraint: "sms_codes_code_hash_chk"},
			{name: "eleven attempts", sql: code, args: []any{uuid.NewV7(), u, "login", number, mac, 11, "5 minutes"}, state: chk,
				constraint: "sms_codes_attempts_chk"},
			{name: "expired at creation", sql: code, args: []any{uuid.NewV7(), u, "login", number, mac, 0, "0 minutes"}, state: chk,
				constraint: "sms_codes_expiry_chk"},
			{name: "a landline code", sql: code, args: []any{uuid.NewV7(), u, "login", "+902120000001", mac, 0, "5 minutes"}, state: chk,
				constraint: "sms_codes_phone_e164_chk"},
			{name: "a code of an unknown account", sql: code, args: []any{uuid.NewV7(), uuid.NewV7(), "login", number, mac, 0, "5 minutes"},
				state: fk, constraint: "sms_codes_user_id_fkey"},
		})
		// app_rw deletes both (removal, erasure, retention).
		w.exec(`DELETE FROM sms_codes WHERE user_id IN ($1, $2)`, u, v)
		w.exec(`DELETE FROM user_phones WHERE user_id = $1`, u)
		if n := w.count(`SELECT count(*) FROM user_phones WHERE user_id = $1`, u); n != 0 {
			t.Fatalf("the number survived its deletion (%d)", n)
		}
	}
	check(t)

	owner := testutil.OwnerConn(t, w.d)
	if _, err := owner.Exec(t.Context(), mustRead(t, "000177_create_user_phones.down.sql")); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM information_schema.tables WHERE table_name IN ('user_phones', 'sms_codes')`) +
		w.count(`SELECT count(*) FROM retention_policies WHERE code = 'sms_code'`); n != 0 {
		t.Fatalf("down left %d objects of 000177", n)
	}
	if _, err := owner.Exec(t.Context(), mustRead(t, "000177_create_user_phones.up.sql")); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM retention_policies WHERE code = 'sms_code' AND target = 'sms_codes' AND NOT legal_approved`); n != 1 {
		t.Fatalf("sms_code policy rows after up = %d", n)
	}
	check(t)
}

// TestSchema_SMSCodesUserCreatedIndex (BE-181, migration 000181): the usage
// of an account's SMS codes in a window reads a full index, consumed codes
// included.
func TestSchema_SMSCodesUserCreatedIndex(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	def := queryString(t, w.d, `SELECT indexdef FROM pg_indexes WHERE indexname = 'sms_codes_user_created_idx'`)
	if !strings.Contains(def, "(user_id, purpose, created_at)") || strings.Contains(def, "WHERE") {
		t.Fatalf("indexdef = %q", def)
	}
}

// TestSchema_SMSResetPreference (BE-186, migration 000182): the password reset
// by SMS of an account:
//   - off by default, a date when on, never next to the SMS second step
//     (user_phones_sms_reset_sms_mfa_chk);
//   - sms_codes takes the purpose phone_change;
//   - the down migration drops the column, the constraint and the codes of the
//     purpose; the up one brings them back.
func TestSchema_SMSResetPreference(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	const code = `INSERT INTO sms_codes (id, user_id, purpose, phone_e164, key_id, code_hash, attempts, expires_at, created_at)
		VALUES ($1, $2, 'phone_change', $3, 'k1', $4, 0, now() + interval '10 minutes', now())`
	check := func(t *testing.T) {
		t.Helper()
		u := w.user()
		number := "+90555" + digits7(w.n())
		w.exec(`INSERT INTO user_phones (user_id, phone_e164, verified_at) VALUES ($1, $2, now())`, u, number)
		if n := w.count(`SELECT count(*) FROM user_phones WHERE user_id = $1 AND sms_reset_enabled_at IS NULL`, u); n != 1 {
			t.Fatalf("a new number with the reset on (%d)", n)
		}
		expectOK(t, w.d.Pool, []p1aCase{
			{name: "the reset on", sql: `UPDATE user_phones SET sms_reset_enabled_at = now() WHERE user_id = $1`, args: []any{u}},
			{name: "a code of the current number", sql: code, args: []any{uuid.NewV7(), u, number, make([]byte, 32)}},
		})
		expectFail(t, w.d.Pool, []p1aCase{
			{name: "the second step next to the reset", sql: `UPDATE user_phones SET sms_mfa_enabled_at = now() WHERE user_id = $1`, args: []any{u},
				state: db.CodeCheckViolation, constraint: "user_phones_sms_reset_sms_mfa_chk"},
		})
		expectOK(t, w.d.Pool, []p1aCase{
			{name: "the reset off", sql: `UPDATE user_phones SET sms_reset_enabled_at = NULL WHERE user_id = $1`, args: []any{u}},
			{name: "then the second step", sql: `UPDATE user_phones SET sms_mfa_enabled_at = now() WHERE user_id = $1`, args: []any{u}},
		})
	}
	check(t)

	owner := testutil.OwnerConn(t, w.d)
	if _, err := owner.Exec(t.Context(), mustRead(t, "000182_sms_reset_preference.down.sql")); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'user_phones' AND column_name = 'sms_reset_enabled_at'`) +
		w.count(`SELECT count(*) FROM sms_codes WHERE purpose = 'phone_change'`); n != 0 {
		t.Fatalf("down left %d objects of 000182", n)
	}
	u := w.user()
	expectFail(t, w.d.Pool, []p1aCase{
		{name: "the purpose after down", sql: code, args: []any{uuid.NewV7(), u, "+905559999976", make([]byte, 32)}, state: db.CodeCheckViolation,
			constraint: "sms_codes_purpose_chk"},
	})
	if _, err := owner.Exec(t.Context(), mustRead(t, "000182_sms_reset_preference.up.sql")); err != nil {
		t.Fatal(err)
	}
	check(t)
}

// TestSchema_SMSResetGrant (BE-240, migrations 000198 and 000199): the grant
// of a verified password reset code is an sms_codes row of its own purpose
// whose hash names one grant (sms_codes_reset_grant_hash_uq, partial: a code
// of another purpose may carry the same bytes). The down migration of 000198
// deletes the grants and refuses the purpose again; the up one brings it
// back.
func TestSchema_SMSResetGrant(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	def := queryString(t, w.d, `SELECT indexdef FROM pg_indexes WHERE indexname = 'sms_codes_reset_grant_hash_uq'`)
	if !strings.Contains(def, "UNIQUE") || !strings.Contains(def, "(code_hash)") || !strings.Contains(def, "'password_reset_grant'") {
		t.Fatalf("indexdef = %q", def)
	}
	const row = `INSERT INTO sms_codes (id, user_id, purpose, phone_e164, key_id, code_hash, attempts, expires_at, created_at)
		VALUES ($1, $2, $3, $4, 'k1', $5, 0, now() + interval '10 minutes', now())`
	check := func(t *testing.T) {
		t.Helper()
		u := w.user()
		number := "+90555" + digits7(w.n())
		a, b := uuid.NewV7(), uuid.NewV7()
		hash := append(append([]byte{}, a[:]...), b[:]...)
		expectOK(t, w.d.Pool, []p1aCase{
			{name: "a grant", sql: row, args: []any{uuid.NewV7(), u, "password_reset_grant", number, hash}},
			{name: "a code with the grant's bytes", sql: row, args: []any{uuid.NewV7(), u, "password_reset", number, hash}},
		})
		expectFail(t, w.d.Pool, []p1aCase{
			{name: "a second grant of the hash", sql: row, args: []any{uuid.NewV7(), u, "password_reset_grant", number, hash},
				state: db.CodeUniqueViolation, constraint: "sms_codes_reset_grant_hash_uq"},
		})
	}
	check(t)

	owner := testutil.OwnerConn(t, w.d)
	if _, err := owner.Exec(t.Context(), mustRead(t, "000198_sms_reset_grant.down.sql")); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM sms_codes WHERE purpose = 'password_reset_grant'`); n != 0 {
		t.Fatalf("down left %d grants", n)
	}
	u := w.user()
	expectFail(t, w.d.Pool, []p1aCase{
		{name: "a grant after down", sql: row, args: []any{uuid.NewV7(), u, "password_reset_grant", "+905559999975", make([]byte, 32)},
			state: db.CodeCheckViolation, constraint: "sms_codes_purpose_chk"},
	})
	if _, err := owner.Exec(t.Context(), mustRead(t, "000198_sms_reset_grant.up.sql")); err != nil {
		t.Fatal(err)
	}
	check(t)
}

// TestSchema_SMSCodesBoundTo (BE-310, migration 000229): what asked for an SMS
// code, 32 bytes or none, whatever the purpose. The down migration drops the
// column and keeps the codes; the up one brings it back.
func TestSchema_SMSCodesBoundTo(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	const bound = `INSERT INTO sms_codes (id, user_id, purpose, phone_e164, key_id, code_hash, bound_to, expires_at, created_at)
		VALUES ($1, $2, $3, $4, 'k1', $5, $6, now() + interval '5 minutes', now())`
	const unbound = `INSERT INTO sms_codes (id, user_id, purpose, phone_e164, key_id, code_hash, expires_at, created_at)
		VALUES ($1, $2, 'login', $3, 'k1', $4, now() + interval '5 minutes', now())`
	u, number, mac := w.user(), "+90555"+digits7(w.n()), make([]byte, 32)
	check := func(t *testing.T) {
		t.Helper()
		expectOK(t, w.d.Pool, []p1aCase{
			{name: "a code of a sign-in", sql: bound, args: []any{uuid.NewV7(), u, "login", number, mac, mac}},
			{name: "a code of a session", sql: bound, args: []any{uuid.NewV7(), u, "phone_change", number, mac, mac}},
			{name: "a code of the release before", sql: unbound, args: []any{uuid.NewV7(), u, number, mac}},
		})
		expectFail(t, w.d.Pool, []p1aCase{
			{name: "a short hash", sql: bound, args: []any{uuid.NewV7(), u, "login", number, mac, make([]byte, 16)},
				state: db.CodeCheckViolation, constraint: "sms_codes_bound_to_chk"},
			{name: "an empty hash", sql: bound, args: []any{uuid.NewV7(), u, "login", number, mac, []byte{}},
				state: db.CodeCheckViolation, constraint: "sms_codes_bound_to_chk"},
		})
	}
	check(t)

	owner := testutil.OwnerConn(t, w.d)
	if _, err := owner.Exec(t.Context(), mustRead(t, "000229_bind_sms_codes.down.sql")); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM sms_codes WHERE user_id = $1`, u); n != 3 {
		t.Fatalf("%d codes after down, want 3", n)
	}
	if _, err := owner.Exec(t.Context(), mustRead(t, "000229_bind_sms_codes.up.sql")); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM sms_codes WHERE user_id = $1 AND bound_to IS NULL`, u); n != 3 {
		t.Fatalf("%d unbound codes after up, want 3", n)
	}
	check(t)
}

// digits7 is seven digits of a counter value (unique numbers per run).
func digits7(n string) string {
	d := []byte("0000000" + n)
	return string(d[len(d)-7:])
}
