//go:build integration

package identity_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/db"
	"koro/internal/platform/obs"
	"koro/internal/platform/token"
)

// serializable is the transactor of a module whose R operation writes in a
// SERIALIZABLE transaction.
func (s *pgSessions) serializable() db.Transactor { return db.TxFunc(s.d.Tx.WithSerializableTx) }

// moduleWrite is the write of another module's R operation by a, whose proof
// was accepted already: one audit record in a transaction of tx.
func (s *pgSessions) moduleWrite(ctx context.Context, a authz.Actor, proven audit.Proven, tx db.Transactor, during func(ctx context.Context) error) error {
	au := audit.New(audit.Deps{Store: audit.NewGormStore(s.d.ORM), Tx: s.d.Tx, Clock: s.clk, Log: obs.Discard()}).Service
	ev := audit.Event{Action: string(authz.BillingIntegrationManage), ResourceType: "integration"}.By(a)
	return proven.DeniedAs(au, obs.Discard(), ev).WithTx(ctx, tx, func(ctx context.Context) error {
		done := ev
		done.Outcome, done.Metadata = audit.Success, map[string]any{audit.MetaReauth: proven.Kind()}
		if err := au.Log(ctx, done); err != nil {
			return err
		}
		return during(ctx)
	})
}

// moduleRecords counts the records of moduleWrite by the env's account.
func (s *pgSessions) moduleRecords(t *testing.T, outcome audit.Outcome) int {
	t.Helper()
	return s.count(t, `SELECT count(*) FROM audit_events WHERE action = $1 AND actor_user_id = $2 AND outcome = $3`,
		string(authz.BillingIntegrationManage), s.a.UserID, string(outcome))
}

func nothingMore(context.Context) error { return nil }

// TestVerify_HoldsTheSession_Postgres (BE-322): while an R operation writes,
// nobody can end the session its request came with; it blocks neither another
// operation of that session nor the account's other sessions.
func TestVerify_HoldsTheSession_Postgres(t *testing.T) {
	t.Parallel()
	s := newPGSessions(t)
	proven, err := s.svc.Verify(t.Context(), s.a, pwProof)
	if err != nil {
		t.Fatal(err)
	}
	err = s.moduleWrite(t.Context(), s.a, proven, s.d.Tx, func(ctx context.Context) error {
		for _, tc := range []struct {
			name, strength string
			of             authz.Actor
			free           bool
		}{
			{"its end", "UPDATE", s.a, false},
			{"its renewal", "NO KEY UPDATE", s.a, false},
			{"another operation", "SHARE", s.a, true},
			{"another session", "UPDATE", s.b, true},
		} {
			_, err := s.d.Pool.Exec(ctx, `SELECT id FROM sessions WHERE id = $1 FOR `+tc.strength+` NOWAIT`, tc.of.SessionID)
			if tc.free != (err == nil) || !tc.free && db.SQLState(err) != "55P03" {
				t.Errorf("%s while the operation writes: %v, want free = %v", tc.name, err, tc.free)
			}
		}
		return nil
	})
	if err != nil || s.moduleRecords(t, audit.Success) != 1 {
		t.Fatalf("operation = %v with %d records, want one", err, s.moduleRecords(t, audit.Success))
	}
}

// TestVerify_SessionEndsWhileTheWriteWaits_Postgres (BE-322): whoever ends
// the session holds its row first, and the operation, whose proof was accepted
// already, waits. It sees the end after it commits, also in a SERIALIZABLE
// transaction, whose snapshot is older, and also when the account's row was
// only locked and not changed: 401, no write and no record. A session that got
// a new credential is still the same one.
func TestVerify_SessionEndsWhileTheWriteWaits_Postgres(t *testing.T) {
	t.Parallel()
	const (
		lockAccount = `SELECT id FROM users WHERE id = (SELECT user_id FROM sessions WHERE id = $1) FOR UPDATE`
		end         = `UPDATE sessions SET revoked_at = now(), revoke_reason = 'admin' WHERE id = $1`
	)
	_, fresh, err := token.New()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		first []string // what the other transaction did, on session $1
		renew []byte   // the credential it gave the session
		want  error
	}{
		{name: "ended under the account's lock", first: []string{lockAccount, end}, want: identity.ErrUnauthenticated},
		{name: "ended without it", first: []string{end}, want: identity.ErrUnauthenticated},
		{name: "expired", first: []string{`UPDATE sessions SET idle_expires_at = created_at - interval '1 day' WHERE id = $1`}, want: identity.ErrUnauthenticated},
		{name: "renewed", first: []string{lockAccount}, renew: fresh},
	} {
		for level, tx := range map[string]func(s *pgSessions) db.Transactor{
			"read committed": func(s *pgSessions) db.Transactor { return s.d.Tx },
			"serializable":   func(s *pgSessions) db.Transactor { return s.serializable() },
		} {
			t.Run(tc.name+"/"+level, func(t *testing.T) {
				t.Parallel()
				s := newPGSessions(t)
				ctx := t.Context()
				proven, err := s.svc.Verify(ctx, s.a, pwProof)
				if err != nil {
					t.Fatal(err)
				}
				other, err := s.d.Pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = other.Rollback(context.WithoutCancel(ctx)) }()
				for _, sql := range tc.first {
					if _, err := other.Exec(ctx, sql, s.a.SessionID); err != nil {
						t.Fatalf("%s: %v", sql, err)
					}
				}
				if tc.renew != nil {
					if _, err := other.Exec(ctx, `UPDATE sessions SET token_hash = $2 WHERE id = $1`, s.a.SessionID, tc.renew); err != nil {
						t.Fatal(err)
					}
				}
				done := make(chan error, 1)
				go func() { done <- s.moduleWrite(ctx, s.a, proven, tx(s), nothingMore) }()
				s.waitForLock(t, tc.name, done)
				if err := other.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				if err := <-done; !errors.Is(err, tc.want) {
					t.Fatalf("operation = %v, want %v", err, tc.want)
				}
				written := 0
				if tc.want == nil {
					written = 1
				}
				if ok, denied := s.moduleRecords(t, audit.Success), s.moduleRecords(t, audit.Denied); ok != written || denied != 0 {
					t.Fatalf("%d success and %d denied records, want %d and none", ok, denied, written)
				}
			})
		}
	}
}

// TestRevokeAll_LocksTheAccountFirst_Postgres (BE-322): an operation of the
// account's holder keeps the account, then a session, and may want another one
// (revokeMyOtherSessions). RevokeAll waits for the account while it holds no
// session, so neither is a deadlock's victim.
func TestRevokeAll_LocksTheAccountFirst_Postgres(t *testing.T) {
	t.Parallel()
	s := newPGSessions(t)
	ctx := t.Context()
	for _, pair := range [][2]authz.Actor{{s.a, s.b}, {s.b, s.a}} { // whichever RevokeAll would reach first
		mine, wanted := pair[0], pair[1]
		operation, err := s.d.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = operation.Rollback(context.WithoutCancel(ctx)) }()
		for _, lock := range []struct {
			sql string
			id  any
		}{
			{`SELECT id FROM users WHERE id = $1 FOR UPDATE`, s.a.UserID},
			{`SELECT id FROM sessions WHERE id = $1 FOR SHARE`, mine.SessionID},
		} {
			if _, err := operation.Exec(ctx, lock.sql, lock.id); err != nil {
				t.Fatal(err)
			}
		}
		done := make(chan error, 1)
		go func() {
			_, err := s.svc.RevokeAll(ctx, s.a.UserID, identity.RevokeRoleChange)
			done <- err
		}()
		s.waitForLock(t, "RevokeAll", done)
		if _, err := operation.Exec(ctx, `SELECT id FROM sessions WHERE id = $1 FOR UPDATE NOWAIT`, wanted.SessionID); err != nil {
			t.Fatalf("RevokeAll holds a session while it waits: %v", err)
		}
		if err := operation.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil || s.live(t) != 0 {
			t.Fatalf("RevokeAll = %v with %d sessions left", err, s.live(t))
		}
		s.exec(t, `UPDATE sessions SET revoked_at = NULL, revoke_reason = NULL WHERE user_id = $1`, s.a.UserID)
	}
}

// TestSessionEnds_RaceWithWrites_Postgres (BE-322): R operations of two
// sessions, in both isolation levels, against everything that ends one, at
// once. Each operation either wrote, with its one record, or answers 401 and
// left none; nobody meets a deadlock.
func TestSessionEnds_RaceWithWrites_Postgres(t *testing.T) {
	t.Parallel()
	s := newPGSessions(t)
	ctx := t.Context()
	boss := s.pgUser(t, identity.NewGormStore(s.d.ORM), "pg-race-admin@koro.test", authz.PlatformAdmin)
	wrote := 0
	for round := range 12 {
		s.clk.Advance(time.Hour) // full rate limits
		s.a, s.b = s.signIn(t, authz.Anonymous()), s.signIn(t, authz.Anonymous())
		write := func(a authz.Actor, tx db.Transactor) func() error {
			proven, err := s.svc.Verify(ctx, a, pwProof)
			if err != nil {
				t.Fatal(err)
			}
			return func() error { return s.moduleWrite(ctx, a, proven, tx, nothingMore) }
		}
		writes := []func() error{write(s.a, s.d.Tx), write(s.b, s.d.Tx), write(s.a, s.serializable()), write(s.b, s.serializable())}
		ends := []func() error{
			func() error { return s.svc.RevokeMyOtherSessions(ctx, s.b, pwProof) },
			func() error { return s.svc.DeleteCurrentSession(ctx, s.a) },
			func() error { _, err := s.svc.RevokeAll(ctx, s.a.UserID, identity.RevokeRoleChange); return err },
			func() error {
				_, err := s.svc.RevokeUserSessions(ctx, boss, s.a.UserID, "ends every session of the account")
				return err
			},
			func() error {
				_, err := s.svc.CreateSession(ctx, s.b, identity.Login{Email: s.email, Password: goodPassword, Client: identity.ClientWeb})
				return err
			},
		}
		answers := make([]error, len(writes)+len(ends))
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i, f := range slices.Concat(writes, ends) {
			wg.Go(func() {
				<-start
				answers[i] = f()
			})
		}
		close(start)
		wg.Wait()
		for i, err := range answers {
			// A SERIALIZABLE transaction may run out of attempts.
			exhausted := db.SQLState(err) == db.CodeSerializationFailure
			switch {
			case err == nil && i < len(writes):
				wrote++
			case err != nil && !errors.Is(err, identity.ErrUnauthenticated) && !exhausted:
				t.Fatalf("round %d, request %d: %v", round, i, err)
			}
		}
		if ok, denied := s.moduleRecords(t, audit.Success), s.moduleRecords(t, audit.Denied); ok != wrote || denied != 0 {
			t.Fatalf("round %d: %d success and %d denied records, want %d and none", round, ok, denied, wrote)
		}
	}
}

// TestRevokePlatformRole_EachOther_Postgres (BE-322): two administrators
// confirm the end of each other's role at once. Each holds its own session and
// closes the other's, so one of them is turned away: its role is over, its
// sessions are closed and what it wanted to write is not written.
func TestRevokePlatformRole_EachOther_Postgres(t *testing.T) {
	t.Parallel()
	p := newPGIdentity(t)
	svc := p.build(t, nil)
	store := identity.NewGormStore(p.d.ORM)
	ctx := t.Context()
	c := p.pgUser(t, store, "pg-each-c@koro.test", authz.PlatformAdmin)
	p.openSession(t, c)
	admins := []authz.Actor{p.pgUser(t, store, "pg-each-a@koro.test", authz.PlatformAdmin), p.pgUser(t, store, "pg-each-b@koro.test", authz.PlatformAdmin)}
	roles := make([]identity.RoleAssignment, len(admins))
	for i, a := range admins {
		p.openSession(t, a)
		rows, err := store.RoleAssignmentsOf(ctx, a.UserID)
		if err != nil || len(rows) != 1 {
			t.Fatalf("role of an administrator = %+v, %v", rows, err)
		}
		roles[i] = rows[0]
		if _, err := svc.RevokePlatformRole(ctx, c, rows[0].ID, "leaves the platform team", pwProof); err != nil {
			t.Fatalf("request: %v", err)
		}
	}
	answers := make([]error, len(admins))
	var wg sync.WaitGroup
	for i, a := range admins {
		wg.Go(func() {
			_, answers[i] = svc.RevokePlatformRole(ctx, a, roles[1-i].ID, "confirmed by the second eye", pwProof)
		})
	}
	wg.Wait()
	first, second := answers[0], answers[1]
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, identity.ErrUnauthenticated) {
		t.Fatalf("answers = %v and %v, want one done and one 401", answers[0], answers[1])
	}
	if n := p.count(t, `SELECT count(*) FROM platform_role_assignments WHERE id IN ($1, $2) AND status = 'revoked'`, roles[0].ID, roles[1].ID); n != 1 {
		t.Fatalf("%d roles revoked, want one", n)
	}
	if n := p.count(t, `SELECT count(*) FROM sessions WHERE user_id IN ($1, $2) AND revoked_at IS NULL`, admins[0].UserID, admins[1].UserID); n != 1 {
		t.Fatalf("%d open sessions of the two, want the one's that was first", n)
	}
}
