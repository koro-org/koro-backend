//go:build integration

package ingest_test

import (
	"testing"

	"koro/internal/ingest"
)

// TestStore_InstagramContract_Gorm (BE-226): the Instagram connections over
// PostgreSQL (000219: the CHECKs, the partial unique indexes, the cascades).
func TestStore_InstagramContract_Gorm(t *testing.T) {
	t.Parallel()
	storeInstagramContract(t, func(t *testing.T) (ingest.Store, world) {
		p := newPGModules(t)
		return ingest.NewGormStore(p.d.ORM), p.world()
	})
}
