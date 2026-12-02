package identity

import (
	"errors"
	"strings"
	"testing"

	"koro/internal/platform/problem"
)

// TestCheckPassword_Policy (BE-237): the configured minimum is the only
// length rule (no MFA exception); a short password is offset by the list,
// pattern and personal-data checks, each with its own code; the field
// error names the minimum and never the password.
func TestCheckPassword_Policy(t *testing.T) {
	t.Parallel()
	ctx := passwordContext{Email: "zerrin.toprakci@example.com", FirstName: "Zerrin", LastName: "Toprakçı"}
	short := passwordContext{Email: "nz@example.com", FirstName: "Naz", LastName: "Öz"}
	cases := []struct {
		name   string
		pw     string
		minLen int
		pc     passwordContext
		want   *problem.Error // nil: accepted
		msg    string
	}{
		{"six at 6", "Kx9#mz", 6, ctx, nil, ""},
		{"seven at 6", "Bulut7!", 6, ctx, nil, ""},
		{"long at 8", "Mavi-Kayik-Bogazda-1923", 8, ctx, nil, ""},
		{"eight at 8", "Kx9#mzTq", 8, ctx, nil, ""},
		{"name shorter than 4 inside a word", "nazlıçiçek", 6, short, nil, ""},
		{"five at 6", "Kx9#m", 6, ctx, ErrWeakPassword, "must be at least 6 characters"},
		{"six at 8", "Kx9#mz", 8, ctx, ErrWeakPassword, "must be at least 8 characters"},
		{"too long", strings.Repeat("Kx9#mzTq", 17), 8, ctx, ErrWeakPassword, "must be at most 128 characters"},
		{"control", "Kx9#m\tzTq", 8, ctx, ErrWeakPassword, "must not contain control characters"},
		{"invalid UTF-8", "Kx9#mzTq\xff", 8, ctx, ErrWeakPassword, "must be valid UTF-8"},
		{"one character", "aaaaaa", 6, ctx, ErrPasswordTooCommon, "is too simple"},
		{"digit run", "123456", 6, ctx, ErrPasswordTooCommon, "is too simple"},
		{"alphabet run", "abcdef", 6, ctx, ErrPasswordTooCommon, "is too simple"},
		{"block repeated", "xk9xk9", 6, ctx, ErrPasswordTooCommon, "is too simple"},
		{"keyboard row", "asdfgh", 6, ctx, ErrPasswordTooCommon, "is too simple"},
		{"keyboard row backwards", "poiuyt", 6, ctx, ErrPasswordTooCommon, "is too simple"},
		{"Turkish keyboard row", "ğpoıuy", 6, ctx, ErrPasswordTooCommon, "is too simple"},
		{"run at the root", "Abc123!", 6, ctx, ErrPasswordTooCommon, "is too simple"},
		{"keyboard root", "qwe!2024", 6, ctx, ErrPasswordTooCommon, "is too simple"},
		{"date", "19052006", 6, ctx, ErrPasswordTooCommon, "is too simple"},
		{"date with dots", "19.05.06", 6, ctx, ErrPasswordTooCommon, "is too simple"},
		{"PIN and a letter", "a83920", 6, ctx, ErrPasswordTooCommon, "is too simple"},
		{"curated", "letmein", 6, ctx, ErrPasswordTooCommon, "is a common or breached password"},
		{"breached list", "!qaz2wsx", 6, ctx, ErrPasswordTooCommon, "is a common or breached password"},
		{"breached entry starting with #", "#1baller", 6, ctx, ErrPasswordTooCommon, "is a common or breached password"},
		{"derived root", "Naruto77", 6, ctx, ErrPasswordTooCommon, "is a common or breached password"},
		{"Turkish root", "Galatasaray1905!", 6, ctx, ErrPasswordTooCommon, "is a common or breached password"},
		{"Turkish name root", "Merve123", 6, ctx, ErrPasswordTooCommon, "is a common or breached password"},
		{"Turkish İ", "İrem2005", 6, ctx, ErrPasswordTooCommon, "is a common or breached password"},
		{"Turkish letters typed as ASCII", "Sifrem!7", 6, ctx, ErrPasswordTooCommon, "is a common or breached password"},
		{"site name", "Koro2026", 6, ctx, ErrPasswordTooCommon, "is a common or breached password"},
		{"first name", "Zerrin!42x", 6, ctx, ErrPasswordPersonal, "must not contain your e-mail address or name"},
		{"last name, Turkish letters", "xTOPRAKÇI7", 6, ctx, ErrPasswordPersonal, "must not contain your e-mail address or name"},
		{"name typed as ASCII", "Toprakci-x", 6, passwordContext{Email: "z@example.com", LastName: "Toprakçı"}, ErrPasswordPersonal, "must not contain your e-mail address or name"},
		{"word of the local part", "toprakci77", 6, ctx, ErrPasswordPersonal, "must not contain your e-mail address or name"},
		{"the address", "zerrin.toprakci@example.com", 6, ctx, ErrPasswordPersonal, "must not contain your e-mail address or name"},
		{"short name as the root", "Naz2024!", 6, short, ErrPasswordPersonal, "must not contain your e-mail address or name"},
		// The local part's generic and short words are not the person's.
		{"generic local word", "demo-parola-2026-koro", 8, passwordContext{Email: "demo.kvkk@example.test"}, nil, ""},
		{"generic role address", "Admin-Mavi-Kayik", 8, passwordContext{Email: "admin@example.org"}, nil, ""},
		{"short local word", "Ali-Mavi-Kayik", 8, passwordContext{Email: "ali.k@example.org"}, nil, ""},
		{"meaningful word beside a generic one", "kvkk-Mavi-Kayik", 8, passwordContext{Email: "demo.kvkk@example.test"},
			ErrPasswordPersonal, "must not contain your e-mail address or name"},
		{"word split at a digit", "Mavi-Ozturk-x", 8, passwordContext{Email: "ozturk1990@example.org"},
			ErrPasswordPersonal, "must not contain your e-mail address or name"},
	}
	for _, c := range cases {
		err := checkPassword(c.pw, c.minLen, c.pc, "body.new_password")
		if c.want == nil {
			if err != nil {
				t.Errorf("%s: %v, want accepted", c.name, err)
			}
			continue
		}
		pe, ok := errors.AsType[*problem.Error](err)
		if !ok || pe.Code() != c.want.Code() {
			t.Errorf("%s: %v, want %s", c.name, err, c.want.Code())
			continue
		}
		f := pe.Fields()
		if len(f) != 1 || f[0].Location != "body.new_password" || f[0].Message != c.msg {
			t.Errorf("%s: fields %+v, want body.new_password %q", c.name, f, c.msg)
		}
		if strings.Contains(err.Error()+f[0].Message, c.pw) {
			t.Errorf("%s: the error repeats the password", c.name)
		}
	}
}

// TestCommonPasswords_Loaded (BE-237): the three parts of the embedded
// list are loaded; "# " lines are comments, an entry may start with "#".
func TestCommonPasswords_Loaded(t *testing.T) {
	t.Parallel()
	if n := len(commonPasswords); n < 47000 {
		t.Fatalf("%d entries, want the curated part, the derived roots and the NCSC part (≥ 47000)", n)
	}
	for _, w := range []string{"sifre123", "monkey", "jordan", "!qaz2wsx", "#1baller", "zxcvbnm123"} {
		if !commonPasswords[w] {
			t.Errorf("%q is not listed", w)
		}
	}
	for w := range commonPasswords {
		if _, domain, at := strings.Cut(w, "@"); strings.HasPrefix(w, "# ") || (at && strings.Contains(domain, ".")) {
			t.Errorf("comment or e-mail-like entry %q", w)
		}
	}
}
