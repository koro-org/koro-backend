package stats

import (
	"context"
	"uuid"

	"koro/internal/authz"
	"koro/internal/directory"
)

// publicResource is the resource of getPublicSummary (BE-232).
var publicResource = authz.Resource{Type: authz.TypeStatsPublic}

// The ports of the public summary (BE-232; 05 §1.3: consumer side,
// narrow). Each counts what the module's own public list shows an
// anonymous caller, so the home page never shows a number its lists
// contradict.

// PublicCatalog is the public catalog's sizes and the orgs of a
// university (directory.Statistics, directory.Service).
type PublicCatalog interface {
	PublicCatalogCounts(ctx context.Context, universityID *uuid.UUID) (directory.PublicCatalog, error)
	UniversityOrgs(ctx context.Context, universityID uuid.UUID) ([]uuid.UUID, error)
}

// KoroEvents counts the upcoming Koro events anonymous listEvents shows
// (events.Statistics).
type KoroEvents interface {
	PublicUpcoming(ctx context.Context, orgIDs []uuid.UUID) (int, error)
}

// ImportedEvents counts the upcoming collected events
// listImportedEvents shows (ingest, same layer: plain types only).
type ImportedEvents interface {
	CountUpcomingEvents(ctx context.Context, universityID *uuid.UUID) (int, error)
}

// PublicSummary is getPublicSummary's answer: the home page's figures.
type PublicSummary struct {
	UpcomingEvents int `json:"upcoming_events" doc:"koro_events + imported_events"`
	KoroEvents     int `json:"koro_events" doc:"Public Koro events that have not ended (what listEvents shows without a date range)"`
	ImportedEvents int `json:"imported_events" doc:"Events collected from official pages that have not ended (what listImportedEvents shows)"`
	Clubs          int `json:"clubs" doc:"Clubs of the catalog (what listClubs shows)"`
	Universities   int `json:"universities" doc:"Active universities (what listUniversities shows); 1 with university_id"`
}

// Public is getPublicSummary (stats.public_summary.read, P): the counts
// of the public lists, of one active university when universityID is
// non-nil (404 when it is unknown or inactive). The answer does not
// depend on the caller.
func (s *service) Public(ctx context.Context, a authz.Actor, universityID *uuid.UUID) (PublicSummary, error) {
	if err := authz.Can(ctx, a, authz.StatsPublicSummaryRead, publicResource); err != nil {
		return PublicSummary{}, err
	}
	cat, err := s.d.PublicCatalog.PublicCatalogCounts(ctx, universityID)
	if err != nil {
		return PublicSummary{}, err
	}
	var orgIDs []uuid.UUID // nil: every organiser
	if universityID != nil {
		ids, err := s.d.PublicCatalog.UniversityOrgs(ctx, *universityID)
		if err != nil {
			return PublicSummary{}, err
		}
		orgIDs = append([]uuid.UUID{}, ids...) // non-nil: none of them counts nothing
	}
	koro, err := s.d.KoroEvents.PublicUpcoming(ctx, orgIDs)
	if err != nil {
		return PublicSummary{}, err
	}
	imported, err := s.d.ImportedEvents.CountUpcomingEvents(ctx, universityID)
	if err != nil {
		return PublicSummary{}, err
	}
	return PublicSummary{
		UpcomingEvents: koro + imported, KoroEvents: koro, ImportedEvents: imported,
		Clubs: cat.Clubs, Universities: cat.Universities,
	}, nil
}
