package messaging

import (
	"cmp"
	"context"
	"slices"
	"uuid"
)

// The inquiry block part of MemStore (inquiryBlockStore; BE-292).

// LockInquiryParties implements Store (no locking in memory).
func (m *MemStore) LockInquiryParties(context.Context, uuid.UUID, uuid.UUID) error { return nil }

// InsertInquiryBlock implements Store.
func (m *MemStore) InsertInquiryBlock(_ context.Context, b InquiryBlock) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]uuid.UUID{b.HostOrgID, b.CompanyOrgID}
	if _, ok := m.inquiryBlocks[k]; ok {
		return false, nil
	}
	b.CreatedAt = m.stamp()
	m.inquiryBlocks[k] = b
	return true, nil
}

// DeleteInquiryBlock implements Store.
func (m *MemStore) DeleteInquiryBlock(_ context.Context, hostOrgID, companyOrgID uuid.UUID) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]uuid.UUID{hostOrgID, companyOrgID}
	_, ok := m.inquiryBlocks[k]
	delete(m.inquiryBlocks, k)
	return ok, nil
}

// InquiryBlocksOf implements Store.
func (m *MemStore) InquiryBlocksOf(_ context.Context, hostOrgID uuid.UUID, companyOrgIDs []uuid.UUID) ([]InquiryBlock, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []InquiryBlock
	for _, b := range m.inquiryBlocks {
		if b.HostOrgID == hostOrgID && slices.Contains(companyOrgIDs, b.CompanyOrgID) {
			out = append(out, b)
		}
	}
	return out, nil
}

// InquiryBlocks implements Store.
func (m *MemStore) InquiryBlocks(_ context.Context, hostOrgID uuid.UUID, after *BlockKey, limit int) ([]InquiryBlock, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	newest := func(a, b InquiryBlock) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), compareID(b.CompanyOrgID, a.CompanyOrgID))
	}
	var out []InquiryBlock
	for _, b := range m.inquiryBlocks {
		if b.HostOrgID != hostOrgID ||
			after != nil && newest(b, InquiryBlock{CompanyOrgID: after.OrgID, CreatedAt: after.CreatedAt}) <= 0 {
			continue
		}
		out = append(out, b)
	}
	slices.SortFunc(out, newest)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
