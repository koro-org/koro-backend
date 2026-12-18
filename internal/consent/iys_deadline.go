package consent

import (
	"context"
	"errors"
	"time"
	"uuid"

	"koro/internal/platform/iys"
)

// When a commercial grant counts (BE-271, T-471). İYS registers a consent
// taken outside İYS within three business days only (Yönetmelik m.7/11); one
// it does not get in time is not valid for commercial messages (m.7/12). The
// ledger says what the subject did and never changes, so the ledger alone
// does not answer "may Koro send?": a registration's consent whose owner
// proves the address a week later is still "granted" there. The submission
// of the grant completes the answer. A grant of a requires_iys purpose
// counts only while İYS has it or can still take it in time:
//
//	sent                       counts
//	pending, failed in time    counts (on its way, as before BE-271)
//	held in time               waits: nobody proved the address yet (BE-267)
//	anything else              lapsed: pending, failed or held past the
//	                           deadline, cancelled, skipped, no submission
//
// Every commercial gate asks this rule through Checker (FilterActive:
// outreach's dispatch, notify's commercial messages, students' event
// dimension of an audience; HasActive), so a late grant counts nowhere. A
// lapsed grant is the subject's to renew: listMyConsents reports it
// (renewal_required) and a new grant is a new act with its own date and
// submission. Nothing asks for it by message.
//
// The deadline (iys.RegistrationDeadline) knows weekends but no public
// holidays, so it is never later than İYS's: around a holiday Koro calls a
// grant late a little early and asks again, and never the reverse.

// grantStanding is what a commercial grant of the ledger is worth.
type grantStanding int

const (
	grantLapsed grantStanding = iota // must be given again (the safe zero value)
	grantWaits                       // counts once the address is verified
	grantCounts                      // in force for commercial messages
)

// standingOf judges a grant given at givenAt by the status of its İYS
// submission ("" without one).
func standingOf(st SubmissionStatus, givenAt, now time.Time) grantStanding {
	inTime := !tooLateForIYS(givenAt, now)
	switch {
	case st == SubmissionSent, st.open() && inTime:
		return grantCounts
	case st == SubmissionHeld && inTime:
		return grantWaits
	}
	return grantLapsed
}

// tooLateForIYS reports whether İYS's time to register a consent given at
// givenAt is over.
func tooLateForIYS(givenAt, now time.Time) bool {
	return !now.Before(iys.RegistrationDeadline(givenAt))
}

// standing is standingOf of c, a grant of a requires_iys purpose.
func (s *service) standing(ctx context.Context, c Consent) (grantStanding, error) {
	sub, err := s.submissions().SubmissionOf(ctx, c.ID)
	switch {
	case errors.Is(err, ErrNotFound): // "" below
	case err != nil:
		return grantLapsed, err
	}
	return standingOf(sub.Status, c.OccurredAt, s.now()), nil
}

// countingAmong returns those of userIDs whose newest act of the
// requires_iys purpose is a grant that counts, in ascending ID order.
func (s *service) countingAmong(ctx context.Context, purpose Purpose, userIDs []uuid.UUID) ([]uuid.UUID, error) {
	grants, err := s.submissions().IYSGrants(ctx, purpose, userIDs)
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := make([]uuid.UUID, 0, len(grants))
	for _, g := range grants {
		if standingOf(g.Status, g.OccurredAt, now) == grantCounts {
			out = append(out, g.UserID)
		}
	}
	return out, nil
}

// withRenewals completes the current acts of a user with whether a
// commercial grant among them has lapsed.
func (s *service) withRenewals(ctx context.Context, cur []Consent) ([]CurrentConsent, error) {
	purposes, err := s.purposes().Purposes(ctx)
	if err != nil {
		return nil, err
	}
	needsIYS := make(map[Purpose]bool, len(purposes))
	for _, p := range purposes {
		needsIYS[p.Code] = p.RequiresIYS
	}
	out := make([]CurrentConsent, len(cur))
	for i, c := range cur {
		out[i].Consent = c
		if c.Action != Granted || !needsIYS[c.PurposeCode] {
			continue
		}
		st, err := s.standing(ctx, c)
		if err != nil {
			return nil, err
		}
		out[i].RenewalRequired = st == grantLapsed
	}
	return out, nil
}
