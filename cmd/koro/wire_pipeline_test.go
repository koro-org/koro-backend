package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"koro/internal/pipeline"
	"koro/internal/platform/clock"
	"koro/internal/platform/db"
	"koro/internal/platform/domainevent"
	"koro/internal/platform/httpx"
	"koro/internal/platform/obs"
	"koro/internal/platform/outbox"
	"koro/internal/platform/privacy"
)

// useMemStore installs the in-memory pipeline store used by service,
// wiring and authz matrix tests (05 §13.2). First owner: BE-286. Only
// tickets of the pipeline module edit this file (BE-001 R4). Rows use the
// real clock (the matrix fixtures put their own times).
func (w *pipelineWiring) useMemStore() {
	w.store = pipeline.NewMemStore(clock.Real().Now)
	w.tx = db.NopTx{}
}

// TestWire_PipelineProvidesServicePrivacyAndRoutes (BE-286): pipeline
// builds over events, orgs, directory, identity and audit; registers its
// KVKK provider and the sweeper of pipeline_item_closed and
// pipeline_item_stale; subscribes to Koro's own events and schedules the
// morning reminder (BE-288); and serves its eight
// operations on the org surface with their idempotency.
func TestWire_PipelineProvidesServicePrivacyAndRoutes(t *testing.T) {
	t.Parallel()
	c := newTestContainer(t)
	if err := c.build(); err != nil {
		t.Fatal(err)
	}
	if c.pipeline.svc == nil {
		t.Fatal("pipeline did not set its service")
	}
	if !slices.ContainsFunc(c.privacy, func(p privacy.Provider) bool { return p.Name() == "pipeline" }) {
		t.Fatal("pipeline privacy provider not registered")
	}
	if !slices.ContainsFunc(c.sweepers, func(s privacy.RetentionSweeper) bool {
		return slices.Equal(s.PolicyCodes(), []string{pipeline.PolicyItemClosed, pipeline.PolicyItemStale})
	}) {
		t.Fatal("pipeline_item_closed and pipeline_item_stale have no sweeper")
	}
	var jobs []string
	for _, j := range c.infra.jobs.Jobs() {
		if strings.HasPrefix(j.Name, "pipeline.") {
			jobs = append(jobs, j.Name+" "+j.Cron)
		}
	}
	if want := []string{pipeline.DueStepRemindersJobName + " 0 9 * * *"}; !slices.Equal(jobs, want) {
		t.Fatalf("pipeline jobs %v, want %v", jobs, want)
	}
	for topic, name := range map[string]string{
		domainevent.TopicOrderPlaced:          pipeline.LinkOrderPlacedTaskName,
		domainevent.TopicOrderCancelled:       pipeline.LinkOrderCancelledTaskName,
		domainevent.TopicOrderExpired:         pipeline.LinkOrderExpiredTaskName,
		domainevent.TopicEventCancelled:       pipeline.LinkEventCancelledTaskName,
		domainevent.TopicEventScheduleChanged: pipeline.LinkEventRescheduledTaskName,
		domainevent.TopicEventUpdated:         pipeline.RefreshEventTitleTaskName,
		domainevent.TopicMembershipEnded:      pipeline.ReleaseAssigneeTaskName,
		domainevent.TopicClubInquiryCreated:   pipeline.LinkInquirySentTaskName,
		domainevent.TopicClubInquiryAnswered:  pipeline.LinkInquiryAnsweredTaskName,
	} {
		if !slices.ContainsFunc(c.infra.subs.For(topic), func(s outbox.Subscription) bool { return s.Name == name }) {
			t.Fatalf("%s: subscription %s not registered", topic, name)
		}
	}

	app, err := httpx.New(httpx.Deps{Log: obs.Discard(), Actors: c.actors})
	if err != nil {
		t.Fatal(err)
	}
	c.registerRoutes(app.V1)
	paths := app.API.OpenAPI().Paths
	const items = "/api/v1/orgs/{org_id}/pipeline/items"
	for _, tc := range []struct{ method, path, id, idem string }{
		{"GET", items, "listPipelineItems", ""},
		{"POST", items, "createPipelineItem", "optional"},
		{"GET", items + "/{item_id}", "getPipelineItem", ""},
		{"PATCH", items + "/{item_id}", "updatePipelineItem", ""},
		{"DELETE", items + "/{item_id}", "deletePipelineItem", ""},
		{"GET", items + "/{item_id}/timeline", "listPipelineItemTimeline", ""},
		{"POST", items + "/{item_id}/notes", "addPipelineNote", "optional"},
		{"DELETE", items + "/{item_id}/notes/{note_id}", "deletePipelineNote", ""},
	} {
		p := paths[tc.path]
		if p == nil {
			t.Fatalf("%s: path not registered", tc.path)
		}
		reg := p.Get
		switch tc.method {
		case "POST":
			reg = p.Post
		case "PATCH":
			reg = p.Patch
		case "DELETE":
			reg = p.Delete
		}
		if reg == nil || reg.OperationID != tc.id {
			t.Fatalf("%s %s: operation %s not registered", tc.method, tc.path, tc.id)
		}
		if got := fmt.Sprint(reg.Extensions["x-koro-surface"]); got != "org" {
			t.Fatalf("%s: surface %s, want org", tc.id, got)
		}
		if got, _ := reg.Extensions["x-koro-idempotency"].(string); got != tc.idem {
			t.Fatalf("%s: idempotency %q, want %q", tc.id, got, tc.idem)
		}
	}
}
