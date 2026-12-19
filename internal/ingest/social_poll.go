package ingest

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"
	"uuid"
)

// ingest.social_poll (BE-221; R-006 §4.5): twice a day the due social
// sources are read through their platform's SocialFeed, many accounts per
// call, and each new post goes through the cheap pre-filter, the
// extractor's Draft (text first; the poster only when the caption gives no
// date), the shared validation, the publication rule and the cross-channel
// deduplication. The user's order of priority (2026-12-02): correct data,
// then cost, then speed.
//
// Fail closed, three ways: the poll does nothing without
// INGEST_SOCIAL_PROVIDER=on and a platform feed; nothing without a
// publishing extractor (the language model with its key: the development
// extractor turned real posts into garbage, saha testi B-03); and nothing
// once the month's spend in the usage ledger (the language model's calls
// and the providers' runs) reaches INGEST_MONTHLY_SPEND_CAP_USD (Q-76),
// checked before every provider call and every extractor call.

// SocialPollJobName reads the due social sources (INGEST_SOCIAL_POLL).
const SocialPollJobName = "ingest.social_poll"

// Why a social poll stopped early (SocialResult.Stopped).
const (
	stopOff       = "off"           // INGEST_SOCIAL_PROVIDER off, or no platform feed
	stopNoFeed    = "no_feed"       // no platform feed (reported as off)
	stopExtractor = "extractor_off" // no publishing extractor
	stopSpendCap  = "spend_cap"     // the month's spend reached the cap (or no cap is set)
)

// codeSpendCap is the run error code of a run the spend cap stopped.
const codeSpendCap = "spend_cap"

// errSpendCap: the month's spend reached the cap; the extractor is not
// called (not the source's fault).
var errSpendCap = errors.New("ingest: the monthly spend cap is reached")

// defaultSpendCap is Q-76's $50 in micro-USD (Config.MonthlySpendCap 0).
const defaultSpendCap = 50_000_000

// SocialResult summarises one social poll.
type SocialResult struct {
	Accounts int    // social sources read
	Posts    int    // posts processed (new, or edited since)
	Events   int    // events read from pages that state them (BE-224)
	Calls    int    // extractor calls
	Stopped  string // "" or why the poll stopped: off, extractor_off, spend_cap
}

// Social poll limits.
const (
	// socialBatch is the due social sources read per poll.
	socialBatch = 1000
	// quietAfter: an account whose newest post is older is polled
	// quietFactor times less often (R-006 §4.6: a quiet account every
	// other day).
	quietAfter  = 14 * 24 * time.Hour
	quietFactor = 6
)

// socialStop says why the social collection may not run now ("" it may).
func (s *service) socialStop() string {
	switch {
	case !s.d.Config.SocialEnabled:
		return stopOff
	case s.d.Extractor == nil || !s.d.Extractor.Publishable():
		return stopExtractor
	case len(s.d.Social) == 0 && len(s.d.SocialEvents) == 0 && !s.instagramOn():
		return stopNoFeed
	}
	return ""
}

// overSpendCap reports whether the month's spend reached the cap (Q-76). No
// cap configured or an unreadable ledger is over the cap too: fail closed.
func (s *service) overSpendCap(ctx context.Context) (bool, error) {
	limit := s.d.Config.MonthlySpendCap
	if limit <= 0 {
		return true, nil
	}
	t, err := s.d.Store.UsageSince(ctx, s.monthStart(s.now()))
	if err != nil {
		return true, err
	}
	return t.CostUSDMicros >= limit, nil
}

// spendCapAlarm logs (once per poll or tick) that the cap stopped the
// collection.
func (s *service) spendCapAlarm(ctx context.Context, job string) {
	s.m.socialSpendCap.Add(1)
	s.d.Log.LogAttrs(ctx, slog.LevelError, "ingest monthly spend cap reached: collection stopped", slog.Bool("alarm", true),
		slog.String("job", job), slog.Int64("cap_usd_micros", s.d.Config.MonthlySpendCap))
}

// RunSocialPoll implements Service.
func (s *service) RunSocialPoll(ctx context.Context) (SocialResult, error) {
	var res SocialResult
	if why := s.socialStop(); why != "" {
		res.Stopped = why
		if why == stopNoFeed {
			res.Stopped = stopOff
			return res, s.providerOff(ctx)
		}
		if why == stopExtractor {
			s.m.socialOff.Add(1)
		}
		return res, nil
	}
	over, err := s.overSpendCap(ctx)
	if over {
		res.Stopped = stopSpendCap
		s.spendCapAlarm(ctx, SocialPollJobName)
		return res, err
	}
	if err := s.providerOff(ctx); err != nil {
		return res, err
	}
	var adapters []AdapterName
	for _, a := range socialAdapters {
		if s.feeds(a) {
			adapters = append(adapters, a.name)
		}
	}
	due, err := s.d.Store.DueSocialSources(ctx, adapters, s.now(), socialBatch)
	if err != nil {
		return res, err
	}
	groups := map[AdapterName][]Source{}
	for _, src := range due {
		groups[src.Adapter] = append(groups[src.Adapter], src)
	}
	for _, a := range socialAdapters {
		size := maxAccountsPerCall
		if a.statesEvents() {
			size = maxEventPagesAtOnce
		}
		for srcs := range slices.Chunk(groups[a.name], size) {
			if ctx.Err() != nil {
				break
			}
			stop, err := s.pollAccounts(ctx, a, srcs, &res)
			if err != nil {
				return res, err
			}
			if stop != "" {
				res.Stopped = stop
				s.spendCapAlarm(ctx, SocialPollJobName)
				return res, nil
			}
		}
	}
	return res, ctx.Err()
}

// feeds reports whether a provider reads the accounts of an adapter.
func (s *service) feeds(a socialAdapter) bool {
	if a.statesEvents() {
		return s.d.SocialEvents[a.platform] != nil
	}
	return s.feedOf(a) != nil
}

// feedOf is the feed that reads the posts of an adapter's accounts, nil for
// none: the platform's, or the clubs' own connections (BE-226).
func (s *service) feedOf(a socialAdapter) SocialFeed {
	if a.name != AdapterInstagramGraph {
		return s.d.Social[a.platform]
	}
	if !s.instagramOn() {
		return nil
	}
	return connectedFeed{s}
}

// providerOff ends the run of the due sources no provider reads, saying why
// (provider_off): an admin sees it on the source, and nothing counts as its
// failure (BE-224).
func (s *service) providerOff(ctx context.Context) error {
	var off []AdapterName
	for _, a := range socialAdapters {
		if !s.feeds(a) {
			off = append(off, a.name)
		}
	}
	due, err := s.d.Store.DueSocialSources(ctx, off, s.now(), socialBatch)
	if err != nil {
		return err
	}
	for _, src := range due {
		if err := s.finishUnfetched(ctx, src, OutcomeUnsupported, codeProviderOff, nil); err != nil {
			return err
		}
	}
	return nil
}

// pollAccounts reads one provider call's accounts and processes their posts (or
// their pages' events).
func (s *service) pollAccounts(ctx context.Context, a socialAdapter, srcs []Source, res *SocialResult) (string, error) {
	// Q-76: the cap is checked before every provider call too.
	if over, err := s.overSpendCap(ctx); err != nil || over {
		return stopSpendCap, err
	}
	claimed := make([]Source, 0, len(srcs))
	for _, src := range srcs {
		c, ok, err := s.claim(ctx, src.ID)
		if err != nil {
			return "", err
		}
		if ok {
			claimed = append(claimed, c)
		}
	}
	if a.name == AdapterInstagramGraph {
		var err error
		if claimed, err = s.activeClubs(ctx, claimed); err != nil {
			return "", err
		}
	}
	if len(claimed) == 0 {
		return "", nil
	}
	if a.statesEvents() {
		return "", s.pollEventPages(ctx, a.platform, s.d.SocialEvents[a.platform], claimed, res)
	}
	p := a.platform
	now := s.now()
	req := FeedRequest{Platform: p, MaxPosts: maxPostsPerAccount}
	asked := map[string]bool{}
	for _, src := range claimed {
		req.Accounts = append(req.Accounts, SocialAccount{Handle: *src.Handle, Since: socialSince(src, now),
			AccountID: deref(src.PlatformAccountID), Hint: deref(src.ProviderHint)})
		asked[*src.Handle] = true
	}
	feed := s.feedOf(a)
	fr, err := feed.Recent(ctx, req)
	s.recordFeedUsage(ctx, fr.Usage)
	if err != nil {
		return "", s.feedFailed(ctx, p, feed.Name(), claimed, fr.Accounts, now, err)
	}
	posts := cleanPosts(p, fr.Posts, asked, now)
	for i, src := range claimed {
		res.Accounts++
		ar, ok := fr.Accounts[*src.Handle]
		if !ok {
			ar.Status = AccountError
		}
		learnAccount(&src, ar)
		// The hint is kept only when the chain says the account cannot be
		// read by its earlier links (BE-222). The provider that answered
		// sets the trust of what is read now: this copy of the source
		// carries it to socialEvent (never stored: finishSocial locks the
		// row anew).
		hint := ""
		if providerRe.MatchString(ar.Hint) {
			hint = ar.Hint
		}
		if providerRe.MatchString(ar.Provider) {
			src.ProviderHint = &ar.Provider
		}
		st := runState{run: Run{ID: uuid.NewV7(), SourceID: src.ID, StartedAt: now}}
		if ar.Status != AccountOK {
			st.run.Outcome, st.run.ErrorCode, st.noFault = accountOutcome(ar.Status)
			if err := s.finishSocial(ctx, src, st, hint, nil); err != nil {
				return "", err
			}
			continue
		}
		cursor, stop, err := s.accountPosts(ctx, p, src, posts[*src.Handle], &st, res)
		if err != nil {
			return "", err
		}
		if st.run.Outcome == "" {
			st.run.Outcome = OutcomeOK
		}
		if err := s.finishSocial(ctx, src, st, hint, cursor); err != nil {
			return "", err
		}
		if a.name == AdapterInstagramGraph && st.published > 0 {
			s.tellSuggestions(ctx, src)
		}
		if stop != "" {
			// The accounts left of this call keep their cursor: their
			// posts are read again at the next poll.
			for _, rest := range claimed[i+1:] {
				skipped := runState{run: Run{ID: uuid.NewV7(), SourceID: rest.ID, StartedAt: now,
					Outcome: OutcomeExtractError, ErrorCode: ptr(codeSpendCap)}, noFault: true}
				if err := s.finishSocial(ctx, rest, skipped, "", nil); err != nil {
					return "", err
				}
			}
			return stop, nil
		}
	}
	return "", nil
}

// feedFailed ends the runs of a provider call that failed as a whole: not the
// sources' fault. What it learned of the accounts is kept.
func (s *service) feedFailed(ctx context.Context, p Platform, provider string, claimed []Source,
	accounts map[string]AccountResult, now time.Time, cause error) error {
	s.d.Log.LogAttrs(ctx, slog.LevelWarn, "ingest social provider failed", slog.String("platform", string(p)),
		slog.String("provider", provider), slog.Int("accounts", len(claimed)), slog.String("err", cause.Error()))
	for _, src := range claimed {
		learnAccount(&src, accounts[*src.Handle])
		st := runState{run: Run{ID: uuid.NewV7(), SourceID: src.ID, StartedAt: now, Outcome: OutcomeFetchError,
			ErrorCode: ptr("provider")}, noFault: true}
		if err := s.finishSocial(ctx, src, st, "", nil); err != nil {
			return err
		}
	}
	return nil
}

// learnAccount keeps the account ID a provider named in this copy of the
// source; finishSocial stores it.
func learnAccount(src *Source, ar AccountResult) {
	if platformAccountIDRe.MatchString(ar.AccountID) {
		src.PlatformAccountID = &ar.AccountID
	}
}

// socialOverlap is how far before an account's last complete poll its
// next one reads again (a post published just before that poll may have
// shown up after it; the post ledger skips what was read).
const socialOverlap = 3 * time.Hour

// socialSince is the time after which an account's posts are asked for
// (BE-222: a paid provider bills every post it returns): its cursor (the
// newest post processed), else the oldest post age read, and never before
// its last complete poll minus socialOverlap: the posts older than that
// were read then (a quiet account's cursor lies weeks back).
func socialSince(src Source, now time.Time) time.Time {
	since := now.Add(-maxPostAge)
	if src.CursorAt != nil && src.CursorAt.After(since) {
		since = *src.CursorAt
	}
	if src.LastOKAt != nil {
		if ok := src.LastOKAt.Add(-socialOverlap); ok.After(since) && ok.Before(now) {
			since = ok
		}
	}
	return since
}

// accountOutcome maps an account's answer to its run: a missing, private
// or unreadable account is the source's failure (it pauses after
// INGEST_FAIL_LIMIT polls); a rate limit or a provider error is not.
func accountOutcome(st AccountStatus) (Outcome, *string, bool) {
	switch st {
	case AccountNotFound:
		return OutcomeHTTPError, ptr("account_not_found"), false
	case AccountPrivate:
		return OutcomeHTTPError, ptr("account_private"), false
	case AccountNotProfessional:
		return OutcomeUnsupported, ptr("account_not_professional"), false
	case AccountRateLimited:
		return OutcomeFetchError, ptr("rate_limited"), true
	case AccountDisconnected:
		return OutcomeUnsupported, ptr("account_disconnected"), true // paused already (BE-226)
	}
	return OutcomeFetchError, ptr("provider"), true
}

// recordFeedUsage writes the provider calls of a poll to the usage ledger
// (Q-76: the Apify runs with their cost; a free call with 0), whether the
// call answered or failed, outside any transaction.
func (s *service) recordFeedUsage(ctx context.Context, usage []FeedUsage) {
	for _, u := range usage {
		provider := u.Provider
		if !providerRe.MatchString(provider) {
			provider = "unknown"
		}
		row := Usage{ID: uuid.NewV7(), OccurredAt: s.now(), Provider: provider, Purpose: PurposeSocial,
			Calls: max(u.Calls, 1), CostUSDMicros: max(u.CostUSDMicros, 0)}
		if err := s.d.Store.InsertUsage(ctx, row); err != nil {
			s.d.Log.LogAttrs(ctx, slog.LevelError, "ingest usage not recorded", slog.Bool("alarm", true),
				slog.String("provider", provider), slog.String("purpose", string(PurposeSocial)),
				slog.Int64("cost_usd_micros", row.CostUSDMicros), slog.String("err", err.Error()))
		}
	}
}

// finishSocial writes a social run: the provider that answered, the account's
// ID when src carries a new one (learnAccount), the cursor (only forward) and,
// for an account quiet for quietAfter, a later next run (a page's events have
// no cursor: never); the rest as every run (finishTx: fail count, pause).
func (s *service) finishSocial(ctx context.Context, src Source, st runState, hint string, cursor *time.Time) error {
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		cur, err := s.d.Store.LockSource(ctx, src.ID)
		if errors.Is(err, errNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if hint != "" {
			cur.ProviderHint = &hint
		}
		if cursor != nil && (cur.CursorAt == nil || cursor.After(*cur.CursorAt)) {
			c := cursor.UTC()
			cur.CursorAt = &c
		}
		if cur.PlatformAccountID == nil {
			cur.PlatformAccountID = src.PlatformAccountID
		}
		now := s.now()
		quiet := cur.Adapter != AdapterFacebookEvents && (cur.CursorAt == nil || now.Sub(*cur.CursorAt) > quietAfter)
		if cur.NextRunAt != nil && quiet && st.run.Outcome == OutcomeOK {
			next := now.Add(cur.Interval() * quietFactor)
			cur.NextRunAt = &next
		}
		if err := s.finishTx(ctx, cur, st); err != nil {
			return err
		}
		return s.settleMatch(ctx, src, cur)
	})
}

func (s *service) socialPoll(ctx context.Context) error {
	res, err := s.RunSocialPoll(ctx)
	if res.Accounts > 0 || res.Stopped == stopSpendCap || res.Stopped == stopExtractor || err != nil {
		attrs := []slog.Attr{slog.Int("accounts", res.Accounts), slog.Int("posts", res.Posts), slog.Int("events", res.Events),
			slog.Int("calls", res.Calls), slog.String("stopped", res.Stopped)}
		if err != nil {
			attrs = append(attrs, slog.String("err", err.Error()))
		}
		s.d.Log.LogAttrs(ctx, slog.LevelInfo, "ingest social poll", attrs...)
	}
	return err
}
