package pipeline

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/platform/civil"
	"koro/internal/platform/clock"
	"koro/internal/platform/problem"
	"koro/internal/platform/textx"
)

// The CSV export (exportPipelineItems; BE-287, design §3.2-7, §7-9): the
// records of a list filter as a spreadsheet file that replaces the
// company's Excel. Excel-TR friendly: UTF-8 with a byte order mark, ";"
// between cells, CRLF line ends; every cell is text and formula injection
// is neutralised (textx.SafeCell). Personal data is kept to the minimum:
// no note text ever, no e-mail address; the assignee and the creator are
// company employees shown as "Ayşe K.". At most MaxExportRows records: a
// filter that matches more is 422 pipeline.export_too_large (the caller
// narrows it), never a cut file. The export is audited with its row count
// and filters (design §7-7).

// MaxExportRows bounds an export (design §3.2-7).
const MaxExportRows = 2000

// utf8BOM starts the file: spreadsheets then read it as UTF-8.
const utf8BOM = "\uFEFF"

// ExportFile is the answer of exportPipelineItems.
type ExportFile struct {
	Name string // koro-izlenenler-YYYY-MM-DD.csv (today, Europe/Istanbul)
	Rows int
	Body []byte
}

// exportHeader is the header row (Turkish: the file is the company's own
// spreadsheet).
var exportHeader = []string{
	"Etkinlik", "Etkinlik tarihi", "Etkinlik durumu", "Kulüp / Üniversite", "Tür", "Üniversite", "Aşama",
	"Vazgeçme nedeni", "Sorumlu", "Sonraki adım", "Sonraki adım tarihi", "Gecikmiş", "Son hareket", "Oluşturan",
	"Oluşturulma", "Kayıt no",
}

var stageLabels = map[Stage]string{
	StageInterested: "İlgileniliyor", StageContacted: "Talep iletildi", StageNegotiating: "Görüşülüyor",
	StageWon: "Anlaşıldı", StageLost: "Vazgeçildi",
}

var lostLabels = map[LostReason]string{
	LostBudget: "Bütçe", LostTiming: "Zamanlama", LostNoResponse: "Yanıt yok", LostClubDeclined: "Kulüp kabul etmedi",
	LostAudienceMismatch: "Kitle uygun değil", LostOther: "Diğer",
}

var eventStatusLabels = map[string]string{
	"published": "Yayında", "cancelled": "İptal edildi", "completed": "Tamamlandı",
}

var hostKindLabels = map[HostKind]string{HostClub: "Kulüp", HostUniversity: "Üniversite"}

// Export implements Service.
func (s *service) Export(ctx context.Context, a authz.Actor, orgID uuid.UUID, q ListQuery) (ExportFile, error) {
	if err := authz.Can(ctx, a, authz.PipelineItemExport, surface(orgID)); err != nil {
		return ExportFile{}, err
	}
	if err := s.company(ctx, orgID, false); err != nil {
		return ExportFile{}, err
	}
	f, err := s.filter(a, q)
	if err != nil {
		return ExportFile{}, err
	}
	sort := q.Sort
	if sort == "" {
		sort = SortLastActivity
	}
	if !sort.Valid() {
		return ExportFile{}, problem.Field("query.sort", "must be last_activity, next_step_on or event_starts_at")
	}
	rows, err := s.items().ListItems(ctx, orgID, ItemQuery{ItemFilter: f, Sort: sort, Limit: MaxExportRows + 1})
	if err != nil {
		return ExportFile{}, err
	}
	if len(rows) > MaxExportRows {
		return ExportFile{}, ErrExportTooLarge
	}
	views, err := s.views(ctx, a, rows, false)
	if err != nil {
		return ExportFile{}, err
	}
	body, err := writeExport(views)
	if err != nil {
		return ExportFile{}, err
	}
	meta := map[string]any{"rows": len(views), "sort": string(sort), "stages": len(q.Stages), "assignee": assigneeCode(q),
		"host_org_id": q.HostOrgID != nil, "event_id": q.EventID != nil, "due": string(q.Due)}
	org := orgID
	ev := audit.Event{Action: string(authz.PipelineItemExport), Outcome: audit.Success, ActorOrgID: &org, OrgID: &org,
		ResourceType: auditItemResource, Metadata: meta}.By(a)
	if err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error { return s.d.Audit.Log(ctx, ev) }); err != nil {
		return ExportFile{}, err
	}
	return ExportFile{Name: "koro-izlenenler-" + s.today().String() + ".csv", Rows: len(views), Body: body}, nil
}

// assigneeCode is the assignee filter of q as an audit code.
func assigneeCode(q ListQuery) string {
	switch {
	case q.AssigneeMe:
		return "me"
	case q.AssigneeNone:
		return "none"
	case q.AssigneeID != nil:
		return "member"
	}
	return ""
}

// writeExport renders the views as the CSV file.
func writeExport(views []ItemView) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(utf8BOM)
	w := csv.NewWriter(&buf)
	w.Comma, w.UseCRLF = ';', true
	if err := w.Write(exportHeader); err != nil {
		return nil, fmt.Errorf("pipeline: export csv: %w", err)
	}
	for _, v := range views {
		row := exportRow(v)
		for i := range row {
			row[i] = textx.SafeCell(row[i])
		}
		if err := w.Write(row); err != nil {
			return nil, fmt.Errorf("pipeline: export csv: %w", err)
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, fmt.Errorf("pipeline: export csv: %w", err)
	}
	return buf.Bytes(), nil
}

// exportRow is one record's cells, in exportHeader order.
func exportRow(v ItemView) []string {
	it := v.Item
	var title, starts, status string
	if e := v.Event; e != nil {
		title, starts = e.Title, exportTime(e.StartsAt)
		switch {
		case e.Deleted:
			status = "Silindi"
		case e.Live:
			status = eventStatusLabels[e.Status]
		}
	}
	var uni string
	if v.Host.University != nil {
		uni = v.Host.University.Name
	}
	var lost string
	if it.LostReason != nil {
		lost = lostLabels[*it.LostReason]
	}
	overdue := "Hayır"
	if v.Overdue {
		overdue = "Evet"
	}
	return []string{
		title, starts, status, v.Host.Name, hostKindLabels[v.Host.Kind], uni, stageLabels[it.Stage], lost, personName(v.Assignee),
		deref(it.NextStep), exportDay(it.NextStepOn), overdue, exportTime(&it.LastActivityAt), personName(v.CreatedBy),
		exportTime(&it.CreatedAt), it.ID.String(),
	}
}

func personName(p *Person) string {
	if p == nil {
		return ""
	}
	return p.DisplayName
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// exportTime is a time as Excel-TR reads it: "15.01.2027 18:00" in
// Europe/Istanbul ("" for none).
func exportTime(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.In(clock.Istanbul()).Format("02.01.2006 15:04")
}

// exportDay is a day as Excel-TR reads it: "23.12.2026".
func exportDay(d *civil.Date) string {
	if d == nil {
		return ""
	}
	return fmt.Sprintf("%02d.%02d.%04d", d.Day, int(d.Month), d.Year)
}

// DueSteps implements Reminders: the open records of the company whose
// next step falls today or before and that are the caller's or nobody's
// (design §5.1 stats pipeline_due), gated by pipeline.item.list.
func (s *service) DueSteps(ctx context.Context, a authz.Actor, orgID uuid.UUID) (int, error) {
	if err := authz.Can(ctx, a, authz.PipelineItemList, surface(orgID)); err != nil {
		return 0, err
	}
	if err := s.company(ctx, orgID, false); err != nil {
		return 0, err
	}
	today := s.today()
	counts, err := s.items().CountItemsByStage(ctx, orgID, ItemFilter{
		Assignee: &AssigneeFilter{UserID: a.UserID, OrNone: true}, DueBy: &today,
	})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, c := range counts {
		n += c
	}
	return n, nil
}
