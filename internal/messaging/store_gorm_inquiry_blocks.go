package messaging

import (
	"context"
	"fmt"
	"uuid"

	"koro/internal/platform/db"
)

// The inquiry block part of the GORM store (inquiryBlockStore; BE-292).

const inquiryBlockCols = `host_org_id, host_org_kind, company_org_id, created_at`

// inquiryPartiesLockKey is the advisory lock namespace of a company and a
// host (LockInquiryParties). A transaction takes it before any other lock of
// the inquiries, so the order is the same everywhere.
const inquiryPartiesLockKey = "messaging.club_inquiry_parties:"

// inquiryBlocks runs a block query.
//
// cross-org: an executor; every caller writes its own scope into sql.
func (s gormStore) inquiryBlocks(ctx context.Context, op, sql string, args map[string]any) ([]InquiryBlock, error) {
	var out []InquiryBlock
	if err := db.Conn(ctx, s.orm).Raw(sql, args).Scan(&out).Error; err != nil {
		return nil, wrap(op, err)
	}
	return out, nil
}

// LockInquiryParties implements Store (READ COMMITTED: the statements after
// it see what the former holder committed).
//
// cross-org: a lock on the two organizations of the caller's inquiry or
// block; it reads no row.
func (s gormStore) LockInquiryParties(ctx context.Context, orgID, hostOrgID uuid.UUID) error {
	if orgID == uuid.Nil() || hostOrgID == uuid.Nil() {
		return fmt.Errorf("messaging: lock inquiry parties: %w", db.ErrMissingOrgScope)
	}
	if err := db.Conn(ctx, s.orm).Exec(`SELECT pg_advisory_xact_lock(hashtextextended( ?, 0))`,
		inquiryPartiesLockKey+orgID.String()+":"+hostOrgID.String()).Error; err != nil {
		return wrap("lock inquiry parties", err)
	}
	return nil
}

// InsertInquiryBlock implements Store.
//
// cross-org: host_org_id is the row's scope: the club or university of the
// caller's path.
func (s gormStore) InsertInquiryBlock(ctx context.Context, b InquiryBlock) (bool, error) {
	if b.HostOrgID == uuid.Nil() {
		return false, fmt.Errorf("messaging: insert inquiry block: %w", db.ErrMissingOrgScope)
	}
	res := db.Conn(ctx, s.orm).Exec(`INSERT INTO club_inquiry_blocks (host_org_id, host_org_kind, company_org_id)
		VALUES ( @host, @host_kind, @company) ON CONFLICT (host_org_id, company_org_id) DO NOTHING`,
		map[string]any{"host": b.HostOrgID, "host_kind": string(b.HostOrgKind), "company": b.CompanyOrgID})
	if res.Error != nil {
		return false, wrap("insert inquiry block", res.Error)
	}
	return res.RowsAffected == 1, nil
}

// DeleteInquiryBlock implements Store.
//
// cross-org: the scope is the host's own column.
func (s gormStore) DeleteInquiryBlock(ctx context.Context, hostOrgID, companyOrgID uuid.UUID) (bool, error) {
	if hostOrgID == uuid.Nil() {
		return false, fmt.Errorf("messaging: delete inquiry block: %w", db.ErrMissingOrgScope)
	}
	res := db.Conn(ctx, s.orm).Exec(`DELETE FROM club_inquiry_blocks WHERE host_org_id = @host AND company_org_id = @company`,
		map[string]any{"host": hostOrgID, "company": companyOrgID})
	if res.Error != nil {
		return false, wrap("delete inquiry block", res.Error)
	}
	return res.RowsAffected == 1, nil
}

// InquiryBlocksOf implements Store.
//
// cross-org: the scope is the host's own column.
func (s gormStore) InquiryBlocksOf(ctx context.Context, hostOrgID uuid.UUID, companyOrgIDs []uuid.UUID) ([]InquiryBlock, error) {
	if hostOrgID == uuid.Nil() {
		return nil, fmt.Errorf("messaging: inquiry blocks among: %w", db.ErrMissingOrgScope)
	}
	if len(companyOrgIDs) == 0 {
		return nil, nil
	}
	return s.inquiryBlocks(ctx, "inquiry blocks among", `SELECT `+inquiryBlockCols+` FROM club_inquiry_blocks
		WHERE host_org_id = @host AND company_org_id = ANY(CAST( @companies AS uuid[]))`,
		map[string]any{"host": hostOrgID, "companies": db.UUIDArray(companyOrgIDs)})
}

// InquiryBlocks implements Store over club_inquiry_blocks_newest_idx.
//
// cross-org: the scope is the host's own column.
func (s gormStore) InquiryBlocks(ctx context.Context, hostOrgID uuid.UUID, after *BlockKey, limit int) ([]InquiryBlock, error) {
	if hostOrgID == uuid.Nil() {
		return nil, fmt.Errorf("messaging: inquiry blocks: %w", db.ErrMissingOrgScope)
	}
	args := map[string]any{"host": hostOrgID, "limit": limit}
	where := ""
	if after != nil {
		where = ` AND (created_at, company_org_id) < ( @after_at, @after_org)`
		args["after_at"], args["after_org"] = after.CreatedAt, after.OrgID
	}
	return s.inquiryBlocks(ctx, "inquiry blocks", `SELECT `+inquiryBlockCols+` FROM club_inquiry_blocks
		WHERE host_org_id = @host`+where+` ORDER BY created_at DESC, company_org_id DESC LIMIT @limit`, args)
}
