package authz_test

import (
	"testing"

	"koro/internal/authz"
	"koro/internal/authz/authztest"
)

// TestIngestPolicy_InstagramConnectionIsTheClubAdmins (BE-226): reading,
// connecting and disconnecting a club's Instagram account are its club_admin's
// only: a member without the role and the platform's staff (platform_admin too)
// 403, everyone else 404. Meta's callbacks are anyone's to send (the signature
// decides), on their own resource alone.
func TestIngestPolicy_InstagramConnectionIsTheClubAdmins(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	res := authz.OrgResource(authztest.ID("club_a"), string(authz.OrgClub), "active")
	forbidden, notFound := authz.ErrForbidden, authz.ErrNotFound
	want := map[string]error{
		"club_admin": nil, "club_member": forbidden, "anonymous": forbidden,
		"moderator": forbidden, "support": forbidden, "dpo": forbidden, "platform_admin": forbidden,
		"finance_admin": forbidden, "talent_auditor": forbidden,
	}
	hook := authz.Resource{Type: authz.TypeInstagramWebhook}
	for _, p := range authztest.Personas() {
		w, ok := want[p.Name]
		if !ok {
			w = notFound
		}
		t.Run(p.Name, func(t *testing.T) {
			t.Parallel()
			for _, act := range []authz.Action{authz.IngestInstagramRead, authz.IngestInstagramConnect, authz.IngestInstagramDisconnect} {
				wantErr(t, authz.Can(ctx, p.Actor, act, res), w, false)
			}
			wantErr(t, authz.Can(ctx, p.Actor, authz.IngestInstagramWebhookReceive, hook), nil, false)
		})
	}
	p, _ := authztest.Get("company_admin")
	company := authz.OrgResource(authztest.ID("company_a"), string(authz.OrgCompany), "active")
	wantErr(t, authz.Can(ctx, p.Actor, authz.IngestInstagramConnect, company), forbidden, false)
	if err := authz.Can(ctx, authz.Anonymous(), authz.IngestInstagramWebhookReceive, res); err == nil {
		t.Error("the callback's action was granted on a club")
	}
}
