package ingest

import (
	"context"
	"net/http"
	"strings"
	"time"
	"uuid"

	"github.com/danielgtaylor/huma/v2"

	"koro/internal/authz"
	"koro/internal/platform/httpx"
	"koro/internal/platform/httpx/op"
	"koro/internal/platform/page"
	"koro/internal/platform/problem"
)

// The admin's collection numbers over HTTP (BE-231; 04 §2.25 doc patch in
// the ticket): adminListIngestRuns and adminGetIngestSummary.

// registerStats adds the BE-231 operations (called by Register).
func registerStats(api huma.API, h handler) {
	op.Register(api, "ingest", huma.Operation{
		OperationID: "adminListIngestRuns", Method: http.MethodGet, Path: "/admin/ingest/runs",
		Summary: "List the runs of every collection source",
		Description: "Newest first, with the source's label and host. outcome takes one or more outcomes " +
			"(comma separated); from/to bound started_at.",
	}, op.Meta{Action: string(authz.IngestSourceRead), Surface: op.SurfaceAdmin}, h.adminListRuns)

	op.Register(api, "ingest", huma.Operation{
		OperationID: "adminGetIngestSummary", Method: http.MethodGet, Path: "/admin/ingest/summary",
		Summary: "Get the collection at a glance",
		Description: "The sources by health, the collected events waiting for a review, the last run, and the " +
			"month's (Europe/Istanbul) spend of the paid providers against the monthly cap with the month's calls. " +
			"Amounts are micro-USD integers (1 USD = 1 000 000).",
	}, op.Meta{Action: string(authz.IngestSourceList), Surface: op.SurfaceAdmin}, h.adminSummary)
}

// IngestRunSourceDTO names the source of a run.
type IngestRunSourceDTO struct {
	ID           uuid.UUID  `json:"id"`
	Label        string     `json:"label"`
	Host         string     `json:"host"`
	Kind         string     `json:"kind" enum:"club_list,events,social"`
	UniversityID uuid.UUID  `json:"university_id"`
	ClubID       *uuid.UUID `json:"club_id,omitempty"`
}

// AdminIngestRunDTO is a run of any source.
type AdminIngestRunDTO struct {
	IngestRunDTO
	Source IngestRunSourceDTO `json:"source"`
}

// AdminIngestRunList is a page of runs, newest first.
type AdminIngestRunList struct {
	Items      []AdminIngestRunDTO `json:"items"`
	NextCursor string              `json:"next_cursor,omitempty"`
}

// IngestSourceHealthDTO counts the sources by health.
type IngestSourceHealthDTO struct {
	Total   int `json:"total"`
	Healthy int `json:"healthy" doc:"Enabled, no failure, yields"`
	Silent  int `json:"silent" doc:"Enabled, no failure, but INGEST_ZERO_YIELD_ALARM empty runs in a row"`
	Failing int `json:"failing" doc:"Enabled, its last run failed"`
	Paused  int `json:"paused" doc:"Disabled"`
}

// IngestMonthDTO is the month's use of the paid providers.
type IngestMonthDTO struct {
	Start          time.Time `json:"start" doc:"The first instant of the month (Europe/Istanbul)"`
	SpendUSDMicros int64     `json:"spend_usd_micros" doc:"The month's cost of the paid providers (micro-USD)"`
	CapUSDMicros   int64     `json:"cap_usd_micros" doc:"The monthly cap (micro-USD)"`
	Calls          int       `json:"calls" doc:"The month's calls of the paid providers (language model, Apify)"`
}

// IngestSummaryDTO is the collection at a glance.
type IngestSummaryDTO struct {
	Sources       IngestSourceHealthDTO `json:"sources"`
	PendingReview int                   `json:"pending_review" doc:"Collected events waiting for a platform admin"`
	LastRunAt     *time.Time            `json:"last_run_at,omitempty" doc:"The start of the latest run of any source"`
	Month         IngestMonthDTO        `json:"month"`
}

// sortStartedDesc is the run list's cursor sort key.
const sortStartedDesc = "started_at_desc"

type adminListRunsInput struct {
	page.Params
	Outcome      string `query:"outcome" doc:"One or more outcomes, comma separated (ok, unchanged, not_modified, robots_denied, blocked, http_error, fetch_error, parse_error, extract_error, unsupported)"`
	SourceID     string `query:"source_id" format:"uuid"`
	UniversityID string `query:"university_id" format:"uuid"`
	From         string `query:"from" format:"date-time" doc:"Started at or after"`
	To           string `query:"to" format:"date-time" doc:"Started before"`
}

type runListOutput struct{ Body AdminIngestRunList }

func (in *adminListRunsInput) query(fp string) (RunQuery, error) {
	var f RunFilter
	var err error
	if in.Outcome != "" {
		for o := range strings.SplitSeq(in.Outcome, ",") {
			f.Outcomes = append(f.Outcomes, Outcome(strings.TrimSpace(o)))
		}
	}
	if f.SourceID, err = httpx.OptID("query.source_id", in.SourceID); err != nil {
		return RunQuery{}, err
	}
	if f.UniversityID, err = httpx.OptID("query.university_id", in.UniversityID); err != nil {
		return RunQuery{}, err
	}
	if f.From, err = optTime("query.from", in.From); err != nil {
		return RunQuery{}, err
	}
	if f.To, err = optTime("query.to", in.To); err != nil {
		return RunQuery{}, err
	}
	q := RunQuery{Filter: f, Limit: in.Limit}
	c, err := page.Decode(in.Cursor, sortStartedDesc, fp, 2)
	if err != nil || c == nil {
		return q, err
	}
	t, err := c.Time(0)
	if err != nil {
		return RunQuery{}, err
	}
	id, err := c.UUID(1)
	if err != nil {
		return RunQuery{}, err
	}
	q.After = &RunAfter{StartedAt: t, ID: id}
	return q, nil
}

func (h handler) adminListRuns(ctx context.Context, in *adminListRunsInput) (*runListOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	fp := page.Fingerprint("adminListIngestRuns", in.Outcome, in.SourceID, in.UniversityID, in.From, in.To)
	q, err := in.query(fp)
	if err != nil {
		return nil, err
	}
	p, err := h.svc.AdminListRuns(ctx, a, q)
	if err != nil {
		return nil, err
	}
	out := &runListOutput{Body: AdminIngestRunList{Items: make([]AdminIngestRunDTO, len(p.Items))}}
	for i, it := range p.Items {
		out.Body.Items[i] = AdminIngestRunDTO{IngestRunDTO: toRunDTO(it.Run), Source: IngestRunSourceDTO{
			ID: it.Source.ID, Label: it.Source.Label, Host: it.Source.Host, Kind: string(it.Source.Kind),
			UniversityID: it.Source.UniversityID, ClubID: it.Source.ClubOrgID,
		}}
	}
	if p.Next != nil {
		out.Body.NextCursor = page.Next(sortStartedDesc, fp, page.TimeVal(p.Next.StartedAt), page.UUIDVal(p.Next.ID))
	}
	return out, nil
}

type summaryOutput struct{ Body IngestSummaryDTO }

func (h handler) adminSummary(ctx context.Context, _ *struct{}) (*summaryOutput, error) {
	a, err := authz.ActorFrom(ctx)
	if err != nil {
		return nil, err
	}
	s, err := h.svc.AdminSummary(ctx, a)
	if err != nil {
		return nil, err
	}
	return &summaryOutput{Body: IngestSummaryDTO{
		Sources: IngestSourceHealthDTO{Total: s.Sources.Total(), Healthy: s.Sources.Healthy, Silent: s.Sources.Silent,
			Failing: s.Sources.Failing, Paused: s.Sources.Paused},
		PendingReview: s.PendingReview, LastRunAt: s.LastRunAt,
		Month: IngestMonthDTO{Start: s.MonthStart, SpendUSDMicros: s.MonthSpend, CapUSDMicros: s.MonthlyCap,
			Calls: s.MonthCalls},
	}}, nil
}

// withStats completes a source's DTO with its stats (BE-231).
func withStats(d IngestSourceDTO, st SourceStats) IngestSourceDTO {
	d.Health, d.LastRunAt, d.MonthCalls = string(st.Health), st.LastRunAt, st.MonthCalls
	return d
}

// healthQuery checks the health filter of adminListIngestSources.
func healthQuery(s string) (SourceHealth, error) {
	h := SourceHealth(s)
	if s != "" && !h.Valid() {
		return "", problem.Field("query.health", "unknown health")
	}
	return h, nil
}
