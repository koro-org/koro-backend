package identity_test

import (
	"bytes"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/civil"
	"koro/internal/platform/clock"
	"koro/internal/platform/token"
)

// storeWorld is one fresh store.
type storeWorld struct {
	s identity.Store
}

var contractBase = time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)

// contractStale is a caller's timestamp the stores ignore: created_at and
// updated_at come from one clock, the database's (02 §0.1 [ts], BE-069).
var contractStale = time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)

// ticking is the clock of the in-memory contract stores: it moves on each
// reading, as the database's does between statements.
func ticking() func() time.Time {
	clk := clock.NewFake(contractBase)
	return func() time.Time { clk.Advance(time.Millisecond); return clk.Now() }
}

func contractUser(email string) identity.User {
	b, _ := civil.New(2001, time.June, 2)
	return identity.User{
		ID: uuid.NewV7(), Status: identity.StatusActive, Email: email, EmailNormalized: email, PasswordHash: "$argon2id$x",
		FirstName: "Ada", LastName: "Yılmaz", BirthDate: &b, Persona: identity.PersonaStudent, Locale: identity.LocaleTR,
		CreatedAt: contractStale, UpdatedAt: contractStale,
	}
}

func contractSession(userID uuid.UUID, at time.Time) identity.Session {
	_, hash, _ := token.New()
	return identity.Session{ID: uuid.NewV7(), UserID: userID, TokenHash: hash, ClientKind: identity.ClientWeb,
		CreatedAt: at, LastSeenAt: at, IdleExpiresAt: at.Add(time.Hour), AbsoluteExpiresAt: at.Add(2 * time.Hour), IP: "203.0.113.9", UserAgent: "UA"}
}

// storeContract is the contract both stores pass (05 §13.3): the in-memory
// one here, the GORM one against PostgreSQL in store_integration_test.go.
func storeContract(t *testing.T, newWorld func(t *testing.T) storeWorld) {
	t.Helper()
	t.Run("users", func(t *testing.T) {
		t.Parallel()
		s, ctx := newWorld(t).s, t.Context()
		u := contractUser(uuid.NewV7().String() + "@contract.test")
		if err := s.InsertUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		dup := contractUser(u.Email)
		if err := s.InsertUser(ctx, dup); !errors.Is(err, identity.ErrEmailTaken) {
			t.Fatalf("duplicate address = %v, want ErrEmailTaken", err)
		}
		got, err := s.User(ctx, u.ID)
		if err != nil || got.Email != u.Email || got.BirthDate == nil || *got.BirthDate != *u.BirthDate || got.Persona != u.Persona {
			t.Fatalf("User = %+v, %v", got, err)
		}
		// The store stamps both columns on insert, at once (BE-069).
		if got.CreatedAt.IsZero() || got.CreatedAt.Equal(contractStale) || !got.UpdatedAt.Equal(got.CreatedAt) {
			t.Fatalf("insert stamps created_at %v, updated_at %v; want one store stamp", got.CreatedAt, got.UpdatedAt)
		}
		if _, found, _ := s.UserByEmail(ctx, u.EmailNormalized); !found {
			t.Fatal("UserByEmail missed")
		}
		// Unvalidated sign-in input: a NUL byte is "no such user", not a
		// PostgreSQL encoding error (SQLSTATE 22021; BE-213).
		if _, found, err := s.UserByEmail(ctx, "\x00\x1fc@koro.test"); found || err != nil {
			t.Fatalf("UserByEmail(NUL) = %v, %v; want not found, nil", found, err)
		}
		if _, err := s.User(ctx, uuid.NewV7()); !errors.Is(err, identity.ErrNotFound) {
			t.Fatalf("unknown user = %v", err)
		}
		lock := contractBase.Add(time.Hour)
		got.FailedLogins, got.LockedUntil, got.Locale, got.FirstName = 3, &lock, identity.LocaleEN, "Ayşe"
		if err := s.UpdateUser(ctx, got); err != nil {
			t.Fatal(err)
		}
		again, _ := s.LockUser(ctx, u.ID)
		if shared, err := s.ShareLockUser(ctx, u.ID); err != nil || shared.ID != again.ID || shared.PasswordHash != again.PasswordHash {
			t.Fatalf("ShareLockUser = %s, %v, want %s", shared.ID, err, again.ID)
		}
		if _, err := s.ShareLockUser(ctx, uuid.NewV7()); !errors.Is(err, identity.ErrNotFound) {
			t.Fatalf("ShareLockUser of an unknown account: %v", err)
		}
		if again.FailedLogins != 3 || again.LockedUntil == nil || !again.LockedUntil.Equal(lock) || again.Locale != identity.LocaleEN || again.FirstName != "Ayşe" ||
			!again.CreatedAt.Equal(got.CreatedAt) || again.UpdatedAt.Before(again.CreatedAt) {
			t.Fatalf("after update = %+v", again)
		}
		other := contractUser(uuid.NewV7().String() + "@contract.test")
		if err := s.InsertUser(ctx, other); err != nil {
			t.Fatal(err)
		}
		other.Email, other.EmailNormalized = u.Email, u.EmailNormalized
		if err := s.UpdateUser(ctx, other); !errors.Is(err, identity.ErrEmailTaken) {
			t.Fatalf("update to a taken address = %v", err)
		}
		us, _ := s.Users(ctx, []uuid.UUID{u.ID, uuid.NewV7()})
		if len(us) != 1 || us[0].ID != u.ID {
			t.Fatalf("Users = %+v", us)
		}
		// A birth date is set once (BE-202): written where there is none,
		// never replaced; UpdateUser never writes it.
		nb := contractUser(uuid.NewV7().String() + "@contract.test")
		nb.Persona, nb.BirthDate = identity.PersonaCompany, nil
		if err := s.InsertUser(ctx, nb); err != nil {
			t.Fatal(err)
		}
		first, _ := civil.New(2004, time.May, 20)
		second, _ := civil.New(1990, time.January, 1)
		if set, err := s.SetBirthDate(ctx, nb.ID, first); err != nil || !set {
			t.Fatalf("SetBirthDate = %v, %v", set, err)
		}
		if set, err := s.SetBirthDate(ctx, nb.ID, second); err != nil || set {
			t.Fatalf("second SetBirthDate = %v, %v", set, err)
		}
		if set, err := s.SetBirthDate(ctx, uuid.NewV7(), first); err != nil || set {
			t.Fatalf("SetBirthDate of a missing row = %v, %v", set, err)
		}
		withBirth, _ := s.User(ctx, nb.ID)
		withBirth.BirthDate = &second
		if err := s.UpdateUser(ctx, withBirth); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.User(ctx, nb.ID); got.BirthDate == nil || *got.BirthDate != first || got.UpdatedAt.Before(got.CreatedAt) {
			t.Fatalf("birth date = %v, want %v", got.BirthDate, first)
		}
		// An owner change (BE-269): once, of an unverified account only; the
		// birth date goes with it, also a student's, and the persona may be
		// corrected from then on.
		taken := contractUser(uuid.NewV7().String() + "@contract.test")
		taken.Status = identity.StatusPendingEmail
		if err := s.InsertUser(ctx, taken); err != nil {
			t.Fatal(err)
		}
		if set, err := s.SetPersona(ctx, taken.ID, identity.PersonaCompany); err != nil || set {
			t.Fatalf("SetPersona before an owner change = %v, %v", set, err)
		}
		since := contractBase.Add(time.Minute)
		for i, want := range []bool{true, false} {
			if set, err := s.SetOwnerSince(ctx, taken.ID, since.Add(time.Duration(i)*time.Hour)); err != nil || set != want {
				t.Fatalf("SetOwnerSince %d = %v, %v; want %v", i+1, set, err, want)
			}
		}
		for name, id := range map[string]uuid.UUID{"a verified account": u.ID, "a missing row": uuid.NewV7()} {
			if set, err := s.SetOwnerSince(ctx, id, since); err != nil || set {
				t.Fatalf("SetOwnerSince of %s = %v, %v", name, set, err)
			}
		}
		owned, err := s.User(ctx, taken.ID)
		if err != nil || owned.OwnerSince == nil || !owned.OwnerSince.Equal(since) || owned.BirthDate != nil || owned.Persona != identity.PersonaStudent {
			t.Fatalf("after the owner change = %+v, %v", owned, err)
		}
		owned.Status, owned.OwnerSince = identity.StatusActive, nil // UpdateUser does not write it
		if err := s.UpdateUser(ctx, owned); err != nil {
			t.Fatal(err)
		}
		if set, err := s.SetPersona(ctx, taken.ID, identity.PersonaCompany); err != nil || !set {
			t.Fatalf("SetPersona after an owner change = %v, %v", set, err)
		}
		if set, err := s.SetBirthDate(ctx, taken.ID, first); err != nil || !set {
			t.Fatalf("SetBirthDate after an owner change = %v, %v", set, err)
		}
		if got, _ := s.User(ctx, taken.ID); got.Persona != identity.PersonaCompany || got.OwnerSince == nil || got.BirthDate == nil ||
			got.Status != identity.StatusActive {
			t.Fatalf("the owner's account = %+v", got)
		}
		// The owner confirms the details, once: the persona is fixed then.
		if set, err := s.ConfirmOwner(ctx, nb.ID, since); err != nil || set {
			t.Fatalf("ConfirmOwner without an owner change = %v, %v", set, err)
		}
		for i, want := range []bool{true, false} {
			if set, err := s.ConfirmOwner(ctx, taken.ID, since.Add(time.Duration(i+1)*time.Minute)); err != nil || set != want {
				t.Fatalf("ConfirmOwner %d = %v, %v; want %v", i+1, set, err, want)
			}
		}
		if set, err := s.SetPersona(ctx, taken.ID, identity.PersonaClub); err != nil || set {
			t.Fatalf("SetPersona after the confirmation = %v, %v", set, err)
		}
		if got, _ := s.User(ctx, taken.ID); got.OwnerConfirmedAt == nil || !got.OwnerConfirmedAt.Equal(since.Add(time.Minute)) ||
			got.Persona != identity.PersonaCompany {
			t.Fatalf("the confirmed account = %+v", got)
		}
		if ok, err := s.EraseUser(ctx, taken.ID, contractBase.Add(2*time.Hour)); err != nil || !ok {
			t.Fatal(err)
		}
		if set, err := s.SetPersona(ctx, taken.ID, identity.PersonaClub); err != nil || set {
			t.Fatalf("SetPersona of a tombstone = %v, %v", set, err)
		}
		// Erasure: a tombstone, idempotent, the address is free again.
		if ok, err := s.EraseUser(ctx, u.ID, contractBase.Add(2*time.Hour)); err != nil || !ok {
			t.Fatalf("EraseUser = %v, %v", ok, err)
		}
		if ok, err := s.EraseUser(ctx, u.ID, contractBase.Add(3*time.Hour)); err != nil || ok {
			t.Fatalf("second EraseUser = %v, %v", ok, err)
		}
		tomb, _ := s.User(ctx, u.ID)
		if tomb.Status != identity.StatusErased || tomb.Email != "" || tomb.PasswordHash != "" || tomb.FirstName != "" || tomb.BirthDate != nil || tomb.ErasedAt == nil {
			t.Fatalf("tombstone = %+v", tomb)
		}
		if set, err := s.SetBirthDate(ctx, u.ID, first); err != nil || set {
			t.Fatalf("SetBirthDate of a tombstone = %v, %v", set, err)
		}
		if _, found, _ := s.UserByEmail(ctx, u.EmailNormalized); found {
			t.Fatal("a tombstone is still found by address")
		}
	})

	t.Run("sessions", func(t *testing.T) {
		t.Parallel()
		s, ctx := newWorld(t).s, t.Context()
		u := contractUser(uuid.NewV7().String() + "@contract.test")
		if err := s.InsertUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		a := contractSession(u.ID, contractBase)
		b := contractSession(u.ID, contractBase.Add(time.Minute))
		c := contractSession(u.ID, contractBase.Add(2*time.Minute))
		for _, x := range []identity.Session{a, b, c} {
			if err := s.InsertSession(ctx, x); err != nil {
				t.Fatal(err)
			}
		}
		got, found, err := s.SessionByTokenHash(ctx, a.TokenHash)
		if err != nil || !found || got.ID != a.ID || got.IP != "203.0.113.9" || !bytes.Equal(got.TokenHash, a.TokenHash) {
			t.Fatalf("SessionByTokenHash = %+v, %v, %v", got, found, err)
		}
		if _, found, _ := s.SessionByTokenHash(ctx, token.Hash("nope")); found {
			t.Fatal("unknown hash found")
		}
		// Touch never passes the absolute expiry.
		if err := s.TouchSession(ctx, a.ID, contractBase.Add(30*time.Minute), contractBase.Add(10*time.Hour)); err != nil {
			t.Fatal(err)
		}
		got, _ = s.Session(ctx, a.ID)
		if !got.IdleExpiresAt.Equal(a.AbsoluteExpiresAt) || !got.LastSeenAt.Equal(contractBase.Add(30*time.Minute)) {
			t.Fatalf("touched = %+v", got)
		}
		// ShareLockSession reads the row Session does, an ended one too.
		for _, id := range []uuid.UUID{a.ID, b.ID} {
			want, err := s.Session(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := s.ShareLockSession(ctx, id); err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("ShareLockSession = %+v, %v, want %+v", got, err, want)
			}
		}
		if _, err := s.ShareLockSession(ctx, uuid.NewV7()); !errors.Is(err, identity.ErrNotFound) {
			t.Fatalf("ShareLockSession of an unknown session = %v, want ErrNotFound", err)
		}
		// Revoke: only the owner's, only once.
		if ok, _ := s.RevokeSession(ctx, uuid.NewV7(), a.ID, contractBase, identity.RevokeLogout); ok {
			t.Fatal("revoked through another user")
		}
		if ok, err := s.RevokeSession(ctx, u.ID, a.ID, contractBase.Add(time.Minute), identity.RevokeLogout); !ok || err != nil {
			t.Fatalf("RevokeSession = %v, %v", ok, err)
		}
		if ok, _ := s.RevokeSession(ctx, u.ID, a.ID, contractBase.Add(time.Minute), identity.RevokeLogout); ok {
			t.Fatal("revoked twice")
		}
		if got, err := s.ShareLockSession(ctx, a.ID); err != nil || got.RevokedAt == nil || got.RevokeReason != identity.RevokeLogout {
			t.Fatalf("ShareLockSession of a revoked session = %+v, %v", got, err)
		}
		unrevoked, err := s.UnrevokedSessionIDs(ctx, u.ID)
		if err != nil || len(unrevoked) != 2 || !slices.Contains(unrevoked, b.ID) || !slices.Contains(unrevoked, c.ID) {
			t.Fatalf("UnrevokedSessionIDs = %v, %v", unrevoked, err)
		}
		if theirs, err := s.UnrevokedSessionIDs(ctx, uuid.NewV7()); err != nil || len(theirs) != 0 {
			t.Fatalf("UnrevokedSessionIDs of another user = %v, %v", theirs, err)
		}
		live, _ := s.ActiveSessions(ctx, u.ID, contractBase.Add(3*time.Minute), nil, 10)
		if len(live) != 2 || live[0].ID != c.ID || live[1].ID != b.ID {
			t.Fatalf("ActiveSessions = %v", ids(live))
		}
		page2, _ := s.ActiveSessions(ctx, u.ID, contractBase.Add(3*time.Minute), &c.ID, 10)
		if len(page2) != 1 || page2[0].ID != b.ID {
			t.Fatalf("ActiveSessions after = %v", ids(page2))
		}
		// RecentSessions: every row of the user, revoked and ended ones too,
		// newest first, at most limit (BE-209).
		recent, err := s.RecentSessions(ctx, u.ID, 10)
		if err != nil || !slices.Equal(ids(recent), []uuid.UUID{c.ID, b.ID, a.ID}) || recent[2].RevokedAt == nil ||
			recent[0].IP != "203.0.113.9" || recent[0].UserAgent != "UA" || recent[0].ClientKind != identity.ClientWeb {
			t.Fatalf("RecentSessions = %v, %v", ids(recent), err)
		}
		if two, _ := s.RecentSessions(ctx, u.ID, 2); !slices.Equal(ids(two), []uuid.UUID{c.ID, b.ID}) {
			t.Fatalf("RecentSessions limit 2 = %v", ids(two))
		}
		if theirs, err := s.RecentSessions(ctx, uuid.NewV7(), 10); err != nil || len(theirs) != 0 {
			t.Fatalf("RecentSessions of another user = %v, %v", ids(theirs), err)
		}
		if n, err := s.RevokeUserSessions(ctx, u.ID, &c.ID, contractBase.Add(4*time.Minute), identity.RevokePasswordChange); err != nil || n != 1 {
			t.Fatalf("RevokeUserSessions = %d, %v", n, err)
		}
		got, _ = s.Session(ctx, b.ID)
		if got.RevokeReason != identity.RevokePasswordChange {
			t.Fatalf("b = %+v", got.RevokeReason)
		}
		// Cleanup: ended before the cutoff (a revoked at +1 min, b at +4 min).
		n, err := s.DeleteEndedSessions(ctx, contractBase.Add(2*time.Minute), 100)
		if err != nil || n != 1 {
			t.Fatalf("DeleteEndedSessions = %d, %v", n, err)
		}
		all, _ := s.SessionsOf(ctx, u.ID)
		if len(all) != 2 {
			t.Fatalf("SessionsOf = %d", len(all))
		}
		if n, _ := s.DeleteUserSessions(ctx, u.ID); n != 2 {
			t.Fatalf("DeleteUserSessions = %d", n)
		}
	})

	t.Run("email tokens", func(t *testing.T) {
		t.Parallel()
		s, ctx := newWorld(t).s, t.Context()
		u := contractUser(uuid.NewV7().String() + "@contract.test")
		if err := s.InsertUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		mk := func(p identity.TokenPurpose, target string) identity.EmailToken {
			_, h, _ := token.New()
			return identity.EmailToken{ID: uuid.NewV7(), UserID: u.ID, Purpose: p, TargetEmail: target, KeyID: "k1", TokenHash: h,
				ExpiresAt: contractBase.Add(time.Hour), CreatedAt: contractBase}
		}
		t1, t2 := mk(identity.PurposeAccountEmail, ""), mk(identity.PurposeEmailChange, "n@contract.test")
		for _, x := range []identity.EmailToken{t1, t2} {
			if err := s.InsertEmailToken(ctx, x); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.CloseOpenTokens(ctx, u.ID, identity.PurposeAccountEmail, contractBase.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		got, found, err := s.EmailTokenByHash(ctx, t1.TokenHash)
		if err != nil || !found || got.ConsumedAt == nil {
			t.Fatalf("closed token = %+v, %v", got, err)
		}
		if ok, _ := s.ConsumeEmailToken(ctx, t1.ID, contractBase); ok {
			t.Fatal("a closed token was consumed")
		}
		if ok, err := s.ConsumeEmailToken(ctx, t2.ID, contractBase.Add(2*time.Minute)); !ok || err != nil {
			t.Fatalf("ConsumeEmailToken = %v, %v", ok, err)
		}
		if ok, _ := s.ConsumeEmailToken(ctx, t2.ID, contractBase.Add(3*time.Minute)); ok {
			t.Fatal("consumed twice")
		}
		locked, err := s.LockEmailToken(ctx, t2.ID)
		if err != nil || locked.TargetEmail != "n@contract.test" {
			t.Fatalf("LockEmailToken = %+v, %v", locked, err)
		}
		if _, err := s.EmailToken(ctx, uuid.NewV7()); !errors.Is(err, identity.ErrNotFound) {
			t.Fatalf("unknown token = %v", err)
		}
		t3 := mk(identity.PurposePasswordReset, "")
		if err := s.InsertEmailToken(ctx, t3); err != nil {
			t.Fatal(err)
		}
		if n, err := s.DeleteEndedEmailTokens(ctx, contractBase.Add(5*time.Minute), 100); err != nil || n != 2 {
			t.Fatalf("DeleteEndedEmailTokens = %d, %v", n, err)
		}
		if n, _ := s.DeleteUserEmailTokens(ctx, u.ID); n != 1 {
			t.Fatalf("DeleteUserEmailTokens = %d", n)
		}
	})

	t.Run("platform roles in effect (06 H-33)", func(t *testing.T) {
		t.Parallel()
		s, ctx := newWorld(t).s, t.Context()
		var us []identity.User
		for range 3 {
			u := contractUser(uuid.NewV7().String() + "@contract.test")
			if err := s.InsertUser(ctx, u); err != nil {
				t.Fatal(err)
			}
			us = append(us, u)
		}
		target, a, b := us[0], us[1], us[2]
		now := contractBase
		rows := []identity.RoleAssignment{
			{ID: uuid.NewV7(), UserID: target.ID, Role: authz.PlatformAdmin, Reason: "awaiting approval", Status: identity.RolePending, RequestedBy: &a.ID, RequestedAt: now},
			{ID: uuid.NewV7(), UserID: target.ID, Role: authz.PlatformSupport, Reason: "support team", Status: identity.RoleActive, RequestedBy: &a.ID, RequestedAt: now, GrantedAt: &now},
			{ID: uuid.NewV7(), UserID: target.ID, Role: authz.PlatformFinanceAdmin, Reason: "finance team", Status: identity.RoleRevokePending,
				RequestedBy: &a.ID, RequestedAt: now, ApprovedBy: &b.ID, ApprovedAt: &now, GrantedAt: &now,
				RevokeReason: "leaving the team", RevokeRequestedBy: &a.ID, RevokeRequestedAt: &now},
			{ID: uuid.NewV7(), UserID: target.ID, Role: authz.PlatformDPO, Reason: "former dpo", Status: identity.RoleRevoked,
				RequestedBy: &a.ID, RequestedAt: now, GrantedAt: &now, RevokeReason: "role ended", RevokedBy: &b.ID, RevokedAt: &now},
			{ID: uuid.NewV7(), UserID: target.ID, Role: authz.PlatformModerator, Reason: "refused request", Status: identity.RoleRejected,
				RequestedBy: &a.ID, RequestedAt: now, RejectedBy: &b.ID, RejectedAt: &now},
		}
		for _, r := range rows {
			if err := s.InsertRoleAssignment(ctx, r); err != nil {
				t.Fatalf("%s %s: %v", r.Role, r.Status, err)
			}
		}
		got, err := s.PlatformRoles(ctx, target.ID)
		want := []authz.PlatformRole{authz.PlatformFinanceAdmin, authz.PlatformSupport}
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("PlatformRoles = %v, %v; want %v", got, err, want)
		}
		if h, _ := s.UsersWithRole(ctx, authz.PlatformAdmin); len(h) != 0 {
			t.Fatalf("a pending platform_admin request counts: %v", h)
		}
		// A second open row of (user, role) is refused (…_open_uq).
		dup := identity.RoleAssignment{ID: uuid.NewV7(), UserID: target.ID, Role: authz.PlatformAdmin, Reason: "second request",
			Status: identity.RolePending, RequestedBy: &b.ID, RequestedAt: now}
		if err := s.InsertRoleAssignment(ctx, dup); !errors.Is(err, identity.ErrRoleAssignmentOpen) {
			t.Fatalf("second open row = %v", err)
		}
		// A privileged role in effect without a second approver is refused,
		// except the bootstrap row (no requester at all).
		bad := identity.RoleAssignment{ID: uuid.NewV7(), UserID: a.ID, Role: authz.PlatformAdmin, Reason: "single approver",
			Status: identity.RoleActive, RequestedBy: &b.ID, RequestedAt: now, GrantedAt: &now}
		if err := s.InsertRoleAssignment(ctx, bad); err == nil {
			t.Fatal("platform_admin in effect without approval accepted")
		}
		boot := identity.RoleAssignment{ID: uuid.NewV7(), UserID: a.ID, Role: authz.PlatformAdmin, Reason: "bootstrap",
			Status: identity.RoleActive, RequestedAt: now, GrantedAt: &now}
		if err := s.InsertRoleAssignment(ctx, boot); err != nil {
			t.Fatalf("bootstrap row: %v", err)
		}
		if h, _ := s.UsersWithRole(ctx, authz.PlatformAdmin); !slices.Equal(h, []uuid.UUID{a.ID}) {
			t.Fatalf("UsersWithRole = %v", h)
		}
		if all, _ := s.RoleAssignmentsOf(ctx, target.ID); len(all) != len(rows) {
			t.Fatalf("RoleAssignmentsOf = %d", len(all))
		}
	})
	t.Run("four-eyes role flow (06 H-17)", func(t *testing.T) {
		t.Parallel()
		s, ctx := newWorld(t).s, t.Context()
		var us [4]identity.User
		for i := range us {
			us[i] = contractUser(uuid.NewV7().String() + "@contract.test")
			if err := s.InsertUser(ctx, us[i]); err != nil {
				t.Fatal(err)
			}
		}
		a, b, c, target := us[0].ID, us[1].ID, us[2].ID, us[3].ID
		now := contractBase
		ra := identity.RoleAssignment{ID: uuid.NewV7(), UserID: target, Role: authz.PlatformFinanceAdmin, Reason: "needs finance",
			Status: identity.RolePending, RequestedBy: &a, RequestedAt: now}
		if err := s.InsertRoleAssignment(ctx, ra); err != nil {
			t.Fatal(err)
		}
		// approved_by = requested_by: …_four_eyes_chk → the authz problem code.
		bad := ra
		bad.Status, bad.ApprovedBy, bad.ApprovedAt, bad.GrantedAt = identity.RoleActive, &a, &now, &now
		if err := s.UpdateRoleAssignment(ctx, bad); !errors.Is(err, authz.ErrFourEyes) {
			t.Fatalf("self approval = %v, want ErrFourEyes", err)
		}
		// active without any approver: …_privileged_chk.
		bad.ApprovedBy, bad.ApprovedAt = nil, nil
		if err := s.UpdateRoleAssignment(ctx, bad); err == nil {
			t.Fatal("privileged role in effect without approver accepted")
		}
		ok := ra
		ok.Status, ok.ApprovedBy, ok.ApprovedAt, ok.GrantedAt = identity.RoleActive, &b, &now, &now
		if err := s.UpdateRoleAssignment(ctx, ok); err != nil {
			t.Fatalf("approval by b: %v", err)
		}
		got, err := s.RoleAssignment(ctx, ra.ID)
		if err != nil || got.Status != identity.RoleActive || *got.ApprovedBy != b || got.GrantedAt == nil {
			t.Fatalf("RoleAssignment = %+v, %v", got, err)
		}
		if eff, pend, rp, err := s.CountRoleAssignments(ctx, authz.PlatformFinanceAdmin); err != nil || eff != 1 || pend != 0 || rp != 0 {
			t.Fatalf("Count = %d %d %d %v", eff, pend, rp, err)
		}
		// Revocation: request by b, confirmation by the same b refused (…_revoke_four_eyes_chk).
		got.Status, got.RevokeReason, got.RevokeRequestedBy, got.RevokeRequestedAt = identity.RoleRevokePending, "left the team", &b, &now
		if err := s.UpdateRoleAssignment(ctx, got); err != nil {
			t.Fatalf("revoke request: %v", err)
		}
		if roles, _ := s.PlatformRoles(ctx, target); len(roles) != 1 {
			t.Fatalf("revoke_pending not in effect: %v", roles)
		}
		if _, _, rp, _ := s.CountRoleAssignments(ctx, authz.PlatformFinanceAdmin); rp != 1 {
			t.Fatalf("revoke_pending count %d", rp)
		}
		self := got
		self.Status, self.RevokedBy, self.RevokedAt = identity.RoleRevoked, &b, &now
		if err := s.UpdateRoleAssignment(ctx, self); !errors.Is(err, authz.ErrFourEyes) {
			t.Fatalf("self-confirmed revocation = %v, want ErrFourEyes", err)
		}
		got.Status, got.RevokedBy, got.RevokedAt = identity.RoleRevoked, &c, &now
		if err := s.UpdateRoleAssignment(ctx, got); err != nil {
			t.Fatalf("confirmation by c: %v", err)
		}
		if roles, _ := s.PlatformRoles(ctx, target); len(roles) != 0 {
			t.Fatalf("revoked role in effect: %v", roles)
		}
		// Lists: open ones by default, everything with IncludeEnded; newest first; paging.
		ra2 := identity.RoleAssignment{ID: uuid.NewV7(), UserID: target, Role: authz.PlatformSupport, Reason: "support desk",
			Status: identity.RoleActive, RequestedBy: &a, RequestedAt: now, GrantedAt: &now}
		if err := s.InsertRoleAssignment(ctx, ra2); err != nil {
			t.Fatal(err)
		}
		open, _ := s.RoleAssignments(ctx, identity.RoleQuery{Limit: 10})
		all, _ := s.RoleAssignments(ctx, identity.RoleQuery{IncludeEnded: true, Limit: 10})
		fin, _ := s.RoleAssignments(ctx, identity.RoleQuery{Role: authz.PlatformFinanceAdmin, IncludeEnded: true, Limit: 10})
		page2, _ := s.RoleAssignments(ctx, identity.RoleQuery{IncludeEnded: true, After: &ra2.ID, Limit: 10})
		if len(open) != 1 || len(all) != 2 || all[0].ID != ra2.ID || len(fin) != 1 || len(page2) != 1 || page2[0].ID != ra.ID {
			t.Fatalf("lists: open %d all %d fin %d page2 %d", len(open), len(all), len(fin), len(page2))
		}
		// A self-assignment: …_self_chk → 403.
		self2 := identity.RoleAssignment{ID: uuid.NewV7(), UserID: a, Role: authz.PlatformSupport, Reason: "self service",
			Status: identity.RoleActive, RequestedBy: &a, RequestedAt: now, GrantedAt: &now}
		if err := s.InsertRoleAssignment(ctx, self2); !errors.Is(err, identity.ErrForbidden) {
			t.Fatalf("self assignment = %v, want ErrForbidden", err)
		}
		if _, err := s.RoleAssignment(ctx, uuid.NewV7()); !errors.Is(err, identity.ErrNotFound) {
			t.Fatalf("unknown assignment = %v", err)
		}
	})
	t.Run("mfa secrets and recovery codes", func(t *testing.T) {
		t.Parallel()
		s, ctx := newWorld(t).s, t.Context()
		u := contractUser(uuid.NewV7().String() + "@contract.test")
		if err := s.InsertUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		if _, found, err := s.TOTP(ctx, u.ID); found || err != nil {
			t.Fatalf("TOTP before enrollment: %v %v", found, err)
		}
		if used, _ := s.UseTOTPStep(ctx, u.ID, 10); used {
			t.Fatal("a step was used without a TOTP")
		}
		if err := s.PutTOTP(ctx, identity.TOTP{UserID: u.ID, SecretEnc: []byte("sealed-1"), CreatedAt: contractStale}); err != nil {
			t.Fatal(err)
		}
		first, _, _ := s.TOTP(ctx, u.ID)
		if first.CreatedAt.IsZero() || first.CreatedAt.Equal(contractStale) {
			t.Fatalf("enrollment stamped %v; want the store's created_at (BE-069)", first.CreatedAt)
		}
		if err := s.PutTOTP(ctx, identity.TOTP{UserID: u.ID, SecretEnc: []byte("sealed-2"), CreatedAt: contractStale}); err != nil {
			t.Fatalf("re-enrollment: %v", err)
		}
		if again, _, _ := s.TOTP(ctx, u.ID); again.CreatedAt.Before(first.CreatedAt) {
			t.Fatalf("re-enrollment stamped %v before the first %v", again.CreatedAt, first.CreatedAt)
		}
		if used, _ := s.UseTOTPStep(ctx, u.ID, 10); used {
			t.Fatal("an unconfirmed TOTP accepted a step")
		}
		// Only the secret the first code was checked with (BE-314).
		if ok, err := s.ConfirmTOTP(ctx, u.ID, []byte("sealed-1"), 100, contractBase); ok || err != nil {
			t.Fatalf("ConfirmTOTP of a replaced enrollment = %v %v", ok, err)
		}
		if ok, err := s.ConfirmTOTP(ctx, u.ID, []byte("sealed-2"), 100, contractBase); !ok || err != nil {
			t.Fatalf("ConfirmTOTP = %v %v", ok, err)
		}
		if ok, _ := s.ConfirmTOTP(ctx, u.ID, []byte("sealed-2"), 101, contractBase); ok {
			t.Fatal("confirmed twice")
		}
		got, found, _ := s.TOTP(ctx, u.ID)
		if !found || string(got.SecretEnc) != "sealed-2" || got.ConfirmedAt == nil || got.LastUsedStep == nil || *got.LastUsedStep != 100 {
			t.Fatalf("TOTP = %+v", got)
		}
		if err := s.PutTOTP(ctx, identity.TOTP{UserID: u.ID, SecretEnc: []byte("sealed-3")}); !errors.Is(err, identity.ErrMFAAlreadyEnabled) {
			t.Fatalf("enrollment over a confirmed TOTP = %v", err)
		}
		// Replay guard: a step ≤ the last used one is refused, a later one once.
		for _, c := range []struct {
			step int64
			want bool
		}{{100, false}, {99, false}, {101, true}, {101, false}, {103, true}, {102, false}} {
			if used, err := s.UseTOTPStep(ctx, u.ID, c.step); used != c.want || err != nil {
				t.Fatalf("UseTOTPStep(%d) = %v %v, want %v", c.step, used, err, c.want)
			}
		}
		// Another authenticator (BE-311): over the confirmation it was read with
		// only, to the microsecond, and as a new enrollment with its own step.
		at, step := contractBase.Add(time.Hour), int64(7)
		next := identity.TOTP{UserID: u.ID, SecretEnc: []byte("sealed-4"), ConfirmedAt: &at, LastUsedStep: &step, CreatedAt: contractStale}
		for name, c := range map[string]struct {
			user uuid.UUID
			was  time.Time
		}{"another confirmation": {u.ID, contractBase.Add(time.Microsecond)}, "another account": {uuid.NewV7(), contractBase}} {
			x := next
			x.UserID = c.user
			if ok, err := s.ReplaceTOTP(ctx, x, c.was); ok || err != nil {
				t.Fatalf("ReplaceTOTP over %s = %v, %v", name, ok, err)
			}
		}
		if ok, err := s.ReplaceTOTP(ctx, next, contractBase); !ok || err != nil {
			t.Fatalf("ReplaceTOTP = %v, %v", ok, err)
		}
		if ok, err := s.ReplaceTOTP(ctx, next, contractBase); ok || err != nil {
			t.Fatalf("ReplaceTOTP twice = %v, %v", ok, err)
		}
		got, _, _ = s.TOTP(ctx, u.ID)
		if string(got.SecretEnc) != "sealed-4" || got.ConfirmedAt == nil || !got.ConfirmedAt.Equal(at) || got.LastUsedStep == nil || *got.LastUsedStep != step ||
			got.CreatedAt.Before(first.CreatedAt) {
			t.Fatalf("TOTP after ReplaceTOTP = %+v", got)
		}
		if used, _ := s.UseTOTPStep(ctx, u.ID, step); used {
			t.Fatal("the new authenticator's first step was accepted again")
		}
		hashes := [][]byte{token.Hash("code-1"), token.Hash("code-2")}
		if err := s.ReplaceRecoveryCodes(ctx, u.ID, hashes, contractBase); err != nil {
			t.Fatal(err)
		}
		unused := func(user uuid.UUID, hash []byte, want bool) {
			t.Helper()
			if ok, err := s.RecoveryCodeUnused(ctx, user, hash); ok != want || err != nil {
				t.Fatalf("RecoveryCodeUnused = %v, %v; want %v", ok, err, want)
			}
		}
		unused(u.ID, hashes[0], true)
		unused(u.ID, hashes[0], true) // asking uses nothing up
		unused(uuid.NewV7(), hashes[0], false)
		unused(u.ID, token.Hash("code-9"), false)
		if used, _ := s.UseRecoveryCode(ctx, u.ID, hashes[0], contractBase); !used {
			t.Fatal("recovery code not accepted")
		}
		unused(u.ID, hashes[0], false)
		if used, _ := s.UseRecoveryCode(ctx, u.ID, hashes[0], contractBase); used {
			t.Fatal("recovery code accepted twice")
		}
		if left, _ := s.RecoveryCodesLeft(ctx, u.ID); left != 1 {
			t.Fatalf("left %d", left)
		}
		// The set's own time, as given, while a code of it is unused.
		issued := func(want time.Time, wantFound bool) {
			t.Helper()
			if at, found, err := s.RecoveryCodesIssuedAt(ctx, u.ID); err != nil || found != wantFound || !at.Equal(want) {
				t.Fatalf("RecoveryCodesIssuedAt = %v, %v, %v; want %v, %v", at, found, err, want, wantFound)
			}
		}
		issued(contractBase, true)
		later := contractBase.Add(time.Microsecond)
		if err := s.ReplaceRecoveryCodes(ctx, u.ID, [][]byte{token.Hash("code-3")}, later); err != nil {
			t.Fatal(err)
		}
		issued(later, true)
		if used, _ := s.UseRecoveryCode(ctx, u.ID, hashes[1], contractBase); used {
			t.Fatal("a replaced code still works")
		}
		if n, _ := s.DeleteRecoveryCodes(ctx, u.ID); n != 1 {
			t.Fatalf("DeleteRecoveryCodes = %d", n)
		}
		if n, _ := s.DeleteTOTP(ctx, u.ID); n != 1 {
			t.Fatalf("DeleteTOTP = %d", n)
		}
		if err := s.ReplaceRecoveryCodes(ctx, u.ID, [][]byte{token.Hash("code-4")}, later); err != nil {
			t.Fatal(err)
		}
		if used, _ := s.UseRecoveryCode(ctx, u.ID, token.Hash("code-4"), later); !used {
			t.Fatal("recovery code not accepted")
		}
		issued(time.Time{}, false) // the last one is used
	})
	t.Run("session token rotation (BE-302)", func(t *testing.T) {
		t.Parallel()
		s, ctx := newWorld(t).s, t.Context()
		var us [2]identity.User
		for i := range us {
			us[i] = contractUser(uuid.NewV7().String() + "@contract.test")
			if err := s.InsertUser(ctx, us[i]); err != nil {
				t.Fatal(err)
			}
		}
		u := us[0].ID
		sess, ended := contractSession(u, contractBase), contractSession(u, contractBase)
		for _, x := range []identity.Session{sess, ended} {
			if err := s.InsertSession(ctx, x); err != nil {
				t.Fatal(err)
			}
		}
		if ok, err := s.RevokeSession(ctx, u, ended.ID, contractBase, identity.RevokeReplaced); !ok || err != nil {
			t.Fatalf("RevokeSession = %v, %v", ok, err)
		}
		_, fresh, _ := token.New()
		for name, c := range map[string]struct {
			user, id uuid.UUID
			old      []byte
		}{
			"another user's":     {us[1].ID, sess.ID, sess.TokenHash},
			"an unknown session": {u, uuid.NewV7(), sess.TokenHash},
			"an ended session":   {u, ended.ID, ended.TokenHash},
			"another token":      {u, sess.ID, fresh},
		} {
			if ok, err := s.RotateSessionToken(ctx, c.user, c.id, c.old, fresh); ok || err != nil {
				t.Fatalf("%s: RotateSessionToken = %v, %v; want no change", name, ok, err)
			}
		}
		if ok, err := s.RotateSessionToken(ctx, u, sess.ID, sess.TokenHash, fresh); !ok || err != nil {
			t.Fatalf("RotateSessionToken = %v, %v", ok, err)
		}
		if ok, _ := s.RotateSessionToken(ctx, u, sess.ID, sess.TokenHash, fresh); ok {
			t.Fatal("the earlier token rotated the session again")
		}
		got, err := s.Session(ctx, sess.ID)
		if err != nil || !bytes.Equal(got.TokenHash, fresh) || got.RevokedAt != nil || !got.AbsoluteExpiresAt.Equal(sess.AbsoluteExpiresAt) ||
			!got.IdleExpiresAt.Equal(sess.IdleExpiresAt) {
			t.Fatalf("after the rotation = %v, revoked %v, until %v", err, got.RevokedAt, got.AbsoluteExpiresAt)
		}
		if got, err = s.Session(ctx, ended.ID); err != nil || !bytes.Equal(got.TokenHash, ended.TokenHash) || got.RevokeReason != identity.RevokeReplaced {
			t.Fatalf("the ended session = %v, %q", err, got.RevokeReason)
		}
		// Every other session of the account ends for the change.
		if n, err := s.RevokeUserSessions(ctx, u, &ended.ID, contractBase, identity.RevokeMFAChange); err != nil || n != 1 {
			t.Fatalf("RevokeUserSessions = %d, %v", n, err)
		}
		if got, err = s.Session(ctx, sess.ID); err != nil || got.RevokeReason != identity.RevokeMFAChange {
			t.Fatalf("closed for %q, %v", got.RevokeReason, err)
		}
	})
	t.Run("four-eyes account actions (06 H-47)", func(t *testing.T) {
		t.Parallel()
		s, ctx := newWorld(t).s, t.Context()
		var us [3]identity.User
		for i := range us {
			us[i] = contractUser(uuid.NewV7().String() + "@contract.test")
			if err := s.InsertUser(ctx, us[i]); err != nil {
				t.Fatal(err)
			}
		}
		a, b, target := us[0].ID, us[1].ID, us[2].ID
		r := identity.AccountActionRequest{ID: uuid.NewV7(), TargetUserID: target, Action: identity.AccountSuspend, Reason: "suspicious",
			Status: identity.AccountActionPending, RequestedBy: a, RequestedAt: contractBase, ExpiresAt: contractBase.Add(24 * time.Hour)}
		if err := s.InsertAccountAction(ctx, r); err != nil {
			t.Fatal(err)
		}
		dup := r
		dup.ID, dup.RequestedBy = uuid.NewV7(), b
		if err := s.InsertAccountAction(ctx, dup); !errors.Is(err, identity.ErrAccountActionOpen) {
			t.Fatalf("second pending request = %v", err)
		}
		other := dup
		other.ID, other.Action = uuid.NewV7(), identity.AccountResetMFA
		if err := s.InsertAccountAction(ctx, other); err != nil {
			t.Fatalf("another action: %v", err)
		}
		self := r
		self.ID, self.Action, self.RequestedBy = uuid.NewV7(), identity.AccountRevokeSessions, target
		if err := s.InsertAccountAction(ctx, self); !errors.Is(err, identity.ErrForbidden) {
			t.Fatalf("self request = %v", err)
		}
		got, found, err := s.LockOpenAccountAction(ctx, target, identity.AccountSuspend)
		if err != nil || !found || got.ID != r.ID || got.RequestedBy != a {
			t.Fatalf("LockOpenAccountAction = %+v %v %v", got, found, err)
		}
		at := contractBase.Add(time.Hour)
		got.Status, got.ApprovedBy, got.ApprovedAt = identity.AccountActionApproved, &a, &at
		if err := s.UpdateAccountAction(ctx, got); !errors.Is(err, authz.ErrFourEyes) {
			t.Fatalf("self approval = %v", err)
		}
		got.ApprovedBy = &b
		if err := s.UpdateAccountAction(ctx, got); err != nil {
			t.Fatalf("approval: %v", err)
		}
		if _, found, _ := s.LockOpenAccountAction(ctx, target, identity.AccountSuspend); found {
			t.Fatal("an approved request is still open")
		}
		if err := s.InsertAccountAction(ctx, dup); err != nil {
			t.Fatalf("new request after the approval: %v", err)
		}
		all, _ := s.AccountActionsOf(ctx, target)
		if len(all) != 3 || all[0].Status != identity.AccountActionApproved || *all[0].ApprovedBy != b || all[0].ApprovedAt == nil {
			t.Fatalf("AccountActionsOf = %+v", all)
		}
	})
	t.Run("admin search, mfa flag, suspension, session mfa", func(t *testing.T) {
		t.Parallel()
		s, ctx := newWorld(t).s, t.Context()
		tag := uuid.NewV7().String()[:8]
		u := contractUser(tag + "-x@contract.test")
		u.FirstName, u.LastName = "Zeynep"+tag, "Öztürk"
		if err := s.InsertUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		v := contractUser(tag + "-y@contract.test")
		v.FirstName = "Zeynep" + tag
		if err := s.InsertUser(ctx, v); err != nil {
			t.Fatal(err)
		}
		byMail, _ := s.SearchUsers(ctx, identity.UserSearch{Email: u.EmailNormalized, Limit: 10})
		byName, _ := s.SearchUsers(ctx, identity.UserSearch{Name: "zeynep" + tag, Limit: 10})
		one, _ := s.SearchUsers(ctx, identity.UserSearch{Name: "zeynep" + tag, Limit: 1})
		next, _ := s.SearchUsers(ctx, identity.UserSearch{Name: "zeynep" + tag, After: &v.ID, Limit: 10})
		if len(byMail) != 1 || byMail[0].ID != u.ID || len(byName) != 2 || byName[0].ID != v.ID || len(one) != 1 || len(next) != 1 || next[0].ID != u.ID {
			t.Fatalf("search: mail %d name %d one %d next %d", len(byMail), len(byName), len(one), len(next))
		}
		if got, _ := s.SearchUsers(ctx, identity.UserSearch{Name: "zeynep" + tag + "%", Limit: 10}); len(got) != 0 {
			t.Fatal("LIKE wildcards are not escaped")
		}
		cur, _ := s.User(ctx, u.ID)
		at := contractBase.Add(time.Minute)
		cur.MFAEnabled, cur.Status, cur.SuspendedAt, cur.SuspensionReason = true, identity.StatusSuspended, &at, "spam"
		if err := s.UpdateUser(ctx, cur); err != nil {
			t.Fatal(err)
		}
		got, _ := s.User(ctx, u.ID)
		if !got.MFAEnabled || got.Status != identity.StatusSuspended || got.SuspendedAt == nil || got.SuspensionReason != "spam" {
			t.Fatalf("UpdateUser lost columns: %+v", got)
		}
		if sus, _ := s.SearchUsers(ctx, identity.UserSearch{Name: "zeynep" + tag, Status: identity.StatusSuspended, Limit: 10}); len(sus) != 1 {
			t.Fatalf("status filter: %d", len(sus))
		}
		sess := contractSession(v.ID, contractBase)
		if err := s.InsertSession(ctx, sess); err != nil {
			t.Fatal(err)
		}
		if ok, _ := s.MarkSessionMFA(ctx, u.ID, sess.ID, at); ok {
			t.Fatal("marked another user's session")
		}
		if ok, _ := s.MarkSessionMFA(ctx, v.ID, sess.ID, at); !ok {
			t.Fatal("MarkSessionMFA missed")
		}
		if x, _ := s.Session(ctx, sess.ID); x.MFAVerifiedAt == nil || !x.MFAVerifiedAt.Equal(at) {
			t.Fatalf("mfa_verified_at %v", x.MFAVerifiedAt)
		}
		// Cleared (BE-314): every unrevoked session of the account, no other
		// one's; a session that ended keeps what it was.
		second, ended, theirs := contractSession(v.ID, contractBase), contractSession(v.ID, contractBase), contractSession(u.ID, contractBase)
		for _, x := range []identity.Session{second, ended, theirs} {
			if err := s.InsertSession(ctx, x); err != nil {
				t.Fatal(err)
			}
			if ok, err := s.MarkSessionMFA(ctx, x.UserID, x.ID, at); !ok || err != nil {
				t.Fatalf("MarkSessionMFA = %v, %v", ok, err)
			}
		}
		if ok, err := s.RevokeSession(ctx, v.ID, ended.ID, at, identity.RevokeLogout); !ok || err != nil {
			t.Fatalf("RevokeSession = %v, %v", ok, err)
		}
		if err := s.ClearSessionsMFA(ctx, v.ID); err != nil {
			t.Fatal(err)
		}
		for id, want := range map[uuid.UUID]bool{sess.ID: false, second.ID: false, ended.ID: true, theirs.ID: true} {
			if x, err := s.Session(ctx, id); err != nil || (x.MFAVerifiedAt != nil) != want {
				t.Fatalf("after ClearSessionsMFA: verified %v (%v), want %v", x.MFAVerifiedAt, err, want)
			}
		}
	})
	t.Run("admin search role filters", func(t *testing.T) {
		// BE-190: the sign-up role and a platform role in effect (06 H-33:
		// a pending request or a revoked role does not count) narrow the
		// search; each filter combines with the name.
		t.Parallel()
		s, ctx := newWorld(t).s, t.Context()
		tag := uuid.NewV7().String()[:8]
		user := func(local string, p identity.Persona) identity.User {
			t.Helper()
			u := contractUser(tag + "-" + local + "@contract.test")
			u.FirstName, u.Persona = "Rol"+tag, p
			if err := s.InsertUser(ctx, u); err != nil {
				t.Fatal(err)
			}
			return u
		}
		stu, com, mod, pend, gone := user("s", identity.PersonaStudent), user("c", identity.PersonaCompany),
			user("m", identity.PersonaPlatform), user("p", identity.PersonaPlatform), user("g", identity.PersonaPlatform)
		now := contractBase
		for _, r := range []identity.RoleAssignment{
			{ID: uuid.NewV7(), UserID: mod.ID, Role: authz.PlatformModerator, Reason: "moderation", Status: identity.RoleActive,
				RequestedBy: &stu.ID, RequestedAt: now, GrantedAt: &now},
			{ID: uuid.NewV7(), UserID: pend.ID, Role: authz.PlatformModerator, Reason: "awaiting approval", Status: identity.RolePending,
				RequestedBy: &stu.ID, RequestedAt: now},
			{ID: uuid.NewV7(), UserID: gone.ID, Role: authz.PlatformModerator, Reason: "former moderator", Status: identity.RoleRevoked,
				RequestedBy: &stu.ID, RequestedAt: now, GrantedAt: &now, RevokeReason: "role ended", RevokedBy: &com.ID, RevokedAt: &now},
		} {
			if err := s.InsertRoleAssignment(ctx, r); err != nil {
				t.Fatalf("%s: %v", r.Status, err)
			}
		}
		found := func(q identity.UserSearch) []uuid.UUID {
			t.Helper()
			q.Name, q.Limit = "rol"+tag, 10
			got, err := s.SearchUsers(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			out := make([]uuid.UUID, len(got))
			for i, u := range got {
				out[i] = u.ID
			}
			return out
		}
		if got := found(identity.UserSearch{Persona: identity.PersonaCompany}); !slices.Equal(got, []uuid.UUID{com.ID}) {
			t.Fatalf("persona company = %v", got)
		}
		if got := found(identity.UserSearch{Persona: identity.PersonaPlatform}); len(got) != 3 {
			t.Fatalf("persona platform = %v", got)
		}
		if got := found(identity.UserSearch{PlatformRole: authz.PlatformModerator}); !slices.Equal(got, []uuid.UUID{mod.ID}) {
			t.Fatalf("moderators in effect = %v, want only %v", got, mod.ID)
		}
		if got := found(identity.UserSearch{PlatformRole: authz.PlatformAdmin}); len(got) != 0 {
			t.Fatalf("platform admins = %v", got)
		}
		if got := found(identity.UserSearch{PlatformRole: authz.PlatformModerator, Persona: identity.PersonaStudent}); len(got) != 0 {
			t.Fatalf("both filters = %v", got)
		}
	})
	t.Run("phones and SMS codes", func(t *testing.T) {
		t.Parallel()
		phoneContract(t, newWorld(t).s)
	})
	t.Run("unverified accounts (BE-265)", func(t *testing.T) {
		t.Parallel()
		unverifiedContract(t, newWorld(t).s)
	})
}

// unverifiedContract: EraseUnverified erases the pending accounts
// registered and last unsuspended before the cut-off that hold no open
// verification link issued since, oldest first, up to the limit; it
// deletes their tokens and frees their address. A later change of the row
// (a failed sign-in), a reset link and a replaced link do not keep an
// account; an active account, a newer open verification link, a later
// unsuspension and a cut-off before the registrations do.
func unverifiedContract(t *testing.T, s identity.Store) {
	t.Helper()
	ctx := t.Context()
	insert := func(status identity.Status) identity.User {
		t.Helper()
		u := contractUser(uuid.NewV7().String() + "@contract.test")
		u.Status = status
		if err := s.InsertUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		got, err := s.User(ctx, u.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	oldest, kept, second, unsuspended, active := insert(identity.StatusPendingEmail), insert(identity.StatusPendingEmail),
		insert(identity.StatusPendingEmail), insert(identity.StatusPendingEmail), insert(identity.StatusActive)
	first := oldest.CreatedAt
	cutoff := active.CreatedAt.Add(time.Microsecond) // every account registered before it
	link := func(u identity.User, p identity.TokenPurpose, created time.Time, consumed bool) identity.EmailToken {
		t.Helper()
		_, h, _ := token.New()
		x := identity.EmailToken{ID: uuid.NewV7(), UserID: u.ID, Purpose: p, KeyID: "k1", TokenHash: h,
			ExpiresAt: created.Add(24 * time.Hour), CreatedAt: created}
		if consumed {
			x.ConsumedAt = &created
		}
		if err := s.InsertEmailToken(ctx, x); err != nil {
			t.Fatal(err)
		}
		return x
	}
	gone := link(oldest, identity.PurposeAccountEmail, first, false)
	link(kept, identity.PurposeAccountEmail, cutoff, false)                     // a verification link issued at the cut-off keeps it
	link(second, identity.PurposeAccountEmail, cutoff.Add(time.Minute), true)   // a newer link that was replaced does not…
	link(second, identity.PurposeAccountEmail, cutoff.Add(-time.Hour), false)   // …nor an open one issued before the cut-off…
	link(second, identity.PurposePasswordReset, cutoff.Add(time.Minute), false) // …nor a reset link anyone may ask for
	link(active, identity.PurposeAccountEmail, cutoff.Add(time.Minute), false)  // an active account's tokens are not this cleanup's
	second.FailedLogins = 1                                                     // a failed sign-in after the cut-off moves updated_at only
	if err := s.UpdateUser(ctx, second); err != nil {
		t.Fatal(err)
	}
	unsuspended.UnsuspendedAt = &cutoff // lifted at the cut-off: its window starts again
	if err := s.UpdateUser(ctx, unsuspended); err != nil {
		t.Fatal(err)
	}
	if u, _ := s.User(ctx, unsuspended.ID); u.UnsuspendedAt == nil || !u.UnsuspendedAt.Equal(cutoff) {
		t.Fatalf("unsuspended_at = %v, want %s", u.UnsuspendedAt, cutoff)
	}
	if ids, err := s.EraseUnverified(ctx, first.Add(-time.Second), cutoff, 10); err != nil || len(ids) != 0 {
		t.Fatalf("EraseUnverified before every registration = %v, %v", ids, err)
	}
	at := cutoff.Add(time.Hour).UTC().Truncate(time.Microsecond)
	if ids, err := s.EraseUnverified(ctx, cutoff, at, 1); err != nil || len(ids) != 1 || ids[0] != oldest.ID {
		t.Fatalf("EraseUnverified limit 1 = %v, %v; want the oldest account", ids, err)
	}
	if u, _ := s.User(ctx, oldest.ID); u.Status != identity.StatusErased || u.Email != "" || u.EmailNormalized != "" ||
		u.PasswordHash != "" || u.FirstName != "" || u.BirthDate != nil || u.ErasedAt == nil || !u.ErasedAt.Equal(at) {
		t.Fatalf("the oldest unverified account = %+v, want a tombstone erased at %s", u, at)
	}
	if _, err := s.EmailToken(ctx, gone.ID); !errors.Is(err, identity.ErrNotFound) {
		t.Fatalf("the erased account's token: %v", err)
	}
	if ids, err := s.EraseUnverified(ctx, cutoff, at, 10); err != nil || len(ids) != 1 || ids[0] != second.ID {
		t.Fatalf("EraseUnverified = %v, %v; want the second unverified account only", ids, err)
	}
	for id, want := range map[uuid.UUID]identity.Status{second.ID: identity.StatusErased, kept.ID: identity.StatusPendingEmail,
		unsuspended.ID: identity.StatusPendingEmail, active.ID: identity.StatusActive} {
		if u, _ := s.User(ctx, id); u.Status != want {
			t.Fatalf("account %s = %s, want %s", id, u.Status, want)
		}
	}
	if n, _ := s.DeleteUserEmailTokens(ctx, second.ID); n != 0 {
		t.Fatalf("the second account kept %d tokens", n)
	}
	again := contractUser(oldest.Email)
	if err := s.InsertUser(ctx, again); err != nil {
		t.Fatalf("the erased account's address is not free: %v", err)
	}
}

func ids(ss []identity.Session) []uuid.UUID {
	out := make([]uuid.UUID, len(ss))
	for i, s := range ss {
		out[i] = s.ID
	}
	return out
}

func TestStore_Contract_Mem(t *testing.T) {
	t.Parallel()
	storeContract(t, func(*testing.T) storeWorld { return storeWorld{s: identity.NewMemStore(ticking())} })
}
