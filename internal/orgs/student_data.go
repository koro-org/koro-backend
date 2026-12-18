package orgs

// StudentDataAccess is the one rule of when a company may read what it
// holds about students (BE-245, Q-107; 03 §2.3): nil when it may,
// ErrOrgSuspended while the platform has suspended it. Every company path
// that answers about a student asks it after authz: the level 3 list,
// profile and CV and the names derived from them (students), the contact
// requests, the conversations and their live signal (messaging). Discovery
// is closed to every company that is not active by its own rule (03 k20).
//
// Nothing is taken away: the grants, requests and conversations stay as
// they are and open again with the reactivation. The company's own data
// (orders, invoices, settings, statistics) stays readable. The other
// statuses change nothing here: a company in review holds no grant or
// conversation yet (it cannot send a request), a closed one has no member
// left to read.
func StudentDataAccess(o OrgSummary) error {
	if o.Status == StatusSuspended {
		return ErrOrgSuspended
	}
	return nil
}
