package config

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"koro/internal/platform/passwd"
)

// Passwd configures password hashing (internal/platform/passwd; 05 §14.1).
// API and seed only. Owner: BE-003.
//
// Rotating the pepper (BE-313), without a password reset:
//
//  1. PASSWORD_PEPPERS=p2:<new value> beside PASSWORD_PEPPER, on every
//     replica: p2 verifies, new hashes still use PASSWORD_PEPPER.
//  2. PASSWORD_PEPPER_ACTIVE=p2: new hashes use p2, a sign-in moves the
//     account's older hash to it. Undone by clearing the variable again;
//     PASSWORD_PEPPERS stays as long as a hash names p2.
//  3. `koro keys status` counts the accounts left on each pepper. Without
//     PASSWORD_PEPPER those still on it cannot sign in until they set a new
//     password (password reset).
type Passwd struct {
	// Pepper is mixed into every password with HMAC before argon2id. It is
	// not stored in the database; staging/prod read it from a Docker secret
	// (PASSWORD_PEPPER_FILE). It is the pepper of the hashes that name none.
	// Required unless PASSWORD_PEPPER_ACTIVE names one of PASSWORD_PEPPERS.
	// Changing its value invalidates every hash made with it: rotate instead.
	Pepper Secret `env:"PASSWORD_PEPPER"`
	// Peppers are the named peppers, "id:value[,id:value...]" (commas or
	// white space between entries); the value is used as it is, like
	// PASSWORD_PEPPER. IDs are stored in the hashes and are no secret.
	Peppers Secret `env:"PASSWORD_PEPPERS"`
	// PepperActive is the ID in Peppers new hashes are made with; empty:
	// PASSWORD_PEPPER.
	PepperActive string `env:"PASSWORD_PEPPER_ACTIVE"`
	// Concurrency bounds simultaneous argon2id runs (19 MiB each).
	Concurrency int `env:"PASSWORD_HASH_CONCURRENCY" envDefault:"4"`
	// MinLength is PASSWORD_MIN_LENGTH (BE-237, Q-96): the shortest
	// password identity lets anyone set, for every account (MFA or not).
	// Default 8; 6 to 64 (a demo may choose 6). Below the default the
	// list, pattern and personal-data checks of identity carry the rest;
	// existing passwords are not re-checked. Only the API reads it.
	MinLength int `env:"PASSWORD_MIN_LENGTH" envDefault:"8"`
}

// Bounds of PASSWORD_MIN_LENGTH; identity.PasswordMinLenFloor and
// identity.PasswordMinLenCeiling are the same numbers
// (TestWire_IdentityPasswordMinLength).
const (
	minPasswordMinLength = 6
	maxPasswordMinLength = 64
)

// PepperList returns PASSWORD_PEPPER (without an ID, when set) and the
// entries of PASSWORD_PEPPERS. Errors name an entry by position, never its
// value.
func (p Passwd) PepperList() ([]passwd.Pepper, error) {
	var out []passwd.Pepper
	if !p.Pepper.IsZero() {
		out = append(out, passwd.Pepper{Secret: []byte(p.Pepper.Reveal())})
	}
	entries := strings.FieldsFunc(p.Peppers.Reveal(), func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
	for i, e := range entries {
		id, value, ok := strings.Cut(e, ":")
		if !ok || id == "" || !textKeyRe.MatchString(value) {
			return nil, fmt.Errorf("PASSWORD_PEPPERS: entry %d must be id:value, the value 32–256 characters of [A-Za-z0-9._~+/=-]", i+1)
		}
		out = append(out, passwd.Pepper{ID: id, Secret: []byte(value)})
	}
	return out, nil
}

// ActivePepper is the ID of the pepper new hashes are made with, "" for
// PASSWORD_PEPPER.
func (p Passwd) ActivePepper() string { return strings.TrimSpace(p.PepperActive) }

func (p *Passwd) validate(c Common) error {
	var errs []error
	switch {
	case p.Pepper.IsZero() && p.ActivePepper() == "":
		errs = append(errs, errors.New("PASSWORD_PEPPER is required unless PASSWORD_PEPPER_ACTIVE names one of PASSWORD_PEPPERS"))
	case !p.Pepper.IsZero() && len(p.Pepper.Reveal()) < passwd.MinPepperLen:
		errs = append(errs, fmt.Errorf("PASSWORD_PEPPER must be at least %d bytes", passwd.MinPepperLen))
	case c.ProdLike() && !p.Pepper.IsZero() && weakSecretText(p.Pepper.Reveal()):
		errs = append(errs, errors.New("PASSWORD_PEPPER looks like a placeholder in staging/prod (generate one: openssl rand -base64 48)"))
	}
	if len(errs) == 0 {
		errs = append(errs, p.validatePeppers(c)...)
	}
	if p.Concurrency < 1 || p.Concurrency > 64 {
		errs = append(errs, errors.New("PASSWORD_HASH_CONCURRENCY must be between 1 and 64"))
	}
	if p.MinLength < minPasswordMinLength || p.MinLength > maxPasswordMinLength {
		errs = append(errs, fmt.Errorf("PASSWORD_MIN_LENGTH must be between %d and %d", minPasswordMinLength, maxPasswordMinLength))
	}
	return errors.Join(errs...)
}

// validatePeppers checks the named peppers and the choice of the active one.
func (p *Passwd) validatePeppers(c Common) []error {
	peppers, err := p.PepperList()
	if err != nil {
		return []error{err}
	}
	var errs []error
	if err := passwd.CheckPeppers(peppers, p.ActivePepper()); err != nil {
		errs = append(errs, fmt.Errorf("PASSWORD_PEPPER, PASSWORD_PEPPERS and PASSWORD_PEPPER_ACTIVE: %w", err))
	}
	for _, x := range peppers {
		if x.ID != "" && c.ProdLike() && weakSecretText(string(x.Secret)) {
			errs = append(errs, fmt.Errorf("PASSWORD_PEPPERS: pepper %q looks like a placeholder in staging/prod", x.ID))
		}
	}
	return errs
}
