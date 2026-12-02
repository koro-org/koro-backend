package ingest

import (
	"cmp"
	"context"
	"slices"
	"time"
	"uuid"
)

// The in-memory side of the admin's numbers and of the usage ledger
// (BE-231; store_gorm_stats.go is the PostgreSQL side).

// SourcesByID implements Store.
func (s *MemStore) SourcesByID(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]Source, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[uuid.UUID]Source, len(ids))
	for _, id := range ids {
		if r, ok := s.sources[id]; ok {
			out[id] = r
		}
	}
	return out, nil
}

// CountSourcesByHealth implements Store.
func (s *MemStore) CountSourcesByHealth(_ context.Context, silentAfter int) (HealthCounts, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var c HealthCounts
	for _, r := range s.sources {
		switch r.Health(silentAfter) {
		case HealthPaused:
			c.Paused++
		case HealthFailing:
			c.Failing++
		case HealthSilent:
			c.Silent++
		default:
			c.Healthy++
		}
	}
	return c, nil
}

// ListAllRuns implements Store.
func (s *MemStore) ListAllRuns(_ context.Context, f RunFilter, after *RunAfter, limit int) ([]Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Run
	for _, r := range s.runs {
		src := s.sources[r.SourceID]
		switch {
		case len(f.Outcomes) > 0 && !slices.Contains(f.Outcomes, r.Outcome),
			f.SourceID != nil && r.SourceID != *f.SourceID,
			f.UniversityID != nil && src.UniversityID != *f.UniversityID,
			f.From != nil && r.StartedAt.Before(*f.From), f.To != nil && !r.StartedAt.Before(*f.To),
			after != nil && cmp.Or(r.StartedAt.Compare(after.StartedAt), r.ID.Compare(after.ID)) >= 0:
			continue
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b Run) int { return cmp.Or(b.StartedAt.Compare(a.StartedAt), b.ID.Compare(a.ID)) })
	return head(out, limit), nil
}

// LastRunStarts implements Store.
func (s *MemStore) LastRunStarts(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[uuid.UUID]time.Time{}
	for _, r := range s.runs {
		if !slices.Contains(ids, r.SourceID) {
			continue
		}
		if t, ok := out[r.SourceID]; !ok || r.StartedAt.After(t) {
			out[r.SourceID] = r.StartedAt
		}
	}
	return out, nil
}

// LastRunAt implements Store.
func (s *MemStore) LastRunAt(_ context.Context) (*time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var last *time.Time
	for _, r := range s.runs {
		if last == nil || r.StartedAt.After(*last) {
			t := r.StartedAt
			last = &t
		}
	}
	return last, nil
}

// CountEvents implements Store.
func (s *MemStore) CountEvents(_ context.Context, f EventFilter) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, e := range s.events {
		if matchEvent(e, f) {
			n++
		}
	}
	return n, nil
}

// checkUsage mirrors the CHECKs of ingest_usage (000193).
func checkUsage(u Usage) error {
	valid := func(p string) bool {
		if len(p) < 1 || len(p) > 32 {
			return false
		}
		for _, r := range p {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
				return false
			}
		}
		return true
	}
	switch {
	case !valid(u.Provider),
		u.Purpose != PurposeExtract && u.Purpose != PurposeQuickImport && u.Purpose != PurposeSocial,
		u.Model != nil && (len([]rune(*u.Model)) < 1 || len([]rune(*u.Model)) > 100),
		u.Calls < 1, u.InputTokens < 0, u.OutputTokens < 0, u.CacheReadTokens < 0, u.CacheWriteTokens < 0,
		u.CostUSDMicros < 0:
		return errCheck
	}
	return nil
}

// InsertUsage implements Store.
func (s *MemStore) InsertUsage(_ context.Context, u Usage) error {
	if err := checkUsage(u); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.usage[u.ID]; ok {
		return errConflict
	}
	s.usage[u.ID] = u
	return nil
}

// UsageSince implements Store.
func (s *MemStore) UsageSince(_ context.Context, since time.Time) (UsageTotals, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var t UsageTotals
	for _, u := range s.usage {
		if !u.OccurredAt.Before(since) {
			t.CostUSDMicros += u.CostUSDMicros
			t.Calls += u.Calls
		}
	}
	return t, nil
}

// SourceCallsSince implements Store.
func (s *MemStore) SourceCallsSince(_ context.Context, ids []uuid.UUID, since time.Time) (map[uuid.UUID]int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[uuid.UUID]int{}
	for _, u := range s.usage {
		if u.SourceID != nil && slices.Contains(ids, *u.SourceID) && !u.OccurredAt.Before(since) {
			out[*u.SourceID] += u.Calls
		}
	}
	return out, nil
}

// DeleteUsageBefore implements Store.
func (s *MemStore) DeleteUsageBefore(_ context.Context, before time.Time, limit int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for id, u := range s.usage {
		if n < limit && u.OccurredAt.Before(before) {
			delete(s.usage, id)
			n++
		}
	}
	return n, nil
}
