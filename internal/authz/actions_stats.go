// Action constants of the stats module (BE-163; 03 §5.23 doc patch): the
// panel summaries of SR §8, the platform roles' queue sizes (BE-196) and
// the org panels' home page (BE-234) and the public summary of the home
// page (BE-232).
// TestActions_CountMatchesDesign and TestActions_MatchDesignDoc pin the
// content.

package authz

// HTTP actions of the stats module (03 §5.23), in table order.
const (
	StatsPlatformRead   Action = "stats.platform.read"
	StatsClubRead       Action = "stats.club.read"
	StatsCompanyRead    Action = "stats.company.read"
	StatsUniversityRead Action = "stats.university.read"
	StatsQueuesRead     Action = "stats.queues.read"
	StatsHomeRead       Action = "stats.home.read"
	// StatsPublicSummaryRead is getPublicSummary (BE-232): the public
	// counts of the home page (P).
	StatsPublicSummaryRead Action = "stats.public_summary.read"
)

// statsActions lists the HTTP actions of stats in 03 §5.23 order.
var statsActions = []Action{
	StatsPlatformRead,
	StatsClubRead,
	StatsCompanyRead,
	StatsUniversityRead,
	StatsQueuesRead,
	StatsHomeRead,
	StatsPublicSummaryRead,
}
