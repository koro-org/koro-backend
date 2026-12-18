package orgs_test

import (
	"errors"
	"testing"

	"koro/internal/orgs"
)

// TestStudentDataAccess (BE-245, Q-107): only a suspension closes the
// students' data to a company.
func TestStudentDataAccess(t *testing.T) {
	t.Parallel()
	for st, want := range map[orgs.Status]error{
		orgs.StatusActive: nil, orgs.StatusPendingReview: nil, orgs.StatusClosed: nil, orgs.StatusSuspended: orgs.ErrOrgSuspended,
	} {
		if err := orgs.StudentDataAccess(orgs.OrgSummary{Kind: orgs.KindCompany, Status: st}); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", st, err, want)
		}
	}
}
