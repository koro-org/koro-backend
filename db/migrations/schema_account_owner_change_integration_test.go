//go:build integration

package migrations_test

import (
	"testing"
	"uuid"

	"koro/internal/platform/db"
	"koro/internal/platform/testutil"
)

// TestSchema_AccountOwnerChange (BE-269, migration 000217): a student
// account lacks a birth date only after an owner change; the owner accepts
// a terms version the registration accepted in a row of its own, once; the
// system withdraws consents, and the statements of the earlier image
// (BE-274) still work. The down migration keeps the owner's
// acceptance and whatever the old CHECKs cannot hold any more, and refuses
// both from then on; the up one brings them back.
func TestSchema_AccountOwnerChange(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	terms, sum := w.termsNotice("terms_of_use", "all", "Kullanım koşulları")
	student := func(owned bool) uuid.UUID {
		id := uuid.NewV7()
		w.exec(`INSERT INTO users (id, status, email, email_normalized, first_name, last_name, signup_persona, birth_date)
			VALUES ($1, 'pending_email', $2, $2, 'Ada', 'Yılmaz', 'student', DATE '2005-05-17')`, id, id.String()+"@example.test")
		if owned {
			w.exec(`UPDATE users SET owner_since = now(), birth_date = NULL WHERE id = $1`, id)
		}
		return id
	}
	const accept = `INSERT INTO terms_acceptances (user_id, notice_version_id, text_sha256, channel, after_owner_change, accepted_at)
		VALUES ($1, $2, $3, 'web', $4, now())`
	const withdraw = `INSERT INTO consents (user_id, purpose_code, action, channel) VALUES ($1, 'commercial_email', 'withdrawn', 'system')`
	check := func(t *testing.T) uuid.UUID {
		t.Helper()
		u, kept := student(true), student(false)
		expectOK(t, w.d.Pool, []p1aCase{
			{"the registration's acceptance", accept, []any{u, terms, sum, false}, "", ""},
			{"the owner's acceptance", accept, []any{u, terms, sum, true}, "", ""},
			{"a system withdrawal", withdraw, []any{u}, "", ""},
		})
		expectFail(t, w.d.Pool, []p1aCase{
			{"a birth date cleared without an owner change", `UPDATE users SET birth_date = NULL WHERE id = $1`, []any{kept},
				db.CodeCheckViolation, "users_student_birth_date_chk"},
			{"the owner's acceptance twice", accept, []any{u, terms, sum, true}, db.CodeUniqueViolation, "terms_acceptances_user_notice_uq"},
			{"the registration's twice", accept, []any{u, terms, sum, false}, db.CodeUniqueViolation, "terms_acceptances_user_notice_uq"},
			{"an unknown channel", `INSERT INTO consents (user_id, purpose_code, action, channel)
				VALUES ($1, 'commercial_email', 'withdrawn', 'fax')`, []any{u}, db.CodeCheckViolation, "consents_channel_chk"},
		})
		// The image before this schema (BE-274): its acceptances name no
		// conflict target and no new column. One that names the old key
		// (before BE-274) cannot run any more.
		other := student(false)
		old := `INSERT INTO terms_acceptances (user_id, notice_version_id, text_sha256, channel, accepted_at)
			VALUES ($1, $2, $3, 'web', now()) ON CONFLICT`
		for i, want := range []int64{1, 0} {
			if tag, err := w.d.Pool.Exec(t.Context(), old+` DO NOTHING`, other, terms, sum); err != nil || tag.RowsAffected() != want {
				t.Fatalf("acceptance %d of the earlier image = %v, %v; want %d rows", i+1, tag, err, want)
			}
		}
		expectFail(t, w.d.Pool, []p1aCase{
			{"a conflict target on the old key", old + ` (user_id, notice_version_id) DO NOTHING`, []any{other, terms, sum}, "42P10", ""},
			{"a confirmation without an owner change", `UPDATE users SET owner_confirmed_at = now() WHERE id = $1`, []any{kept},
				db.CodeCheckViolation, "users_owner_confirmed_chk"},
		})
		w.exec(`UPDATE users SET owner_confirmed_at = now() WHERE id = $1`, u)
		return u
	}
	u := check(t)

	owner := testutil.OwnerConn(t, w.d)
	if _, err := owner.Exec(t.Context(), mustRead(t, "000217_account_owner_change.down.sql")); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM terms_acceptances WHERE user_id = $1`, u); n != 1 {
		t.Fatalf("down left %d acceptances of the version, want the owner's", n)
	}
	if n := w.count(`SELECT count(*) FROM consents WHERE user_id = $1 AND channel = 'system'`, u); n != 1 {
		t.Fatalf("down left %d system withdrawals, want 1 (append-only)", n)
	}
	expectFail(t, w.d.Pool, []p1aCase{
		{"a system withdrawal without the migration", withdraw, []any{u}, db.CodeCheckViolation, "consents_channel_chk"},
		{"a student without a birth date without it", `INSERT INTO users (status, email, email_normalized, first_name, last_name, signup_persona)
			VALUES ('active', 'late@example.test', 'late@example.test', 'Ada', 'Yılmaz', 'student')`, nil,
			db.CodeCheckViolation, "users_student_birth_date_chk"},
	})
	// The guard of the ledger is closed again.
	expectFail(t, owner, []p1aCase{{"owner delete", `DELETE FROM terms_acceptances WHERE user_id = $1`, []any{u}, "23001", ""}})
	// The student without a birth date would break the CHECK of the up
	// migration too (owner_since is gone): the date is given first.
	w.exec(`UPDATE users SET birth_date = DATE '2005-05-17' WHERE id = $1`, u)
	if _, err := owner.Exec(t.Context(), mustRead(t, "000217_account_owner_change.up.sql")); err != nil {
		t.Fatal(err)
	}
	check(t)
}
