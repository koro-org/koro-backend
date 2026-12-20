package authz

import "uuid"

// Resource types of the pipeline module beyond 03 §3.5 (Policy.Types).
const (
	// TypePipelineItem is a company's follow-up record (pipeline_items,
	// BE-286): OrgID = the company (the path's org; the row's own once it is
	// read, 06 H-38), OwnerUserID = created_by (uuid.Nil when unknown: the
	// surface before a row is read, or a creator erased), Attrs stage
	// ("" on the surface). The calendar and the export pass the surface.
	TypePipelineItem = "pipeline_item"
	// TypePipelineNote is a note of a record (pipeline_notes): OrgID = the
	// company, OwnerUserID = author_user_id (uuid.Nil once erased). No
	// Attrs.
	TypePipelineNote = "pipeline_note"

	// AttrPipelineStage is the stage of a pipeline_item (interested,
	// contacted, negotiating, won, lost; "" on the surface).
	AttrPipelineStage = "stage"
)

// pipelinePolicy is the policy of the pipeline module (03 §5.26; BE-286,
// design sirket-takvim-takip-2026-12-21 §5.2). Only tickets of the pipeline
// module edit this file (BE-001 R5).
//
//	pipeline.calendar.read                 cmm S, cma S (BE-287's operation)
//	pipeline.item.list, .read              cmm S, cma S
//	pipeline.item.create                   cmm S·kP1, cma S·kP1 (kP1 is the service's: I/O)
//	pipeline.item.update                   cmm S, cma S
//	pipeline.item.delete                   cmm O (a record it opened), cma S
//	pipeline.note.create                   cmm S, cma S
//	pipeline.note.delete                   cmm O (a note it wrote), cma S
//	pipeline.item.export                   cmm S, cma S (BE-287's operation)
//
// A follow-up record is the company's internal commercial record (§3.3):
// only its recruiter (cmm) and its company_admin/owner (cma, k-mfa) act on
// it. The company path is the org management surface (03 §3.6, §7.6): other
// members of the path's org (a club's members on a club's path) and every
// platform role see it and get 403; everyone else, the counterpart club's
// admin included, gets 404, so a club never learns that a company follows
// it. No platform role holds a cell, not even break-glass (K11: the only
// way in is a data subject request through the KVKK provider); with no
// staff path there is nothing for the party rule (asMember) to drop.
//
// kP1 (the service's, 03 §3.3): the company is not closed (404) nor
// suspended (403 orgs.org_suspended; pending_review may prepare its
// records), the event is one the caller may read (events.event.read: 404)
// and is neither a draft nor cancelled (422), the counterpart is an active
// club or university (422). A suspended company reads its records but
// writes none (03 §2.3), the service's too.
//
// Resources (06 H-27): pipeline_item with OwnerUserID = created_by and
// Attrs stage; pipeline_note with OwnerUserID = author_user_id. The O cells
// of delete are RoleSelf for the recruiter of the record's company only.
func pipelinePolicy() Policy {
	return Policy{
		Types: map[string][]string{TypePipelineItem: {AttrPipelineStage}, TypePipelineNote: nil},
		Visible: func(a Actor, act Action, r Resource) bool {
			switch act {
			case PipelineNoteDelete:
				return r.Type == TypePipelineNote && r.OrgID != nil && OrgSurfaceVisible(a, r.OrgID)
			case PipelineCalendarRead, PipelineItemList, PipelineItemRead, PipelineItemCreate, PipelineItemUpdate,
				PipelineItemDelete, PipelineNoteCreate, PipelineItemExport:
				return r.Type == TypePipelineItem && r.OrgID != nil && OrgSurfaceVisible(a, r.OrgID)
			}
			return false
		},
		Grants: func(a Actor, act Action, r Resource) []Grant {
			if r.OrgID == nil {
				return nil
			}
			switch act {
			case PipelineItemDelete, PipelineNoteDelete:
				return pipelineGrants(a, *r.OrgID, true)
			case PipelineCalendarRead, PipelineItemList, PipelineItemRead, PipelineItemCreate, PipelineItemUpdate,
				PipelineNoteCreate, PipelineItemExport:
				return pipelineGrants(a, *r.OrgID, false)
			}
			return nil
		},
	}
}

// pipelineGrants are the company roles of orgID: the recruiter S (own: O,
// its own records and notes only) and the company_admin/owner S.
func pipelineGrants(a Actor, orgID uuid.UUID, own bool) []Grant {
	var gs []Grant
	if a.HasOrgRole(orgID, MemberRecruiter) {
		if own {
			gs = append(gs, Grant{Role: RoleSelf})
		} else {
			gs = append(gs, Grant{Role: RoleCompanyMember})
		}
	}
	if a.HasOrgRole(orgID, MemberCompanyAdmin, MemberCompanyOwner) {
		gs = append(gs, Grant{Role: RoleCompanyAdmin})
	}
	return gs
}
