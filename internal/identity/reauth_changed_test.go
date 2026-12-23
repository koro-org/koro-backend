package identity_test

import (
	"context"
	"testing"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/problem/problemtest"
)

// TestReauth_EndsWithThePassword (BE-269): the password is proven before
// the transaction, so a reset or the operator's promotion can commit
// between the proof and the write. changeMyPassword and requestEmailChange
// then write nothing: the password the reset set (none after a promotion)
// stays, no address change opens and the sessions stay closed. Every other
// R operation: TestReauthDenied_EveryIdentityROperation.
func TestReauth_EndsWithThePassword(t *testing.T) {
	t.Parallel()
	const address = "ada@koro.test"
	for changeName, change := range map[string]func(t *testing.T, e *reauthEnv){
		"password reset": func(t *testing.T, e *reauthEnv) {
			if err := e.svc.RequestPasswordReset(t.Context(), authz.Anonymous(), address); err != nil {
				t.Error(err)
			}
			if err := e.svc.ConfirmPasswordReset(t.Context(), authz.Anonymous(), e.lastToken(t, "identity.password_reset"), otherPassword); err != nil {
				t.Error(err)
			}
		},
		"promotion by the operator": func(t *testing.T, e *reauthEnv) {
			seeds := bootstrapSeeds()
			seeds[0].PromoteReason = promoteReason
			if _, err := newBootstrapper(t, e.env).Run(t.Context(), seeds); err != nil {
				t.Error(err)
			}
		},
	} {
		for opName, op := range map[authz.Action]func(ctx context.Context, e *reauthEnv, a authz.Actor) error{
			authz.IdentityPasswordChange: func(ctx context.Context, e *reauthEnv, a authz.Actor) error {
				return renewErr(e.svc.ChangePassword(ctx, a, identity.PasswordChange{CurrentPassword: goodPassword, NewPassword: newPassword}))
			},
			authz.IdentityEmailChangeRequest: func(ctx context.Context, e *reauthEnv, a authz.Actor) error {
				return e.svc.RequestEmailChange(ctx, a, "other@koro.test", pwProof, "")
			},
		} {
			t.Run(changeName+"/"+string(opName), func(t *testing.T) {
				t.Parallel()
				e := newReauthEnv(t)
				u := e.activeUser(t, address)
				_, a := e.login(t, address, identity.ClientWeb)
				var changed identity.User
				var events, tasks int
				e.lock.arm(func() {
					change(t, e)
					changed = e.accountOf(t, address)
					events, tasks = len(e.out.Events()), len(e.q.Tasks())
				})
				problemtest.WantErr(t, op(t.Context(), e, a), identity.ErrReauthFailed)

				cur := e.accountOf(t, address)
				if changed.ID != u.ID || cur.PasswordHash != changed.PasswordHash || cur.PasswordHash == u.PasswordHash {
					t.Fatal("the earlier password's request changed the password")
				}
				if n := e.liveSessions(t, u.ID); n != 0 {
					t.Fatalf("%d live sessions, want none", n)
				}
				if len(e.out.Events()) != events || len(e.q.Tasks()) != tasks {
					t.Fatal("a link or a notice of the refused request went out")
				}
				ev := e.audit.of(string(opName))
				if len(ev) != 1 || ev[0].Outcome != audit.Denied || ev[0].Reason != audit.ReasonReauthFailed {
					t.Fatalf("audit = %+v, want one denied record", ev)
				}
			})
		}
	}
}

// TestSendMFALoginSMS_AccountChangedMeanwhile: a challenge whose password
// changes while its code is being issued sends none (BE-269).
func TestSendMFALoginSMS_AccountChangedMeanwhile(t *testing.T) {
	t.Parallel()
	for name, change := range accountChanges {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const address = "ada@koro.test"
			e := newReauthEnv(t)
			u := e.smsMFAUser(t, e.sms, address, testPhone)
			ch := e.passwordStep(t, address, identity.ClientWeb)
			tasks := len(e.q.Tasks())
			e.lock.arm(func() {
				change(&u)
				if err := e.store.UpdateUser(t.Context(), u); err != nil {
					t.Error(err)
				}
			})
			_, err := e.svc.SendMFALoginSMS(t.Context(), authz.Anonymous(), ch.ID)
			problemtest.WantErr(t, err, identity.ErrMFALoginFailed)
			if len(e.q.Tasks()) != tasks {
				t.Fatal("a sign-in code was queued")
			}
		})
	}
}
