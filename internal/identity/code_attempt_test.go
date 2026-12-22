package identity_test

import (
	"crypto/sha256"
	"encoding/base32"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/identity"
	"koro/internal/platform/problem/problemtest"
	"koro/internal/platform/token"
)

// Recovery codes of 128 bits next to the earlier ones, and SMS codes that
// answer only where they were asked for (BE-310).

// recoveryShape is a recovery code as it is shown: 26 base32 characters (128
// bits) in five groups.
var recoveryShape = regexp.MustCompile(`^[a-z2-7]{5}(-[a-z2-7]{5}){3}-[a-z2-7]{6}$`)

// maxRecoveryInput is the maxLength of recovery_code in the contract; the
// clients take it from there.
const maxRecoveryInput = 32

// TestRecoveryCodes_128Bits: the codes of a confirmation and of a renewal are
// different, carry 128 random bits and fit the field of the contract as they
// are shown.
func TestRecoveryCodes_128Bits(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	_, a, secret, codes := e.mfaUser(t, "long@example.com")
	fresh, _, err := e.svc.RegenerateRecoveryCodes(t.Context(), a, identity.ReauthProof{TOTPCode: e.nextCode(t, secret)})
	if err != nil {
		t.Fatal(err)
	}
	coder := base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)
	seen := map[string]bool{}
	for _, c := range slices.Concat(codes, fresh) {
		if !recoveryShape.MatchString(c) || len(c) > maxRecoveryInput {
			t.Fatalf("a recovery code of %d characters does not have the shape %s", len(c), recoveryShape)
		}
		b, err := coder.DecodeString(strings.ReplaceAll(c, "-", ""))
		if err != nil || len(b)*8 != 128 {
			t.Fatalf("a recovery code holds %d bits (%v), want 128", len(b)*8, err)
		}
		if seen[string(b)] {
			t.Fatal("the same recovery code twice")
		}
		seen[string(b)] = true
	}
}

// earlierRecoveryCode is a recovery code as accounts held them before: 16
// characters, xxxx-xxxx-xxxx-xxxx, stored as SHA-256(domain ‖ user ID ‖ the
// characters).
func earlierRecoveryCode(userID uuid.UUID, c string) (shown string, hash []byte) {
	h := sha256.New()
	h.Write([]byte("koro/identity/recovery-code/v1"))
	h.Write(userID[:])
	h.Write([]byte(c))
	return c[0:4] + "-" + c[4:8] + "-" + c[8:12] + "-" + c[12:16], h.Sum(nil)
}

// TestRecoveryCode_EarlierCodesUntilRenewed: the codes an account already
// holds go on working, each once, however they are typed; a renewal ends
// them. Every refusal is the same, whichever length was typed.
func TestRecoveryCode_EarlierCodesUntilRenewed(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	u, a, secret, current := e.mfaUser(t, "earlier@example.com")
	raw := []string{"abcdefghijklmnop", "qrstuvwxyz234567", "a2b3c4d5e6f7g2h3"}
	shown, hashes := make([]string, len(raw)), make([][]byte, len(raw))
	for i, c := range raw {
		shown[i], hashes[i] = earlierRecoveryCode(u.ID, c)
	}
	if err := e.store.ReplaceRecoveryCodes(ctx, u.ID, hashes, e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	login := func(code string) error {
		t.Helper()
		res, err := e.svc.CreateSession(ctx, authz.Anonymous(), identity.Login{Email: u.Email, Password: goodPassword, Client: identity.ClientMobile})
		if err != nil || !res.MFARequired {
			t.Fatalf("password step = %+v, %v; want a challenge", res, err)
		}
		_, err = e.svc.CompleteMFALogin(ctx, authz.Anonymous(), identity.MFALogin{ChallengeID: res.Challenge.ID, RecoveryCode: code})
		return err
	}
	if err := login(shown[0]); err != nil {
		t.Fatalf("an earlier code: %v", err)
	}
	problemtest.WantErr(t, login(shown[0]), identity.ErrMFALoginFailed)
	if err := login(" " + strings.ToUpper(raw[1]) + " "); err != nil {
		t.Fatalf("an earlier code in upper case without dashes: %v", err)
	}

	fresh, _, err := e.svc.RegenerateRecoveryCodes(ctx, a, identity.ReauthProof{TOTPCode: e.nextCode(t, secret)})
	if err != nil {
		t.Fatal(err)
	}
	want := login("abcde") // no recovery code at all
	problemtest.WantErr(t, want, identity.ErrMFALoginFailed)
	for name, code := range map[string]string{
		"an earlier code after the renewal": shown[2],
		"a long code that was replaced":     current[0],
	} {
		err := login(code)
		problemtest.WantErr(t, err, identity.ErrMFALoginFailed)
		if err.Error() != want.Error() {
			t.Fatalf("%s = %q, want the refusal of any other text: %q", name, err, want)
		}
	}
	if err := login(strings.ToUpper(strings.ReplaceAll(fresh[0], "-", " "))); err != nil {
		t.Fatalf("a new code with spaces, in upper case: %v", err)
	}
	problemtest.WantErr(t, login(fresh[0]), identity.ErrMFALoginFailed)
}

// smsLogin is the SMS second step of email's account (its number: testPhone).
type smsLogin struct {
	*env
	email string
	last  func() string
}

func (s smsLogin) begin(t *testing.T) identity.MFAChallenge {
	t.Helper()
	return s.passwordStep(t, s.email, identity.ClientMobile)
}

// send asks for the SMS code of ch and returns it.
func (s smsLogin) send(t *testing.T, ch identity.MFAChallenge) string {
	t.Helper()
	if _, err := s.svc.SendMFALoginSMS(t.Context(), authz.Anonymous(), ch.ID); err != nil {
		t.Fatalf("SendMFALoginSMS: %v", err)
	}
	s.sendSMS(t)
	return s.last()
}

func (s smsLogin) complete(t *testing.T, ch identity.MFAChallenge, code string) error {
	t.Helper()
	_, err := s.svc.CompleteMFALogin(t.Context(), authz.Anonymous(), identity.MFALogin{ChallengeID: ch.ID, SMSCode: code})
	return err
}

func newSMSLogin(t *testing.T, email string) (smsLogin, identity.User) {
	t.Helper()
	e, f := smsEnv(t)
	u := e.smsMFAUser(t, f, email, testPhone)
	return smsLogin{env: e, email: email, last: func() string { return lastSMSCode(t, f, testPhone) }}, u
}

// TestSMSLogin_CodeOfItsOwnSignIn: of two open sign-ins of an account, the
// SMS code of A completes A and not B; there it is refused like any wrong
// code and leaves the code and its tries to A.
func TestSMSLogin_CodeOfItsOwnSignIn(t *testing.T) {
	t.Parallel()
	s, u := newSMSLogin(t, "two.signins@example.com")
	a, b := s.begin(t), s.begin(t)
	code := s.send(t, a)
	wrong, other := s.complete(t, b, "000000"), s.complete(t, b, code)
	problemtest.WantErr(t, other, identity.ErrMFALoginFailed)
	if wrong == nil || other.Error() != wrong.Error() {
		t.Fatalf("the code of A in B = %v, a wrong code = %v; want the same refusal", other, wrong)
	}
	if cur, _ := s.store.User(t.Context(), u.ID); cur.FailedLogins != 2 {
		t.Fatalf("%d failures after two wrong codes", cur.FailedLogins)
	}
	if open, found, err := s.store.OpenSMSCode(t.Context(), u.ID, identity.SMSLogin); err != nil || !found || open.Attempts != 0 {
		t.Fatalf("the code of A after B's attempts = %d tries, %v, %v; want it open and untried", open.Attempts, found, err)
	}
	if err := s.complete(t, a, code); err != nil {
		t.Fatalf("the code of A in A: %v", err)
	}
}

// TestSMSLogin_SendAgain: a second code of the same sign-in replaces the
// first; a code sent for another sign-in ends it too, and each answers only
// its own.
func TestSMSLogin_SendAgain(t *testing.T) {
	t.Parallel()
	s, _ := newSMSLogin(t, "send.again@example.com")
	a := s.begin(t)
	first, second := s.send(t, a), s.send(t, a)
	problemtest.WantErr(t, s.complete(t, a, first), identity.ErrMFALoginFailed)

	b := s.begin(t)
	ofB := s.send(t, b)
	problemtest.WantErr(t, s.complete(t, a, second), identity.ErrMFALoginFailed)
	problemtest.WantErr(t, s.complete(t, a, ofB), identity.ErrMFALoginFailed)
	if err := s.complete(t, b, ofB); err != nil {
		t.Fatalf("the code of B in B: %v", err)
	}
	if err := s.complete(t, a, s.send(t, a)); err != nil {
		t.Fatalf("A after asking again: %v", err)
	}
}

// TestPhoneVerify_CodeOfItsOwnSession: the code of a new number confirms it
// in the session that asked for it, not in another session of the account.
func TestPhoneVerify_CodeOfItsOwnSession(t *testing.T) {
	t.Parallel()
	e, f := smsEnv(t)
	ctx := t.Context()
	u := e.activeUser(t, "verify.session@example.com")
	_, a := e.login(t, "verify.session@example.com", identity.ClientWeb)
	_, b := e.login(t, "verify.session@example.com", identity.ClientMobile)
	if _, err := e.svc.StartPhoneVerification(ctx, a, testPhone, pwProof, ""); err != nil {
		t.Fatal(err)
	}
	e.sendSMS(t)
	code := lastSMSCode(t, f, testPhone)
	_, _, err := e.svc.ConfirmPhoneVerification(ctx, b, code)
	problemtest.WantErr(t, err, identity.ErrInvalidSMSCode)
	if _, found, _ := e.store.Phone(ctx, u.ID); found {
		t.Fatal("another session confirmed the number")
	}
	if _, _, err := e.svc.ConfirmPhoneVerification(ctx, a, code); err != nil {
		t.Fatalf("the session that asked: %v", err)
	}
}

// TestPhoneChange_CodeOfItsOwnSession: the code of the current number allows a
// change in the session that asked for it, not in another session of the
// account.
func TestPhoneChange_CodeOfItsOwnSession(t *testing.T) {
	t.Parallel()
	e, f := smsEnv(t)
	ctx := t.Context()
	const email = "change.session@example.com"
	u := e.smsMFAUser(t, f, email, testPhone)
	_, a := e.login2(t, f, email)
	_, b := e.login2(t, f, email)
	enr, err := e.svc.EnrollTOTP(ctx, b, pwProof)
	if err != nil {
		t.Fatal(err)
	}
	code := e.changeCode(t, f, a, testPhone)
	for name, change := range map[string]func() error{
		"authenticator": func() error {
			_, r, err := e.svc.ConfirmTOTP(ctx, b, totpCode(t, enr.Secret, e.clk.Now()), pwProof, code)
			return renewErr(r, err)
		},
		"start":   func() error { _, err := e.svc.StartPhoneVerification(ctx, b, testPhone2, pwProof, code); return err },
		"remove":  func() error { return renewErr(e.svc.RemovePhone(ctx, b, pwProof, code)) },
		"disable": func() error { return renewErr(e.svc.DisableSMSMFA(ctx, b, pwProof, code)) },
	} {
		if err := change(); err == nil {
			t.Fatalf("%s in another session was accepted", name)
		} else {
			problemtest.WantErr(t, err, identity.ErrInvalidSMSCode)
		}
	}
	if p, found, _ := e.store.Phone(ctx, u.ID); !found || p.SMSMFAEnabledAt == nil {
		t.Fatalf("the phone after the refusals = %+v, %v", p, found)
	}
	e.clk.Advance(time.Minute) // past the wait of the wrong codes
	if _, err := e.svc.DisableSMSMFA(ctx, a, pwProof, code); err != nil {
		t.Fatalf("the session that asked: %v", err)
	}
}

// TestMFAChallenge_IDIsAToken: the ID of a sign-in is a token (token.New), a
// new one each time.
func TestMFAChallenge_IDIsAToken(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mfaUser(t, "challenge.id@example.com")
	seen := map[string]bool{}
	for range 3 {
		id := e.passwordStep(t, "challenge.id@example.com", identity.ClientWeb).ID
		if !token.WellFormed(id) || seen[id] {
			t.Fatalf("a challenge ID of %d characters is not a fresh token", len(id))
		}
		seen[id] = true
	}
}

// TestSMSLogin_OpenSignInAcrossRelease: a sign-in that began on the release
// before (its ID is a UUID) goes on: the code already sent for it completes
// it, and so does one sent now, which answers there only.
func TestSMSLogin_OpenSignInAcrossRelease(t *testing.T) {
	t.Parallel()
	s, u := newSMSLogin(t, "across@example.com")
	ctx := t.Context()
	u, err := s.store.User(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	earlier := func() identity.MFAChallenge {
		id, now := uuid.NewV4().String(), s.clk.Now()
		if err := identity.SeedChallenge(ctx, s.chal, id, u, identity.ClientMobile, now.Add(identity.ChallengeTTL), now); err != nil {
			t.Fatal(err)
		}
		return identity.MFAChallenge{ID: id}
	}
	ch := earlier()
	code := s.send(t, ch)
	row, found, err := s.store.OpenSMSCode(ctx, u.ID, identity.SMSLogin)
	if err != nil || !found || row.BoundTo == nil {
		t.Fatalf("the code sent = %v, %v", found, err)
	}
	row.BoundTo = nil // as the release before stores it
	if _, err := s.store.DeleteUserSMSCodes(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.store.InsertSMSCode(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := s.complete(t, ch, code); err != nil {
		t.Fatalf("the code sent before the release: %v", err)
	}

	ch, other := earlier(), s.begin(t)
	code = s.send(t, ch)
	problemtest.WantErr(t, s.complete(t, other, code), identity.ErrMFALoginFailed)
	if err := s.complete(t, ch, code); err != nil {
		t.Fatalf("a code sent after it: %v", err)
	}
}
