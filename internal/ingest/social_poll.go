package ingest

import (
	"context"
	"errors"
	"log/slog"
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
	case !s.d.Config.SocialEnabled || len(s.d.Social) == 0:
		return stopOff
	case s.d.Extractor == nil || !s.d.Extractor.Publishable():
		return stopExtractor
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
	var adapters []AdapterName
	for _, a := range socialAdapters {
		if s.d.Social[a.platform] != nil {
			adapters = append(adapters, a.name)
		}
	}
	due, err := s.d.Store.DueSocialSources(ctx, adapters, s.now(), socialBatch)
	if err != nil {
		return res, err
	}
	groups := map[Platform][]Source{}
	for _, src := range due {
		p := platformOf(src.Adapter)
		groups[p] = append(groups[p], src)
	}
	for _, p := range Platforms() {
		srcs := groups[p]
		for len(srcs) > 0 && ctx.Err() == nil {
			n := min(len(srcs), maxAccountsPerCall)
			stop, err := s.pollAccounts(ctx, p, srcs[:n], &res)
			if err != nil {
				return res, err
			}
			if stop != "" {
				res.Stopped = stop
				s.spendCapAlarm(ctx, SocialPollJobName)
				return res, nil
			}
			srcs = srcs[n:]
		}
	}
	return res, ctx.Err()
}

// pollAccounts reads one provider call's accounts and processes their posts.
func (s *service) pollAccounts(ctx context.Context, p Platform, srcs []Source, res *SocialResult) (string, error) {
	// Q-76: the cap is checked before every provider call too.
	if over, err := s.overSpendCap(ctx); err != nil || over {
		return stopSpendCap, err
	}
	handles := make([]string, 0, len(srcs))
	for _, src := range srcs {
		handles = append(handles, deref(src.Handle))
	}
	// The opt-out paused these sources already; this is the second lock.
	out, err := s.d.Store.OptedOut(ctx, p, handles)
	if err != nil {
		return "", err
	}
	claimed := make([]Source, 0, len(srcs))
	for _, src := range srcs {
		if out[deref(src.Handle)] {
			if err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
				_, err := s.pauseOptedOut(ctx, src.ID)
				return err
			}); err != nil {
				return "", err
			}
			continue
		}
		c, ok, err := s.claim(ctx, src.ID)
		if err != nil {
			return "", err
		}
		if ok {
			claimed = append(claimed, c)
		}
	}
	if len(claimed) == 0 {
		return "", nil
	}
	now := s.now()
	req := FeedRequest{Platform: p, MaxPosts: maxPostsPerAccount}
	asked := map[string]bool{}
	for _, src := range claimed {
		req.Accounts = append(req.Accounts, SocialAccount{Handle: *src.Handle, Since: socialSince(src, now),
			Hint: deref(src.ProviderHint)})
		asked[*src.Handle] = true
	}
	feed := s.d.Social[p]
	fr, err := feed.Recent(ctx, req)
	s.recordFeedUsage(ctx, fr.Usage)
	if err != nil {
		s.d.Log.LogAttrs(ctx, slog.LevelWarn, "ingest social provider failed", slog.String("platform", string(p)),
			slog.String("provider", feed.Name()), slog.Int("accounts", len(claimed)), slog.String("err", err.Error()))
		for _, src := range claimed {
			st := runState{run: Run{ID: uuid.NewV7(), SourceID: src.ID, StartedAt: now, Outcome: OutcomeFetchError,
				ErrorCode: ptr("provider")}, noFault: true}
			if err := s.finishSocial(ctx, src, st, "", nil); err != nil {
				return "", err
			}
		}
		return "", nil
	}
	posts := cleanPosts(p, fr.Posts, asked, now)
	for i, src := range claimed {
		res.Accounts++
		ar, ok := fr.Accounts[*src.Handle]
		if !ok {
			ar.Status = AccountError
		}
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

// finishSocial writes a social run: the provider that answered, the
// cursor (only forward) and, for an account quiet for quietAfter, a later
// next run; the rest as every run (finishTx: fail count, pause).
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
		now := s.now()
		if cur.NextRunAt != nil && (cur.CursorAt == nil || now.Sub(*cur.CursorAt) > quietAfter) && st.run.Outcome == OutcomeOK {
			next := now.Add(cur.Interval() * quietFactor)
			cur.NextRunAt = &next
		}
		return s.finishTx(ctx, cur, st)
	})
}

func (s *service) socialPoll(ctx context.Context) error {
	res, err := s.RunSocialPoll(ctx)
	if res.Accounts > 0 || res.Stopped == stopSpendCap || res.Stopped == stopExtractor || err != nil {
		attrs := []slog.Attr{slog.Int("accounts", res.Accounts), slog.Int("posts", res.Posts), slog.Int("calls", res.Calls),
			slog.String("stopped", res.Stopped)}
		if err != nil {
			attrs = append(attrs, slog.String("err", err.Error()))
		}
		s.d.Log.LogAttrs(ctx, slog.LevelInfo, "ingest social poll", attrs...)
	}
	return err
}
