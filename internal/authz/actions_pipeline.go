// Action constants of the pipeline module (BE-286; 03 §5.26 doc patch): the
// company's own follow-up records of club and university events and of the
// clubs themselves (design sirket-takvim-takip-2026-12-21 §5.2). The
// calendar (pipeline.calendar.read) and the CSV export
// (pipeline.item.export) are BE-287's operations; the constants exist
// already so that 03 §5.26 is complete. TestActions_CountMatchesDesign and
// TestActions_MatchDesignDoc pin the content.

package authz

// HTTP actions of the pipeline module (03 §5.26), in table order.
const (
	PipelineCalendarRead Action = "pipeline.calendar.read"
	PipelineItemList     Action = "pipeline.item.list"
	PipelineItemRead     Action = "pipeline.item.read"
	PipelineItemCreate   Action = "pipeline.item.create"
	PipelineItemUpdate   Action = "pipeline.item.update"
	PipelineItemDelete   Action = "pipeline.item.delete"
	PipelineNoteCreate   Action = "pipeline.note.create"
	PipelineNoteDelete   Action = "pipeline.note.delete"
	PipelineItemExport   Action = "pipeline.item.export"
)

// pipelineActions lists the HTTP actions of pipeline in 03 §5.26 order.
var pipelineActions = []Action{
	PipelineCalendarRead,
	PipelineItemList,
	PipelineItemRead,
	PipelineItemCreate,
	PipelineItemUpdate,
	PipelineItemDelete,
	PipelineNoteCreate,
	PipelineNoteDelete,
	PipelineItemExport,
}
