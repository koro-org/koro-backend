package messaging_test

import (
	"context"
	"errors"
	"testing"
	"uuid"

	"koro/internal/authz"
	"koro/internal/authz/authztest"
	"koro/internal/messaging"
	"koro/internal/orgs"
	"koro/internal/platform/problem"
)

// companyReads are the company path's reads that answer about a student,
// by name, for request and conversation.
func (e *env) companyReads(ctx context.Context, a authz.Actor, request, conversation uuid.UUID) map[string]error {
	p := e.asCompany()
	_, sent := e.svc.ListSent(ctx, a, e.companyA, messaging.ListQuery{})
	_, one := e.svc.GetSent(ctx, a, e.companyA, request)
	_, list := e.svc.ListConversations(ctx, a, p, messaging.ConversationListQuery{})
	_, conv := e.svc.GetConversation(ctx, a, p, conversation)
	_, msgs := e.svc.ListMessages(ctx, a, p, conversation, nil, 0)
	_, live := e.svc.OpenLive(ctx, a, p)
	return map[string]error{"list requests": sent, "request": one, "list conversations": list, "conversation": conv,
		"messages": msgs, "live signal": live}
}

// TestSuspendedCompany_ReadsNoStudent (BE-245, Q-107): a suspended company
// reads neither its contact requests nor its conversations (403
// orgs.org_suspended, also for a request or conversation that does not
// exist); its path still decides first (404 for another company's member,
// 403 forbidden for staff). Nothing is lost: the student reads everything
// meanwhile, cannot write (the company could not answer), and the
// reactivated company finds its requests and messages as they were.
func TestSuspendedCompany_ReadsNoStudent(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	req, conv := e.accepted(t, "student")
	rid, cid := req.Request.ID, conv.Conversation.ID
	e.say(t, "student", asStudent, cid, "Merhaba, yaz için uygunum.")

	e.orgs.status(e.companyA, orgs.StatusSuspended)
	for _, c := range []struct {
		who      string
		rid, cid uuid.UUID
		want     error
		whose    string
	}{
		{"company_member", rid, cid, orgs.ErrOrgSuspended, "its own records"},
		{"company_admin", rid, cid, orgs.ErrOrgSuspended, "its own records"},
		{"company_member", uuid.NewV7(), uuid.NewV7(), orgs.ErrOrgSuspended, "unknown records"},
		{"company_admin", uuid.NewV7(), uuid.NewV7(), orgs.ErrOrgSuspended, "unknown records"},
		{"other_company_member", rid, cid, problem.ErrNotFound, "another company's records"},
		{"platform_admin", rid, cid, authz.ErrForbidden, "a company's records"},
	} {
		for what, err := range e.companyReads(ctx, actor(t, c.who), c.rid, c.cid) {
			if !errors.Is(err, c.want) {
				t.Errorf("%s, %s: %s = %v, want %v", c.who, c.whose, what, err, c.want)
			}
		}
	}

	// The member's own markers answer nothing about the student: they stay.
	if err := e.svc.MarkRead(ctx, actor(t, "company_member"), e.asCompany(), cid, nil); err != nil {
		t.Errorf("mark read: %v", err)
	}
	// The student's side is as before.
	if v, err := e.svc.GetMine(ctx, actor(t, "student"), rid); err != nil || v.Company.ID != e.companyA {
		t.Errorf("the student's request = %+v, %v", v, err)
	}
	if p, err := e.svc.ListMessages(ctx, actor(t, "student"), asStudent, cid, nil, 0); err != nil || len(p.Items) != 1 {
		t.Errorf("the student's messages = %+v, %v", p.Items, err)
	}
	if v, err := e.svc.GetConversation(ctx, actor(t, "student"), asStudent, cid); err != nil || v.CanSend {
		t.Errorf("the student's conversation = %+v, %v; want it readable, not writable", v, err)
	}

	e.orgs.status(e.companyA, orgs.StatusActive)
	for what, err := range e.companyReads(ctx, actor(t, "company_member"), rid, cid) {
		if err != nil {
			t.Errorf("reactivated: %s %v", what, err)
		}
	}
	p, err := e.svc.ListMessages(ctx, actor(t, "company_member"), e.asCompany(), cid, nil, 0)
	if err != nil || len(p.Items) != 1 || p.Items[0].SenderUserID != authztest.ID("student") {
		t.Fatalf("messages after the reactivation = %+v, %v", p.Items, err)
	}
}
