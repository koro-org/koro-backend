package messaging

import (
	"context"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/orgs"
	"koro/internal/platform/page"
)

// ---- a host's blocks of companies (BE-292)

// InquiryBlockView is a host's block with the company's public card.
type InquiryBlockView struct {
	Company   InquiryOrg
	CreatedAt time.Time
}

// InquiryBlockPage is a page of listClubInquiryBlocks.
type InquiryBlockPage struct {
	Items []InquiryBlockView
	Next  *BlockKey
}

// InquiryBlocking is the block part of Service (BE-292): a club or
// university takes no inquiry from a company. The rule of the students'
// blocks (contact_blocks): the company is never told, it sees an ordinary
// decline or end and the neutral answer of a new inquiry. Behind the
// feature's gate like ClubInquiries.
type InquiryBlocking interface {
	// BlockInquiryCompany is blockClubInquiryCompany
	// (messaging.club_inquiry_block.manage): idempotent; the company's open
	// inquiries to the host are declined or ended.
	BlockInquiryCompany(ctx context.Context, a authz.Actor, hostOrgID, companyOrgID uuid.UUID) error
	// UnblockInquiryCompany is unblockClubInquiryCompany
	// (messaging.club_inquiry_block.manage): idempotent.
	UnblockInquiryCompany(ctx context.Context, a authz.Actor, hostOrgID, companyOrgID uuid.UUID) error
	// ListInquiryBlocks is listClubInquiryBlocks
	// (messaging.club_inquiry_block.list), newest first.
	ListInquiryBlocks(ctx context.Context, a authz.Actor, hostOrgID uuid.UUID, after *BlockKey, limit int) (InquiryBlockPage, error)
}

// blockHost authorises act on the blocks of the host hostOrgID and returns
// it: the gate, authz on its surface, the organization (write: a suspended
// one changes nothing).
func (s *service) blockHost(ctx context.Context, a authz.Actor, act authz.Action, hostOrgID uuid.UUID, write bool) (orgs.OrgSummary, error) {
	if err := s.inquiriesOpen(); err != nil {
		return orgs.OrgSummary{}, err
	}
	if err := authz.Can(ctx, a, act, InquiryTo(hostOrgID).surface()); err != nil {
		return orgs.OrgSummary{}, err
	}
	return s.pathOrg(ctx, hostOrgID, false, write, InquiryHost.kinds()...)
}

// BlockInquiryCompany implements Service. In one transaction: the lock of
// the two organizations (an inquiry being written lands before the block,
// which closes it, or is refused after it) → the block (once) → the
// company's open inquiries to the host: one that waits is declined
// (club_inquiry.answered as for any decline: the company cannot tell a block
// from it), one past its 30 days expires, a correspondence ends → the audit
// record in the host's trail. A repeated block with nothing open writes
// nothing.
func (s *service) BlockInquiryCompany(ctx context.Context, a authz.Actor, hostOrgID, companyOrgID uuid.UUID) error {
	host, err := s.blockHost(ctx, a, authz.MessagingClubInquiryBlockManage, hostOrgID, true)
	if err != nil {
		return err
	}
	if err := s.blockable(ctx, companyOrgID); err != nil {
		return err
	}
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		if err := s.inquiryBlocks().LockInquiryParties(ctx, companyOrgID, host.ID); err != nil {
			return err
		}
		added, err := s.inquiryBlocks().InsertInquiryBlock(ctx, InquiryBlock{HostOrgID: host.ID, HostOrgKind: host.Kind, CompanyOrgID: companyOrgID})
		if err != nil {
			return err
		}
		declined, ended, err := s.closeOnInquiryBlock(ctx, a, companyOrgID, host.ID)
		if err != nil || !added && declined+ended == 0 {
			return err
		}
		return s.d.Audit.Log(ctx, inquiryBlockEvent(host.ID, companyOrgID, map[string]any{"blocked": true,
			"declined_inquiries": declined, "ended_inquiries": ended}).By(a))
	})
}

// closeOnInquiryBlock closes the company's open inquiries to the host in the
// block's transaction and returns how many it declined and ended.
func (s *service) closeOnInquiryBlock(ctx context.Context, a authz.Actor, companyOrgID, hostOrgID uuid.UUID) (declined, ended int, err error) {
	open, err := s.inquiries().LockOpenInquiries(ctx, companyOrgID, hostOrgID)
	if err != nil {
		return 0, 0, err
	}
	now := s.now()
	for _, q := range open {
		switch {
		case q.Status == InquiryAccepted:
			ended++
			err = s.endInquiry(ctx, a, q, InquiryHost, now)
		case q.OpenAt(now):
			declined++
			err = s.answerInquiry(ctx, a, q, InquiryAnswer{Decision: DecisionDeclined}, now)
		default:
			err = s.expireInquiry(ctx, q, now)
		}
		if err != nil {
			return 0, 0, err
		}
	}
	return declined, ended, nil
}

// UnblockInquiryCompany implements Service: the block goes (an absent one is
// no error). What the block closed stays closed, and the pause after a
// decline goes on.
func (s *service) UnblockInquiryCompany(ctx context.Context, a authz.Actor, hostOrgID, companyOrgID uuid.UUID) error {
	host, err := s.blockHost(ctx, a, authz.MessagingClubInquiryBlockManage, hostOrgID, true)
	if err != nil {
		return err
	}
	if err := s.blockable(ctx, companyOrgID); err != nil {
		return err
	}
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		removed, err := s.inquiryBlocks().DeleteInquiryBlock(ctx, host.ID, companyOrgID)
		if err != nil || !removed {
			return err
		}
		return s.d.Audit.Log(ctx, inquiryBlockEvent(host.ID, companyOrgID, map[string]any{"blocked": false}).By(a))
	})
}

// inquiryBlockEvent is the audit record of a block change: the host's own
// trail alone (the company never sees it).
func inquiryBlockEvent(hostOrgID, companyOrgID uuid.UUID, meta map[string]any) audit.Event {
	org := hostOrgID
	meta["company_org_id"] = companyOrgID.String()
	return audit.Event{Action: string(authz.MessagingClubInquiryBlockManage), Outcome: audit.Success, OrgID: &org, ActorOrgID: &org,
		ResourceType: authz.TypeClubInquiry, Metadata: meta}
}

// ListInquiryBlocks implements Service.
func (s *service) ListInquiryBlocks(ctx context.Context, a authz.Actor, hostOrgID uuid.UUID, after *BlockKey, limit int) (InquiryBlockPage, error) {
	if _, err := s.blockHost(ctx, a, authz.MessagingClubInquiryBlockList, hostOrgID, false); err != nil {
		return InquiryBlockPage{}, err
	}
	limit = page.ClampLimit(limit)
	rows, err := s.inquiryBlocks().InquiryBlocks(ctx, hostOrgID, after, limit+1)
	if err != nil {
		return InquiryBlockPage{}, err
	}
	rows, more := page.Cut(rows, limit)
	ids := make([]uuid.UUID, len(rows))
	for i, b := range rows {
		ids[i] = b.CompanyOrgID
	}
	cards, err := s.inquiryOrgs(ctx, ids)
	if err != nil {
		return InquiryBlockPage{}, err
	}
	out := InquiryBlockPage{Items: make([]InquiryBlockView, len(rows))}
	for i, b := range rows {
		out.Items[i] = InquiryBlockView{Company: cards.card(b.CompanyOrgID, orgs.KindCompany), CreatedAt: b.CreatedAt}
	}
	if more {
		last := rows[len(rows)-1]
		out.Next = &BlockKey{CreatedAt: last.CreatedAt, OrgID: last.CompanyOrgID}
	}
	return out, nil
}
