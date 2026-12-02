package files_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"koro/internal/files"
	"koro/internal/platform/clock"
	"koro/internal/platform/db"
	"koro/internal/platform/problem"
)

// storeContract is the contract both stores pass (05 §13.3): the in-memory
// one here, the GORM one against PostgreSQL in store_integration_test.go.
func storeContract(t *testing.T, newStore func(t *testing.T) (files.Store, db.TxManager)) {
	t.Helper()
	base := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	// A caller's timestamps the stores ignore: created_at and updated_at
	// come from one clock, the database's (02 §0.1 [ts], BE-069).
	stale := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	user := uuid.NewV7()
	row := func(purpose files.Purpose) files.File {
		id := uuid.NewV7()
		size := int64(42)
		return files.File{
			ID: id, Purpose: purpose, OwnerUserID: &user, UploadedBy: &user, Bucket: "q", StorageKey: string(purpose) + "/" + id.String(),
			DeclaredMIME: files.MIMEPDF, SizeBytes: &size, Status: files.StatusUploading, ScanStatus: files.ScanPending,
			CreatedAt: stale, UpdatedAt: stale,
		}
	}
	stored := func(t *testing.T, s files.Store, ids ...uuid.UUID) []files.File {
		t.Helper()
		out := make([]files.File, len(ids))
		for i, id := range ids {
			f, err := s.Get(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			out[i] = f
		}
		return out
	}
	activate := func(f files.File) files.File {
		mime := files.MIMEPDF
		f.Status, f.SHA256, f.DetectedMIME = files.StatusActive, bytes.Repeat([]byte{7}, 32), &mime
		return f
	}

	t.Run("insert get update delete", func(t *testing.T) {
		t.Parallel()
		s, _ := newStore(t)
		ctx := t.Context()
		f := row(files.PurposeCV)
		name := "CV.pdf"
		f.OriginalName = &name
		if err := s.Insert(ctx, f); err != nil {
			t.Fatalf("Insert: %v", err)
		}
		got, err := s.Get(ctx, f.ID)
		if err != nil || got.Purpose != f.Purpose || *got.OriginalName != name || *got.UploadedBy != user || *got.SizeBytes != 42 ||
			got.Status != files.StatusUploading || got.SHA256 != nil {
			t.Fatalf("Get = %+v, %v", got, err)
		}
		// The store stamps both columns on insert, at once (BE-069).
		if got.CreatedAt.IsZero() || got.CreatedAt.Equal(stale) || !got.UpdatedAt.Equal(got.CreatedAt) {
			t.Fatalf("insert stamps created_at %v, updated_at %v; want one store stamp, not the caller's", got.CreatedAt, got.UpdatedAt)
		}
		got = activate(got)
		module, entity, now := "students", uuid.NewV7(), base.Add(time.Hour)
		got.AttachedModule, got.AttachedEntityID, got.AttachedAt = &module, &entity, &now
		if err := s.Update(ctx, got); err != nil {
			t.Fatalf("Update: %v", err)
		}
		again, _ := s.Get(ctx, f.ID)
		if again.Status != files.StatusActive || !bytes.Equal(again.SHA256, got.SHA256) || !again.Attached() ||
			*again.AttachedEntityID != entity || !again.CreatedAt.Equal(got.CreatedAt) ||
			again.UpdatedAt.Before(again.CreatedAt) || again.UpdatedAt.Before(got.UpdatedAt) {
			t.Fatalf("after Update: %+v", again)
		}
		if err := s.Delete(ctx, f.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Get(ctx, f.ID); !errors.Is(err, files.ErrNotFound) {
			t.Fatalf("Get after Delete = %v", err)
		}
		if err := s.Delete(ctx, f.ID); err != nil {
			t.Fatalf("Delete of a missing row = %v", err)
		}
		if err := s.Update(ctx, got); !errors.Is(err, files.ErrNotFound) {
			t.Fatalf("Update of a missing row = %v", err)
		}
	})

	t.Run("get many", func(t *testing.T) {
		t.Parallel()
		s, _ := newStore(t)
		ctx := t.Context()
		a, b := row(files.PurposePayoutReceipt), row(files.PurposeDeliveryEvidence)
		for _, f := range []files.File{a, b} {
			if err := s.Insert(ctx, f); err != nil {
				t.Fatal(err)
			}
		}
		got, err := s.GetMany(ctx, []uuid.UUID{b.ID, uuid.NewV7(), a.ID})
		if err != nil || len(got) != 2 {
			t.Fatalf("GetMany = %+v, %v; want the two rows that exist (BE-154)", got, err)
		}
		byID := map[uuid.UUID]files.File{got[0].ID: got[0], got[1].ID: got[1]}
		if byID[a.ID].Purpose != files.PurposePayoutReceipt || byID[b.ID].Purpose != files.PurposeDeliveryEvidence ||
			byID[a.ID].Status != files.StatusUploading {
			t.Fatalf("GetMany rows = %+v", got)
		}
		if got, err := s.GetMany(ctx, nil); err != nil || len(got) != 0 {
			t.Fatalf("GetMany(nil) = %+v, %v", got, err)
		}
	})

	t.Run("constraints", func(t *testing.T) {
		t.Parallel()
		s, _ := newStore(t)
		ctx := t.Context()
		f := row(files.PurposeCV)
		if err := s.Insert(ctx, f); err != nil {
			t.Fatal(err)
		}
		dup := row(files.PurposeCV)
		dup.StorageKey = f.StorageKey
		if err := s.Insert(ctx, dup); !errors.Is(err, problem.ErrConflict) {
			t.Fatalf("duplicate storage key = %v, want 409 (files_storage_key_uq)", err)
		}
		bad := row(files.PurposeCV)
		bad.Status = files.StatusActive // without sha256: files_active_chk
		if err := s.Insert(ctx, bad); !errors.Is(err, problem.ErrValidation) {
			t.Fatalf("active without sha256 = %v, want 422", err)
		}
		half := activate(row(files.PurposeCV))
		module := "students"
		half.AttachedModule = &module // without entity: files_attached_chk
		if err := s.Insert(ctx, half); !errors.Is(err, problem.ErrValidation) {
			t.Fatalf("half attached = %v, want 422", err)
		}
		unknown := row("selfie")
		if err := s.Insert(ctx, unknown); !errors.Is(err, problem.ErrValidation) {
			t.Fatalf("unknown purpose = %v, want 422", err)
		}
	})

	t.Run("orphans and pending scans page by id", func(t *testing.T) {
		t.Parallel()
		s, _ := newStore(t)
		ctx := t.Context()
		var old []uuid.UUID
		for range 3 {
			f := row(files.PurposeCV)
			if err := s.Insert(ctx, f); err != nil {
				t.Fatal(err)
			}
			old = append(old, f.ID)
		}
		attached := activate(row(files.PurposeCV))
		module, entity := "students", uuid.NewV7()
		attached.AttachedModule, attached.AttachedEntityID, attached.AttachedAt = &module, &entity, &base
		attached.ScanStatus = files.ScanSkipped
		pending := activate(row(files.PurposeAvatar))
		pending.DeclaredMIME = files.MIMEPNG
		for _, f := range []files.File{attached, pending} {
			if err := s.Insert(ctx, f); err != nil {
				t.Fatal(err)
			}
		}
		old = append(old, pending.ID)
		// The store's clock decides what is old: the cutoff follows the
		// last stamp, and a row inserted afterwards is younger.
		var cutoff time.Time
		for _, f := range stored(t, s, append(old, attached.ID)...) {
			if f.CreatedAt.After(cutoff) {
				cutoff = f.CreatedAt
			}
		}
		cutoff = cutoff.Add(time.Microsecond)
		young := row(files.PurposeCV)
		if err := s.Insert(ctx, young); err != nil {
			t.Fatal(err)
		}
		if y := stored(t, s, young.ID)[0]; !y.CreatedAt.After(cutoff) {
			t.Fatalf("young row stamped %v, not after the cutoff %v", y.CreatedAt, cutoff)
		}
		first, err := s.Orphans(ctx, cutoff, uuid.Nil(), 2)
		if err != nil || len(first) != 2 {
			t.Fatalf("Orphans page 1 = %d, %v", len(first), err)
		}
		rest, _ := s.Orphans(ctx, cutoff, first[1].ID, 10)
		var ids []uuid.UUID
		for _, f := range append(first, rest...) {
			ids = append(ids, f.ID)
		}
		if len(ids) != 4 {
			t.Fatalf("orphans = %v, want the 4 old unattached rows %v", ids, old)
		}
		for i := range ids[1:] {
			if bytes.Compare(ids[i][:], ids[i+1][:]) >= 0 {
				t.Fatalf("orphans not in id order: %v", ids)
			}
		}
		scans, err := s.PendingScans(ctx, cutoff, uuid.Nil(), 10)
		if err != nil || len(scans) != 1 || scans[0].ID != pending.ID {
			t.Fatalf("PendingScans = %+v, %v", scans, err)
		}
		mine, err := s.UnattachedOf(ctx, user)
		if err != nil || len(mine) != 5 {
			t.Fatalf("UnattachedOf = %d rows, %v; want 5", len(mine), err)
		}
		// Skipped scans (files.rescan_skipped) page by id too.
		skipped2 := activate(row(files.PurposeCV))
		skipped2.ScanStatus = files.ScanSkipped
		if err := s.Insert(ctx, skipped2); err != nil {
			t.Fatal(err)
		}
		sk, err := s.SkippedScans(ctx, uuid.Nil(), 1)
		if err != nil || len(sk) != 1 || sk[0].ID != attached.ID {
			t.Fatalf("SkippedScans page 1 = %+v, %v", sk, err)
		}
		sk, err = s.SkippedScans(ctx, sk[0].ID, 10)
		if err != nil || len(sk) != 1 || sk[0].ID != skipped2.ID {
			t.Fatalf("SkippedScans page 2 = %+v, %v", sk, err)
		}
	})

	t.Run("public keys: shape, purpose, scan and the backfill list", func(t *testing.T) {
		t.Parallel()
		s, _ := newStore(t)
		ctx := t.Context()
		logo := func(scan files.ScanStatus) files.File {
			f := activate(row(files.PurposeOrgLogo))
			png := files.MIMEPNG
			f.DeclaredMIME, f.DetectedMIME, f.ScanStatus, f.OwnerUserID = png, &png, scan, nil
			return f
		}
		keyOf := func(f files.File) *string {
			k := string(f.Purpose) + "/" + f.ID.String() + "-0123456789abcdef0123456789abcdef.png"
			return &k
		}
		clean, skipped, pending := logo(files.ScanClean), logo(files.ScanSkipped), logo(files.ScanPending)
		cv := activate(row(files.PurposeCV))
		cv.ScanStatus = files.ScanClean
		for _, f := range []files.File{clean, skipped, pending, cv} {
			if err := s.Insert(ctx, f); err != nil {
				t.Fatal(err)
			}
		}
		got, err := s.Unpublished(ctx, []files.ScanStatus{files.ScanClean}, uuid.Nil(), 10)
		if err != nil || len(got) != 1 || got[0].ID != clean.ID {
			t.Fatalf("Unpublished(clean) = %+v, %v; want the clean logo only", got, err)
		}
		got, _ = s.Unpublished(ctx, []files.ScanStatus{files.ScanClean, files.ScanSkipped}, clean.ID, 10)
		if len(got) != 1 || got[0].ID != skipped.ID {
			t.Fatalf("Unpublished(clean, skipped) after the clean one = %+v", got)
		}
		clean.PublicKey = keyOf(clean)
		if err := s.Update(ctx, clean); err != nil {
			t.Fatalf("Update with a public key: %v", err)
		}
		if again := stored(t, s, clean.ID)[0]; again.PublicKey == nil || *again.PublicKey != *clean.PublicKey {
			t.Fatalf("public key after Update = %v", again.PublicKey)
		}
		if got, _ := s.Unpublished(ctx, []files.ScanStatus{files.ScanClean}, uuid.Nil(), 10); len(got) != 0 {
			t.Fatalf("Unpublished after the copy = %+v", got)
		}
		for name, f := range map[string]files.File{
			"pending scan":    func() files.File { f := pending; f.PublicKey = keyOf(f); return f }(),
			"private purpose": func() files.File { f := cv; f.PublicKey = keyOf(clean); return f }(),
			"infected":        func() files.File { f := clean; f.ScanStatus = files.ScanInfected; return f }(),
			"not a key":       func() files.File { f := skipped; k := "org_logo/../secret.png"; f.PublicKey = &k; return f }(),
		} {
			if err := s.Update(ctx, f); !errors.Is(err, problem.ErrValidation) {
				t.Errorf("%s: Update = %v, want 422 (files_public_key_chk / _format_chk)", name, err)
			}
		}
		dup := skipped
		dup.PublicKey = clean.PublicKey
		if err := s.Update(ctx, dup); !errors.Is(err, problem.ErrConflict) {
			t.Fatalf("duplicate public key = %v, want 409 (files_public_key_uq)", err)
		}
	})

	t.Run("ingest_poster: fetched, in the backfill, public JPEG key (BE-238)", func(t *testing.T) {
		t.Parallel()
		s, _ := newStore(t)
		ctx := t.Context()
		f := activate(row(files.PurposeIngestPoster))
		jpg := files.MIMEJPEG
		f.DeclaredMIME, f.DetectedMIME, f.ScanStatus, f.OwnerUserID, f.UploadedBy = jpg, &jpg, files.ScanClean, nil, nil
		if err := s.Insert(ctx, f); err != nil {
			t.Fatalf("Insert ingest_poster (files_purpose_chk): %v", err)
		}
		if got, err := s.Unpublished(ctx, []files.ScanStatus{files.ScanClean}, uuid.Nil(), 10); err != nil || len(got) != 1 || got[0].ID != f.ID {
			t.Fatalf("Unpublished = %+v, %v; want the poster", got, err)
		}
		bad := "ingest_poster/" + f.ID.String() + ".jpg"
		f.PublicKey = &bad
		if err := s.Update(ctx, f); !errors.Is(err, problem.ErrValidation) {
			t.Fatalf("malformed poster key = %v, want 422 (files_public_key_format_chk)", err)
		}
		key := "ingest_poster/" + f.ID.String() + "-0123456789abcdef0123456789abcdef.jpg"
		f.PublicKey = &key
		if err := s.Update(ctx, f); err != nil {
			t.Fatalf("poster public key: %v (files_public_key_chk / _format_chk)", err)
		}
		if got, _ := s.Unpublished(ctx, []files.ScanStatus{files.ScanClean}, uuid.Nil(), 10); len(got) != 0 {
			t.Fatalf("Unpublished after the copy = %+v", got)
		}
	})

	t.Run("retired: stored, out of the backfill, no public key (BE-180)", func(t *testing.T) {
		t.Parallel()
		s, _ := newStore(t)
		ctx := t.Context()
		f := activate(row(files.PurposeOrgLogo))
		png := files.MIMEPNG
		f.DeclaredMIME, f.DetectedMIME, f.ScanStatus, f.OwnerUserID = png, &png, files.ScanClean, nil
		if err := s.Insert(ctx, f); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Unpublished(ctx, []files.ScanStatus{files.ScanClean}, uuid.Nil(), 10); err != nil || len(got) != 1 {
			t.Fatalf("Unpublished before = %+v, %v", got, err)
		}
		at := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
		f.RetiredAt = &at
		if err := s.Update(ctx, f); err != nil {
			t.Fatalf("Update(retired): %v", err)
		}
		if again := stored(t, s, f.ID)[0]; again.RetiredAt == nil || !again.RetiredAt.Equal(at) {
			t.Fatalf("retired_at after Update = %v", again.RetiredAt)
		}
		if got, err := s.Unpublished(ctx, []files.ScanStatus{files.ScanClean}, uuid.Nil(), 10); err != nil || len(got) != 0 {
			t.Fatalf("Unpublished after = %+v, %v", got, err)
		}
		k := string(f.Purpose) + "/" + f.ID.String() + "-0123456789abcdef0123456789abcdef.png"
		f.PublicKey = &k
		if err := s.Update(ctx, f); !errors.Is(err, problem.ErrValidation) {
			t.Fatalf("Update(retired with a public key) = %v, want 422 (files_retired_public_chk)", err)
		}
	})

	t.Run("lock in a transaction", func(t *testing.T) {
		t.Parallel()
		s, tx := newStore(t)
		f := row(files.PurposeCV)
		if err := s.Insert(t.Context(), f); err != nil {
			t.Fatal(err)
		}
		err := tx.WithTx(t.Context(), func(ctx context.Context) error {
			got, err := s.Lock(ctx, f.ID)
			if err != nil || got.ID != f.ID {
				t.Fatalf("Lock = %v", err)
			}
			_, err = s.Lock(ctx, uuid.NewV7())
			if !errors.Is(err, files.ErrNotFound) {
				t.Fatalf("Lock(missing) = %v", err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestStore_Contract_Mem(t *testing.T) {
	t.Parallel()
	storeContract(t, func(*testing.T) (files.Store, db.TxManager) {
		// A clock that moves on each reading, as the database's does
		// between statements.
		clk := clock.NewFake(time.Date(2026, 10, 3, 9, 0, 0, 0, time.UTC))
		return files.NewMemStore(func() time.Time { clk.Advance(time.Millisecond); return clk.Now() }), db.NopTx{}
	})
}
