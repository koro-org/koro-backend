package identity_test

import (
	"context"
	"encoding/base32"
	"slices"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/problem/problemtest"
	"koro/internal/platform/token"
)

// BE-319: the link of an address change stands for the proof it was asked for
// with, so it ends when the second step goes on or is replaced.

// endsEmailChange reports whether c turns a second step on or replaces it.
func (c secondStepChange) endsEmailChange() bool {
	return slices.Contains([]authz.Action{authz.IdentityMfaConfirm, authz.IdentityMfaChangeConfirm, authz.IdentitySmsMfaEnable,
		authz.IdentityPhoneVerify}, c.action)
}

// putLink opens a link of purpose for user at now, next to the public flow,
// and returns its token.
func putLink(t *testing.T, store identity.Store, now time.Time, user uuid.UUID, purpose identity.TokenPurpose, target string) string {
	t.Helper()
	_, random, err := token.New()
	if err != nil {
		t.Fatal(err)
	}
	raw := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(random)
	if err := store.InsertEmailToken(t.Context(), identity.EmailToken{ID: uuid.NewV7(), UserID: user, Purpose: purpose, TargetEmail: target,
		KeyID: "k1", TokenHash: token.Hash(raw), ExpiresAt: now.Add(30 * time.Minute), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	return raw
}

// linkOpen reports whether the link of raw can still be used.
func (e *env) linkOpen(t *testing.T, raw string) bool {
	t.Helper()
	l, found, err := e.store.EmailTokenByHash(t.Context(), token.Hash(raw))
	if err != nil || !found {
		t.Fatalf("EmailTokenByHash = %v, %v", found, err)
	}
	return l.ConsumedAt == nil
}

// wantAddress checks the address of user.
func (e *env) wantAddress(t *testing.T, user uuid.UUID, want string) {
	t.Helper()
	u, err := e.store.User(t.Context(), user)
	if err != nil || u.EmailNormalized != want {
		t.Fatalf("address %s, %v; want %s", u.EmailNormalized, err, want)
	}
}

// TestSecondStep_EndsTheEmailChange: an unconfirmed change of the address ends
// when the second step goes on or is replaced; turning a step off and new
// recovery codes leave it. A reset link stays open: it proves the address the
// account has, anybody may ask for another one, and the next sign-in asks for
// the second step anyway. Another account's link is not touched.
func TestSecondStep_EndsTheEmailChange(t *testing.T) {
	t.Parallel()
	const email, moved = "ada@example.com", "moved@example.com"
	for _, tc := range secondStepChanges() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newReauthEnv(t)
			ctx := t.Context()
			a, change := tc.setup(t, e, email)
			other := e.activeUser(t, "bora@example.com")
			now := e.clk.Now()
			link := putLink(t, e.store, now, a.UserID, identity.PurposeEmailChange, moved)
			reset := putLink(t, e.store, now, a.UserID, identity.PurposePasswordReset, "")
			theirs := putLink(t, e.store, now, other.ID, identity.PurposeEmailChange, "bora.moved@example.com")

			if _, err := change(ctx); err != nil {
				t.Fatal(err)
			}
			if !e.linkOpen(t, reset) || !e.linkOpen(t, theirs) {
				t.Fatalf("the reset link open %v, another account's link open %v; want both", e.linkOpen(t, reset), e.linkOpen(t, theirs))
			}
			if !tc.endsEmailChange() {
				if err := e.svc.ConfirmEmailChange(ctx, authz.Anonymous(), link); err != nil {
					t.Fatalf("the link: %v", err)
				}
				e.wantAddress(t, a.UserID, moved)
				return
			}
			problemtest.WantErr(t, e.svc.ConfirmEmailChange(ctx, authz.Anonymous(), link), identity.ErrInvalidToken)
			e.wantAddress(t, a.UserID, email)
			if err := e.svc.ConfirmPasswordReset(ctx, authz.Anonymous(), reset, otherPassword); err != nil {
				t.Fatalf("the reset link: %v", err)
			}
			res, err := e.svc.CreateSession(ctx, authz.Anonymous(), identity.Login{Email: email, Password: otherPassword, Client: identity.ClientWeb})
			if err != nil || !res.MFARequired || res.Token != "" {
				t.Fatalf("sign-in after the reset = %v, second step asked for %v", err, res.MFARequired)
			}
		})
	}
}

// TestSecondStep_EmailChangeAskedForBefore: a change of the address asked for
// with the password alone, before the account had a second step, is not
// confirmed after it. The link ends in the transaction that turns the step on.
// Asked for again with the proof of now, the change goes through.
func TestSecondStep_EmailChangeAskedForBefore(t *testing.T) {
	t.Parallel()
	const email, moved = "ada@example.com", "moved@example.com"
	for name, turnOn := range map[string]func(t *testing.T, e *reauthEnv, a authz.Actor) (again func() (identity.ReauthProof, string)){
		"SMS step": func(t *testing.T, e *reauthEnv, a authz.Actor) func() (identity.ReauthProof, string) {
			if _, err := e.svc.EnableSMSMFA(t.Context(), a, pwProof); err != nil {
				t.Fatal(err)
			}
			return func() (identity.ReauthProof, string) { return pwProof, e.changeCode(t, e.sms, a, testPhone) }
		},
		"authenticator": func(t *testing.T, e *reauthEnv, a authz.Actor) func() (identity.ReauthProof, string) {
			secret, _ := e.enableMFA(t, a)
			return func() (identity.ReauthProof, string) { return byCode(e.nextCode(t, secret)), "" }
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env, f, st := newTxEnv(t)
			e := &reauthEnv{env: env, sms: f}
			ctx := t.Context()
			u := e.activeUser(t, email)
			_, a := e.login(t, email, identity.ClientWeb)
			e.verifiedPhone(t, f, a, testPhone)
			ask := func(p identity.ReauthProof, phoneCode string) string {
				t.Helper()
				if err := e.svc.RequestEmailChange(t.Context(), a, moved, p, phoneCode); err != nil {
					t.Fatal(err)
				}
				return e.lastToken(t, "identity.email_change")
			}
			before := ask(pwProof, "")

			st.txs = map[string]any{}
			again := turnOn(t, e, a)
			if st.txs["e-mail links"] == nil || st.txs["e-mail links"] != st.txs["session renewed"] {
				t.Fatalf("transactions %v, want one", st.txs)
			}
			problemtest.WantErr(t, e.svc.ConfirmEmailChange(ctx, authz.Anonymous(), before), identity.ErrInvalidToken)
			e.wantAddress(t, u.ID, email)
			if n := e.noticesOf(t, identity.NoticeEmailChanged); n != 0 {
				t.Fatalf("%d notices of a change that did not happen", n)
			}

			if err := e.svc.ConfirmEmailChange(ctx, authz.Anonymous(), ask(again())); err != nil {
				t.Fatalf("asked for again: %v", err)
			}
			e.wantAddress(t, u.ID, moved)
		})
	}
}

// TestSecondStep_NoChangeKeepsTheEmailChange: what leaves the second step as
// it is leaves the link too: a refused change, an enrollment that is not
// confirmed, a number the sign-in does not use, a step that is already on and
// the number of the step verified again.
func TestSecondStep_NoChangeKeepsTheEmailChange(t *testing.T) {
	t.Parallel()
	const email, moved = "ada@example.com", "moved@example.com"
	wrong := identity.ReauthProof{Password: wrongPassword}

	t.Run("one after the other", func(t *testing.T) {
		t.Parallel()
		e := newReauthEnv(t)
		ctx := t.Context()
		u := e.activeUser(t, email)
		_, a := e.login(t, email, identity.ClientWeb)
		link := putLink(t, e.store, e.clk.Now(), u.ID, identity.PurposeEmailChange, moved)
		kept := func(when string) {
			t.Helper()
			if !e.linkOpen(t, link) {
				t.Fatalf("%s: the link ended", when)
			}
		}
		e.verifiedPhone(t, e.sms, a, testPhone2)
		e.verifiedPhone(t, e.sms, a, testPhone)
		kept("after another number with the step off")
		problemtest.WantErr(t, renewErr(e.svc.EnableSMSMFA(ctx, a, wrong)), identity.ErrReauthFailed)
		kept("after a wrong proof for the SMS step")
		enr, err := e.svc.EnrollTOTP(ctx, a, pwProof)
		if err != nil {
			t.Fatal(err)
		}
		kept("after an enrollment")
		_, r, err := e.svc.ConfirmTOTP(ctx, a, e.wrongCode(t, enr.Secret), pwProof, "")
		problemtest.WantErr(t, renewErr(r, err), identity.ErrInvalidMFACode)
		kept("after a wrong code")

		if _, err := e.svc.EnableSMSMFA(ctx, a, pwProof); err != nil {
			t.Fatal(err)
		}
		if e.linkOpen(t, link) {
			t.Fatal("the link is open after the step went on")
		}
		link = putLink(t, e.store, e.clk.Now(), u.ID, identity.PurposeEmailChange, moved)
		if _, err := e.svc.EnableSMSMFA(ctx, a, pwProof); err != nil {
			t.Fatal(err)
		}
		kept("turning the step on that is on")
		if _, err := e.svc.StartPhoneVerification(ctx, a, testPhone, pwProof, e.changeCode(t, e.sms, a, testPhone)); err != nil {
			t.Fatal(err)
		}
		e.sendSMS(t)
		if _, r, err := e.svc.ConfirmPhoneVerification(ctx, a, lastSMSCode(t, e.sms, testPhone)); err != nil || r != (identity.SessionRenewal{}) {
			t.Fatalf("the same number again = %v, %v", r, err)
		}
		kept("after the same number again")
	})

	// Another request turned the step on after this one's proof was accepted,
	// and the change of the address was asked for by the rules of the step.
	t.Run("turned on meanwhile", func(t *testing.T) {
		t.Parallel()
		e := newReauthEnv(t)
		ctx := t.Context()
		u := e.activeUser(t, email)
		_, a := e.login(t, email, identity.ClientWeb)
		e.verifiedPhone(t, e.sms, a, testPhone)
		var link string
		e.lock.armAfter(1, func() { // the first lock accepts the proof, the second writes
			now := e.clk.Now()
			if ok, err := e.store.SetSMSMFA(t.Context(), u.ID, &now); !ok || err != nil {
				t.Errorf("SetSMSMFA = %v, %v", ok, err)
			}
			link = putLink(t, e.store, now, u.ID, identity.PurposeEmailChange, moved)
		})
		if r, err := e.svc.EnableSMSMFA(ctx, a, pwProof); err != nil || r != (identity.SessionRenewal{}) {
			t.Fatalf("EnableSMSMFA = %v, %v; want no change", r, err)
		}
		if link == "" || !e.linkOpen(t, link) {
			t.Fatal("a request that changed nothing ended the link")
		}
	})
}

// TestSecondStep_NextToConfirmEmailChange: the change of the second step and
// the confirmation of a new address at once end as one after the other. The
// one that locks the account first wins: the step first, and the link the
// other request already found open is refused; the address first, and the step
// goes on with the new address in place.
func TestSecondStep_NextToConfirmEmailChange(t *testing.T) {
	t.Parallel()
	const email, moved = "ada@example.com", "moved@example.com"
	for _, tc := range secondStepChanges() {
		if !tc.endsEmailChange() {
			continue
		}
		setup := func(t *testing.T) (e *reauthEnv, a authz.Actor, change func(context.Context) (identity.SessionRenewal, error), link string) {
			t.Helper()
			e = newReauthEnv(t)
			a, change = tc.setup(t, e, email)
			return e, a, change, putLink(t, e.store, e.clk.Now(), a.UserID, identity.PurposeEmailChange, moved)
		}
		t.Run(tc.name+"/the step first", func(t *testing.T) {
			t.Parallel()
			e, a, change, link := setup(t)
			var r identity.SessionRenewal
			e.lock.arm(func() {
				var err error
				if r, err = change(t.Context()); err != nil {
					t.Error(err)
				}
			})
			problemtest.WantErr(t, e.svc.ConfirmEmailChange(t.Context(), authz.Anonymous(), link), identity.ErrInvalidToken)
			if r.Token == "" {
				t.Fatal("the second step did not change")
			}
			e.wantAddress(t, a.UserID, email)
		})
		t.Run(tc.name+"/the address first", func(t *testing.T) {
			t.Parallel()
			e, a, change, link := setup(t)
			e.lock.armAfter(tc.locksBeforeTheWrite(), func() {
				if err := e.svc.ConfirmEmailChange(t.Context(), authz.Anonymous(), link); err != nil {
					t.Error(err)
				}
			})
			if r, err := change(t.Context()); err != nil || r.Token == "" {
				t.Fatalf("the change of the second step = %v", err)
			}
			e.wantAddress(t, a.UserID, moved)
		})
	}
}
