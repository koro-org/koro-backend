package pipeline

import "koro/internal/platform/problem"

// Errors of the pipeline module (design §5.1). The org status rules of 03
// §2.3 reuse orgs.ErrOrgSuspended, an event the caller may not read is the
// events module's own 404, If-Match is problem.ErrPreconditionRequired /
// ErrPreconditionFailed (428/412): a code is registered once (06 H-52).
var (
	// ErrNotFound: another company's record or note (IDOR), an unknown one,
	// a closed company's surface for a write.
	ErrNotFound = problem.ErrNotFound
	// ErrItemExists: the company already follows the event, or the club or
	// university without an event (pipeline_items_event_uq, _host_uq). The
	// record is found with listPipelineItems?event_id= or ?host_org_id=.
	ErrItemExists = problem.New(problem.Conflict, "pipeline.item_exists",
		"The company already follows this event or organization")
	// ErrEventNotTrackable: the event is a draft or cancelled, or its
	// organiser is no club or university.
	ErrEventNotTrackable = problem.New(problem.Invalid, "pipeline.event_not_trackable",
		"This event cannot be followed")
	// ErrHostNotTrackable: the counterpart is not an active club or
	// university (an unknown org included).
	ErrHostNotTrackable = problem.New(problem.Invalid, "pipeline.host_not_trackable",
		"This organization cannot be followed")
	// ErrAssigneeNotMember: the assignee is not an active panel member
	// (recruiter, company_admin, company_owner) of the company.
	ErrAssigneeNotMember = problem.New(problem.Invalid, "pipeline.assignee_not_member",
		"The assignee is not an active member of the company")
	// ErrLostReasonStage: a lost reason on a record that is not (or does
	// not become) lost.
	ErrLostReasonStage = problem.New(problem.Invalid, "pipeline.lost_reason_stage",
		"A lost reason needs the lost stage")
	// ErrExportTooLarge: the filter of exportPipelineItems matches more than
	// MaxExportRows records (BE-287); the caller narrows it.
	ErrExportTooLarge = problem.New(problem.Invalid, "pipeline.export_too_large",
		"Too many records to export; narrow the filter")
	// ErrEmptyPatch: updatePipelineItem without a field.
	ErrEmptyPatch = problem.New(problem.Invalid, "pipeline.empty_patch", "Nothing to update")
)
