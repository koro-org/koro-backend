package messaging

import (
	"cmp"
	"context"
	"slices"
	"time"
	"uuid"

	"koro/internal/platform/problem"
)

// The inquiry part of MemStore (inquiryStore; BE-289).

func cloneTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	at := *t
	return &at
}

func cloneID(id *uuid.UUID) *uuid.UUID {
	if id == nil {
		return nil
	}
	c := *id
	return &c
}

func cloneInquiry(q Inquiry) Inquiry {
	q.EventID, q.SenderUserID, q.RespondedByUserID = cloneID(q.EventID), cloneID(q.SenderUserID), cloneID(q.RespondedByUserID)
	q.RespondedAt, q.ClosedAt = cloneTime(q.RespondedAt), cloneTime(q.ClosedAt)
	if q.EndedBySide != nil {
		q.EndedBySide = new(*q.EndedBySide)
	}
	if q.EventTitleSnapshot != nil {
		title := *q.EventTitleSnapshot
		q.EventTitleSnapshot = &title
	}
	return q
}

func cloneInquiryMessage(m InquiryMessage) InquiryMessage {
	m.SenderUserID = cloneID(m.SenderUserID)
	return m
}

// matches reports whether q is the open inquiry of t (the partial unique
// indexes).
func (t InquiryTarget) matches(q Inquiry) bool {
	if q.OrgID != t.OrgID || q.ClosedAt != nil {
		return false
	}
	if t.EventID != nil {
		return q.EventID != nil && *q.EventID == *t.EventID
	}
	return q.EventID == nil && q.EventTitleSnapshot == nil && q.HostOrgID == t.HostOrgID
}

// InsertInquiry implements Store: atomic under the mutex, as the company's
// advisory lock makes it in PostgreSQL.
func (m *MemStore) InsertInquiry(_ context.Context, q Inquiry, since time.Time, limit int) (Inquiry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, dup := m.inquiries[q.ID]; dup {
		return Inquiry{}, problem.ErrConflict
	}
	n := 0
	for _, o := range m.inquiries {
		if o.OrgID == q.OrgID && !o.CreatedAt.Before(since) {
			n++
		}
	}
	if n >= limit {
		return Inquiry{}, ErrInquiryDailyLimit
	}
	t := InquiryTarget{OrgID: q.OrgID, HostOrgID: q.HostOrgID, EventID: q.EventID}
	if q.ClosedAt == nil && (q.EventID != nil || q.EventTitleSnapshot == nil) {
		for _, o := range m.inquiries {
			if t.matches(o) {
				return Inquiry{}, ErrInquiryOpen
			}
		}
	}
	at := m.stamp()
	q.CreatedAt, q.UpdatedAt = at, at
	m.inquiries[q.ID] = cloneInquiry(q)
	return cloneInquiry(q), nil
}

// InquiryOfOrg implements Store.
func (m *MemStore) InquiryOfOrg(_ context.Context, side InquirySide, orgID, id uuid.UUID) (Inquiry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	q, ok := m.inquiries[id]
	if !ok || orgID == uuid.Nil() || q.org(side) != orgID {
		return Inquiry{}, ErrNotFound
	}
	return cloneInquiry(q), nil
}

// InquiryByID implements Store.
func (m *MemStore) InquiryByID(_ context.Context, id uuid.UUID) (Inquiry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	q, ok := m.inquiries[id]
	if !ok {
		return Inquiry{}, ErrNotFound
	}
	return cloneInquiry(q), nil
}

// LockInquiry implements Store (no locking in memory).
func (m *MemStore) LockInquiry(ctx context.Context, id uuid.UUID) (Inquiry, error) {
	return m.InquiryByID(ctx, id)
}

// LockOpenInquiry implements Store (no locking in memory).
func (m *MemStore) LockOpenInquiry(_ context.Context, t InquiryTarget) (Inquiry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, q := range m.inquiries {
		if t.matches(q) {
			return cloneInquiry(q), nil
		}
	}
	return Inquiry{}, ErrNotFound
}

// LockOpenInquiries implements Store (no locking in memory).
func (m *MemStore) LockOpenInquiries(_ context.Context, orgID, hostOrgID uuid.UUID) ([]Inquiry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Inquiry
	for _, q := range m.inquiries {
		if q.OrgID == orgID && q.HostOrgID == hostOrgID && q.ClosedAt == nil {
			out = append(out, cloneInquiry(q))
		}
	}
	slices.SortFunc(out, func(a, b Inquiry) int { return compareID(a.ID, b.ID) })
	return out, nil
}

// DeclinedInquirySince implements Store.
func (m *MemStore) DeclinedInquirySince(_ context.Context, orgID, hostOrgID uuid.UUID, since time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, q := range m.inquiries {
		if q.OrgID == orgID && q.HostOrgID == hostOrgID && q.EventID == nil && q.EventTitleSnapshot == nil &&
			q.Status == InquiryDeclined && q.RespondedAt.After(since) {
			return true, nil
		}
	}
	return false, nil
}

// validInquiry applies the CHECKs of the closing (club_inquiries_*_chk).
func validInquiry(q Inquiry) bool {
	switch q.Status {
	case InquirySent, InquirySeen:
		return q.RespondedAt == nil && q.RespondedByUserID == nil && q.ClosedAt == nil && q.EndedBySide == nil
	case InquiryAccepted:
		return q.RespondedAt != nil && (q.ClosedAt == nil) == (q.EndedBySide == nil)
	case InquiryDeclined:
		return q.RespondedAt != nil && q.ClosedAt != nil && q.EndedBySide == nil
	case InquiryWithdrawn, InquiryExpired:
		return q.RespondedAt == nil && q.RespondedByUserID == nil && q.ClosedAt != nil && q.EndedBySide == nil
	}
	return false
}

// SaveInquiry implements Store.
func (m *MemStore) SaveInquiry(_ context.Context, q Inquiry) (Inquiry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.inquiries[q.ID]
	if !ok {
		return Inquiry{}, ErrNotFound
	}
	cur.Status, cur.RespondedByUserID, cur.RespondedAt, cur.ClosedAt = q.Status, q.RespondedByUserID, q.RespondedAt, q.ClosedAt
	cur.EndedBySide = q.EndedBySide
	cur.CompanyUnanswered, cur.CompanyUnread, cur.HostUnread = q.CompanyUnanswered, q.CompanyUnread, q.HostUnread
	cur.LastActivityAt, cur.UpdatedAt = q.LastActivityAt, m.stamp()
	if !validInquiry(cur) {
		return Inquiry{}, problem.ErrValidation
	}
	m.inquiries[q.ID] = cloneInquiry(cur)
	return cloneInquiry(cur), nil
}

// compareInquiries orders inquiries by last_activity_at DESC, id DESC.
func compareInquiries(a, b Inquiry) int {
	return cmp.Or(b.LastActivityAt.Compare(a.LastActivityAt), compareID(b.ID, a.ID))
}

// ListInquiries implements Store.
func (m *MemStore) ListInquiries(_ context.Context, q InquiryQuery) ([]Inquiry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if q.OrgID == uuid.Nil() {
		return nil, ErrNotFound
	}
	var out []Inquiry
	for _, r := range m.inquiries {
		switch {
		case r.org(q.Side) != q.OrgID,
			q.Status != "" && r.Effective(q.Now) != q.Status, !q.Group.Has(r, q.Now),
			q.EventID != nil && (r.EventID == nil || *r.EventID != *q.EventID),
			q.HostOrgID != nil && r.HostOrgID != *q.HostOrgID,
			q.After != nil && compareInquiries(r, Inquiry{ID: q.After.ID, LastActivityAt: q.After.At}) <= 0:
			continue
		}
		out = append(out, cloneInquiry(r))
	}
	slices.SortFunc(out, compareInquiries)
	if len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

// CountInquiries implements Store.
func (m *MemStore) CountInquiries(_ context.Context, side InquirySide, orgID uuid.UUID, now time.Time) (InquiryCounts, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if orgID == uuid.Nil() {
		return InquiryCounts{}, ErrNotFound
	}
	var out InquiryCounts
	for _, q := range m.inquiries {
		if q.org(side) != orgID {
			continue
		}
		unread, waiting := q.Unread(side) > 0, q.Effective(now).Waiting()
		if unread {
			out.Unread++
		}
		if waiting {
			out.Waiting++
		}
		if unread || waiting && side == InquiryHost {
			out.Attention++
		}
	}
	return out, nil
}

// CurrentInquiries implements Store.
func (m *MemStore) CurrentInquiries(_ context.Context, orgID uuid.UUID, eventIDs, hostIDs []uuid.UUID) ([]Inquiry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := map[uuid.UUID]Inquiry{} // by event or host: a UUID names one of them
	for _, q := range m.inquiries {
		var key uuid.UUID
		switch {
		case q.OrgID != orgID:
			continue
		case q.EventID != nil && slices.Contains(eventIDs, *q.EventID):
			key = *q.EventID
		case q.EventID == nil && q.EventTitleSnapshot == nil && slices.Contains(hostIDs, q.HostOrgID):
			key = q.HostOrgID
		default:
			continue
		}
		cur, ok := rows[key]
		if better := (q.ClosedAt == nil) != (cur.ClosedAt == nil); !ok || better && q.ClosedAt == nil ||
			!better && compareInquiries(q, cur) < 0 {
			rows[key] = q
		}
	}
	out := make([]Inquiry, 0, len(rows))
	for _, q := range rows {
		out = append(out, cloneInquiry(q))
	}
	return out, nil
}

// DueInquiries implements Store.
func (m *MemStore) DueInquiries(_ context.Context, now time.Time, limit int) ([]Inquiry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Inquiry
	for _, q := range m.inquiries {
		if q.Status.Waiting() && !q.ExpiresAt.After(now) {
			out = append(out, cloneInquiry(q))
		}
	}
	slices.SortFunc(out, func(a, b Inquiry) int { return cmp.Or(a.ExpiresAt.Compare(b.ExpiresAt), compareID(a.ID, b.ID)) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// InsertInquiryMessage implements Store.
func (m *MemStore) InsertInquiryMessage(_ context.Context, msg InquiryMessage) (InquiryMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.inquiries[msg.InquiryID]; !ok {
		return InquiryMessage{}, problem.ErrConflict // the foreign key
	}
	if _, dup := m.inquiryMsgs[msg.ID]; dup {
		return InquiryMessage{}, problem.ErrConflict
	}
	m.inquiryMsgs[msg.ID] = cloneInquiryMessage(msg)
	return cloneInquiryMessage(msg), nil
}

// InquiryMessageIn implements Store.
func (m *MemStore) InquiryMessageIn(_ context.Context, inquiryID, id uuid.UUID) (InquiryMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	msg, ok := m.inquiryMsgs[id]
	if !ok || msg.InquiryID != inquiryID {
		return InquiryMessage{}, ErrNotFound
	}
	return cloneInquiryMessage(msg), nil
}

// inquiryMessagesWhere returns the messages keep accepts, oldest first (the
// caller holds the mutex).
func (m *MemStore) inquiryMessagesWhere(keep func(InquiryMessage) bool) []InquiryMessage {
	var out []InquiryMessage
	for _, msg := range m.inquiryMsgs {
		if keep(msg) {
			out = append(out, cloneInquiryMessage(msg))
		}
	}
	slices.SortFunc(out, func(a, b InquiryMessage) int { return compareID(a.ID, b.ID) })
	return out
}

// LatestInquiryMessage implements Store.
func (m *MemStore) LatestInquiryMessage(_ context.Context, inquiryID uuid.UUID, side InquirySide) (InquiryMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := m.inquiryMessagesWhere(func(msg InquiryMessage) bool { return msg.InquiryID == inquiryID && msg.SenderSide == side })
	if len(rows) == 0 {
		return InquiryMessage{}, ErrNotFound
	}
	return rows[len(rows)-1], nil
}

// InquiryMessages implements Store.
func (m *MemStore) InquiryMessages(_ context.Context, inquiryID uuid.UUID, before *uuid.UUID, limit int) ([]InquiryMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.inquiryMessagesWhere(func(msg InquiryMessage) bool {
		return msg.InquiryID == inquiryID && (before == nil || compareID(msg.ID, *before) < 0)
	})
	slices.Reverse(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// InquiriesOfUser implements Store.
func (m *MemStore) InquiriesOfUser(_ context.Context, userID uuid.UUID) ([]Inquiry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Inquiry
	for _, q := range m.inquiries {
		if isUser(q.SenderUserID, userID) || isUser(q.RespondedByUserID, userID) {
			out = append(out, cloneInquiry(q))
		}
	}
	slices.SortFunc(out, func(a, b Inquiry) int { return compareID(a.ID, b.ID) })
	return out, nil
}

// InquiryMessagesBy implements Store.
func (m *MemStore) InquiryMessagesBy(_ context.Context, userID uuid.UUID) ([]InquiryMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.inquiryMessagesWhere(func(msg InquiryMessage) bool { return isUser(msg.SenderUserID, userID) }), nil
}

// DeleteHostMessagesBy implements Store.
func (m *MemStore) DeleteHostMessagesBy(_ context.Context, userID uuid.UUID) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for id, msg := range m.inquiryMsgs {
		if msg.SenderSide == InquiryHost && isUser(msg.SenderUserID, userID) {
			delete(m.inquiryMsgs, id)
			n++
		}
	}
	return n, nil
}

// ClearInquiryUser implements Store.
func (m *MemStore) ClearInquiryUser(_ context.Context, userID uuid.UUID) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for id, q := range m.inquiries {
		sent, answered := isUser(q.SenderUserID, userID), isUser(q.RespondedByUserID, userID)
		if !sent && !answered {
			continue
		}
		if sent {
			q.SenderUserID = nil
		}
		if answered {
			q.RespondedByUserID = nil
		}
		q.UpdatedAt = m.stamp()
		m.inquiries[id] = q
		n++
	}
	for id, msg := range m.inquiryMsgs {
		if isUser(msg.SenderUserID, userID) {
			msg.SenderUserID = nil
			m.inquiryMsgs[id] = msg
			n++
		}
	}
	return n, nil
}

// inactiveInquiries returns the inquiries silent since before cutoff, oldest
// first (the caller holds the mutex).
func (m *MemStore) inactiveInquiries(cutoff time.Time) []Inquiry {
	var out []Inquiry
	for _, q := range m.inquiries {
		if q.LastActivityAt.Before(cutoff) {
			out = append(out, q)
		}
	}
	slices.SortFunc(out, func(a, b Inquiry) int {
		return cmp.Or(a.LastActivityAt.Compare(b.LastActivityAt), compareID(a.ID, b.ID))
	})
	return out
}

// CountInquiriesInactiveBefore implements Store.
func (m *MemStore) CountInquiriesInactiveBefore(_ context.Context, cutoff time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.inactiveInquiries(cutoff)), nil
}

// PurgeInquiriesInactive implements Store.
func (m *MemStore) PurgeInquiriesInactive(_ context.Context, cutoff time.Time, limit int) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := m.inactiveInquiries(cutoff)
	if len(rows) > limit {
		rows = rows[:limit]
	}
	for _, q := range rows {
		delete(m.inquiries, q.ID)
		for id, msg := range m.inquiryMsgs {
			if msg.InquiryID == q.ID {
				delete(m.inquiryMsgs, id)
			}
		}
	}
	return len(rows), nil
}
