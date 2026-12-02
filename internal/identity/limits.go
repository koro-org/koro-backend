package identity

import (
	"github.com/danielgtaylor/huma/v2"

	"koro/internal/platform/httpx/op"
)

// Request field types whose OpenAPI length bounds come from the constants
// the service checks with (BE-117): a struct tag cannot name a constant, so
// each type sets its bounds in TransformSchema and the generated contract
// (and the client Zod schemas built from it) can never drift from the Go
// rule again. huma counts characters as the service does; the service
// still checks after normalization (05 §9.5, NFKC for passwords) and keeps
// its own error codes for everything inside the bounds.
type (
	// nameText is a first or last name (cleanName: 1–maxNameLen).
	nameText string
	// emailText is an address the service parses (parseEmail: ≤ maxEmailLen).
	emailText string
	// passwordText is a password being set: registration, reset, change
	// (checkPassword: PasswordMinLenFloor–maxPasswordLen). The contract's
	// minimum is the lowest PASSWORD_MIN_LENGTH a deployment may set, so a
	// client schema never refuses what the server allows; the server
	// applies its configured minimum on top (BE-237).
	passwordText string
	// reasonText is a staff reason (cleanReason: minReasonLen–maxReasonLen).
	reasonText string
	// reviewNoteText is an optional review note (cleanReviewNote: ≤ maxReviewNote).
	reviewNoteText string
)

// TransformSchema implements huma.SchemaTransformer.
func (nameText) TransformSchema(_ huma.Registry, s *huma.Schema) *huma.Schema {
	return op.LengthBounds(s, 1, maxNameLen)
}

// TransformSchema implements huma.SchemaTransformer.
func (emailText) TransformSchema(_ huma.Registry, s *huma.Schema) *huma.Schema {
	return op.LengthBounds(s, 0, maxEmailLen)
}

// passwordDoc describes every password being set in the contract.
const passwordDoc = "The server requires its configured minimum length (8 unless the deployment sets 6–64; 422 " +
	"identity.weak_password names it). Common, breached and predictable passwords (422 identity.password_too_common) " +
	"and passwords containing the e-mail address or name (422 identity.password_contains_personal_info) are refused."

// TransformSchema implements huma.SchemaTransformer.
func (passwordText) TransformSchema(_ huma.Registry, s *huma.Schema) *huma.Schema {
	s.Description = passwordDoc
	return op.LengthBounds(s, PasswordMinLenFloor, maxPasswordLen)
}

// TransformSchema implements huma.SchemaTransformer.
func (reasonText) TransformSchema(_ huma.Registry, s *huma.Schema) *huma.Schema {
	return op.LengthBounds(s, minReasonLen, maxReasonLen)
}

// TransformSchema implements huma.SchemaTransformer.
func (reviewNoteText) TransformSchema(_ huma.Registry, s *huma.Schema) *huma.Schema {
	return op.LengthBounds(s, 0, maxReviewNote)
}
