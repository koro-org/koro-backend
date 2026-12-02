//go:build integration

package ingest_test

import (
	"testing"

	"koro/internal/ingest"
)

// TestStore_SocialContract_Gorm (BE-221): the social contract over
// PostgreSQL (000196: the CHECKs, the handle index, the cascades).
func TestStore_SocialContract_Gorm(t *testing.T) {
	t.Parallel()
	storeSocialContract(t, func(t *testing.T) (ingest.Store, world) {
		p := newPGModules(t)
		return ingest.NewGormStore(p.d.ORM), p.world()
	})
}
