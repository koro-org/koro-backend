//go:build integration

package migrations_test

import (
	"crypto/sha256"
	"testing"
	"uuid"

	"koro/internal/platform/db"
	"koro/internal/platform/testutil"
)

// TestSchema_SessionRevokeReasons (BE-302, migration 000227): a session may
// also end for mfa_change and replaced; the down migration keeps every ended
// session ended under the closest earlier reason and refuses the two new
// ones again, the up one takes them back.
func TestSchema_SessionRevokeReasons(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	u := w.user()
	const session = `INSERT INTO sessions (id, user_id, token_hash, client_kind, idle_expires_at, absolute_expires_at, revoked_at, revoke_reason)
		VALUES ($1, $2, $3, 'web', now() + interval '1 hour', now() + interval '2 hours', now(), $4)`
	ended := func(id uuid.UUID, reason string) p1aCase {
		h := sha256.Sum256([]byte(id.String()))
		return p1aCase{name: "ended for " + reason, sql: session, args: []any{id, u, h[:], reason}}
	}
	refused := func(reason string) p1aCase {
		c := ended(uuid.NewV7(), reason)
		c.state, c.constraint = db.CodeCheckViolation, "sessions_revoke_reason_chk"
		return c
	}
	earlier := []string{"logout", "password_change", "admin", "erasure", "mfa_reset", "suspended", "role_change"}
	mfa, replaced := uuid.NewV7(), uuid.NewV7()
	cases := []p1aCase{ended(mfa, "mfa_change"), ended(replaced, "replaced")}
	for _, r := range earlier {
		cases = append(cases, ended(uuid.NewV7(), r))
	}
	expectOK(t, w.d.Pool, cases)
	expectFail(t, w.d.Pool, []p1aCase{refused("expired")})

	owner := testutil.OwnerConn(t, w.d)
	if _, err := owner.Exec(t.Context(), mustRead(t, "000227_session_revoke_reasons.down.sql")); err != nil {
		t.Fatal(err)
	}
	for id, reason := range map[uuid.UUID]string{mfa: "mfa_reset", replaced: "logout"} {
		if n := w.count(`SELECT count(*) FROM sessions WHERE id = $1 AND revoked_at IS NOT NULL AND revoke_reason = $2`, id, reason); n != 1 {
			t.Fatalf("no session ended for %s after down", reason)
		}
	}
	expectFail(t, w.d.Pool, []p1aCase{refused("mfa_change"), refused("replaced")})
	expectOK(t, w.d.Pool, []p1aCase{ended(uuid.NewV7(), "logout")})

	if _, err := owner.Exec(t.Context(), mustRead(t, "000227_session_revoke_reasons.up.sql")); err != nil {
		t.Fatal(err)
	}
	expectOK(t, w.d.Pool, []p1aCase{ended(uuid.NewV7(), "mfa_change"), ended(uuid.NewV7(), "replaced")})
}
