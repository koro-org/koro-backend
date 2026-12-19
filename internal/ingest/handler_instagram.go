package ingest

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"koro/internal/authz"
	"koro/internal/platform/httpx"
	"koro/internal/platform/httpx/op"
)

// maxInstagramCallback bounds the body of Meta's callbacks (one signed_request).
const maxInstagramCallback = 16 << 10

// registerInstagram adds the clubs' Instagram connections (BE-226;
// instagram.go).
func registerInstagram(api huma.API, h handler) {
	op.Register(api, "ingest", huma.Operation{
		OperationID: "getClubInstagramConnection", Method: http.MethodGet, Path: "/orgs/{org_id}/instagram-connection",
		Summary: "Get the club's Instagram connection",
		Description: "How the connection of the club's own Instagram account stands. status none: not connected (offer " +
			"it when available is true); connected: its posts are read through Instagram's API with the club's consent, " +
			"and their events are listed like every collected event; broken: the connection ended without the club's " +
			"doing (ended_reason), connect again. reading false on a connected account: the posts are not being read " +
			"now (the collection is off in this environment, or a platform admin or the club's suspension holds it).",
	}, op.Meta{Action: string(authz.IngestInstagramRead), Surface: op.SurfaceOrg}, h.getInstagram)

	op.Register(api, "ingest", huma.Operation{
		OperationID: "startClubInstagramConnection", Method: http.MethodPost, Path: "/orgs/{org_id}/instagram-connection/authorize",
		Summary: "Start connecting the club's Instagram account",
		Description: "Send the browser to authorize_url: the account's owner signs in on Instagram and allows Koro to " +
			"read the account's posts (instagram_business_basic; a business or creator account). Instagram sends the " +
			"browser back to the web's connection page with code and state, or with error when the owner declined; " +
			"pass them to completeClubInstagramConnection in the same session, for the same club, before expires_at. " +
			"503 ingest.instagram_off where accounts cannot be connected. An Idempotency-Key is ignored: every call " +
			"is an attempt of its own.",
	}, op.Meta{Action: string(authz.IngestInstagramConnect), Surface: op.SurfaceOrg,
		Idempotency: op.IdempotencyOptional}, h.startInstagram)

	op.Register(api, "ingest", huma.Operation{
		OperationID: "completeClubInstagramConnection", Method: http.MethodPost, Path: "/orgs/{org_id}/instagram-connection",
		Summary: "Connect the club's Instagram account",
		Description: "code and state as Instagram sent them back. The state works once, for ten minutes, for the " +
			"session, the user and the club it was given to; anything else is 422 ingest.instagram_state_invalid (start " +
			"again). 422 ingest.instagram_code_refused or ingest.instagram_permission_missing: Instagram did not confirm, " +
			"or the owner did not allow the posts to be read. 409 ingest.instagram_connected_elsewhere: the account is " +
			"another club's; 409 ingest.instagram_other_account: the club is connected to another account, disconnect " +
			"that one first. 422 ingest.account_opted_out: the account's owner asked Koro not to read it. Connecting the " +
			"same account again renews the consent. While it is connected, the account's public page is not read.",
	}, op.Meta{Action: string(authz.IngestInstagramConnect), Surface: op.SurfaceOrg,
		Idempotency: op.IdempotencyOptional}, h.completeInstagram)

	op.Register(api, "ingest", huma.Operation{
		OperationID: "disconnectClubInstagram", Method: http.MethodDelete, Path: "/orgs/{org_id}/instagram-connection",
		Summary: "Disconnect the club's Instagram account",
		Description: "Koro deletes its access at once and reads the account no more, its public page neither. The events " +
			"already listed stay (the club declines them one by one). access_revoked false: Instagram did not take the " +
			"access back by itself; tell the owner to remove Koro in Instagram's own settings (apps and websites). " +
			"Also clears a broken connection. 404 when there is none.",
	}, op.Meta{Action: string(authz.IngestInstagramDisconnect), Surface: op.SurfaceOrg}, h.disconnectInstagram)

	const signed = "Meta calls it (an application/x-www-form-urlencoded body with signed_request); the signature with the " +
		"Instagram app's secret is the identity: cookies and bearer tokens are ignored, 401 " +
		"ingest.instagram_signature_invalid without it, or when it was signed more than a day ago. The answer does not say whether the account is known. 404 " +
		"where accounts cannot be connected."
	op.Register(api, "ingest", huma.Operation{
		OperationID: "receiveInstagramDeauthorization", Method: http.MethodPost, Path: "/webhooks/instagram/deauthorize",
		Summary: "Receive Meta's notice that an account's owner removed Koro", DefaultStatus: http.StatusOK,
		Description:  "The account's connection ends and Koro's access is deleted. " + signed,
		MaxBodyBytes: maxInstagramCallback, SkipValidateBody: true,
	}, op.Meta{Action: string(authz.IngestInstagramWebhookReceive), Surface: op.SurfaceWebhook, RateLimit: op.RateWebhook,
		Idempotency: op.IdempotencyOptional}, h.instagramDeauthorized)

	op.Register(api, "ingest", huma.Operation{
		OperationID: "receiveInstagramDataDeletion", Method: http.MethodPost, Path: "/webhooks/instagram/data-deletion",
		Summary: "Receive Meta's data deletion request for an account", DefaultStatus: http.StatusOK,
		Description: "The connection, the collected events read through it, their posters and the processed posts are " +
			"deleted, as a rule before the answer, which is the receipt Meta shows the owner; a deletion that fails is " +
			"stored and tried again every hour. The account's public page is not read either until the club connects it " +
			"again. " + signed,
		MaxBodyBytes: maxInstagramCallback, SkipValidateBody: true,
	}, op.Meta{Action: string(authz.IngestInstagramWebhookReceive), Surface: op.SurfaceWebhook, RateLimit: op.RateWebhook,
		Idempotency: op.IdempotencyOptional}, h.instagramDataDeletion)
}

// InstagramConnectionDTO is a club's Instagram connection. It never carries a
// token or an account ID.
type InstagramConnectionDTO struct {
	Available   bool       `json:"available" doc:"Accounts can be connected in this environment"`
	Status      string     `json:"status" enum:"none,connected,broken"`
	Username    string     `json:"username,omitempty" doc:"The account's name, without @"`
	ConnectedAt *time.Time `json:"connected_at,omitempty"`
	Reading     bool       `json:"reading" doc:"The account's posts are being read"`
	LastReadAt  *time.Time `json:"last_read_at,omitempty" doc:"The last complete reading of its posts"`
	EndedAt     *time.Time `json:"ended_at,omitempty" doc:"status broken"`
	EndedReason string     `json:"ended_reason,omitempty" enum:"deauthorized,refused,expired,claimed,idle,moved" doc:"status broken. deauthorized: the account's owner removed Koro in Instagram; refused: Instagram no longer accepts the access (a password change, a closed account); expired: the access could not be renewed in time; claimed: the club's profile went to a new admin; idle: the account was not read for two weeks (a platform admin had stopped it, the club was suspended, or the collection did not run here); moved: the account's owner connected it to another club, and the events collected from it for this one were deleted"`
}

// InstagramAuthorizationDTO is a started connect attempt.
type InstagramAuthorizationDTO struct {
	AuthorizeURL string    `json:"authorize_url" doc:"Open it in the same browser; do not store or share it"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// InstagramDisconnectionDTO is the answer of disconnectClubInstagram.
type InstagramDisconnectionDTO struct {
	AccessRevoked bool `json:"access_revoked" doc:"Instagram took the access back; false: the owner removes Koro in Instagram's settings"`
}

// InstagramDataDeletionDTO is the receipt in the form Meta asks for.
type InstagramDataDeletionDTO struct {
	URL              string `json:"url" doc:"The web page that explains the request, with the code"`
	ConfirmationCode string `json:"confirmation_code"`
}

func toInstagramDTO(v InstagramView) InstagramConnectionDTO {
	out := InstagramConnectionDTO{Available: v.Available, Status: string(v.State), Username: v.Username, Reading: v.Reading,
		LastReadAt: v.LastReadAt, EndedAt: v.EndedAt, EndedReason: string(v.EndedReason)}
	if !v.ConnectedAt.IsZero() {
		out.ConnectedAt = &v.ConnectedAt
	}
	return out
}

type instagramInput struct{ OrgPath }

type instagramOutput struct{ Body InstagramConnectionDTO }

func (h handler) getInstagram(ctx context.Context, in *instagramInput) (*instagramOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	v, err := h.svc.GetInstagram(ctx, a, httpx.ParseID(in.OrgID))
	if err != nil {
		return nil, err
	}
	return &instagramOutput{Body: toInstagramDTO(v)}, nil
}

type instagramAuthorizationOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         InstagramAuthorizationDTO
}

func (h handler) startInstagram(ctx context.Context, in *instagramInput) (*instagramAuthorizationOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	r, err := h.svc.StartInstagram(ctx, a, httpx.ParseID(in.OrgID))
	if err != nil {
		return nil, err
	}
	return &instagramAuthorizationOutput{CacheControl: "no-store", Body: InstagramAuthorizationDTO(r)}, nil
}

type completeInstagramInput struct {
	OrgPath
	Body struct {
		Code  string `json:"code" minLength:"1" maxLength:"2048" doc:"The code query parameter Instagram sent the browser back with"`
		State string `json:"state" minLength:"1" maxLength:"100" doc:"The state query parameter beside it"`
	}
}

func (h handler) completeInstagram(ctx context.Context, in *completeInstagramInput) (*instagramOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	v, err := h.svc.ConnectInstagram(ctx, a, httpx.ParseID(in.OrgID), in.Body.Code, in.Body.State)
	if err != nil {
		return nil, err
	}
	return &instagramOutput{Body: toInstagramDTO(v)}, nil
}

type instagramDisconnectionOutput struct{ Body InstagramDisconnectionDTO }

func (h handler) disconnectInstagram(ctx context.Context, in *instagramInput) (*instagramDisconnectionOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	revoked, err := h.svc.DisconnectInstagram(ctx, a, httpx.ParseID(in.OrgID))
	if err != nil {
		return nil, err
	}
	return &instagramDisconnectionOutput{Body: InstagramDisconnectionDTO{AccessRevoked: revoked}}, nil
}

type instagramCallbackInput struct {
	RawBody []byte `contentType:"application/x-www-form-urlencoded"`
}

// signedRequest reads the one field of Meta's callbacks; "" is no signature.
func signedRequest(body []byte) string {
	q, err := url.ParseQuery(string(body))
	if err != nil {
		return ""
	}
	return q.Get("signed_request")
}

func (h handler) instagramDeauthorized(ctx context.Context, in *instagramCallbackInput) (*struct{}, error) {
	return nil, h.svc.InstagramDeauthorized(ctx, signedRequest(in.RawBody))
}

type instagramDataDeletionOutput struct{ Body InstagramDataDeletionDTO }

func (h handler) instagramDataDeletion(ctx context.Context, in *instagramCallbackInput) (*instagramDataDeletionOutput, error) {
	r, err := h.svc.InstagramDataDeletion(ctx, signedRequest(in.RawBody))
	if err != nil {
		return nil, err
	}
	return &instagramDataDeletionOutput{Body: InstagramDataDeletionDTO{URL: r.StatusURL, ConfirmationCode: r.Code}}, nil
}
