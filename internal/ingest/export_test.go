package ingest

import (
	"context"

	"koro/internal/platform/domainevent"
)

// ErrNoRow exposes the stores' not-found sentinel to the black-box tests.
var ErrNoRow = errNotFound

// HandleClaimDecidedForTest runs ingest.pause_claimed_sources.
func (m Module) HandleClaimDecidedForTest(ctx context.Context, e domainevent.Envelope) error {
	return m.svc.handleClaimDecided(ctx, e)
}

// PurgeForTest runs ingest.purge_expired.
func (m Module) PurgeForTest(ctx context.Context) error { return m.svc.purgeExpired(ctx) }

// AccountKeyForTest is the key the stores know an account by (BE-260).
func AccountKeyForTest(p Platform, handle string) []byte { return accountKey(p, handle) }

// EventDTOForTest is the public JSON shape of v (BE-230).
func EventDTOForTest(v EventView) ImportedEventDTO { return toEventDTO(v) }

// AdminEventDTOForTest is the admin JSON shape of v (BE-239).
func AdminEventDTOForTest(v EventView) AdminImportedEventDTO { return toAdminEventDTO(v) }
