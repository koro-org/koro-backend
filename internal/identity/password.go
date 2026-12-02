package identity

import (
	_ "embed"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"koro/internal/platform/problem"
	"koro/internal/platform/textx"
)

// Password policy (05 §14.1, ASVS 6.2; BE-237): the shortest password is
// PASSWORD_MIN_LENGTH (Deps.PasswordMinLen: default 8, never below 6), the
// same for every account, with MFA or without; length counted in
// characters after NFKC (the form platform/passwd hashes), no truncation,
// an upper bound instead. A short minimum is offset by what is refused at
// every length: the embedded list of common and breached passwords and
// their roots, predictable strings (a character or block repeated, an
// alphabet, digit or keyboard run, a PIN-, date- or phone-like string of
// digits with at most two other characters) and passwords built from the
// account's e-mail address or name. The policy applies only when a password is set
// (registration, reset, change): existing passwords are never re-checked,
// and the sign-in lockout and the rate limits are not part of it.
const (
	// PasswordMinLenFloor and PasswordMinLenCeiling bound
	// PASSWORD_MIN_LENGTH (config.Passwd checks the same numbers at start;
	// TestWire_IdentityPasswordMinLength keeps them equal). The floor is
	// also the contract's minLength, so a client schema built from it
	// never refuses what a deployment allows.
	PasswordMinLenFloor   = 6
	PasswordMinLenCeiling = 64
	// DefaultPasswordMinLen applies when PASSWORD_MIN_LENGTH is not set.
	DefaultPasswordMinLen = 8

	maxPasswordLen    = 128
	minDistinctRunes  = 5
	minPatternRoot    = 3  // a shorter root is not tested for runs and repeats
	minContextPart    = 4  // e-mail parts and names this long must not appear anywhere in the password
	minShortPart      = 3  // shorter e-mail parts and names are ignored; 3 runes must not be the password's root
	minNonDigits      = 3  // fewer characters other than digits: PIN-, date- or phone-like …
	mostlyDigitsBelow = 10 // … when the password is shorter than this
)

//go:embed common_passwords.txt
var commonPasswordsTxt string

// commonPasswords is the folded embedded list (one password or password
// root per line; a line starting with "# " is a comment, while an entry
// may start with "#"; common_passwords.LICENSE.txt).
var commonPasswords = func() map[string]bool {
	m := map[string]bool{}
	for ln := range strings.SplitSeq(commonPasswordsTxt, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" || ln == "#" || strings.HasPrefix(ln, "# ") {
			continue
		}
		m[fold(norm.NFKC.String(ln))] = true
	}
	return m
}()

// keyboardRows are the folded rows of the US and Turkish Q keyboards, both
// ways: a password that is a run along one of them is predictable.
var keyboardRows = func() []string {
	base := []string{"1234567890", "qwertyuiop", "asdfghjkl", "zxcvbnm", "qwertyuıopğü", "asdfghjklşi", "zxcvbnmöç"}
	var rows []string
	for _, r := range base {
		r = fold(r)
		rows = append(rows, r)
		rs := []rune(r)
		slices.Reverse(rs)
		rows = append(rows, string(rs))
	}
	return rows
}()

// passwordContext is what a password must not be built from.
type passwordContext struct {
	Email     string
	FirstName string
	LastName  string
}

// userPasswordContext is the context of an existing account.
func userPasswordContext(u User) passwordContext {
	return passwordContext{Email: u.Email, FirstName: u.FirstName, LastName: u.LastName}
}

// checkNewPassword applies the policy, with the configured minimum, to a
// password being set.
func (s *service) checkNewPassword(pw string, ctx passwordContext, location string) error {
	return checkPassword(pw, s.d.PasswordMinLen, ctx, location)
}

// checkPassword applies the policy to pw with the shortest length minLen.
// Length, control characters and invalid UTF-8 are ErrWeakPassword (the
// message of a short one names minLen); a listed or predictable password
// is ErrPasswordTooCommon; one built from the account is
// ErrPasswordPersonal. The error names the body field location and never
// contains the password.
func checkPassword(pw string, minLen int, ctx passwordContext, location string) error {
	refuse := func(e *problem.Error, msg string) error {
		return e.WithFields(problem.FieldError{Location: location, Message: msg})
	}
	if !utf8.ValidString(pw) {
		return refuse(ErrWeakPassword, "must be valid UTF-8")
	}
	n := norm.NFKC.String(pw)
	length := utf8.RuneCountInString(n)
	switch {
	case length < minLen:
		return refuse(ErrWeakPassword, fmt.Sprintf("must be at least %d characters", minLen))
	case length > maxPasswordLen:
		return refuse(ErrWeakPassword, fmt.Sprintf("must be at most %d characters", maxPasswordLen))
	}
	for _, r := range n {
		if unicode.IsControl(r) {
			return refuse(ErrWeakPassword, "must not contain control characters")
		}
	}
	lower := fold(n)
	root := passwordRoot(lower)
	if predictable(lower, root) {
		return refuse(ErrPasswordTooCommon, "is too simple")
	}
	if commonPasswords[lower] || (root != "" && commonPasswords[root]) {
		return refuse(ErrPasswordTooCommon, "is a common or breached password")
	}
	for _, part := range contextParts(ctx) {
		if root == part || (utf8.RuneCountInString(part) >= minContextPart && strings.Contains(lower, part)) {
			return refuse(ErrPasswordPersonal, "must not contain your e-mail address or name")
		}
	}
	return nil
}

// turkishFold maps the Turkish letters to the ASCII ones people type
// instead ("Ayşe" → "ayse", "Toprakçı" → "toprakci") and drops a stray
// combining dot above ("i" + U+0307, which NFKC cannot compose).
var turkishFold = strings.NewReplacer("ı", "i", "ç", "c", "ğ", "g", "ö", "o", "ş", "s", "ü", "u", "\u0307", "")

// fold is the form passwords, list entries, keyboard rows and account
// parts are compared in: lower-cased, Turkish letters folded to ASCII.
func fold(s string) string { return turkishFold.Replace(strings.ToLower(s)) }

// predictable reports whether the folded password lower (root: its
// passwordRoot) is a predictable string: too few distinct characters, a
// run or repeat as a whole or at its root ("abc123", "qwe!!!"), or a
// short string of digits with fewer than minNonDigits other characters
// (PINs, dates, phone numbers: "19052006", "19.05.06", "a12345").
func predictable(lower, root string) bool {
	if distinct(lower) < minDistinctRunes || pattern(lower) {
		return true
	}
	if utf8.RuneCountInString(root) >= minPatternRoot && pattern(root) {
		return true
	}
	return utf8.RuneCountInString(lower) < mostlyDigitsBelow && nonDigits(lower) < minNonDigits
}

// pattern reports whether s is a repeat, an alphabet or digit run or a
// keyboard run.
func pattern(s string) bool { return repeated(s) || sequential(s) || keyboardRun(s) }

// keyboardRun reports whether s (3 characters or more) is a run along a
// keyboard row, either way ("asdfgh", "poiuy", "7890").
func keyboardRun(s string) bool {
	if utf8.RuneCountInString(s) < 3 {
		return false
	}
	for _, row := range keyboardRows {
		if strings.Contains(row, s) {
			return true
		}
	}
	return false
}

func nonDigits(s string) int {
	n := 0
	for _, r := range s {
		if !unicode.IsDigit(r) {
			n++
		}
	}
	return n
}

func distinct(s string) int {
	seen := map[rune]bool{}
	for _, r := range s {
		seen[r] = true
	}
	return len(seen)
}

// repeated reports whether s is a shorter string repeated ("abcabcabc…").
func repeated(s string) bool {
	rs := []rune(s)
	for k := 1; k <= len(rs)/2; k++ {
		if len(rs)%k != 0 {
			continue
		}
		ok := true
		for i := k; i < len(rs) && ok; i++ {
			ok = rs[i] == rs[i-k]
		}
		if ok {
			return true
		}
	}
	return false
}

// sequential reports whether every character follows the previous one by
// +1 or every one by -1 ("abcdefghijklmnop", "9876543210…").
func sequential(s string) bool {
	rs := []rune(s)
	if len(rs) < 3 {
		return false
	}
	step := rs[1] - rs[0]
	if step != 1 && step != -1 {
		return false
	}
	for i := 2; i < len(rs); i++ {
		if rs[i]-rs[i-1] != step {
			return false
		}
	}
	return true
}

// passwordRoot returns lower without its trailing digits, punctuation and
// symbols and then without its leading digits ("galatasaray1905!" →
// "galatasaray"): the root a common password hides behind.
func passwordRoot(lower string) string {
	root := strings.TrimRightFunc(lower, func(r rune) bool { return unicode.IsDigit(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) })
	return strings.TrimLeftFunc(root, unicode.IsDigit)
}

// genericLocalWords are e-mail local-part words that name a role, a
// service or a test account rather than the person ("demo.kvkk", "info",
// "admin.koro"): a password may contain them. Folded forms.
var genericLocalWords = map[string]bool{
	"admin": true, "administrator": true, "root": true, "test": true, "tester": true, "user": true, "demo": true,
	"info": true, "mail": true, "email": true, "contact": true, "iletisim": true, "hello": true, "merhaba": true,
	"support": true, "destek": true, "help": true, "yardim": true, "noreply": true, "office": true, "team": true,
	"ekip": true, "club": true, "kulup": true, "student": true, "ogrenci": true,
}

// contextParts returns the folded parts of the account a password must
// not be built from: the e-mail address; the local part and its words
// (split at ".", "-", "_", "+" and digits: "ayse.kaya" → "ayse", "kaya")
// when they are at least minContextPart letters and not generic
// (genericLocalWords: "demo.kvkk" gives "kvkk" only); the names and their
// words, each at least minShortPart characters.
func contextParts(ctx passwordContext) []string {
	var out []string
	add := func(s string, least int) {
		s = fold(norm.NFKC.String(strings.TrimSpace(s)))
		if utf8.RuneCountInString(s) >= least && !genericLocalWords[s] && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	words := func(s string, least int) {
		add(s, least)
		for _, w := range strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) }) {
			add(w, least)
		}
	}
	email := textx.NormalizeEmail(ctx.Email)
	if local, _, ok := strings.Cut(email, "@"); ok {
		words(local, minContextPart)
	}
	add(email, minShortPart)
	words(ctx.FirstName, minShortPart)
	words(ctx.LastName, minShortPart)
	return out
}
