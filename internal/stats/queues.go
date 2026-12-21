package stats

import (
	"context"
	"errors"
	"time"

	"koro/internal/authz"
	"koro/internal/feed"
	"koro/internal/orgs"
)

// Queues implements Service (getAdminQueues; BE-196): the review queue
// sizes of the admin surface for every platform role (k37), each counter
// gated again by its queue's own list action (the rule of BE-192), so a
// role learns the size of the queues it works and nothing else:
//
//	org_reviews        orgs.org.list_admin              moderator, support, platform_admin
//	tax_id_reviews     orgs.org.list_admin              moderator, support, platform_admin (BE-206)
//	club_claims        directory.club_claim.list        support, platform_admin
//	content_reports    feed.report.list                 moderator, platform_admin
//	kvkk_requests      kvkk.dsr.list (kvkk's count)     dpo, platform_admin (k32)
//	student_documents  identity.edu_verification.list   support, platform_admin
//
// A queue the caller may not work is null and is not counted; a failing
// count fails the answer (no partial queue card). The figures are the
// platform panel's queue counters (getAdminStats), computed the same way;
// each comes with the time its oldest item started waiting (BE-293).
func (s *service) Queues(ctx context.Context, a authz.Actor) (QueueStats, error) {
	if err := authz.Can(ctx, a, authz.StatsQueuesRead, adminSurface); err != nil {
		return QueueStats{}, err
	}
	reviews, taxIDs, err := s.orgQueues(ctx, a)
	if err != nil {
		return QueueStats{}, err
	}
	claims, err := s.staffQueue(ctx, a, authz.DirectoryClubClaimList, s.d.Universities.PendingClaims)
	if err != nil {
		return QueueStats{}, err
	}
	reports, err := s.staffQueue(ctx, a, authz.FeedReportList, func(ctx context.Context) (int, *time.Time, error) {
		return s.contentReports(ctx, a)
	})
	if err != nil {
		return QueueStats{}, err
	}
	kvkk, docs, err := s.moduleQueues(ctx, a)
	if err != nil {
		return QueueStats{}, err
	}
	return QueueStats{OrgReviews: reviews.size, TaxIDReviews: taxIDs.size, ClubClaims: claims.size, ContentReports: reports.size,
		KvkkRequests: kvkk.size, StudentDocuments: docs.size,
		OldestWaitingAt: OldestWaitingDTO{OrgReviews: reviews.oldest, TaxIDReviews: taxIDs.oldest, ClubClaims: claims.oldest,
			ContentReports: reports.oldest, KvkkRequests: kvkk.oldest, StudentDocuments: docs.oldest}}, nil
}

// queue is a review queue as the caller may know it: its size and since
// when its oldest item waits (nil for an empty queue); both nil for a
// caller who does not work it.
type queue struct {
	size   *int
	oldest *time.Time
}

// staffQueue is a queue counter over a module's system read (its
// Statistics read, which authorises nobody): stats gates it like the
// queue's own list does first (adminListOrgs, adminListClubClaims,
// listReports: the list action on the admin surface). The count of a
// caller refused is not read.
func (s *service) staffQueue(ctx context.Context, a authz.Actor, act authz.Action,
	count func(context.Context) (int, *time.Time, error)) (queue, error) {
	if err := authz.Can(ctx, a, act, adminSurface); err != nil {
		return queueOf(0, nil, err)
	}
	return queueOf(count(ctx))
}

// moduleQueues are the counters the owning modules gate themselves with
// the queue's list action (BE-192): kvkk counts what kvkk.dsr.list would
// show the caller (03 k32), identity the pending student documents.
func (s *service) moduleQueues(ctx context.Context, a authz.Actor) (kvkk, docs queue, err error) {
	if kvkk, err = queueOf(s.d.DataRequests.PendingRequests(ctx, a)); err != nil {
		return queue{}, queue{}, err
	}
	if docs, err = queueOf(s.d.StudentDocs.PendingEduDocuments(ctx, a)); err != nil {
		return queue{}, queue{}, err
	}
	return kvkk, docs, nil
}

// queueOf maps a queue counter gated by the queue's own action: the
// figures for a caller who may work the queue, none for one the module
// refuses (403/404 of the authorisation), any other error as is (an MFA
// refusal included: it is not "this role does not work the queue").
func queueOf(n int, oldest *time.Time, err error) (queue, error) {
	switch {
	case err == nil && n == 0: // the size and the time may be two reads: an empty queue has no oldest item
		return queue{size: &n}, nil
	case err == nil:
		return queue{size: &n, oldest: oldest}, nil
	case errors.Is(err, authz.ErrForbidden), errors.Is(err, authz.ErrNotFound):
		return queue{}, nil
	}
	return queue{}, err
}

// orgQueues are the two org queues of adminListOrgs, one read for both and
// gated like staffQueue: the orgs awaiting verification and the companies
// whose new tax identifier waits (BE-206). The range of the org counts is
// empty: only the counts by status and the pending reviews are used.
func (s *service) orgQueues(ctx context.Context, a authz.Actor) (reviews, taxIDReviews queue, err error) {
	if err := authz.Can(ctx, a, authz.OrgsOrgListAdmin, adminSurface); err != nil {
		reviews, err = queueOf(0, nil, err)
		return reviews, reviews, err
	}
	now := s.d.Clock.Now()
	st, err := s.d.OrgCounts.OrgStats(ctx, now, now)
	if err != nil {
		return queue{}, queue{}, err
	}
	r, t := pendingOrgReviews(st), st.TaxIDReviews
	return queue{size: &r, oldest: st.OldestReview}, queue{size: &t, oldest: st.OldestTaxIDReview}, nil
}

// contentReports counts the content reports open or in review and reads
// the oldest of them the caller may work. The range of the content counts
// is empty: only the reports by status are used.
func (s *service) contentReports(ctx context.Context, a authz.Actor) (int, *time.Time, error) {
	now := s.d.Clock.Now()
	st, err := s.d.Content.ContentStats(ctx, now, now)
	if err != nil {
		return 0, nil, err
	}
	n := openContentReports(st)
	if n == 0 {
		return 0, nil, nil
	}
	oldest, err := s.d.Reports.OldestReport(ctx, a)
	if err != nil {
		return 0, nil, err
	}
	return n, oldest, nil
}

// pendingOrgReviews is the org review queue: orgs of any kind in
// pending_review.
func pendingOrgReviews(st orgs.OrgStats) int {
	n := 0
	for _, c := range st.Counts {
		if c.Status == orgs.StatusPendingReview {
			n += c.Count
		}
	}
	return n
}

// openContentReports is the content report queue: reports open or in
// review. It is the queue's size, not the caller's page: listReports
// leaves out the reports the caller has a stake in (BE-183, BE-194), the
// count does not, and names none of them.
func openContentReports(st feed.ContentStats) int {
	return st.ReportsByStatus[feed.ReportOpen] + st.ReportsByStatus[feed.ReportInReview]
}
