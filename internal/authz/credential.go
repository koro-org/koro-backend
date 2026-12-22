package authz

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"log/slog"
)

// CredentialDigest is the SHA-256 digest of the credential a request came
// with: the web session's cookie or the mobile app's bearer token
// (sessions.token_hash holds the same digest). It answers one question, does
// this request's credential still stand for its session (Matches), and shows
// its bytes nowhere: not printed, not logged, not serialised. It sits behind
// two pointers, so not even a value that holds it in an unexported field prints
// it: there fmt calls no String and follows the first pointer (a %s it cannot
// format), never the second. The zero value stands for no credential and
// matches nothing.
type CredentialDigest struct{ sum **[sha256.Size]byte }

// NewCredentialDigest wraps the digest of a credential.
func NewCredentialDigest(sum [sha256.Size]byte) CredentialDigest {
	p := &sum
	return CredentialDigest{sum: &p}
}

// Matches reports, in constant time, whether hash is this digest.
func (d CredentialDigest) Matches(hash []byte) bool {
	return d.sum != nil && subtle.ConstantTimeCompare((*d.sum)[:], hash) == 1
}

// String implements fmt.Stringer without revealing the digest.
func (CredentialDigest) String() string { return "authz.CredentialDigest([REDACTED])" }

// GoString keeps %#v from printing the digest.
func (d CredentialDigest) GoString() string { return d.String() }

// LogValue keeps the digest out of the logs.
func (d CredentialDigest) LogValue() slog.Value { return slog.StringValue(d.String()) }

var errDigestNotSerializable = errors.New("authz: a credential digest must never be serialised")

// MarshalText always fails, and with it every encoding that uses it.
func (CredentialDigest) MarshalText() ([]byte, error) { return nil, errDigestNotSerializable }
