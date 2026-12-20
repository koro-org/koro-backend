package pipeline

import (
	"context"
	"fmt"
	"time"
	"uuid"

	"koro/internal/platform/privacy"
)

// privacyRetainedReason explains the records a user opened or held: they
// are the company's commercial record (design §4.6), kept until their own
// retention with the user's references cleared.
const privacyRetainedReason = "pipeline_items a user opened or was assigned to are the company's follow-up record " +
	"(design sirket-takvim-takip §4.6); the user's references (created_by, assignee_user_id, the history's actor and " +
	"assignment references) are cleared and the record is deleted with its retention (pipeline_item_closed: 24 months " +
	"after its closing; pipeline_item_stale: 24 months after its last activity)"

// privacyProvider is the KVKK provider of pipeline (01 §3.3; design §4.6,
// K10): the export holds the notes the user wrote, a summary of the records
// they opened or hold and their own history rows; the erasure deletes the
// notes they wrote (each leaves a note_deleted line by Koro: the company
// sees that a note went, never its text) and clears the user from every
// record and history row. The records stay: they are the company's.
type privacyProvider struct{ s *service }

var _ privacy.Provider = privacyProvider{}

// Name implements privacy.Provider.
func (privacyProvider) Name() string { return "pipeline" }

// Export implements privacy.Provider. The records carry their codes and
// IDs and the next step the user's company set (company employees' work
// data); the counterpart is named by its ID only.
func (p privacyProvider) Export(ctx context.Context, userID uuid.UUID) (privacy.ExportSection, error) {
	st := p.s.d.Store
	out := privacy.ExportSection{Module: "pipeline", Items: []map[string]any{}}
	items, err := st.ItemsOf(ctx, userID)
	if err != nil {
		return privacy.ExportSection{}, err
	}
	for _, it := range items {
		item := map[string]any{
			"record": "pipeline_item", "id": it.ID.String(), "company_org_id": it.OrgID.String(),
			"host_org_id": it.HostOrgID.String(), "stage": string(it.Stage),
			"created_by_you":  it.CreatedBy != nil && *it.CreatedBy == userID,
			"assigned_to_you": it.AssigneeUserID != nil && *it.AssigneeUserID == userID,
			"created_at":      it.CreatedAt.UTC().Format(time.RFC3339), "last_activity_at": it.LastActivityAt.UTC().Format(time.RFC3339),
		}
		if it.EventID != nil {
			item["event_id"] = it.EventID.String()
		}
		if it.NextStep != nil {
			item["next_step"] = *it.NextStep
		}
		if it.NextStepOn != nil {
			item["next_step_on"] = it.NextStepOn.String()
		}
		out.Items = append(out.Items, item)
	}
	notes, err := st.NotesBy(ctx, userID)
	if err != nil {
		return privacy.ExportSection{}, err
	}
	for _, n := range notes {
		item := map[string]any{
			"record": "pipeline_note", "id": n.ID.String(), "item_id": n.ItemID.String(), "company_org_id": n.OrgID.String(),
			"kind": string(n.Kind), "body": n.Body, "created_at": n.CreatedAt.UTC().Format(time.RFC3339),
		}
		if n.OccurredOn != nil {
			item["occurred_on"] = n.OccurredOn.String()
		}
		out.Items = append(out.Items, item)
	}
	acts, err := st.ActivitiesBy(ctx, userID)
	if err != nil {
		return privacy.ExportSection{}, err
	}
	for _, a := range acts {
		item := map[string]any{
			"record": "pipeline_activity", "id": a.ID.String(), "item_id": a.ItemID.String(), "company_org_id": a.OrgID.String(),
			"kind": string(a.Kind), "created_at": a.CreatedAt.UTC().Format(time.RFC3339),
		}
		if a.FromValue != nil {
			item["from"] = *a.FromValue
		}
		if a.ToValue != nil {
			item["to"] = *a.ToValue
		}
		out.Items = append(out.Items, item)
	}
	return out, nil
}

// Erase implements privacy.Provider. Idempotent: a second run finds no
// note and no reference.
func (p privacyProvider) Erase(ctx context.Context, userID uuid.UUID) (privacy.EraseResult, error) {
	res := privacy.EraseResult{Module: "pipeline"}
	st := p.s.d.Store
	err := p.s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		notes, err := st.NotesBy(ctx, userID)
		if err != nil {
			return err
		}
		for _, n := range notes {
			it, err := st.GetItem(ctx, n.OrgID, n.ItemID)
			if err != nil {
				return fmt.Errorf("pipeline: erase note: %w", err)
			}
			if err := p.s.removeNote(ctx, it, n, nil); err != nil {
				return fmt.Errorf("pipeline: erase note: %w", err)
			}
		}
		kept, err := st.ItemsOf(ctx, userID)
		if err != nil {
			return err
		}
		cleared, err := st.ClearUser(ctx, userID)
		if err != nil {
			return fmt.Errorf("pipeline: erase references: %w", err)
		}
		res.Deleted, res.Anonymized, res.Retained = len(notes), cleared, len(kept)
		return nil
	})
	if err != nil {
		return privacy.EraseResult{}, err
	}
	if res.Retained > 0 {
		res.RetainedReason = privacyRetainedReason
	}
	return res, nil
}
