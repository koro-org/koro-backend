package orgs

import "koro/internal/authz"

// StudentDataAccess is the one rule of when an org may read what it holds
// about students (companies: BE-245, Q-107; clubs and universities: BE-251,
// Q-110; 03 §2.3): nil when it may, ErrOrgSuspended while the platform has
// suspended it. Every org path that answers about a student asks it after
// authz and before it reads a row, so that the answer is the same whatever
// the path names:
//
//   - a company: the level 3 list, profile and CV and the names derived
//     from them (students), the contact requests, the conversations and
//     their live signal (messaging); discovery is closed to every company
//     that is not active by its own rule (03 k20);
//   - a club or a university: its members, join requests and invitations
//     (membersOpen, and through it the member card of students), the
//     registrations, export files and staff of its events (events); a
//     university also the claims of its clubs (directory).
//
// The door of an event stays open and shows no name (events, doorNames).
//
// Nothing is taken away: the memberships, registrations, grants, requests
// and conversations stay as they are and open again with the reactivation.
// The org's own data (events, posts, orders, invoices, settings) and the
// numbers that name nobody stay readable. Platform staff who are no party
// review by their own rules (break-glass): the callers do not ask for them.
// The other statuses change nothing here: a company in review holds no
// grant or conversation yet (it cannot send a request), a closed org has no
// member left to read.
func StudentDataAccess(o OrgSummary) error {
	if o.Status == StatusSuspended {
		return ErrOrgSuspended
	}
	return nil
}

// membersOpen is StudentDataAccess for the people of o itself, as a reads
// them: its members, join requests and invitations. A company's are its own
// staff, no students, and stay readable (BE-245); platform staff read by
// break-glass.
func membersOpen(a authz.Actor, o Org) error {
	if o.Kind == KindCompany || staffRead(a, o.ID) {
		return nil
	}
	return StudentDataAccess(o.Summary())
}
