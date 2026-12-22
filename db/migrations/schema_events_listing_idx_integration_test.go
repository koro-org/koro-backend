//go:build integration

package migrations_test

import (
	"strings"
	"testing"

	"koro/internal/platform/testutil"
)

// TestSchema_EventsListingIndexDropped (BE-309, migration 000228): the index
// events_catalog_idx replaced is gone; the down migration builds it again as
// 000054 did, and the up one drops it again.
func TestSchema_EventsListingIndexDropped(t *testing.T) {
	t.Parallel()
	w := newP1aWorld(t)
	owner := testutil.OwnerConn(t, w.d)
	def := func() string {
		t.Helper()
		return queryString(t, w.d, `SELECT max(indexdef) FROM pg_indexes WHERE schemaname = 'public' AND indexname = 'events_listing_idx'`)
	}
	if got := def(); got != "<NULL>" {
		t.Fatalf("after up: indexdef = %q, want no index", got)
	}
	if _, err := owner.Exec(t.Context(), mustRead(t, "000228_drop_events_listing_idx.down.sql")); err != nil {
		t.Fatal(err)
	}
	if got := def(); !strings.Contains(got, "ON public.events USING btree (starts_at, id) WHERE (status = 'published'") {
		t.Fatalf("after down: indexdef = %q", got)
	}
	if _, err := owner.Exec(t.Context(), mustRead(t, "000228_drop_events_listing_idx.up.sql")); err != nil {
		t.Fatal(err)
	}
	if got := def(); got != "<NULL>" {
		t.Fatalf("after the second up: indexdef = %q, want no index", got)
	}
}
