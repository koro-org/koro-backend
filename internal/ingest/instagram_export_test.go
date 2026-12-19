package ingest

import "context"

// The unexported errors of an InstagramLogin, for the black-box tests (BE-226).
var (
	ErrInstagramCodeForTest      = errInstagramCode
	ErrInstagramScopeForTest     = errInstagramScope
	ErrInstagramRefusedForTest   = errInstagramRefused
	ErrInstagramRateForTest      = errInstagramRate
	ErrInstagramSignatureForTest = errInstagramSignature
)

// InstagramUpkeepForTest runs ingest.instagram_upkeep.
func (m Module) InstagramUpkeepForTest(ctx context.Context) error { return m.svc.instagramUpkeep(ctx) }

// SignInstagramForTest signs a request as Meta does.
func SignInstagramForTest(secret string, s InstagramSigned) string { return signRequest(secret, s) }
