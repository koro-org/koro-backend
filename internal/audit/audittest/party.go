package audittest

import (
	"context"
	"errors"
	"maps"
	"testing"

	"koro/internal/audit"
	"koro/internal/authz"
)

// RefusesParty runs a staff decision as a, who belongs to an org the decided
// record names, and fails unless the party rule refuses it (BE-229): 403
// forbidden, and one more denied record of act, as want has it (resource
// type and ID, org, metadata) with the reason org_member and a as the actor.
// call hands over no usable re-authentication proof where the operation
// takes one: a party is refused before it is asked for.
func RefusesParty(t *testing.T, rec *Recorder, act authz.Action, a authz.Actor, want audit.Event,
	call func(ctx context.Context, a authz.Actor) error) {
	t.Helper()
	before := len(rec.All())
	if err := call(authz.WithActor(t.Context(), a), a); !errors.Is(err, authz.ErrForbidden) {
		t.Fatalf("%s by a party = %v, want 403 forbidden", act, err)
	}
	all := rec.All()
	if len(all) != before+1 {
		t.Fatalf("%s by a party wrote %d records, want the denied one: %+v", act, len(all)-before, all[before:])
	}
	got := all[before]
	same := func(x, y any) bool { return x == y }
	id := func(e audit.Event) [2]string {
		var out [2]string
		if e.OrgID != nil {
			out[0] = e.OrgID.String()
		}
		if e.ResourceID != nil {
			out[1] = e.ResourceID.String()
		}
		return out
	}
	if got.Action != string(act) || got.Outcome != audit.Denied || got.Reason != audit.ReasonOrgMember ||
		got.ActorUserID == nil || *got.ActorUserID != a.UserID || got.ResourceType != want.ResourceType || id(got) != id(want) ||
		!maps.EqualFunc(got.Metadata, want.Metadata, same) {
		t.Fatalf("%s: denied record = %+v (org, resource %v), want %+v (%v)", act, got, id(got), want, id(want))
	}
}
