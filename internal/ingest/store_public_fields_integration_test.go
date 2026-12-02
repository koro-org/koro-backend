//go:build integration

package ingest_test

import (
	"testing"
	"uuid"

	"koro/internal/ingest"
)

// TestStore_PublicFields_PG (BE-230): the public fields and filters over
// PostgreSQL (000196: the CHECKs, the files FK, koro_norm).
func TestStore_PublicFields_PG(t *testing.T) {
	t.Parallel()
	publicFieldsContract(t, func(t *testing.T) (ingest.Store, publicWorld) {
		p := newPGModules(t)
		return ingest.NewGormStore(p.d.ORM), publicWorld{world: p.world(), file: func(t *testing.T) uuid.UUID {
			t.Helper()
			id := uuid.NewV7()
			if _, err := p.d.Pool.Exec(t.Context(), `INSERT INTO files (id, purpose, bucket, storage_key, declared_mime,
				size_bytes, sha256, status, scan_status)
				VALUES ($1, 'event_cover', 'koro-files-dev', $2, 'image/webp', 10, decode(repeat('ab', 32), 'hex'),
				'active', 'clean')`, id, "event_cover/2026/12/"+id.String()); err != nil {
				t.Fatal(err)
			}
			return id
		}}
	})
}
