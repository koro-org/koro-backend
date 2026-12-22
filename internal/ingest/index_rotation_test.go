package ingest_test

import (
	"bytes"
	"errors"
	"testing"

	"koro/internal/ingest"
	"koro/internal/platform/crypto"
	"koro/internal/platform/problem/problemtest"
)

// rotatingIndexer is crypto.Indexer under the keys of one step of a rotation
// ("" is the key without an ID, "x2" the one that takes its place).
type rotatingIndexer struct{ *crypto.Indexer }

func (r *rotatingIndexer) use(t *testing.T, active string, ids ...string) {
	t.Helper()
	keys := make([]crypto.Key, len(ids))
	for i, id := range ids {
		keys[i] = crypto.Key{ID: id, Secret: bytes.Repeat([]byte{byte(1 + len(id))}, crypto.MinMACKeySize)}
	}
	x, err := crypto.NewRotatingIndexer(keys, active)
	if err != nil {
		t.Fatal(err)
	}
	r.Indexer = x
}

// TestInstagram_WithdrawalIndexKeyRotation (BE-313): an account whose owner had
// its data deleted stays withdrawn after the blind index key changed, also when
// its record is written again under the new key, and a new consent lifts it
// under both.
func TestInstagram_WithdrawalIndexKeyRotation(t *testing.T) {
	t.Parallel()
	idx := &rotatingIndexer{}
	idx.use(t, "", "")
	e := newInstagramEnv(t, "anahtar_kulup", func(d *ingest.Deps) { d.Indexer = idx })
	ctx, pad := t.Context(), admin(t)
	record := func() (ingest.InstagramWithdrawal, error) {
		return e.store.InstagramWithdrawal(ctx, idx.BlindIndex(ingest.WithdrawalIndexPurpose, []byte("anahtar_kulup")).All()...)
	}
	e.connect(t)
	if _, err := e.svc.InstagramDataDeletion(ctx, e.login.Sign(ingest.InstagramSigned{AccountID: e.acc.ID, IssuedAt: e.clk.Now()})); err != nil {
		t.Fatal(err)
	}

	idx.use(t, "x2", "", "x2")
	if w, err := record(); err != nil || !w.Final || w.KeyID != nil {
		t.Fatalf("after the switch = %+v, %v; want the final record of the first key", w, err)
	}
	if err := e.store.DeleteSource(ctx, e.source.ID); err != nil {
		t.Fatal(err)
	}
	r, err := e.svc.AdminBulkAddSocialSources(ctx, pad, []ingest.BulkSocialItem{{UniversityID: e.uni.ID, ClubID: &e.club,
		Platform: ingest.PlatformInstagram, Handle: "anahtar_kulup"}})
	if err != nil || r.Created != 1 {
		t.Fatalf("import = %+v %v", r, err)
	}
	src, err := e.store.GetSource(ctx, *r.Rows[0].SourceID)
	if err != nil {
		t.Fatal(err)
	}
	e.wantPaused(t, "imported after the switch", src, ingest.PausedDisconnected)
	_, err = e.svc.AdminUpdateSource(ctx, pad, src.ID, ingest.SourcePatch{Enabled: on()})
	problemtest.WantProblem(t, err, 409, "ingest.account_withdrawn")

	e.connect(t)
	if _, err := record(); !errors.Is(err, ingest.ErrNoRow) {
		t.Fatalf("after a new consent = %v, want no record under either key", err)
	}
	if _, err := e.svc.DisconnectInstagram(ctx, e.admin, e.club); err != nil {
		t.Fatal(err)
	}
	if w, err := record(); err != nil || w.KeyID == nil || *w.KeyID != "x2" {
		t.Errorf("a new record = %+v, %v; want key x2", w, err)
	}
}
