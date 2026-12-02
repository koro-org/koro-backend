package ingest

import (
	"context"
	"log/slog"
)

// yieldedBefore reports whether a source yielded before its current run
// of empty successful runs (B-14: the alarm fired on sources that never
// yielded). The streak counter is reset only by a yield, so an earlier
// successful run before the streak's ZeroYieldAlarm-1 stored ones is one
// that yielded. Runs are kept 90 days: a yield older than that is
// forgotten (no alarm rather than a false one).
func (s *service) yieldedBefore(ctx context.Context, cur Source) bool {
	runs, err := s.d.Store.ListAllRuns(ctx, RunFilter{SourceID: &cur.ID, Outcomes: []Outcome{OutcomeOK}}, nil,
		cur.ZeroYieldRuns)
	if err != nil {
		s.d.Log.LogAttrs(ctx, slog.LevelWarn, "ingest yield history unavailable", slog.String("source_id", cur.ID.String()),
			slog.String("err", err.Error()))
		return false
	}
	return len(runs) >= cur.ZeroYieldRuns
}
