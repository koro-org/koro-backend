package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"uuid"

	"koro/internal/authz/authztest"
	"koro/internal/messaging"
	"koro/internal/platform/clock"
	"koro/internal/platform/db"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/httpx"
	"koro/internal/platform/obs"
	"koro/internal/platform/privacy"
	"koro/internal/platform/problem"
)

// useMemStore installs the in-memory messaging stores used by service,
// wiring and authz matrix tests (05 §13.2). First owner: BE-056.
// Only tickets of the messaging module edit this file (BE-001 R4).
// created_at and updated_at use the real clock (matrix fixtures put their
// own rows).
func (w *messagingWiring) useMemStore() {
	w.store = messaging.NewMemStore(clock.Real().Now)
	w.tx = db.NopTx{}
}

// TestWire_MessagingProvidesServiceTasksAndPrivacy (BE-056): messaging
// builds over discovery's pseudonyms and hook, students, entitlements,
// orgs, feed and audit; registers its KVKK provider and the
// contact_request_closed sweeper, the expiry job of 01 §7 and the two
// notice subscriptions of 01 §6.2, and its 10 operations with their
// surfaces, rate class and idempotency; the conversations' (BE-162) and
// the club inquiries' (BE-289) are pinned next to them.
func TestWire_MessagingProvidesServiceTasksAndPrivacy(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	if c.messaging.svc == nil {
		t.Fatal("messaging did not set its service")
	}
	if !slices.ContainsFunc(c.privacy, func(p privacy.Provider) bool { return p.Name() == "messaging" }) {
		t.Fatal("messaging privacy provider not registered")
	}
	claimed := false
	for _, s := range c.sweepers {
		claimed = claimed || slices.Equal(s.PolicyCodes(), []string{messaging.PolicyContactRequestClosed,
			messaging.PolicyConversationClosed, messaging.PolicyClubInquiryClosed})
	}
	if !claimed {
		t.Fatal("contact_request_closed, conversation_closed and club_inquiry_closed have no sweeper")
	}
	var jobs []string
	for _, j := range c.infra.jobs.Jobs() {
		if j.Name == messaging.ExpireJobName || j.Name == messaging.ExpireInquiriesJobName {
			jobs = append(jobs, j.Name+" "+j.Cron+" "+j.Queue)
		}
	}
	if want := []string{"messaging.expire_requests 40 * * * * default", "messaging.expire_club_inquiries 45 * * * * default"}; !slices.Equal(jobs, want) {
		t.Fatalf("messaging jobs %q, want %q (01 §7)", jobs, want)
	}
	subs := map[string]string{}
	for _, s := range c.infra.subs.All() {
		subs[s.Name] = s.Topic
	}
	if subs[messaging.NotifyReceivedTaskName] != domainevent.TopicContactRequestCreated ||
		subs[messaging.NotifyClosedTaskName] != domainevent.TopicContactRequestClosed ||
		subs[messaging.NotifyMessageTaskName] != domainevent.TopicConversationMessageSent ||
		subs[messaging.NotifyInquiryReceivedTaskName] != domainevent.TopicClubInquiryCreated ||
		subs[messaging.NotifyInquiryAnsweredTaskName] != domainevent.TopicClubInquiryAnswered ||
		subs[messaging.NotifyInquiryMessageTaskName] != domainevent.TopicClubInquiryMessageSent {
		t.Fatalf("messaging subscriptions %v", subs)
	}

	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: c.actors})
	if err != nil {
		t.Fatal(err)
	}
	c.registerRoutes(app.V1)
	paths := app.API.OpenAPI().Paths
	for _, tc := range []struct{ method, path, id, surface string }{
		{"POST", "/api/v1/orgs/{org_id}/contact-requests", "createContactRequest", "org"},
		{"GET", "/api/v1/orgs/{org_id}/contact-requests", "listSentContactRequests", "org"},
		{"GET", "/api/v1/orgs/{org_id}/contact-requests/{request_id}", "getSentContactRequest", "org"},
		{"POST", "/api/v1/orgs/{org_id}/contact-requests/{request_id}/withdraw", "withdrawContactRequest", "org"},
		{"GET", "/api/v1/me/contact-requests", "listMyContactRequests", "self"},
		{"GET", "/api/v1/me/contact-requests/{request_id}", "getMyContactRequest", "self"},
		{"POST", "/api/v1/me/contact-requests/{request_id}/respond", "respondMyContactRequest", "self"},
		{"PUT", "/api/v1/me/company-blocks/{org_id}", "blockCompany", "self"},
		{"DELETE", "/api/v1/me/company-blocks/{org_id}", "unblockCompany", "self"},
		{"GET", "/api/v1/me/company-blocks", "listMyCompanyBlocks", "self"},
		// BE-162: the conversations, on both paths.
		{"GET", "/api/v1/orgs/{org_id}/conversations", "listOrgConversations", "org"},
		{"GET", "/api/v1/orgs/{org_id}/conversations/{conversation_id}", "getOrgConversation", "org"},
		{"GET", "/api/v1/orgs/{org_id}/conversations/{conversation_id}/messages", "listOrgConversationMessages", "org"},
		{"POST", "/api/v1/orgs/{org_id}/conversations/{conversation_id}/messages", "sendOrgConversationMessage", "org"},
		{"POST", "/api/v1/orgs/{org_id}/conversations/{conversation_id}/read", "markOrgConversationRead", "org"},
		{"POST", "/api/v1/orgs/{org_id}/conversations/{conversation_id}/close", "closeOrgConversation", "org"},
		{"PUT", "/api/v1/orgs/{org_id}/conversations/{conversation_id}/mute", "muteOrgConversation", "org"},
		{"DELETE", "/api/v1/orgs/{org_id}/conversations/{conversation_id}/mute", "unmuteOrgConversation", "org"},
		{"GET", "/api/v1/me/conversations", "listMyConversations", "self"},
		{"GET", "/api/v1/me/conversations/{conversation_id}", "getMyConversation", "self"},
		{"GET", "/api/v1/me/conversations/{conversation_id}/messages", "listMyConversationMessages", "self"},
		{"POST", "/api/v1/me/conversations/{conversation_id}/messages", "sendMyConversationMessage", "self"},
		{"POST", "/api/v1/me/conversations/{conversation_id}/read", "markMyConversationRead", "self"},
		{"POST", "/api/v1/me/conversations/{conversation_id}/close", "closeMyConversation", "self"},
		{"PUT", "/api/v1/me/conversations/{conversation_id}/mute", "muteMyConversation", "self"},
		{"DELETE", "/api/v1/me/conversations/{conversation_id}/mute", "unmuteMyConversation", "self"},
		// BE-162b: the message reports.
		{"POST", "/api/v1/orgs/{org_id}/conversations/{conversation_id}/messages/{message_id}/report", "reportOrgConversationMessage", "org"},
		{"POST", "/api/v1/me/conversations/{conversation_id}/messages/{message_id}/report", "reportMyConversationMessage", "self"},
		{"GET", "/api/v1/admin/reports/{report_id}/messages", "adminGetReportedMessages", "admin"},
		// BE-289: the inquiries of companies to clubs and universities.
		{"GET", "/api/v1/orgs/{org_id}/club-inquiry-status", "getClubInquiryStatus", "org"},
		{"POST", "/api/v1/orgs/{org_id}/club-inquiries", "createClubInquiry", "org"},
		{"GET", "/api/v1/orgs/{org_id}/club-inquiries", "listSentClubInquiries", "org"},
		{"GET", "/api/v1/orgs/{org_id}/club-inquiries/{inquiry_id}", "getSentClubInquiry", "org"},
		{"POST", "/api/v1/orgs/{org_id}/club-inquiries/{inquiry_id}/messages", "sendClubInquiryMessage", "org"},
		{"POST", "/api/v1/orgs/{org_id}/club-inquiries/{inquiry_id}/withdraw", "withdrawClubInquiry", "org"},
		{"GET", "/api/v1/orgs/{org_id}/received-inquiries", "listReceivedClubInquiries", "org"},
		{"GET", "/api/v1/orgs/{org_id}/received-inquiries/{inquiry_id}", "getReceivedClubInquiry", "org"},
		{"POST", "/api/v1/orgs/{org_id}/received-inquiries/{inquiry_id}/respond", "respondClubInquiry", "org"},
		{"POST", "/api/v1/orgs/{org_id}/received-inquiries/{inquiry_id}/messages", "sendReceivedClubInquiryMessage", "org"},
		// BE-292: their counts, ends, reports and a host's blocks.
		{"GET", "/api/v1/orgs/{org_id}/club-inquiry-counts", "getClubInquiryCounts", "org"},
		{"POST", "/api/v1/orgs/{org_id}/club-inquiries/{inquiry_id}/end", "endClubInquiry", "org"},
		{"POST", "/api/v1/orgs/{org_id}/received-inquiries/{inquiry_id}/end", "endReceivedClubInquiry", "org"},
		{"POST", "/api/v1/orgs/{org_id}/club-inquiries/{inquiry_id}/report", "reportClubInquiry", "org"},
		{"POST", "/api/v1/orgs/{org_id}/received-inquiries/{inquiry_id}/report", "reportReceivedClubInquiry", "org"},
		{"GET", "/api/v1/admin/reports/{report_id}/club-inquiry", "adminGetReportedInquiry", "admin"},
		{"GET", "/api/v1/orgs/{org_id}/club-inquiry-blocks", "listClubInquiryBlocks", "org"},
		{"PUT", "/api/v1/orgs/{org_id}/club-inquiry-blocks/{company_org_id}", "blockClubInquiryCompany", "org"},
		{"DELETE", "/api/v1/orgs/{org_id}/club-inquiry-blocks/{company_org_id}", "unblockClubInquiryCompany", "org"},
	} {
		p := paths[tc.path]
		if p == nil {
			t.Fatalf("%s: path not registered", tc.path)
		}
		op := p.Get
		switch tc.method {
		case "POST":
			op = p.Post
		case "PUT":
			op = p.Put
		case "DELETE":
			op = p.Delete
		}
		if op == nil || op.OperationID != tc.id {
			t.Fatalf("%s %s: operation %s not registered", tc.method, tc.path, tc.id)
		}
		if got := fmt.Sprint(op.Extensions["x-koro-surface"]); got != tc.surface {
			t.Fatalf("%s: surface %s, want %s", tc.id, got, tc.surface)
		}
	}
	create := paths["/api/v1/orgs/{org_id}/contact-requests"].Post
	if rl := fmt.Sprint(create.Extensions["x-koro-rate-limit"]); rl != "contact_request" {
		t.Fatalf("createContactRequest rate class = %s, want contact_request (04 §1.9)", rl)
	}
	if idem := fmt.Sprint(create.Extensions["x-koro-idempotency"]); idem != "required" {
		t.Fatalf("createContactRequest idempotency = %s, want required (04 §1.8)", idem)
	}
	for _, path := range []string{"/api/v1/orgs/{org_id}/conversations/{conversation_id}/messages",
		"/api/v1/me/conversations/{conversation_id}/messages", "/api/v1/orgs/{org_id}/club-inquiries/{inquiry_id}/messages",
		"/api/v1/orgs/{org_id}/received-inquiries/{inquiry_id}/messages"} {
		if rl := fmt.Sprint(paths[path].Post.Extensions["x-koro-rate-limit"]); rl != "message_send" {
			t.Fatalf("%s rate class = %s, want message_send (BE-162)", path, rl)
		}
	}
}

// TestWire_MessagingLiveAndReports (BE-162b): the conversations' two
// WebSockets are gin routes on the events hub (outside OpenAPI; an
// anonymous handshake is 401 problem+json, a malformed org of the company
// route too), and the moderators' read takes the break_glass rate class.
func TestWire_MessagingLiveAndReports(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	if c.events.hub == nil {
		t.Fatal("no realtime hub")
	}
	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: c.actors})
	if err != nil {
		t.Fatal(err)
	}
	c.registerRoutes(app.V1)
	paths := app.API.OpenAPI().Paths
	for _, p := range []string{"/api/v1/me/conversations/live", "/api/v1/orgs/{org_id}/conversations/live"} {
		if _, ok := paths[p]; ok {
			t.Fatalf("the WebSocket %s must stay out of OpenAPI", p)
		}
	}
	for _, path := range []string{"/api/v1/me/conversations/live", "/api/v1/orgs/" + uuid.NewV7().String() + "/conversations/live"} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/problem+json") {
			t.Fatalf("anonymous handshake %s: %d %s", path, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
	for _, p := range []string{"/api/v1/admin/reports/{report_id}/messages", "/api/v1/admin/reports/{report_id}/club-inquiry"} {
		read := paths[p].Get
		if rl := fmt.Sprint(read.Extensions["x-koro-rate-limit"]); rl != "break_glass" {
			t.Fatalf("%s rate class = %s, want break_glass", read.OperationID, rl)
		}
	}
}

// TestWire_FeedMessageParties (BE-183): the feed asks messaging, built after
// it, at call time; no messaging is 503, never a report without its sides.
func TestWire_FeedMessageParties(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	got, err := feedMessageParties{c: c}.PartiesOfMessageReports(t.Context(), []uuid.UUID{uuid.NewV7()})
	if err != nil || len(got) != 0 {
		t.Fatalf("parties = %+v, %v", got, err)
	}
	if _, err := (feedMessageParties{c: &container{}}).PartiesOfMessageReports(t.Context(), nil); !errors.Is(err, problem.ErrUnavailable) {
		t.Fatalf("without messaging = %v", err)
	}
}

// TestWire_ClubInquiriesClosedByDefault (BE-289):
// MESSAGING_CLUB_INQUIRIES_ENABLED is false unless set, and then the
// inquiries are unknown to the rest of Koro; set, messaging builds with
// events and directory and knows them.
func TestWire_ClubInquiriesClosedByDefault(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{false, true} {
		c := newTestContainer(t)
		if c.infra.cfg.Messaging.ClubInquiriesEnabled {
			t.Fatal("the club inquiries are open by default; MESSAGING_CLUB_INQUIRIES_ENABLED must default to false")
		}
		c.infra.cfg.Messaging.ClubInquiriesEnabled = on
		if err := c.build(); err != nil {
			t.Fatal(err)
		}
		admin, ok := authztest.Get("company_admin")
		if !ok {
			t.Fatal("no company_admin")
		}
		got, err := c.messaging.svc.InquiriesEnabled(t.Context(), admin.Actor, authztest.ID("company_a"))
		if err != nil || got != on {
			t.Fatalf("enabled = %v, %v; want %v", got, err, on)
		}
	}
}
