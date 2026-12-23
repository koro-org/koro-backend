package identity_test

import (
	"errors"
	"testing"

	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/problem"
	"koro/internal/platform/problem/problemtest"
)

// TestPasswordMinLength_Configured (BE-237): Deps.PasswordMinLen is the
// shortest password of registration and change (reset shares the check);
// 0 is the default 8, whose refusal names the minimum; a listed or
// personal password has its own code; a value outside 6–64 stops
// identity.New.
func TestPasswordMinLength_Configured(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const six = "Kx9#mz"

	demo := newEnv(t, func(d *identity.Deps) { d.PasswordMinLen = 6 })
	reg := demo.registration("alt.sinir@example.com")
	reg.Password = six
	if err := demo.svc.Register(ctx, authz.Anonymous(), reg); err != nil {
		t.Fatalf("six characters at PASSWORD_MIN_LENGTH=6: %v", err)
	}
	demo.activeUser(t, "degisim@example.com")
	_, a := demo.login(t, "degisim@example.com", identity.ClientWeb)
	if err := renewErr(demo.svc.ChangePassword(ctx, a, identity.PasswordChange{CurrentPassword: goodPassword, NewPassword: "Pq7!ws"})); err != nil {
		t.Fatalf("change to six characters at 6: %v", err)
	}
	if err := renewErr(demo.svc.ChangePassword(ctx, a, identity.PasswordChange{CurrentPassword: "Pq7!ws", NewPassword: "Pq7!w"})); !errors.Is(err, identity.ErrWeakPassword) {
		t.Fatalf("five characters at 6 = %v, want %v", err, identity.ErrWeakPassword)
	}

	def := newEnv(t)
	reg = def.registration("varsayilan@example.com")
	reg.Password = six
	err := def.svc.Register(ctx, authz.Anonymous(), reg)
	problemtest.WantErr(t, err, identity.ErrWeakPassword)
	if pe, ok := errors.AsType[*problem.Error](err); !ok || len(pe.Fields()) != 1 || pe.Fields()[0].Message != "must be at least 8 characters" {
		t.Fatalf("default minimum error = %v", err)
	}
	reg.Password = "Merve2024"
	problemtest.WantErr(t, def.svc.Register(ctx, authz.Anonymous(), reg), identity.ErrPasswordTooCommon)
	reg.Password = "Yilmaz.Kx9#"
	problemtest.WantErr(t, def.svc.Register(ctx, authz.Anonymous(), reg), identity.ErrPasswordPersonal)

	var d identity.Deps
	newEnv(t, func(x *identity.Deps) { d = *x })
	for _, n := range []int{-1, 5, 65} {
		d.PasswordMinLen = n
		if _, err := identity.New(d); err == nil {
			t.Fatalf("identity.New with PasswordMinLen %d succeeded", n)
		}
	}
}
