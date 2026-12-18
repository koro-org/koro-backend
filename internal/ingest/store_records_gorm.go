package ingest

import (
	"cmp"
	"context"
	"uuid"

	"gorm.io/gorm/clause"

	"koro/internal/platform/db"
)

// The sources' records of 000203 (BE-250) and the write of a source's change
// on PostgreSQL. Not an org's tenant data: the platform's collection.

const recordCols = `record_key, kind, source_id, imported_event_id, group_key, title, starts_at, ends_at, all_day,
	location_text, withdrawn, seen_at`

// SourceRecords implements Store.
//
// cross-org: the platform's records of a source.
func (s gormStore) SourceRecords(ctx context.Context, sourceID uuid.UUID) ([]EventRecord, error) {
	var out []EventRecord
	err := db.Conn(ctx, s.orm).Select(recordCols).Where("source_id = ? AND kind = ?", sourceID, string(RecordCurrent)).
		Order("record_key").Find(&out).Error
	if err != nil {
		return nil, wrap("source records", err)
	}
	return out, nil
}

// UpsertRecord implements Store.
//
// cross-org: the platform's records of a source.
func (s gormStore) UpsertRecord(ctx context.Context, r EventRecord) error {
	err := db.Conn(ctx, s.orm).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "kind"}, {Name: "record_key"}},
		DoUpdates: clause.AssignmentColumns([]string{"source_id", "imported_event_id", "group_key", "title", "starts_at",
			"ends_at", "all_day", "location_text", "withdrawn", "seen_at"}),
	}).Create(&r).Error
	if err != nil {
		return wrap("upsert event record", err)
	}
	return nil
}

// EventByFormerFingerprint implements Store.
//
// cross-org: public imported events.
func (s gormStore) EventByFormerFingerprint(ctx context.Context, fp []byte) (ImportedEvent, uuid.UUID, error) {
	r, err := take[EventRecord]("former fingerprint", recordCols,
		db.Conn(ctx, s.orm).Where("kind = ? AND record_key = ?", string(RecordFormer), fp))
	if err != nil {
		return ImportedEvent{}, uuid.Nil(), err
	}
	e, err := s.GetEvent(ctx, r.ImportedEventID)
	return e, r.SourceID, err
}

// UpdateEvent implements Store.
//
// cross-org: public imported events.
func (s gormStore) UpdateEvent(ctx context.Context, e ImportedEvent) error {
	var hidden *string
	if e.HiddenReason != nil {
		hidden = ptr(string(*e.HiddenReason))
	}
	res := db.Conn(ctx, s.orm).Exec(`UPDATE imported_events SET source_id = @source, source_url = @url,
		source_kind = @kind, source_handle = @handle, source_published_at = @published, registration_url = @form, owner_key = @owner,
		university_id = @uni, club_org_id = @club,
		title = @title, starts_at = @starts, ends_at = @ends, all_day = @all_day, location_text = @loc, category = @cat,
		evidence = @evidence, confidence = @confidence, fingerprint = @fp, expires_at = @expires, last_seen_at = @seen,
		status = @status, hidden_reason = @hidden, review_reasons = @reasons WHERE id = @id`, map[string]any{
		"id": e.ID, "source": e.SourceID, "url": e.SourceURL, "kind": string(cmp.Or(e.SourceKind, SourceKindWeb)), "handle": e.SourceHandle,
		"published": e.SourcePublishedAt, "form": e.RegistrationURL, "owner": e.OwnerKey,
		"uni": e.UniversityID, "club": e.ClubOrgID, "title": e.Title, "starts": e.StartsAt, "ends": e.EndsAt,
		"all_day": e.AllDay, "loc": e.LocationText, "cat": string(e.Category), "evidence": e.Evidence,
		"confidence": e.Confidence, "fp": e.Fingerprint, "expires": e.ExpiresAt, "seen": e.LastSeenAt,
		"status": string(e.Status), "hidden": hidden, "reasons": append(db.TextArray{}, e.ReviewReasons...),
	})
	if res.Error != nil {
		return wrap("update imported event", res.Error)
	}
	if res.RowsAffected == 0 {
		return errNotFound
	}
	return nil
}
