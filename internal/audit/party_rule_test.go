package audit_test

import (
	"context"
	"errors"
	"testing"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/authz/authztest"
)

// TestCanDecide (BE-229): the party rule's refusal, and no other, is written
// down as denied with the reason org_member, in the caller's context (no
// transaction of its own). A scoped record is scoped to the org the decider
// belongs to, whichever side of the record it is; an unscoped one stays so.
// A record that cannot be written fails the request.
func TestCanDecide(t *testing.T) {
	t.Parallel()
	buyer, seller := authztest.ID("company_a"), authztest.ID("club_a")
	fin, _ := authztest.Get("finance_admin")
	pad, _ := authztest.Get("platform_admin")
	stu, _ := authztest.Get("student")
	first := authztest.ID("finance_admin_2")
	refund := func(requester uuid.UUID) authz.Resource {
		return authz.Resource{Type: authz.TypeRefund, ID: authztest.ID("refund"), OrgID: &buyer, Attrs: map[string]string{
			authz.AttrStatus: "requested", authz.AttrRequestedBy: requester.String(), authz.AttrPartyOrgIDs: authz.PartyOrgIDs(seller)}}
	}
	act := authz.PaymentsRefundApprove
	id := authztest.ID("refund")
	scoped := audit.Event{OrgID: &buyer, ResourceType: authz.TypeRefund, ResourceID: &id, Metadata: map[string]any{"step": "x"}}
	unscoped := scoped
	unscoped.OrgID = nil
	cases := []struct {
		name   string
		a      authz.Actor
		r      authz.Resource
		denied audit.Event
		want   error
		org    *uuid.UUID // of the record
		logged bool
	}{
		{"allowed", fin.Actor, refund(first), scoped, nil, nil, false},
		{"the buyer's", authztest.Join(fin.Actor, "company_a", authz.MemberRecruiter), refund(first), scoped, authz.ErrForbidden, &buyer, true},
		{"the seller's", authztest.Join(fin.Actor, "club_a", authz.MemberMember), refund(first), scoped, authz.ErrForbidden, &seller, true},
		{"unscoped", authztest.Join(fin.Actor, "club_a", authz.MemberMember), refund(first), unscoped, authz.ErrForbidden, nil, true},
		{"another org's", authztest.Join(fin.Actor, "club_b", authz.MemberClubAdmin), refund(first), scoped, nil, nil, false},
		{"four eyes", fin.Actor, refund(fin.Actor.UserID), scoped, authz.ErrFourEyes, nil, false},
		{"no cell", authztest.Join(pad.Actor, "club_a", authz.MemberMember), refund(first), scoped, authz.ErrForbidden, nil, false},
		{"no staff", stu.Actor, refund(first), scoped, authz.ErrForbidden, nil, false},
	}
	for _, tc := range cases {
		l := &recordingLogger{}
		err := audit.CanDecide(t.Context(), l, tc.a, act, tc.r, tc.denied)
		if !errors.Is(err, tc.want) || tc.want == nil && err != nil {
			t.Errorf("%s: CanDecide = %v, want %v", tc.name, err, tc.want)
		}
		if (len(l.rows) == 1) != tc.logged || len(l.rows) > 1 {
			t.Errorf("%s: %d records, logged = %v", tc.name, len(l.rows), tc.logged)
			continue
		}
		if !tc.logged {
			continue
		}
		e := l.rows[0]
		if e.Action != string(act) || e.Outcome != audit.Denied || e.Reason != "org_member" || e.ActorUserID == nil ||
			*e.ActorUserID != tc.a.UserID || e.ResourceID == nil || *e.ResourceID != id || e.Metadata["step"] != "x" {
			t.Errorf("%s: record = %+v", tc.name, e)
		}
		if (e.OrgID == nil) != (tc.org == nil) || tc.org != nil && *e.OrgID != *tc.org {
			t.Errorf("%s: scoped to %v, want %v", tc.name, e.OrgID, tc.org)
		}
	}
	if *scoped.OrgID != buyer {
		t.Error("CanDecide changed the caller's event")
	}
	down := errors.New("audit is down")
	party := authztest.Join(fin.Actor, "club_a", authz.MemberMember)
	if err := audit.CanDecide(context.Background(), &recordingLogger{fail: down}, party, act, refund(first), scoped); !errors.Is(err, down) {
		t.Errorf("a refusal that cannot be recorded = %v, want the audit failure", err)
	}
}
