package ingest

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"koro/internal/authz"
	"koro/internal/platform/httpx/op"
	"koro/internal/platform/page"
)

// registerOptOuts adds the accounts that asked not to be read (BE-221, BE-225,
// BE-253; optouts.go).
func registerOptOuts(api huma.API, h handler) {
	op.Register(api, "ingest", huma.Operation{
		OperationID: "adminOptOutSocialAccount", Method: http.MethodPost, Path: "/admin/ingest/social-optouts",
		Summary: "Stop reading a social account for good",
		Description: "The owner of a social account, a YouTube channel, a Luma calendar or a Meetup group asked that " +
			"it not be read (R-006 §4.8): the opt-out holds until adminWithdrawSocialOptOut takes it back, the " +
			"account's sources pause (optout), their public or waiting events are hidden (removal_request) and the " +
			"posters copied from the account are deleted, also from an event another source lists, which stays. " +
			"A post the account shares with another one is not read on that one's page either, and what was read from " +
			"it there goes the same way (events_hidden counts it; sources_paused does not: that source runs on). " +
			"A name that cannot be an account of the platform is 422 on body.handle (YouTube: the channel ID, not the " +
			"@name). A Luma calendar read by its ID and by its page's name needs both. " +
			"The request's contact details are not stored here.",
	}, op.Meta{Action: string(authz.IngestSourceUpdate), Surface: op.SurfaceAdmin,
		Idempotency: op.IdempotencyOptional}, h.adminOptOut)

	op.Register(api, "ingest", huma.Operation{
		OperationID: "adminListSocialOptOuts", Method: http.MethodGet, Path: "/admin/ingest/social-optouts",
		Summary: "List the accounts that asked not to be read",
		Description: "The newest first. sources is how many collection sources the opt-out holds: 0 for an account " +
			"that was never a source, or whose name was mistyped.",
	}, op.Meta{Action: string(authz.IngestSourceList), Surface: op.SurfaceAdmin}, h.adminListOptOuts)

	op.Register(api, "ingest", huma.Operation{
		OperationID: "adminWithdrawSocialOptOut", Method: http.MethodPost, Path: "/admin/ingest/social-optouts/withdraw",
		Summary: "Take back an opt-out",
		Description: "It was mistyped, or the owner wants the account read again: the entry is deleted. Nothing is " +
			"published or read by itself: the account's sources stay paused (now admin) until " +
			"adminUpdateIngestSource enables them, its hidden events stay hidden until " +
			"adminSetImportedEventStatus restores them. 404 when the account is not on the list.",
	}, op.Meta{Action: string(authz.IngestSourceUpdate), Surface: op.SurfaceAdmin,
		Idempotency: op.IdempotencyOptional}, h.adminWithdrawOptOut)
}

type adminOptOutInput struct {
	Body struct {
		Platform string `json:"platform" enum:"instagram,x,facebook,tiktok,linkedin,youtube,luma,meetup"`
		Handle   string `json:"handle" minLength:"1" maxLength:"65" doc:"The account name, with or without @. youtube: the channel ID (UC…); luma: the calendar ID (cal-…) or a page's name; meetup: the group's name in its address"`
	}
}

type optOutOutput struct{ Body SocialOptOutDTO }

func (h handler) adminOptOut(ctx context.Context, in *adminOptOutInput) (*optOutOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	r, err := h.svc.AdminOptOutSocialAccount(ctx, a, OptOutInput{Platform: Platform(in.Body.Platform), Handle: in.Body.Handle})
	if err != nil {
		return nil, err
	}
	return &optOutOutput{Body: SocialOptOutDTO{Platform: string(r.Platform), Handle: r.Handle, Created: r.Created,
		SourcesPaused: r.SourcesPaused, EventsHidden: r.EventsHidden}}, nil
}

// sortOptOut is the cursor sort key of the opt-out list.
const sortOptOut = "created_at_desc"

type adminListOptOutsInput struct {
	page.Params
	Platform string `query:"platform" enum:"instagram,x,facebook,tiktok,linkedin,youtube,luma,meetup"`
}

type optOutListOutput struct{ Body SocialOptOutList }

func (h handler) adminListOptOuts(ctx context.Context, in *adminListOptOutsInput) (*optOutListOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	fp := page.Fingerprint("adminListSocialOptOuts", in.Platform)
	q := OptOutQuery{Filter: OptOutFilter{Platform: Platform(in.Platform)}, Limit: in.Limit}
	c, err := page.Decode(in.Cursor, sortOptOut, fp, 3)
	if err != nil {
		return nil, err
	}
	if c != nil {
		at, err := c.Time(0)
		if err != nil {
			return nil, err
		}
		q.After = &OptOutAfter{CreatedAt: at, Platform: Platform(c.Vals[1]), Handle: c.Vals[2]}
	}
	p, err := h.svc.AdminListOptOuts(ctx, a, q)
	if err != nil {
		return nil, err
	}
	out := &optOutListOutput{Body: SocialOptOutList{Items: make([]SocialOptOutItemDTO, len(p.Items))}}
	for i, o := range p.Items {
		out.Body.Items[i] = SocialOptOutItemDTO{Platform: string(o.OptOut.Platform), Handle: o.OptOut.Handle,
			CreatedAt: o.OptOut.CreatedAt, Sources: o.Sources}
	}
	if n := p.Next; n != nil {
		out.Body.NextCursor = page.Next(sortOptOut, fp, page.TimeVal(n.CreatedAt), string(n.Platform), n.Handle)
	}
	return out, nil
}

type adminWithdrawOptOutInput struct {
	Body struct {
		Platform string `json:"platform" enum:"instagram,x,facebook,tiktok,linkedin,youtube,luma,meetup"`
		Handle   string `json:"handle" minLength:"1" maxLength:"65" doc:"The name as adminListSocialOptOuts shows it"`
		Reason   string `json:"reason" enum:"mistyped,owner_returned" doc:"mistyped — the wrong account was recorded; owner_returned — the owner wants the account read again"`
	}
}

type optOutWithdrawalOutput struct{ Body SocialOptOutWithdrawalDTO }

func (h handler) adminWithdrawOptOut(ctx context.Context, in *adminWithdrawOptOutInput) (*optOutWithdrawalOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	r, err := h.svc.AdminWithdrawOptOut(ctx, a, WithdrawInput{Platform: Platform(in.Body.Platform), Handle: in.Body.Handle,
		Reason: WithdrawReason(in.Body.Reason)})
	if err != nil {
		return nil, err
	}
	return &optOutWithdrawalOutput{Body: SocialOptOutWithdrawalDTO{Platform: string(r.Platform), Handle: r.Handle,
		SourcesPaused: r.SourcesPaused}}, nil
}
