//go:build integration

package ingest_test

import (
	"testing"

	"koro/internal/ingest"
)

func TestCountEvents_Contract_Gorm(t *testing.T) {
	t.Parallel()
	countContract(t, func(t *testing.T) (ingest.Store, world) {
		p := newPGModules(t)
		return ingest.NewGormStore(p.d.ORM), p.world()
	})
}
