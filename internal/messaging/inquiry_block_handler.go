package messaging

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"koro/internal/authz"
	"koro/internal/platform/httpx"
	"koro/internal/platform/httpx/op"
	"koro/internal/platform/page"
)

// registerInquiryBlocks adds the 3 operations of a host's blocks (BE-292).
func registerInquiryBlocks(api huma.API, h handler) {
	const path = "/orgs/{org_id}/club-inquiry-blocks"
	manage := op.Meta{Action: string(authz.MessagingClubInquiryBlockManage), Surface: op.SurfaceOrg}
	op.Register(api, "messaging", huma.Operation{
		OperationID: "blockClubInquiryCompany", Method: http.MethodPut, Path: path + "/{company_org_id}",
		DefaultStatus: http.StatusNoContent,
		Summary:       "Take no inquiry from a company",
		Description: "The club or university takes no new inquiry from the company; its waiting inquiries are declined and its " +
			"open correspondences end. The company is not told: it sees an ordinary decline or end, and a new inquiry is 409 " +
			"messaging.inquiry_not_taken, the answer of a recent decline too. Blocking twice changes nothing." + closedInquiries,
	}, manage, h.blockInquiryCompany)

	op.Register(api, "messaging", huma.Operation{
		OperationID: "unblockClubInquiryCompany", Method: http.MethodDelete, Path: path + "/{company_org_id}",
		DefaultStatus: http.StatusNoContent,
		Summary:       "Take inquiries from a company again",
		Description: "What the block declined or ended stays closed, and the 90 days after a decline go on. Removing a block " +
			"that does not exist changes nothing." + closedInquiries,
	}, manage, h.unblockInquiryCompany)

	op.Register(api, "messaging", huma.Operation{
		OperationID: "listClubInquiryBlocks", Method: http.MethodGet, Path: path,
		Summary: "List the companies the club or university takes no inquiry from", Description: "Newest first." + closedInquiries,
	}, op.Meta{Action: string(authz.MessagingClubInquiryBlockList), Surface: op.SurfaceOrg}, h.listInquiryBlocks)
}

type inquiryBlockInput struct {
	InquiryOrgPath
	CompanyOrgID string `path:"company_org_id" doc:"Company org ID (an unknown, malformed or non-company ID is 404)"`
}

func (h handler) blockInquiryCompany(ctx context.Context, in *inquiryBlockInput) (*struct{}, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	return nil, h.svc.BlockInquiryCompany(ctx, a, httpx.ParseID(in.OrgID), httpx.ParseID(in.CompanyOrgID))
}

func (h handler) unblockInquiryCompany(ctx context.Context, in *inquiryBlockInput) (*struct{}, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	return nil, h.svc.UnblockInquiryCompany(ctx, a, httpx.ParseID(in.OrgID), httpx.ParseID(in.CompanyOrgID))
}

type listInquiryBlocksInput struct {
	InquiryOrgPath
	page.Params
}

type listInquiryBlocksOutput struct{ Body ClubInquiryBlockList }

func (h handler) listInquiryBlocks(ctx context.Context, in *listInquiryBlocksInput) (*listInquiryBlocksOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	fp := page.Fingerprint("listClubInquiryBlocks", in.OrgID)
	after, err := afterBlock(in.Cursor, fp)
	if err != nil {
		return nil, err
	}
	p, err := h.svc.ListInquiryBlocks(ctx, a, httpx.ParseID(in.OrgID), after, in.Limit)
	if err != nil {
		return nil, err
	}
	out := &listInquiryBlocksOutput{Body: ClubInquiryBlockList{Items: make([]ClubInquiryBlockDTO, len(p.Items)),
		NextCursor: nextBlock(p.Next, fp)}}
	for i, b := range p.Items {
		out.Body.Items[i] = ToClubInquiryBlockDTO(b)
	}
	return out, nil
}
