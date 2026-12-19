package ingest_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/ingest"
	"koro/internal/platform/problem/problemtest"
)

// Only the detail GET may distinguish an explicit source cancellation,
// without returning the event, club, poster or source.
func TestSourceCancellation_DetailOnly(t *testing.T) {
	t.Parallel()
	e, uni, club := feedEnv(t)
	ctx, anon := t.Context(), authz.Anonymous()
	e.source(t, rssSource(uni, &club, lumaFeed))
	e.fetch.Set(lumaFeed, calendar(atolye))
	e.run(t)
	before := e.onlyEvent(t)
	p := calendar(atolye)
	p.Body = []byte(strings.Replace(string(p.Body), "BEGIN:VEVENT", "METHOD:CANCEL\nBEGIN:VEVENT", 1))
	e.next(t, lumaFeed, p)
	check := func(code string) {
		t.Helper()
		v, err := e.svc.GetImportedEvent(ctx, anon, before.ID)
		problemtest.WantProblem(t, err, 404, code)
		if !reflect.DeepEqual(v, ingest.EventView{}) {
			t.Fatal("the error returned event data")
		}
	}
	check("ingest.source_cancelled")
	problemtest.WantProblem(t, e.svc.RequestRemoval(ctx, anon, before.ID, ingest.RemovalCancelled), 404, "ingest.not_found")
	if listed, err := e.svc.ListImportedEvents(ctx, anon, ingest.EventQuery{}); err != nil || len(listed.Items) != 0 {
		t.Fatalf("public list = %d, %v", len(listed.Items), err)
	}
	counter, ok := e.svc.(interface {
		CountUpcomingEvents(context.Context, *uuid.UUID) (int, error)
	})
	if !ok {
		t.Fatal("missing upcoming event counter")
	}
	if n, err := counter.CountUpcomingEvents(ctx, &uni); err != nil || n != 0 {
		t.Fatalf("public count = %d, %v", n, err)
	}
	if d := ingest.AdminEventDTOForTest(ingest.EventView{Event: e.onlyEvent(t)}); d.HiddenReason != "source_withdrawn" {
		t.Fatalf("admin hidden reason = %q", d.HiddenReason)
	}
	e.clk.Set(before.ExpiresAt.Add(-time.Second))
	check("ingest.source_cancelled")
	e.clk.Set(before.ExpiresAt)
	check("ingest.not_found")
}

// A source cannot identify something that was never published. Later
// decisions supersede the cancellation, including a privacy change with
// no intervening publication.
func TestSourceCancellation_Visibility(t *testing.T) {
	t.Parallel()
	for _, tc := range []string{"never public", "private", "postponed", "moved", "admin", "deleted"} {
		t.Run(tc, func(t *testing.T) {
			t.Parallel()
			e, uni, club := feedEnv(t)
			ctx := t.Context()
			e.source(t, rssSource(uni, &club, lumaFeed))
			first := atolye
			if tc == "never public" {
				first += "\nSTATUS:TENTATIVE"
			}
			e.fetch.Set(lumaFeed, calendar(first))
			e.run(t)
			id := e.onlyEvent(t).ID
			e.next(t, lumaFeed, calendar(atolye+"\nSTATUS:CANCELLED"))
			if tc != "never public" {
				_, err := e.svc.GetImportedEvent(ctx, authz.Anonymous(), id)
				problemtest.WantProblem(t, err, 404, "ingest.source_cancelled")
			}
			switch tc {
			case "private":
				e.next(t, lumaFeed, calendar(atolye+"\nCLASS:PRIVATE"))
			case "postponed":
				e.next(t, lumaFeed, calendar(strings.Replace(atolye, "Robotik", "Ertelendi: Robotik", 1)))
			case "moved":
				e.next(t, lumaFeed, calendar(strings.ReplaceAll(atolye, "20261120", "20271120")))
			case "admin":
				if _, err := e.svc.AdminSetEventStatus(ctx, admin(t), id, ingest.StatusHidden); err != nil {
					t.Fatal(err)
				}
			case "deleted":
				if err := e.svc.AdminDeleteImportedEvent(ctx, admin(t), id); err != nil {
					t.Fatal(err)
				}
			}
			_, err := e.svc.GetImportedEvent(ctx, authz.Anonymous(), id)
			problemtest.WantProblem(t, err, 404, "ingest.not_found")
		})
	}
}
