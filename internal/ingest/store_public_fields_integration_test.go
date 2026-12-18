//go:build integration

package ingest_test

import (
	"context"
	"testing"
	"uuid"

	"koro/internal/ingest"
)

// TestStore_PublicFields_PG (BE-230): the public fields and filters over
// PostgreSQL (000195: the CHECKs, the files FK, koro_norm).
func TestStore_PublicFields_PG(t *testing.T) {
	t.Parallel()
	publicFieldsContract(t, func(t *testing.T) (ingest.Store, publicWorld) {
		p := newPGModules(t)
		return ingest.NewGormStore(p.d.ORM), publicWorld{world: p.world(), file: p.file}
	})
}

// file inserts a files row (the parent of image_file_id).
func (p pgModules) file(t *testing.T) uuid.UUID {
	t.Helper()
	id, err := p.insertFile(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (p pgModules) insertFile(ctx context.Context) (uuid.UUID, error) {
	id := uuid.NewV7()
	_, err := p.d.Pool.Exec(ctx, `INSERT INTO files (id, purpose, bucket, storage_key, declared_mime,
		size_bytes, sha256, status, scan_status)
		VALUES ($1, 'event_cover', 'koro-files-dev', $2, 'image/webp', 10, decode(repeat('ab', 32), 'hex'),
		'active', 'clean')`, id, "event_cover/2026/12/"+id.String())
	return id, err
}
