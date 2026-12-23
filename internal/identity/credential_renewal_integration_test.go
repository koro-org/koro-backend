//go:build integration

package identity_test

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/token"
)

// TestCredentialRenewal_Postgres (BE-320): a new password and a step-up give
// the session that asked for them a new token, on PostgreSQL and its
// transactions: with everything else they write, or not at all.
func TestCredentialRenewal_Postgres(t *testing.T) {
	t.Parallel()
	type operation func(ctx context.Context, svc identity.Service, a authz.Actor, totp string) (identity.SessionRenewal, error)
	for name, tc := range map[string]struct {
		run    operation
		others string // revoke_reason of the account's other session afterwards; "": it stays open
	}{
		"password": {func(ctx context.Context, svc identity.Service, a authz.Actor, totp string) (identity.SessionRenewal, error) {
			return svc.ChangePassword(ctx, a, identity.PasswordChange{CurrentPassword: goodPassword, NewPassword: otherPassword, TOTPCode: totp})
		}, "password_change"},
		"step-up": {func(ctx context.Context, svc identity.Service, a authz.Actor, totp string) (identity.SessionRenewal, error) {
			return svc.VerifyMFA(ctx, a, totp)
		}, ""},
	} {
		// setup is an account with TOTP on and two open sessions that are not
		// MFA-verified: a's, which runs the operation, and other.
		setup := func(t *testing.T) (s *pgChange, a, other authz.Actor) {
			t.Helper()
			s = newPGChange(t)
			a, other = s.a, s.a
			a.SessionID, other.SessionID = uuid.NewV7(), uuid.NewV7()
			s.openSession(t, a)
			s.openSession(t, other)
			return s, a, other
		}
		// row is what the operations write about the account and a's session.
		type row struct {
			hash     []byte
			verified bool
			password string
			records  int
		}
		read := func(t *testing.T, s *pgChange, a authz.Actor) (r row) {
			t.Helper()
			if err := s.d.Pool.QueryRow(t.Context(), `SELECT s.token_hash, s.mfa_verified_at IS NOT NULL, u.password_hash,
				(SELECT count(*) FROM audit_events WHERE actor_user_id = u.id AND outcome = 'success' AND action IN ('identity.password.change', 'identity.mfa.verify'))
				FROM sessions s JOIN users u ON u.id = s.user_id WHERE s.id = $1 AND s.revoked_at IS NULL`, a.SessionID).
				Scan(&r.hash, &r.verified, &r.password, &r.records); err != nil {
				t.Fatal(err)
			}
			return r
		}
		// next is a code that was not used yet: a step serves once, also when
		// the operation it proves is rolled back.
		next := func(t *testing.T, s *pgChange) string {
			t.Helper()
			s.clk.Advance(30 * time.Second)
			return totpCode(t, s.secret, s.clk.Now())
		}

		t.Run(name+"/written together or not at all", func(t *testing.T) {
			t.Parallel()
			s, a, other := setup(t)
			before, live := read(t, s, a), s.live(t)
			failing := s.build(t, nil, func(d *identity.Deps) { d.Audit = noAudit{} })
			if r, err := tc.run(t.Context(), failing, a, next(t, s)); !errors.Is(err, errAuditDown) || r != (identity.SessionRenewal{}) {
				t.Fatalf("with the last write down = %v, %v", r, err)
			}
			if after := read(t, s, a); !bytes.Equal(after.hash, before.hash) || after.verified || after.password != before.password || after.records != before.records || s.live(t) != live {
				t.Fatalf("after the rollback: the same token %v, verified %v, the same password %v, %d records (want %d), %d live sessions (want %d)",
					bytes.Equal(after.hash, before.hash), after.verified, after.password == before.password, after.records, before.records, s.live(t), live)
			}

			r, err := tc.run(t.Context(), s.svc, a, next(t, s))
			if err != nil {
				t.Fatal(err)
			}
			after := read(t, s, a)
			if !bytes.Equal(after.hash, token.Hash(r.Token)) || bytes.Equal(after.hash, before.hash) || after.records != before.records+1 {
				t.Fatalf("the session has the token of the answer %v, %d records", bytes.Equal(after.hash, token.Hash(r.Token)), after.records)
			}
			if after.verified != (name == "step-up") || (after.password != before.password) != (name == "password") {
				t.Fatalf("verified %v, password changed %v", after.verified, after.password != before.password)
			}
			if n := s.count(t, `SELECT count(*) FROM sessions WHERE id = $1 AND coalesce(revoke_reason, '') = $2`, other.SessionID, tc.others); n != 1 {
				t.Fatalf("the other session did not end as %q", tc.others)
			}
		})

		// Two requests with one credential: the first to write renews the
		// session, and the other one's credential is not the session's any more.
		t.Run(name+"/two at once", func(t *testing.T) {
			t.Parallel()
			s, a, _ := setup(t)
			came, err := identity.NewGormStore(s.d.ORM).Session(t.Context(), a.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			ctx := withCredential(t.Context(), came)
			codes := []string{next(t, s), totpCode(t, s.secret, s.clk.Now().Add(30*time.Second))}
			var (
				wg       sync.WaitGroup
				renewals [2]identity.SessionRenewal
				errs     [2]error
			)
			for i, code := range codes {
				wg.Go(func() { renewals[i], errs[i] = tc.run(ctx, s.svc, a, code) })
			}
			wg.Wait()
			won := 0
			if errs[0] != nil {
				won = 1
			}
			lost := errs[1-won]
			if errs[won] != nil || (!errors.Is(lost, identity.ErrUnauthenticated) && !errors.Is(lost, identity.ErrReauthFailed) && !errors.Is(lost, identity.ErrInvalidMFACode)) {
				t.Fatalf("two at once = %v and %v, want one of them", errs[0], errs[1])
			}
			if after := read(t, s, a); !bytes.Equal(after.hash, token.Hash(renewals[won].Token)) || renewals[1-won].Token != "" {
				t.Fatal("the session does not have the token of the request that succeeded")
			}
		})
	}
}
