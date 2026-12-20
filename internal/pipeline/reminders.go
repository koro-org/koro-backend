package pipeline

import (
	"context"
	"errors"
	"log/slog"
	"time"
	"uuid"

	"koro/internal/orgs"
	"koro/internal/platform/queue"
)

// The morning reminder (BE-288, design §3.2-6, K13): at 09:00
// Europe/Istanbul every member of a company's panel with open records
// assigned to them whose next step falls today or before gets one in-app
// notice ("today's follow-up steps"; in-app texts are fixed, so the count
// is the home page's pipeline_due, BE-287). Unassigned steps reach nobody
// here: Reminders counts them on every member's home page. A closed or
// suspended company, and a member who left the panel, get nothing. The
// dedupe key (company, member, day) sends it once a day.

// dueBatch is one page of (company, member) pairs.
const dueBatch = 500

// Jobs returns the scheduled jobs of pipeline (01 §7; BE-288).
func (m Module) Jobs() []queue.Job {
	return []queue.Job{{Name: DueStepRemindersJobName, Cron: "0 9 * * *", Queue: queue.Default, Unique: 23 * time.Hour,
		Handle: m.svc.dueStepReminders}}
}

// dueStepReminders is pipeline.due_step_reminders.
func (s *service) dueStepReminders(ctx context.Context) error {
	today := s.today()
	companies := map[uuid.UUID]bool{} // company → may hear
	sent := 0
	var after *DuePair
	for {
		pairs, err := s.links().DueAssignees(ctx, today, after, dueBatch)
		if err != nil {
			return err
		}
		for _, p := range pairs {
			ok, seen := companies[p.OrgID]
			if !seen {
				if ok, err = s.remindable(ctx, p.OrgID); err != nil {
					return err
				}
				companies[p.OrgID] = ok
			}
			if !ok {
				continue
			}
			member, err := s.d.Orgs.HasRole(ctx, p.OrgID, p.UserID, panelRoles...)
			if err != nil {
				return err
			}
			if !member {
				continue
			}
			key := tmplDueSteps + ":" + p.OrgID.String() + ":" + p.UserID.String() + ":" + today.String()
			if err := s.notice(ctx, p.UserID, p.OrgID, p.OrgID, tmplDueSteps, key, map[string]any{"org_id": p.OrgID}); err != nil {
				return err
			}
			sent++
		}
		if len(pairs) < dueBatch {
			break
		}
		after = new(pairs[len(pairs)-1])
	}
	if sent > 0 {
		s.d.Log.LogAttrs(ctx, slog.LevelInfo, "pipeline due step reminders", slog.Int("members", sent))
	}
	return nil
}

// remindable reports whether a company's members hear of their steps: a
// company that is neither closed nor suspended.
func (s *service) remindable(ctx context.Context, orgID uuid.UUID) (bool, error) {
	co, err := s.d.Orgs.Get(ctx, orgID)
	switch {
	case errors.Is(err, orgs.ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	}
	return co.Kind == orgs.KindCompany && co.Status != orgs.StatusClosed && co.Status != orgs.StatusSuspended, nil
}
