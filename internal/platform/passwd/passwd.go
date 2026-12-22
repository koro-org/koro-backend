// Package passwd hashes and verifies passwords (05 §14.1).
//
//   - argon2id, m = 19 MiB, t = 2, p = 1, 16-byte salt, 32-byte key (OWASP
//     minimum), stored as a PHC string: $argon2id$v=19$m=19456,t=2,p=1$salt$key.
//     Verification reads the parameters from the string (bounded, so a
//     tampered hash cannot exhaust memory) and reports needsRehash when they
//     differ from the current ones.
//   - Pepper: the password is NFKC-normalized and mixed with HMAC-SHA256
//     under a ≥ 32-byte pepper that lives outside the database (Docker
//     secret PASSWORD_PEPPER). This also bounds the argon2 input length.
//   - Pepper rotation (BE-313): a hash names the pepper it was made with as
//     a fourth parameter, …,p=1,pepper=p2$…; one without the parameter was
//     made with the pepper that has no ID. New hashes use the active pepper,
//     every other configured pepper still verifies, and needsRehash moves a
//     hash to the active pepper at the next sign-in. Without its pepper a
//     hash is of no use (ErrUnknownPepper): the account sets a new password.
//   - A semaphore limits concurrent computations (each needs 19 MiB).
//   - VerifyDummy burns the same time for unknown users, so response timing
//     does not reveal which e-mail addresses exist. A hash whose pepper is
//     gone costs the same comparison before ErrUnknownPepper.
//
// Password policy (length, breached list, lockout) belongs to identity.
// The package is a leaf (standard library, golang.org/x/crypto, x/text).
package passwd

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
	"golang.org/x/text/unicode/norm"
)

// Current parameters (05 §14.1).
const (
	MemoryKiB = 19 * 1024
	Time      = 2
	Threads   = 1
	KeyLen    = 32
	SaltLen   = 16

	// MinPepperLen is the minimum pepper size in bytes.
	MinPepperLen = 32

	// Bounds for parameters read from a stored hash.
	maxMemoryKiB = 256 * 1024
	maxTime      = 10
	maxThreads   = 8
	minSaltLen   = 8
	maxSaltLen   = 64
	minKeyLen    = 16
	maxKeyLen    = 64
)

// Errors.
var (
	ErrInvalidHash = errors.New("passwd: invalid hash encoding")
	ErrConfig      = errors.New("passwd: invalid configuration")
	// ErrUnknownPepper: the hash names a pepper that is not configured (any
	// more). Nobody can tell whether the password is right.
	ErrUnknownPepper = errors.New("passwd: the pepper of the hash is not configured")
)

var b64 = base64.RawStdEncoding.Strict()

// Pepper is one pepper of a Hasher. ID is stored in the hashes made with it
// and is no secret; "" is the pepper of the hashes that name none.
type Pepper struct {
	ID     string
	Secret []byte
}

// pepperIDRe keeps an ID inside one PHC parameter value.
var pepperIDRe = regexp.MustCompile(`^[A-Za-z0-9.-]{1,16}$`)

// CheckPeppers reports what is wrong with a set of peppers and the ID of the
// active one (New's rules, without building a Hasher). Errors name the IDs,
// never a value.
func CheckPeppers(peppers []Pepper, active string) error {
	var errs []error
	fail := func(id, what string) { errs = append(errs, fmt.Errorf("%w: %s %s", ErrConfig, pepperName(id), what)) }
	found := false
	for i, p := range peppers {
		found = found || p.ID == active
		if p.ID != "" && !pepperIDRe.MatchString(p.ID) {
			fail(p.ID, "needs an ID of 1–16 characters of [A-Za-z0-9.-]")
		}
		if len(p.Secret) < MinPepperLen {
			fail(p.ID, fmt.Sprintf("must be at least %d bytes", MinPepperLen))
		}
		for _, q := range peppers[:i] {
			if q.ID == p.ID {
				fail(p.ID, "is listed twice")
			} else if subtle.ConstantTimeCompare(q.Secret, p.Secret) == 1 {
				fail(p.ID, "has the value of "+pepperName(q.ID))
			}
		}
	}
	if !found {
		fail(active, "is the active one but is not configured")
	}
	return errors.Join(errs...)
}

func pepperName(id string) string {
	if id == "" {
		return "the pepper without an ID"
	}
	return fmt.Sprintf("pepper %q", id)
}

// Hasher hashes and verifies passwords. It is safe for concurrent use.
type Hasher struct {
	peppers map[string][]byte // by ID
	active  string            // the ID new hashes are made with
	sem     chan struct{}
	dummy   string
}

// New returns a Hasher with one pepper, which its hashes do not name.
// pepper must be at least MinPepperLen bytes and maxConcurrent at least 1
// (memory bound: maxConcurrent × 19 MiB).
func New(pepper []byte, maxConcurrent int) (*Hasher, error) {
	return NewRotating([]Pepper{{Secret: pepper}}, "", maxConcurrent)
}

// NewRotating returns a Hasher that verifies the hashes of every pepper and
// makes new ones with the pepper active names (CheckPeppers).
func NewRotating(peppers []Pepper, active string, maxConcurrent int) (*Hasher, error) {
	if err := CheckPeppers(peppers, active); err != nil {
		return nil, err
	}
	if maxConcurrent < 1 {
		return nil, fmt.Errorf("%w: maxConcurrent must be at least 1", ErrConfig)
	}
	h := &Hasher{peppers: make(map[string][]byte, len(peppers)), active: active, sem: make(chan struct{}, maxConcurrent)}
	for _, p := range peppers {
		h.peppers[p.ID] = append([]byte(nil), p.Secret...)
	}
	dummy := make([]byte, SaltLen)
	if _, err := rand.Read(dummy); err != nil {
		return nil, fmt.Errorf("passwd: dummy: %w", err)
	}
	enc, err := h.hashWith(b64.EncodeToString(dummy), MemoryKiB, Time, Threads)
	if err != nil {
		return nil, err
	}
	h.dummy = enc
	return h, nil
}

// Hash returns the PHC-encoded argon2id hash of pw with the current
// parameters and the active pepper.
func (h *Hasher) Hash(ctx context.Context, pw string) (string, error) {
	if err := h.acquire(ctx); err != nil {
		return "", err
	}
	defer h.release()
	return h.hashWith(pw, MemoryKiB, Time, Threads)
}

// Verify reports whether pw matches encoded. needsRehash is true when the
// password matched but encoded uses other parameters or another pepper than
// the current ones: the caller then stores a fresh Hash. A malformed or
// out-of-bounds encoded value returns ErrInvalidHash; one whose pepper is not
// configured ErrUnknownPepper, after the work of a comparison.
func (h *Hasher) Verify(ctx context.Context, pw, encoded string) (ok, needsRehash bool, err error) {
	p, err := parse(encoded)
	if err != nil {
		return false, false, err
	}
	if err := h.acquire(ctx); err != nil {
		return false, false, err
	}
	defer h.release()
	pepper, known := h.peppers[p.pepper]
	if !known {
		pepper = h.peppers[h.active] // the result is thrown away
	}
	got := argon2.IDKey(prehash(pepper, pw), p.salt, p.time, p.memory, p.threads, uint32(len(p.key))) //nolint:gosec // parse bounds the key to 64 bytes
	ok = subtle.ConstantTimeCompare(got, p.key) == 1
	if !known {
		return false, false, ErrUnknownPepper
	}
	return ok, ok && !h.current(p), nil
}

// VerifyDummy performs a verification against an internal hash with the
// current parameters and discards the result. Call it when the user does
// not exist so that the response takes as long as a real verification.
func (h *Hasher) VerifyDummy(ctx context.Context, pw string) error {
	_, _, err := h.Verify(ctx, pw, h.dummy)
	return err
}

// NeedsRehash reports whether encoded was produced with parameters or a
// pepper other than the current ones (or cannot be parsed).
func (h *Hasher) NeedsRehash(encoded string) bool {
	p, err := parse(encoded)
	return err != nil || !h.current(p)
}

// PepperID returns the ID of the pepper encoded was made with, "" for a hash
// that names none.
func PepperID(encoded string) (string, error) {
	p, err := parse(encoded)
	return p.pepper, err
}

func (h *Hasher) acquire(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case h.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *Hasher) release() { <-h.sem }

// prehash = HMAC-SHA256(pepper, NFKC(pw)).
func prehash(pepper []byte, pw string) []byte {
	m := hmac.New(sha256.New, pepper)
	m.Write([]byte(norm.NFKC.String(pw)))
	return m.Sum(nil)
}

func (h *Hasher) hashWith(pw string, memory, time uint32, threads uint8) (string, error) {
	salt := make([]byte, SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("passwd: salt: %w", err)
	}
	key := argon2.IDKey(prehash(h.peppers[h.active], pw), salt, time, memory, threads, KeyLen)
	named := ""
	if h.active != "" {
		named = "," + pepperParam + "=" + h.active
	}
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d%s$%s$%s",
		argon2.Version, memory, time, threads, named, b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

// pepperParam names the pepper among the PHC parameters.
const pepperParam = "pepper"

type params struct {
	memory, time uint32
	threads      uint8
	pepper       string // the pepper's ID, "" when the hash names none
	salt, key    []byte
}

// current reports whether p is what Hash writes now.
func (h *Hasher) current(p params) bool {
	return p.memory == MemoryKiB && p.time == Time && p.threads == Threads && p.pepper == h.active &&
		len(p.salt) == SaltLen && len(p.key) == KeyLen
}

// parse reads a PHC argon2id string strictly: canonical numbers only, no
// padding, parameters within bounds, a pepper last and only by a valid ID.
func parse(encoded string) (params, error) {
	var p params
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" ||
		parts[2] != "v="+strconv.Itoa(argon2.Version) {
		return p, ErrInvalidHash
	}
	fields := strings.Split(parts[3], ",")
	pepper := ""
	if len(fields) == 4 {
		name, id, ok := strings.Cut(fields[3], "=")
		if !ok || name != pepperParam || !pepperIDRe.MatchString(id) {
			return p, ErrInvalidHash
		}
		fields, pepper = fields[:3], id
	}
	if len(fields) != 3 {
		return p, ErrInvalidHash
	}
	var vals [3]uint64
	for i, f := range fields {
		name, val, ok := strings.Cut(f, "=")
		n, err := strconv.ParseUint(val, 10, 32)
		if !ok || err != nil || name != "mtp"[i:i+1] || strconv.FormatUint(n, 10) != val {
			return p, ErrInvalidHash
		}
		vals[i] = n
	}
	m, t, th := vals[0], vals[1], vals[2]
	if t < 1 || t > maxTime || th < 1 || th > maxThreads || m < 8*th || m > maxMemoryKiB {
		return p, ErrInvalidHash
	}
	salt, err := b64.DecodeString(parts[4])
	if err != nil || len(salt) < minSaltLen || len(salt) > maxSaltLen {
		return p, ErrInvalidHash
	}
	key, err := b64.DecodeString(parts[5])
	if err != nil || len(key) < minKeyLen || len(key) > maxKeyLen {
		return p, ErrInvalidHash
	}
	return params{memory: uint32(m), time: uint32(t), threads: uint8(th), pepper: pepper, salt: salt, key: key}, nil
}
