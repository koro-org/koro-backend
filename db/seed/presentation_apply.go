package seed

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"koro/internal/platform/storage"
)

// ObjectPutter stores an object (storage.Objects satisfies it).
type ObjectPutter interface {
	PutObject(ctx context.Context, in storage.PutInput) error
}

// HasDocuments reports whether the plan holds pending student documents
// (Options.QuarantineBucket was set).
func (p *Plan) HasDocuments() bool { return p.docs != nil && len(p.docs.items) > 0 }

// StageDocuments uploads the object of every planned student document
// whose verification is not in the database yet to the quarantine bucket,
// as a browser upload would, and lets Apply insert their rows. A document
// that is there already (decided, or still waiting) is left alone. Without
// a successful call Apply skips the documents.
func StageDocuments(ctx context.Context, pool *pgxpool.Pool, objects ObjectPutter, p *Plan) error {
	if !p.HasDocuments() {
		return nil
	}
	if objects == nil {
		return errors.New("seed: no object storage for the student documents")
	}
	for _, d := range p.docs.items {
		var there bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM edu_verifications WHERE id = $1)`, d.eduID).Scan(&there); err != nil {
			return fmt.Errorf("seed: student document: %w", err)
		}
		if there {
			continue
		}
		err := objects.PutObject(ctx, storage.PutInput{Bucket: d.bucket, Key: d.key, Body: bytes.NewReader(d.data),
			Size: int64(len(d.data)), ContentType: docMIME})
		if err != nil {
			return fmt.Errorf("seed: upload student document: %w", err)
		}
	}
	p.docs.staged = true
	return nil
}

// apply inserts each document's file row and pending verification. A
// verification that is there already keeps its row and file as they are
// (the reviewer may have decided it, the retention may have removed the
// file). A verification that cannot be inserted (the student has another
// pending one) takes its new file row back; its object is left to the
// quarantine bucket's lifecycle rule.
func (d *documentPlan) apply(ctx context.Context, tx pgx.Tx, res *Result) error {
	if !d.staged {
		for range d.items {
			res.Skipped["files"]++
			res.Skipped["edu_verifications"]++
		}
		res.Notes = append(res.Notes, "pending student documents skipped: not uploaded to the quarantine bucket")
		return nil
	}
	for _, doc := range d.items {
		var there bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM edu_verifications WHERE id = $1)`, doc.eduID).Scan(&there); err != nil {
			return fmt.Errorf("seed: student document: %w", err)
		}
		if there {
			res.Existing["files"]++
			res.Existing["edu_verifications"]++
			continue
		}
		sql, args := insertSQL(doc.file)
		ftag, err := tx.Exec(ctx, sql, args...)
		if err != nil {
			return fmt.Errorf("seed: insert into files: %w", err)
		}
		sql, args = insertSQL(doc.edu)
		etag, err := tx.Exec(ctx, sql, args...)
		if err != nil {
			return fmt.Errorf("seed: insert into edu_verifications: %w", err)
		}
		if etag.RowsAffected() == 1 {
			res.Inserted["edu_verifications"]++
			if ftag.RowsAffected() == 1 {
				res.Inserted["files"]++
			} else {
				res.Existing["files"]++
			}
			continue
		}
		res.Existing["edu_verifications"]++
		if ftag.RowsAffected() == 1 {
			if _, err := tx.Exec(ctx, `DELETE FROM files WHERE id = $1`, doc.fileID); err != nil {
				return fmt.Errorf("seed: take back student document: %w", err)
			}
		}
		res.Existing["files"]++
	}
	return nil
}

// apply records the transfers on the demo collection account when it is
// approved (active or retired); otherwise (an operator's account, or the
// demo one pending or rejected) they are skipped.
func (t *transferPlan) apply(ctx context.Context, tx pgx.Tx, res *Result) error {
	var approved bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM collection_accounts WHERE id = $1 AND status IN ('active','retired'))`,
		t.account).Scan(&approved)
	if err != nil {
		return fmt.Errorf("seed: demo collection account: %w", err)
	}
	if !approved {
		res.Skipped["incoming_bank_transfers"] += len(t.rows)
		res.Notes = append(res.Notes, "incoming transfers skipped: the demo collection account is not in use")
		return nil
	}
	for _, r := range t.rows {
		sql, args := insertSQL(r)
		tag, err := tx.Exec(ctx, sql, args...)
		if err != nil {
			return fmt.Errorf("seed: insert into %s: %w", r.Table, err)
		}
		if tag.RowsAffected() == 1 {
			res.Inserted[r.Table]++
		} else {
			res.Existing[r.Table]++
		}
	}
	return nil
}
