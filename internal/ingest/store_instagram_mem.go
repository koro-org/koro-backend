package ingest

import (
	"bytes"
	"cmp"
	"context"
	"regexp"
	"slices"
	"time"
	"uuid"
)

// The Instagram connections of MemStore (000219), under MemStore's mutex.
type memInstagram struct {
	connections map[uuid.UUID]InstagramConnection // by source
	states      map[string]time.Time              // the expiry, by hash
	withdrawals map[string]InstagramWithdrawal    // by key
	deletions   map[string]InstagramDeletionRequest
}

func newMemInstagram() memInstagram {
	return memInstagram{connections: map[uuid.UUID]InstagramConnection{}, states: map[string]time.Time{},
		withdrawals: map[string]InstagramWithdrawal{}, deletions: map[string]InstagramDeletionRequest{}}
}

// InsertInstagramState implements Store.
func (s *MemStore) InsertInstagramState(_ context.Context, hash []byte, expiresAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(hash) != 32 {
		return errCheck
	}
	if _, ok := s.instagram.states[string(hash)]; ok {
		return errConflict
	}
	s.instagram.states[string(hash)] = expiresAt
	return nil
}

// TakeInstagramState implements Store.
func (s *MemStore) TakeInstagramState(_ context.Context, hash []byte, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	at, ok := s.instagram.states[string(hash)]
	if !ok || !at.After(now) {
		return false, nil
	}
	delete(s.instagram.states, string(hash))
	return true, nil
}

// DeleteInstagramStatesBefore implements Store.
func (s *MemStore) DeleteInstagramStatesBefore(_ context.Context, before time.Time, limit int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for k, at := range s.instagram.states {
		if n < limit && at.Before(before) {
			delete(s.instagram.states, k)
			n++
		}
	}
	return n, nil
}

// checkConnection is the CHECKs of ingest_instagram_connections.
func checkConnection(c InstagramConnection) error {
	given := len(c.AccessTokenEnc) > 0
	switch {
	case !platformAccountIDRe.MatchString(c.AccountID), c.ScopedID != nil && !scopedIDRe.MatchString(*c.ScopedID),
		!instagramAccountRe.MatchString(c.Username), c.ConnectedAt.IsZero(), len(c.AccessTokenEnc) > 8192,
		c.EndedReason != nil && !slices.Contains(EndedReasons(), *c.EndedReason):
		return errCheck
	}
	switch c.Status {
	case ConnectionActive:
		if !given || c.TokenExpiresAt == nil || c.TokenRenewedAt == nil || c.EndedAt != nil || c.EndedReason != nil || c.ToldAt != nil {
			return errCheck
		}
	case ConnectionEnded:
		if c.AccessTokenEnc != nil || c.TokenExpiresAt != nil || c.TokenRenewedAt != nil || c.IdleSince != nil ||
			c.EndedAt == nil || c.EndedReason == nil {
			return errCheck
		}
	default:
		return errCheck
	}
	return nil
}

// PutInstagramConnection implements Store.
func (s *MemStore) PutInstagramConnection(_ context.Context, c InstagramConnection) error {
	if err := checkConnection(c); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sources[c.SourceID]; !ok {
		return errConflict
	}
	for id, x := range s.instagram.connections {
		if id != c.SourceID && c.Active() && x.Active() && (x.ClubOrgID == c.ClubOrgID || x.AccountID == c.AccountID) {
			return errConflict
		}
	}
	c.CreatedAt, c.UpdatedAt = s.stamp(), s.stamp()
	if old, ok := s.instagram.connections[c.SourceID]; ok {
		c.CreatedAt = old.CreatedAt
	}
	c.AccessTokenEnc = bytes.Clone(c.AccessTokenEnc)
	s.instagram.connections[c.SourceID] = c
	return nil
}

// LockInstagramConnection implements Store.
func (s *MemStore) LockInstagramConnection(_ context.Context, sourceID uuid.UUID) (InstagramConnection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.instagram.connections[sourceID]
	if !ok {
		return InstagramConnection{}, errNotFound
	}
	return c, nil
}

// connectionsWhere returns the connections that match, by source.
func (s *MemStore) connectionsWhere(match func(InstagramConnection) bool) []InstagramConnection {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []InstagramConnection
	for _, c := range s.instagram.connections {
		if match(c) {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b InstagramConnection) int { return a.SourceID.Compare(b.SourceID) })
	return out
}

// ClubInstagramConnection implements Store.
func (s *MemStore) ClubInstagramConnection(_ context.Context, clubOrgID uuid.UUID) (InstagramConnection, error) {
	cs := s.connectionsWhere(func(c InstagramConnection) bool { return c.ClubOrgID == clubOrgID })
	if len(cs) == 0 {
		return InstagramConnection{}, errNotFound
	}
	return slices.MaxFunc(cs, func(a, b InstagramConnection) int {
		switch {
		case a.Active() != b.Active():
			if a.Active() {
				return 1
			}
			return -1
		case a.Active():
			return a.SourceID.Compare(b.SourceID)
		}
		return cmp.Or(a.EndedAt.Compare(*b.EndedAt), a.SourceID.Compare(b.SourceID))
	}), nil
}

// InstagramConnectionsOf implements Store.
func (s *MemStore) InstagramConnectionsOf(_ context.Context, id string) ([]InstagramConnection, error) {
	return s.connectionsWhere(func(c InstagramConnection) bool {
		return c.AccountID == id || c.ScopedID != nil && *c.ScopedID == id
	}), nil
}

// InstagramConnected implements Store.
func (s *MemStore) InstagramConnected(_ context.Context, username string) (bool, error) {
	return len(s.connectionsWhere(func(c InstagramConnection) bool { return c.Active() && c.Username == username })) > 0, nil
}

// ActiveInstagramConnections implements Store.
func (s *MemStore) ActiveInstagramConnections(_ context.Context, after *uuid.UUID, limit int) ([]InstagramConnection, error) {
	return head(s.connectionsWhere(func(c InstagramConnection) bool {
		return c.Active() && (after == nil || c.SourceID.Compare(*after) > 0)
	}), limit), nil
}

// UntoldInstagramBreaks implements Store.
func (s *MemStore) UntoldInstagramBreaks(_ context.Context, limit int) ([]InstagramConnection, error) {
	return head(s.connectionsWhere(func(c InstagramConnection) bool {
		return !c.Active() && c.ToldAt == nil && c.EndedReason.Broken()
	}), limit), nil
}

// MarkInstagramBreakTold implements Store.
func (s *MemStore) MarkInstagramBreakTold(_ context.Context, sourceID uuid.UUID, endedAt, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.instagram.connections[sourceID]; ok && c.EndedAt != nil && c.EndedAt.Equal(endedAt) {
		c.ToldAt = &now
		s.instagram.connections[sourceID] = c
	}
	return nil
}

// SetInstagramIdle implements Store.
func (s *MemStore) SetInstagramIdle(_ context.Context, sourceID uuid.UUID, since *time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.instagram.connections[sourceID]; ok && c.Active() {
		c.IdleSince = since
		s.instagram.connections[sourceID] = c
	}
	return nil
}

// DeleteEndedInstagramConnections implements Store.
func (s *MemStore) DeleteEndedInstagramConnections(ctx context.Context, before time.Time, limit int) (int, error) {
	ended := s.connectionsWhere(func(c InstagramConnection) bool {
		if c.EndedAt == nil || !c.EndedAt.Before(before) {
			return false
		}
		for _, e := range s.events {
			if e.SourceID != nil && *e.SourceID == c.SourceID {
				return false
			}
		}
		return true
	})
	ended = head(ended, limit)
	for _, c := range ended {
		if err := s.DeleteSource(ctx, c.SourceID); err != nil {
			return 0, err
		}
	}
	return len(ended), nil
}

// PutInstagramWithdrawal implements Store.
func (s *MemStore) PutInstagramWithdrawal(_ context.Context, w InstagramWithdrawal, others ...[]byte) error {
	if len(w.AccountKey) != 32 || w.CreatedAt.IsZero() {
		return errCheck
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range others {
		if old, ok := s.instagram.withdrawals[string(o)]; ok {
			delete(s.instagram.withdrawals, string(o))
			old.AccountKey, old.KeyID = w.AccountKey, w.KeyID
			s.instagram.withdrawals[string(w.AccountKey)] = old
		}
	}
	if old, ok := s.instagram.withdrawals[string(w.AccountKey)]; ok {
		old.Final = old.Final || w.Final
		w = old
	}
	s.instagram.withdrawals[string(w.AccountKey)] = w
	return nil
}

// InstagramWithdrawal implements Store.
func (s *MemStore) InstagramWithdrawal(_ context.Context, keys ...[]byte) (InstagramWithdrawal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range keys {
		if w, ok := s.instagram.withdrawals[string(k)]; ok {
			return w, nil
		}
	}
	return InstagramWithdrawal{}, errNotFound
}

// DeleteInstagramWithdrawal implements Store.
func (s *MemStore) DeleteInstagramWithdrawal(_ context.Context, keys ...[]byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range keys {
		delete(s.instagram.withdrawals, string(k))
	}
	return nil
}

// deletionCodeRe is a confirmation code (ingest_instagram_deletions_code_chk).
var deletionCodeRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// InsertInstagramDeletion implements Store.
func (s *MemStore) InsertInstagramDeletion(_ context.Context, d InstagramDeletionRequest) error {
	if !deletionCodeRe.MatchString(d.Code) || (d.DoneAt == nil) == (d.AccountID == nil) ||
		d.AccountID != nil && !scopedIDRe.MatchString(*d.AccountID) {
		return errCheck
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.instagram.deletions[d.Code]; ok {
		return errConflict
	}
	s.instagram.deletions[d.Code] = d
	return nil
}

// deletionsWhere returns the requests not done that match, oldest first.
func (s *MemStore) deletionsWhere(match func(InstagramDeletionRequest) bool) []InstagramDeletionRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []InstagramDeletionRequest
	for _, d := range s.instagram.deletions {
		if d.DoneAt == nil && match(d) {
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b InstagramDeletionRequest) int {
		return cmp.Or(a.ReceivedAt.Compare(b.ReceivedAt), cmp.Compare(a.Code, b.Code))
	})
	return out
}

// PendingInstagramDeletions implements Store.
func (s *MemStore) PendingInstagramDeletions(_ context.Context, limit int) ([]InstagramDeletionRequest, error) {
	return head(s.deletionsWhere(func(InstagramDeletionRequest) bool { return true }), limit), nil
}

// PendingInstagramDeletionsOf implements Store.
func (s *MemStore) PendingInstagramDeletionsOf(_ context.Context, ids []string) ([]InstagramDeletionRequest, error) {
	return s.deletionsWhere(func(d InstagramDeletionRequest) bool { return slices.Contains(ids, *d.AccountID) }), nil
}

// FinishInstagramDeletion implements Store.
func (s *MemStore) FinishInstagramDeletion(_ context.Context, code string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := s.instagram.deletions[code]; ok && d.DoneAt == nil {
		d.DoneAt, d.AccountID = &now, nil
		s.instagram.deletions[code] = d
	}
	return nil
}

// DeleteInstagramDeletionsBefore implements Store.
func (s *MemStore) DeleteInstagramDeletionsBefore(_ context.Context, before time.Time, limit int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for k, d := range s.instagram.deletions {
		if n < limit && d.DoneAt != nil && d.DoneAt.Before(before) {
			delete(s.instagram.deletions, k)
			n++
		}
	}
	return n, nil
}

// RenameSource implements Store.
func (s *MemStore) RenameSource(_ context.Context, id uuid.UUID, handle, url, label string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.sources[id]
	if !ok {
		return errNotFound
	}
	r.Handle, r.URL, r.Label = &handle, url, label
	if err := checkSource(r); err != nil {
		return err
	}
	for _, x := range s.sources {
		if x.ID != id && (x.URL == url || x.Adapter == r.Adapter && deref(x.Handle) == handle) {
			return ErrSourceExists
		}
	}
	r.UpdatedAt = s.stamp()
	s.sources[id] = r
	return nil
}

// DeleteSource implements Store with the cascades of its foreign keys.
func (s *MemStore) DeleteSource(_ context.Context, id uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sources, id)
	delete(s.instagram.connections, id)
	s.social.dropSource(id)
	for k, r := range s.runs {
		if r.SourceID == id {
			delete(s.runs, k)
		}
	}
	for k, e := range s.events {
		if e.SourceID != nil && *e.SourceID == id {
			e.SourceID = nil
		}
		if e.ImageSourceID != nil && *e.ImageSourceID == id {
			e.ImageSourceID = nil
		}
		s.events[k] = e
	}
	return nil
}

// HandOverSource implements Store.
func (s *MemStore) HandOverSource(_ context.Context, from, to uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sources[to]; !ok {
		return errConflict
	}
	for k, r := range s.social.posts {
		if r.SourceID == from {
			r.SourceID = to
			s.social.posts[k] = r
		}
	}
	for k, r := range s.social.records {
		if r.SourceID == from {
			r.SourceID = to
			s.social.records[k] = r
		}
	}
	for k, e := range s.events {
		if e.SourceID != nil && *e.SourceID == from {
			e.SourceID = &to
		}
		if e.ImageSourceID != nil && *e.ImageSourceID == from {
			e.ImageSourceID = &to
		}
		s.events[k] = e
	}
	return nil
}
