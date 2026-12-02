package ingest

import (
	"context"
	"log/slog"
	"uuid"
)

// similarClubPage is the page size of the scan of a university's imported
// clubs (a few hundred at most).
const similarClubPage = 500

// similarClubReview returns review, or true when the university already
// has an imported club whose name key is one or two typos from key (B-11:
// lists of one university spelling a club two ways). The new club is not
// merged by guess: it waits for a platform admin (imported_clubs
// .needs_review), who can see the pair from the warning's IDs.
func (s *service) similarClubReview(ctx context.Context, src Source, orgID uuid.UUID, key string, review bool) (bool, error) {
	var after *uuid.UUID
	for {
		rows, err := s.d.Store.ListImportedClubs(ctx, ImportedClubFilter{UniversityID: &src.UniversityID}, after, similarClubPage)
		if err != nil {
			return review, err
		}
		for _, r := range rows {
			if r.ClubOrgID != orgID && similarClubKeys(r.NameKey, key) {
				s.d.Log.LogAttrs(ctx, slog.LevelWarn, "ingest opened a club whose name is close to another's: held for review",
					slog.String("source_id", src.ID.String()), slog.String("club_org_id", orgID.String()),
					slog.String("similar_club_org_id", r.ClubOrgID.String()))
				return true, nil
			}
		}
		if len(rows) < similarClubPage {
			return review, nil
		}
		after = &rows[len(rows)-1].ClubOrgID
	}
}
