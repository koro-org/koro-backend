package ingest

import (
	"bytes"
	"cmp"
	"context"
	"slices"
	"time"
	"uuid"
)

// The social part of MemStore (000196), under MemStore's mutex.
type memSocial struct {
	posts   map[socialRowKey]SocialPostRow
	sources map[eventSourceKey]ImportedEventSource
	optouts map[socialRowKey]SocialOptOut
	records map[recordRowKey]EventRecord // 000203 (store_records_mem.go)
}

type socialRowKey struct {
	platform Platform
	id       string // external_id or handle
}

type eventSourceKey struct{ event, source uuid.UUID }

func newMemSocial() memSocial {
	return memSocial{posts: map[socialRowKey]SocialPostRow{}, sources: map[eventSourceKey]ImportedEventSource{},
		optouts: map[socialRowKey]SocialOptOut{}, records: map[recordRowKey]EventRecord{}}
}

// dropSource applies the cascades of a deleted source.
func (m memSocial) dropSource(id uuid.UUID) {
	for k, r := range m.posts {
		if r.SourceID == id {
			delete(m.posts, k)
		}
	}
	for k := range m.sources {
		if k.source == id {
			delete(m.sources, k)
		}
	}
	for k, r := range m.records {
		if r.SourceID == id {
			delete(m.records, k)
		}
	}
}

// dropEvent applies the cascade of a deleted event.
func (m memSocial) dropEvent(id uuid.UUID) {
	for k := range m.sources {
		if k.event == id {
			delete(m.sources, k)
		}
	}
	for k, r := range m.records {
		if r.ImportedEventID == id {
			delete(m.records, k)
		}
	}
}

// DueSocialSources implements Store.
func (s *MemStore) DueSocialSources(_ context.Context, adapters []AdapterName, now time.Time, limit int) ([]Source, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Source
	for _, r := range s.sources {
		if r.Enabled && r.Kind == KindSocial && slices.Contains(adapters, r.Adapter) && r.NextRunAt != nil &&
			!r.NextRunAt.After(now) {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b Source) int {
		return cmp.Or(a.NextRunAt.Compare(*b.NextRunAt), a.ID.Compare(b.ID))
	})
	return head(out, limit), nil
}

// SeenSocialPosts implements Store.
func (s *MemStore) SeenSocialPosts(_ context.Context, p Platform, ids []string) (map[string]SocialPostRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]SocialPostRow{}
	for _, id := range ids {
		if r, ok := s.social.posts[socialRowKey{p, id}]; ok {
			r.CaptionSHA256 = slices.Clone(r.CaptionSHA256)
			out[id] = r
		}
	}
	return out, nil
}

// UpsertSocialPost implements Store.
func (s *MemStore) UpsertSocialPost(_ context.Context, r SocialPostRow) error {
	if !r.Platform.Valid() || !externalIDRe.MatchString(r.ExternalID) || len(r.CaptionSHA256) != 32 ||
		!slices.Contains(PostOutcomes(), r.Outcome) || r.PostedAt.IsZero() || r.ProcessedAt.IsZero() {
		return errCheck
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sources[r.SourceID]; !ok {
		return errConflict
	}
	s.social.posts[socialRowKey{r.Platform, r.ExternalID}] = r
	return nil
}

// DeleteSocialPostsBefore implements Store.
func (s *MemStore) DeleteSocialPostsBefore(_ context.Context, before time.Time, limit int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for k, r := range s.social.posts {
		if n < limit && r.ProcessedAt.Before(before) {
			delete(s.social.posts, k)
			n++
		}
	}
	return n, nil
}

// AddEventSource implements Store.
func (s *MemStore) AddEventSource(_ context.Context, r ImportedEventSource) error {
	if r.URL == "" || len(r.URL) > 2048 || r.SeenAt.IsZero() {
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
	s.social.sources[eventSourceKey{r.ImportedEventID, r.SourceID}] = r
	return nil
}

// ListEventSources implements Store.
func (s *MemStore) ListEventSources(_ context.Context, eventID uuid.UUID) ([]ImportedEventSource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []ImportedEventSource
	for k, r := range s.social.sources {
		if k.event == eventID {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b ImportedEventSource) int {
		return cmp.Or(a.SeenAt.Compare(b.SeenAt), a.SourceID.Compare(b.SourceID))
	})
	return out, nil
}

// OptedOut implements Store.
func (s *MemStore) OptedOut(_ context.Context, p Platform, handles []string) (map[string]bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]bool{}
	for _, h := range handles {
		if _, ok := s.social.optouts[socialRowKey{p, h}]; ok {
			out[h] = true
		}
	}
	return out, nil
}

// AccountOptedOut implements Store.
func (s *MemStore) AccountOptedOut(_ context.Context, key []byte) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.social.optouts {
		if bytes.Equal(accountKey(k.platform, k.id), key) {
			return true, nil
		}
	}
	return false, nil
}

// LockAccount implements Store (nothing to wait for in memory).
func (*MemStore) LockAccount(context.Context, []byte) error { return nil }

// InsertOptOut implements Store.
func (s *MemStore) InsertOptOut(_ context.Context, o SocialOptOut) (bool, error) {
	if !slices.Contains(OptOutPlatforms(), o.Platform) || !handleRe.MatchString(o.Handle) {
		return false, errCheck
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := socialRowKey{o.Platform, o.Handle}
	if _, ok := s.social.optouts[k]; ok {
		return false, nil
	}
	if o.CreatedAt.IsZero() {
		o.CreatedAt = s.stamp()
	}
	s.social.optouts[k] = o
	return true, nil
}

// compareOptOuts orders opt-outs by (created_at, platform, handle).
func compareOptOuts(a, b OptOutAfter) int {
	return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.Platform, b.Platform), cmp.Compare(a.Handle, b.Handle))
}

// ListOptOuts implements Store.
func (s *MemStore) ListOptOuts(_ context.Context, f OptOutFilter, after *OptOutAfter, limit int) ([]SocialOptOut, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []SocialOptOut
	for _, o := range s.social.optouts {
		if f.Platform != "" && o.Platform != f.Platform || after != nil && compareOptOuts(OptOutAfter(o), *after) >= 0 {
			continue
		}
		out = append(out, o)
	}
	slices.SortFunc(out, func(a, b SocialOptOut) int { return compareOptOuts(OptOutAfter(b), OptOutAfter(a)) })
	return head(out, limit), nil
}

// DeleteOptOut implements Store.
func (s *MemStore) DeleteOptOut(_ context.Context, p Platform, handle string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := socialRowKey{p, handle}
	_, ok := s.social.optouts[k]
	delete(s.social.optouts, k)
	return ok, nil
}

// ForgetSourcePosts implements Store.
func (s *MemStore) ForgetSourcePosts(_ context.Context, sourceID uuid.UUID) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	left := func() int { return len(s.social.posts) + len(s.social.sources) + len(s.social.records) }
	n := left()
	s.social.dropSource(sourceID)
	return n - left(), nil
}
