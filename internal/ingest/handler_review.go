package ingest

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"koro/internal/authz"
	"koro/internal/platform/httpx"
	"koro/internal/platform/httpx/op"
)

// registerReview adds the decisions of the review queue (Q-82, BE-233).
func registerReview(api huma.API, h handler) {
	op.Register(api, "ingest", huma.Operation{
		OperationID: "adminApproveImportedEvent", Method: http.MethodPost,
		Path:    "/admin/ingest/imported-events/{imported_event_id}/approve",
		Summary: "Approve a collected event of the review queue",
		Description: "The event (pending_review, or rejected from the queue by a platform admin) becomes public " +
			"(imported). 409 ingest.invalid_state for any other status; 422 ingest.account_opted_out when the owner " +
			"of its account asked that it not be read.",
	}, op.Meta{Action: string(authz.IngestImportedEventModerate), Surface: op.SurfaceAdmin,
		Idempotency: op.IdempotencyOptional}, h.adminApprove)

	op.Register(api, "ingest", huma.Operation{
		OperationID: "adminRejectImportedEvent", Method: http.MethodPost,
		Path:    "/admin/ingest/imported-events/{imported_event_id}/reject",
		Summary: "Reject a collected event of the review queue",
		Description: "With a ready-made reason. The event (pending_review) is never public and a later sighting " +
			"keeps it rejected; adminApproveImportedEvent still publishes it. 409 ingest.invalid_state for any other status.",
	}, op.Meta{Action: string(authz.IngestImportedEventModerate), Surface: op.SurfaceAdmin,
		Idempotency: op.IdempotencyOptional}, h.adminReject)
}

func (h handler) adminApprove(ctx context.Context, in *ImportedEventPath) (*adminEventOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	v, err := h.svc.AdminApproveImportedEvent(ctx, a, httpx.ParseID(in.ImportedEventID))
	if err != nil {
		return nil, err
	}
	return &adminEventOutput{Body: toAdminEventDTO(v)}, nil
}

type adminRejectInput struct {
	ImportedEventPath
	Body struct {
		Reason string `json:"reason" enum:"not_an_event,incorrect,duplicate,wrong_club,spam,personal_data,other" doc:"not_an_event — news, a deadline, an announcement; incorrect — a wrong date, time or place; duplicate — listed already; wrong_club — not this club's event; spam — spam or a site that changed hands; personal_data — it names a person; other"`
	}
}

func (h handler) adminReject(ctx context.Context, in *adminRejectInput) (*adminEventOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	v, err := h.svc.AdminRejectImportedEvent(ctx, a, httpx.ParseID(in.ImportedEventID), RejectReason(in.Body.Reason))
	if err != nil {
		return nil, err
	}
	return &adminEventOutput{Body: toAdminEventDTO(v)}, nil
}
