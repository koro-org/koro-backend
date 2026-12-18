package identity_test

import (
	"testing"
	"uuid"

	"koro/internal/authz"
	"koro/internal/platform/domainevent"
)

// verifiedEvents returns the UserIDs of the committed user.email_verified
// events.
func (e *env) verifiedEvents(t *testing.T) []uuid.UUID {
	t.Helper()
	var out []uuid.UUID
	for _, ev := range e.out.Events() {
		if ev.Topic != domainevent.TopicUserEmailVerified {
			continue
		}
		p, err := domainevent.Decode[domainevent.UserEmailVerified](ev)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, p.UserID)
	}
	return out
}

// TestEmailVerified_EventOnFirstVerification (BE-267): the transaction that
// first proves an account's address (confirmEmail, or a password reset of
// a pending account) writes user.email_verified; registering and a later
// reset of a verified account write none (consent releases the İYS
// submissions that waited for the address on it).
func TestEmailVerified_EventOnFirstVerification(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	if err := e.svc.Register(ctx, authz.Anonymous(), e.registration("confirm@example.com")); err != nil {
		t.Fatal(err)
	}
	if got := e.verifiedEvents(t); len(got) != 0 {
		t.Fatalf("registration wrote user.email_verified for %v", got)
	}
	tok := e.lastToken(t, "identity.verify_email")
	if err := e.svc.ConfirmEmail(ctx, authz.Anonymous(), tok); err != nil {
		t.Fatal(err)
	}
	confirmed, _, err := e.svc.FindByEmail(ctx, "confirm@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if got := e.verifiedEvents(t); len(got) != 1 || got[0] != confirmed {
		t.Fatalf("user.email_verified after confirmEmail = %v, want [%s]", got, confirmed)
	}
	if c, err := e.svc.Contact(ctx, confirmed); err != nil || !c.Verified {
		t.Fatalf("contact after confirmEmail = %+v, %v; want verified", c, err)
	}

	// A pending account proves its address with a password reset.
	if err := e.svc.Register(ctx, authz.Anonymous(), e.registration("reset@example.com")); err != nil {
		t.Fatal(err)
	}
	pending, _, err := e.svc.FindByEmail(ctx, "reset@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if c, err := e.svc.Contact(ctx, pending); err != nil || c.Verified {
		t.Fatalf("contact of a pending account = %+v, %v; want unverified", c, err)
	}
	if err := e.svc.RequestPasswordReset(ctx, authz.Anonymous(), "reset@example.com"); err != nil {
		t.Fatal(err)
	}
	newPW := "Yeni-Ve-Uzun-Parola-4821"
	if err := e.svc.ConfirmPasswordReset(ctx, authz.Anonymous(), e.lastToken(t, "identity.password_reset"), newPW); err != nil {
		t.Fatal(err)
	}
	if got := e.verifiedEvents(t); len(got) != 2 || got[1] != pending {
		t.Fatalf("user.email_verified after the reset = %v, want the pending account last", got)
	}

	// A verified account's reset proves nothing new.
	if err := e.svc.RequestPasswordReset(ctx, authz.Anonymous(), "confirm@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.ConfirmPasswordReset(ctx, authz.Anonymous(), e.lastToken(t, "identity.password_reset"), newPW+"x"); err != nil {
		t.Fatal(err)
	}
	if got := e.verifiedEvents(t); len(got) != 2 {
		t.Fatalf("user.email_verified of an already verified account: %v", got)
	}
}
