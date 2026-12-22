package identity_test

import (
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/httpx"
	"koro/internal/platform/obs"
	"koro/internal/platform/problem"
	"koro/internal/platform/problem/problemtest"
)

// signInFailureSeries are the series of koro_signin_failed_total, "step/reason".
var signInFailureSeries = []string{
	"password/account_changed", "password/email_not_verified", "password/invalid_credentials",
	"password/locked", "password/suspended", "password/unknown_account",
	"second_factor/account_changed", "second_factor/invalid_mfa_code", "second_factor/locked",
	"second_factor/unknown_challenge",
}

// signInFailures reads koro_signin_failed_total of e's process.
func (e *env) signInFailures() map[string]uint64 {
	out := map[string]uint64{}
	for _, c := range e.mod.SignInFailureCounters() {
		out[c.Labels[0]+"/"+c.Labels[1]] = c.Value
	}
	return out
}

// wantCounted runs call and checks that it added one to series, "" to none.
func (e *env) wantCounted(t *testing.T, name, series string, call func()) {
	t.Helper()
	want := e.signInFailures()
	call()
	if series != "" {
		want[series]++
	}
	if got := e.signInFailures(); !maps.Equal(got, want) {
		t.Errorf("%s: counters %v, want %v", name, got, want)
	}
}

// TestSignInFailed_SeriesStartAtZero: every series exists before the first
// sign-in, so increase() sees the first failure; nothing else ever appears.
func TestSignInFailed_SeriesStartAtZero(t *testing.T) {
	t.Parallel()
	got := newEnv(t).signInFailures()
	if len(got) != len(signInFailureSeries) {
		t.Fatalf("%d series: %v, want %d", len(got), got, len(signInFailureSeries))
	}
	for _, s := range signInFailureSeries {
		if n, ok := got[s]; !ok || n != 0 {
			t.Errorf("%s = %d, %v; want 0", s, n, ok)
		}
	}
}

// TestSignInFailed_PasswordStepAnswersAlike: each state of the account has
// its own reason in the counter, while the HTTP answer (status, headers,
// body), the argon2id work and the time (the production timer, in a
// synctest bubble) are the same for all of them. The count is in before the
// floor lets the answer go. Neither counters nor logs name the address.
func TestSignInFailed_PasswordStepAnswersAlike(t *testing.T) {
	t.Parallel()
	sharedHasher() // outside the bubble: the shared hasher's semaphore must not belong to it
	const verifyTime = 200 * time.Millisecond
	synctest.Test(t, func(t *testing.T) {
		logs := &strings.Builder{}
		e := newEnv(t, func(d *identity.Deps) {
			d.Pace = nil // the production timer
			d.Hasher = slowVerifier{PasswordHasher: d.Hasher, d: verifyTime}
			d.Log = obs.NewLogger(logs, obs.LoggerOptions{})
		})
		app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: sessionActors{svc: e.svc}})
		if err != nil {
			t.Fatal(err)
		}
		identity.Register(app.V1, e.svc)
		reasons := map[string]string{
			"unknown address":            "unknown_account",
			"wrong password":             "invalid_credentials",
			"unverified, right password": "email_not_verified",
			"unverified, wrong password": "invalid_credentials",
			"without a password":         "unknown_account",
			"suspended, right password":  "suspended",
			"locked, right password":     "locked",
		}
		states := e.signInStates(t)
		logs.Reset() // the set-up's own lines
		answers := map[string][]string{}
		for name, reason := range reasons {
			in, ok := states[name]
			if !ok {
				t.Fatalf("no state %q", name)
			}
			e.wantCounted(t, name, "password/"+reason, func() {
				before, start := e.signInFailures(), time.Now()
				done := make(chan string, 1)
				go func() {
					rec := campusCall(t, app.Handler(), http.MethodPost, "/auth/sessions", campusIP, "",
						map[string]string{"email": in.Email, "password": in.Password})
					id := rec.Header().Get("X-Request-Id")
					rec.Header().Del("X-Request-Id")
					done <- fmt.Sprint(rec.Code, rec.Header(), strings.ReplaceAll(rec.Body.String(), id, ""))
				}()
				synctest.Wait()
				time.Sleep(verifyTime)
				synctest.Wait() // blocked on the floor
				if maps.Equal(before, e.signInFailures()) {
					t.Errorf("%s: not counted while the floor holds the answer", name)
				}
				answer := <-done
				answers[answer] = append(answers[answer], name)
				if took := time.Since(start); took != verifyTime+identity.AnswerFloor {
					t.Errorf("%s: answered after %v, want %v", name, took, verifyTime+identity.AnswerFloor)
				}
			})
		}
		if len(answers) != 1 {
			t.Errorf("the answers differ by state: %v", answers)
		}
		for a := range answers {
			if !strings.HasPrefix(a, "401") || !strings.Contains(a, "identity.invalid_credentials") {
				t.Errorf("answer %q, want 401 identity.invalid_credentials", a)
			}
		}
		hasNoSecret(t, "log", logs.String(), "@example.com")
	})
}

// TestSignInFailed_NotCounted: a sign-in that succeeds, one without a
// verdict and one over the address's limit are no failed sign-ins.
func TestSignInFailed_NotCounted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.activeUser(t, "ada@example.com")
	e.wantCounted(t, "success", "", func() {
		if err := e.signIn(t, "ada@example.com", goodPassword); err != nil {
			t.Error(err)
		}
	})
	e.wantCounted(t, "an invalid device label", "", func() {
		_, err := e.svc.CreateSession(t.Context(), authz.Anonymous(), identity.Login{
			Email: "ada@example.com", Password: wrongPassword, DeviceLabel: strings.Repeat("x", 101)})
		if err == nil {
			t.Error("accepted")
		}
	})
	e.spendSignIns(t, campusIP)
	e.wantCounted(t, "rate limited", "", func() {
		_, err := e.signInFromIP(t.Context(), campusIP, "ada@example.com", wrongPassword)
		problemtest.WantErr(t, err, problem.ErrRateLimited)
	})
}

// TestSignInFailed_SecondStep: each refusal of completeMfaLogin has its
// reason in the counter and the one answer, identity.mfa_login_failed.
func TestSignInFailed_SecondStep(t *testing.T) {
	t.Parallel()
	const address = "ada@example.com"
	us := &userRaceStore{}
	e := newEnv(t, func(d *identity.Deps) { us.Store = d.Store; d.Store = us })
	_, _, secret, _ := e.mfaUser(t, address)
	begin := func() string { return e.passwordStep(t, address, identity.ClientWeb).ID }
	refused := func(name, reason string, in identity.MFALogin) {
		t.Helper()
		e.wantCounted(t, name, "second_factor/"+reason, func() {
			_, err := e.svc.CompleteMFALogin(t.Context(), authz.Anonymous(), in)
			problemtest.WantErr(t, err, identity.ErrMFALoginFailed)
		})
	}
	change := func(f func(*identity.User)) {
		t.Helper()
		u := e.accountOf(t, address)
		f(&u)
		if err := e.store.UpdateUser(t.Context(), u); err != nil {
			t.Fatal(err)
		}
	}
	now := e.clk.Now()
	suspend := func() {
		change(func(u *identity.User) { u.Status, u.SuspendedAt = identity.StatusSuspended, &now })
	}
	lock := func() {
		until := e.clk.Now().Add(time.Hour)
		change(func(u *identity.User) { u.FailedLogins, u.LockedUntil = 5, &until })
	}
	restore := func() {
		change(func(u *identity.User) {
			u.Status, u.SuspendedAt, u.FailedLogins, u.LockedUntil = identity.StatusActive, nil, 0, nil
		})
	}
	meanwhile := func(f func()) {
		us.mu.Lock()
		defer us.mu.Unlock()
		us.next = f
	}

	refused("unknown challenge", "unknown_challenge", identity.MFALogin{ChallengeID: uuid.NewV4().String(), TOTPCode: "123456"})
	ch := begin()
	refused("wrong TOTP code", "invalid_mfa_code", identity.MFALogin{ChallengeID: ch, TOTPCode: "12345x"})
	refused("wrong recovery code", "invalid_mfa_code", identity.MFALogin{ChallengeID: ch, RecoveryCode: "AAAA-AAAA-AAAA"})
	refused("a factor the account lacks", "invalid_mfa_code", identity.MFALogin{ChallengeID: ch, SMSCode: "123456"})
	e.wantCounted(t, "the right code", "", func() {
		if _, err := e.svc.CompleteMFALogin(t.Context(), authz.Anonymous(), identity.MFALogin{ChallengeID: ch, TOTPCode: e.nextCode(t, secret)}); err != nil {
			t.Error(err)
		}
	})
	refused("used challenge", "unknown_challenge", identity.MFALogin{ChallengeID: ch, TOTPCode: "123456"})

	ch = begin()
	e.clk.Advance(identity.ChallengeTTL)
	refused("expired challenge", "unknown_challenge", identity.MFALogin{ChallengeID: ch, TOTPCode: "123456"})

	for _, c := range []struct {
		name, reason string
		apply        func()
	}{
		{"suspended", "account_changed", suspend},
		{"locked", "locked", lock},
	} {
		ch = begin()
		c.apply()
		refused(c.name+" since the password step", c.reason, identity.MFALogin{ChallengeID: ch, TOTPCode: e.nextCode(t, secret)})
		restore()

		ch = begin()
		code := e.nextCode(t, secret)
		meanwhile(c.apply)
		refused(c.name+" while the code was checked", c.reason, identity.MFALogin{ChallengeID: ch, TOTPCode: code})
		restore()
	}
}

// TestSignInFailed_ChangedMeanwhile: the right password of an account that
// was suspended or locked while the sign-in ran.
func TestSignInFailed_ChangedMeanwhile(t *testing.T) {
	t.Parallel()
	const address = "ada@example.com"
	for reason, change := range map[string]func(*identity.User, time.Time){
		"account_changed": func(u *identity.User, now time.Time) { u.Status, u.SuspendedAt = identity.StatusSuspended, &now },
		"locked":          func(u *identity.User, now time.Time) { until := now.Add(time.Hour); u.LockedUntil = &until },
	} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			e, rs := raceEnv(t)
			e.activeUser(t, address)
			rs.arm(func() {
				u := e.accountOf(t, address)
				change(&u, e.clk.Now())
				if err := e.store.UpdateUser(t.Context(), u); err != nil {
					t.Error(err)
				}
			})
			e.wantCounted(t, reason, "password/"+reason, func() {
				problemtest.WantErr(t, e.signIn(t, address, goodPassword), identity.ErrInvalidCredentials)
			})
		})
	}
}
