package ingest

import (
	"bytes"
	"cmp"
	"context"
	"slices"
	"uuid"
)

// The sources' records of MemStore (000203), under MemStore's mutex.

type recordRowKey struct {
	kind RecordKind
	key  string
}

// SourceRecords implements Store.
func (s *MemStore) SourceRecords(_ context.Context, sourceID uuid.UUID) ([]EventRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []EventRecord
	for _, r := range s.social.records {
		if r.Kind == RecordCurrent && r.SourceID == sourceID {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b EventRecord) int { return bytes.Compare(a.Key, b.Key) })
	return out, nil
}

// UpsertRecord implements Store.
func (s *MemStore) UpsertRecord(_ context.Context, r EventRecord) error {
	n := len([]rune(r.Title))
	if len(r.Key) != 32 || r.GroupKey != nil && len(r.GroupKey) != 32 || n < 3 || n > 200 ||
		r.Kind != RecordCurrent && r.Kind != RecordFormer || r.StartsAt.IsZero() || r.SeenAt.IsZero() ||
		r.LocationText != nil && (*r.LocationText == "" || len([]rune(*r.LocationText)) > 200) {
		return errCheck
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.events[r.ImportedEventID]; !ok {
		return errConflict
	}
	if _, ok := s.sources[r.SourceID]; !ok {
		return errConflict
	}
	r.Key, r.GroupKey = slices.Clone(r.Key), slices.Clone(r.GroupKey)
	s.social.records[recordRowKey{r.Kind, string(r.Key)}] = r
	return nil
}

// EventByFormerFingerprint implements Store.
func (s *MemStore) EventByFormerFingerprint(_ context.Context, fp []byte) (ImportedEvent, uuid.UUID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.social.records[recordRowKey{RecordFormer, string(fp)}]
	if !ok {
		return ImportedEvent{}, uuid.Nil(), errNotFound
	}
	return s.events[r.ImportedEventID], r.SourceID, nil
}

// UpdateEvent implements Store.
func (s *MemStore) UpdateEvent(_ context.Context, e ImportedEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, ok := s.events[e.ID]
	if !ok {
		return errNotFound
	}
	next := old
	next.SourceID, next.SourceURL, next.SourceKind, next.SourceHandle = e.SourceID, e.SourceURL, e.SourceKind, e.SourceHandle
	next.SourcePublishedAt, next.RegistrationURL, next.OwnerKey = e.SourcePublishedAt, e.RegistrationURL, slices.Clone(e.OwnerKey)
	next.UniversityID, next.ClubOrgID = e.UniversityID, e.ClubOrgID
	next.Title, next.StartsAt, next.EndsAt, next.AllDay = e.Title, e.StartsAt, e.EndsAt, e.AllDay
	next.LocationText, next.Category, next.Evidence, next.Confidence = e.LocationText, e.Category, e.Evidence, e.Confidence
	next.Fingerprint, next.ExpiresAt, next.LastSeenAt = slices.Clone(e.Fingerprint), e.ExpiresAt, e.LastSeenAt
	next.Status, next.HiddenReason, next.ReviewReasons = e.Status, e.HiddenReason, slices.Clone(e.ReviewReasons)
	next.SourceKind = cmp.Or(next.SourceKind, SourceKindWeb)
	if err := checkEvent(next); err != nil {
		return err
	}
	for id, x := range s.events {
		if id != e.ID && bytes.Equal(x.Fingerprint, next.Fingerprint) {
			return errConflict
		}
	}
	next.UpdatedAt = s.stamp()
	s.events[e.ID] = next
	return nil
}
