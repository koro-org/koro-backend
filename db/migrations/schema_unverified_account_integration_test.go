//go:build integration

package migrations_test

import (
	"strings"
	"testing"
)

// TestSchema_UnverifiedAccountCleanup (BE-265, migrations 000209–000210):
// users.unsuspended_at is a nullable timestamp, and the cleanup's scan has
// its partial index over the unverified accounts, oldest registration
// first.
func TestSchema_UnverifiedAccountCleanup(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	if typ := queryString(t, w.d, `SELECT data_type || ' ' || is_nullable FROM information_schema.columns
		WHERE table_name = 'users' AND column_name = 'unsuspended_at'`); typ != "timestamp with time zone YES" {
		t.Fatalf("users.unsuspended_at = %q", typ)
	}
	def := queryString(t, w.d, `SELECT indexdef FROM pg_indexes WHERE indexname = 'users_pending_created_idx'`)
	if !strings.Contains(def, "(created_at, id)") || !strings.Contains(def, "WHERE (status = 'pending_email'::text)") {
		t.Fatalf("indexdef = %q", def)
	}
}
