package ingest

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"
	"uuid"

	"koro/internal/directory"
	"koro/internal/platform/db"
	"koro/internal/platform/problem"
)

// fetchJob is the system actor of the runs (audit of the imported clubs).
const fetchJob = "ingest.fetch_due"

// oneOffLease is how long a one-off source (a sitemap's page) waits after
// a failed run before it is tried again.
const oneOffLease = time.Hour

// Run error codes of BE-216 (ingest_runs.error_code).
const (
	// codeExtractorOff: no language model is configured and the page
	// states no event field by field (BE-217: a structured page is read
	// without one), so nothing reads it; not a failure of the source (no
	// fail_count, no pause): it runs again when a key is set.
	codeExtractorOff = "extractor_off"
	// codeContentMismatch: a club's own site no longer reads as the
	// club's (health.go); the source pauses (content_mismatch).
	codeContentMismatch = "content_mismatch"
	// codeRobotsUnreachable: the robots.txt of the source's host or of a
	// redirect's target could not be read; nothing is decided.
	codeRobotsUnreachable = "robots_unreachable"
	// codeLinktreeOff: a Linktree page while reading them is off
	// (Config.LinktreeEnabled): nothing was requested, the source pauses.
	codeLinktreeOff = "linktree_off"
	// codeProviderOff: no provider reads the platform of a social source (none
	// is configured, or its key is missing; said at start): nothing was asked
	// for. Not the source's failure: it runs once there is one.
	codeProviderOff = "provider_off"
)

// TickResult summarises one fetch_due run.
type TickResult struct {
	Runs    int // sources fetched (or refused by robots.txt)
	Skipped int // due sources left for a later tick (host gap, budget)
}

// RunDue implements Service: the due sources, earliest first, at most one
// per host per tick and none of a host fetched less than the gap (the
// host's Crawl-delay when longer) ago, until the tick budget is spent.
func (s *service) RunDue(ctx context.Context) (TickResult, error) {
	var res TickResult
	cfg := s.d.Config
	if !cfg.FetchEnabled {
		return res, nil
	}
	if err := s.resumeChannels(ctx); err != nil { // never in the way of the other sources
		s.d.Log.LogAttrs(ctx, slog.LevelError, "ingest youtube channels not resumed: tried again at the next tick",
			slog.String("err", err.Error()))
	}
	start := s.d.Clock.Now()
	due, err := s.d.Store.DueSources(ctx, s.now(), cfg.TickBatch)
	if err != nil {
		return res, err
	}
	hosts := make([]string, 0, len(due))
	for _, src := range due {
		hosts = append(hosts, src.Host)
	}
	last, err := s.d.Store.HostLastFetched(ctx, hosts)
	if err != nil {
		return res, err
	}
	used := map[string]bool{}
	for _, src := range due {
		if ctx.Err() != nil || s.d.Clock.Now().Sub(start) > cfg.TickBudget {
			res.Skipped += len(due) - res.Runs - res.Skipped
			break
		}
		adapter := s.d.Adapters[src.Adapter]
		if used[src.Host] || s.tooSoon(last, src.Host, cfg.HostGap) {
			res.Skipped++
			continue
		}
		used[src.Host] = true
		if adapter == nil || adapter.Accept() == nil {
			if err := s.finishUnfetched(ctx, src, OutcomeUnsupported, "", nil); err != nil {
				return res, err
			}
			res.Runs++
			continue
		}
		if src.Adapter == AdapterLinktree && !cfg.LinktreeEnabled {
			// Its robots.txt refuses every robot: not even that is asked (BE-273).
			if err := s.finishUnfetched(ctx, src, OutcomeRobotsDenied, codeLinktreeOff, ptr(PausedRobots)); err != nil {
				return res, err
			}
			res.Runs++
			continue
		}
		// A channel read through a VideoFeed is no crawl: its robots.txt is
		// not asked (BE-262).
		verdict, err := RobotsVerdict{Allowed: true}, error(nil)
		// Nor is a Linktree page's: read once for discovery, knowingly, where
		// that is turned on (Config.LinktreeEnabled; R-006 §8 K-8, BE-223).
		if s.videoChannel(src) == "" && src.Adapter != AdapterLinktree {
			verdict, err = s.d.Fetcher.Robots(ctx, src.URL)
		}
		var outcome Outcome
		var code string
		var pause *PausedReason
		switch {
		case errors.Is(err, ErrBlocked):
			outcome = OutcomeBlocked
		case err != nil, verdict.Unreachable:
			outcome, code = OutcomeFetchError, codeRobotsUnreachable
		case !verdict.Allowed:
			outcome, pause = OutcomeRobotsDenied, ptr(PausedRobots)
			if p, _, _ := feedAccountOf(src.URL); p == PlatformYouTube {
				code = codeVideoOff // no API key: why the channel pauses
			}
		}
		if outcome != "" {
			if err := s.finishUnfetched(ctx, src, outcome, code, pause); err != nil {
				return res, err
			}
			res.Runs++
			continue
		}
		if verdict.CrawlDelay > cfg.HostGap && s.tooSoon(last, src.Host, verdict.CrawlDelay) {
			res.Skipped++
			continue
		}
		claimed, ok, err := s.claim(ctx, src.ID)
		if err != nil {
			return res, err
		}
		if !ok {
			continue // another tick took it, or an admin changed it
		}
		if err := s.runSource(ctx, claimed, adapter); err != nil {
			return res, err
		}
		res.Runs++
	}
	return res, nil
}

// errExtractorOff: no language model is configured (Deps.Extractor nil).
var errExtractorOff = errors.New("ingest: no language model is configured")

// extractorName names the extractor for logs ("off" without one).
func (s *service) extractorName() string {
	if s.d.Extractor == nil {
		return "off"
	}
	return s.d.Extractor.Name()
}

// tooSoon reports whether host was fetched less than gap ago.
func (s *service) tooSoon(last map[string]time.Time, host string, gap time.Duration) bool {
	t, ok := last[host]
	return ok && s.d.Clock.Now().Sub(t) < gap
}

// claim takes a due source for this run: still enabled and due, its account
// not opted out, its next
// run moved on (a concurrent tick skips it) and last_fetched_at set now
// (the host gap of every other tick).
func (s *service) claim(ctx context.Context, id uuid.UUID) (Source, bool, error) {
	var out Source
	ok := false
	err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		src, err := s.d.Store.LockSource(ctx, id)
		if errors.Is(err, errNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		now := s.now()
		if !src.Enabled || src.NextRunAt == nil || src.NextRunAt.After(now) {
			return nil
		}
		// The opt-out paused the source already; this is the second lock.
		optedOut, err := s.sourceOptedOut(ctx, src)
		if err != nil {
			return err
		}
		if optedOut {
			_, err := s.pauseOptedOut(ctx, src.ID)
			return err
		}
		// Nor its account, when a club's connection reads it (BE-226).
		elsewhere, err := s.readElsewhere(ctx, src)
		if err != nil {
			return err
		}
		if elsewhere != "" {
			src.Enabled, src.PausedReason, src.NextRunAt = false, &elsewhere, nil
			return s.d.Store.UpdateSource(ctx, src)
		}
		next := now.Add(max(src.Interval(), oneOffLease))
		src.NextRunAt, src.LastFetchedAt = &next, &now
		if err := s.d.Store.UpdateSource(ctx, src); err != nil {
			return err
		}
		out, ok = src, true
		return nil
	})
	return out, ok, err
}

// runState is what one run learned, written by finish.
type runState struct {
	run          Run
	hash         []byte
	etag, lastMd string
	yield        int
	pause        *PausedReason
	// noFault: a failed outcome that is not the source's fault
	// (extractor_off): no fail_count, no pause.
	noFault bool
	// published: the events of the run that are public at once (social posts).
	published int
	// forget: the page went to an extractor that never publishes: the
	// conditional GET state and the body hash are cleared so that a
	// publishing extractor reads the page again (BE-216).
	// BE-225: so does a source that holds later events than were taken
	// (Parsed.Rolling).
	forget bool
	// quiet: the source said itself that it has no event (Parsed.Quiet).
	quiet bool
	// suspect: the page raised a suspicion (review.go siteSuspicion): its
	// events wait for review (BE-233).
	suspect siteCheck
	// notBefore: the source runs again no earlier (the video provider's
	// quota reset; BE-262).
	notBefore *time.Time
}

// runSource fetches, parses and stores one claimed source.
func (s *service) runSource(ctx context.Context, src Source, adapter SourceAdapter) error {
	st := runState{run: Run{ID: uuid.NewV7(), SourceID: src.ID, StartedAt: s.now()}}
	page, err := s.fetchSource(ctx, src, adapter)
	if page.Status != 0 {
		status := page.Status
		st.run.HTTPStatus = &status
	}
	st.run.Bytes = len(page.Body)
	switch {
	case errors.Is(err, ErrBlocked):
		st.run.Outcome = OutcomeBlocked
	case errors.Is(err, ErrRobotsDenied):
		// A redirect's target (BE-249): as if the source named it (RunDue).
		st.run.Outcome, st.pause = OutcomeRobotsDenied, ptr(PausedRobots)
	case errors.Is(err, ErrVideoQuota):
		_, reset := quotaDay(s.now())
		st.run.Outcome, st.run.ErrorCode, st.noFault = OutcomeFetchError, ptr(codeVideoQuota), true
		st.notBefore = ptr(reset.Add(quotaResetMargin))
	case errors.Is(err, ErrVideoRateLimited):
		st.run.Outcome, st.run.ErrorCode, st.noFault = OutcomeFetchError, ptr(codeVideoRateLimited), true
	case errors.Is(err, ErrVideoAuth):
		st.run.Outcome, st.run.ErrorCode, st.noFault = OutcomeFetchError, ptr(codeVideoAuth), true
	case err != nil:
		st.run.Outcome, st.run.ErrorCode = OutcomeFetchError, ptr(fetchErrorCode(err))
	case page.NotModified:
		st.run.Outcome = OutcomeNotModified
	case page.Status < 200 || page.Status > 299:
		st.run.Outcome = OutcomeHTTPError
	}
	if st.run.Outcome != "" {
		return s.finish(ctx, src, st)
	}
	page.At = s.now()
	st.etag, st.lastMd = page.ETag, page.LastModified
	hash := bodyHash(page.Body)
	if bytes.Equal(hash, src.ContentHash) {
		st.run.Outcome, st.hash = OutcomeUnchanged, hash
		return s.finish(ctx, src, st)
	}
	parsed, err := adapter.Parse(ctx, src, page)
	if err != nil {
		st.run.Outcome = OutcomeParseError
		return s.finish(ctx, src, st)
	}
	switch adapter.Kind() {
	case KindClubList:
		s.sinkClubs(ctx, src, parsed.Clubs, &st)
	default:
		if err := s.sinkChildren(ctx, src, parsed.Links, &st); err != nil {
			return err
		}
		if len(parsed.Docs) == 0 && parsed.stated() {
			// Nothing but what is gone: too little to judge the club's site by, so
			// a site that does not read as the club's is only not believed.
			if st.suspect = siteSuspicion(src.ClubOrgID != nil, page, nil); st.suspect == "" {
				st.suspect = s.clubSiteMismatch(ctx, src, page, nil)
			}
		}
		if len(parsed.Docs) > 0 { // an extractor's text or a structured event's evidence
			if why := s.clubSiteMismatch(ctx, src, page, parsed.Docs); why != "" {
				// A hijacked or moved club site (B-07): never read.
				st.run.Outcome, st.run.ErrorCode, st.pause = OutcomeParseError, ptr(codeContentMismatch), ptr(PausedContentMismatch)
				s.d.Log.LogAttrs(ctx, slog.LevelWarn, "ingest club site does not read as the club's: source paused",
					slog.Bool("alarm", true), slog.String("source_id", src.ID.String()), slog.String("host", src.Host),
					slog.String("check", string(why)))
				return s.finish(ctx, src, st)
			}
			if st.suspect = siteSuspicion(src.ClubOrgID != nil, page, parsed.Docs); st.suspect != "" {
				s.d.Log.LogAttrs(ctx, slog.LevelWarn, "ingest page looks suspect: its events wait for review",
					slog.String("source_id", src.ID.String()), slog.String("host", src.Host),
					slog.String("check", string(st.suspect)))
			}
		}
		if len(parsed.Profiles) > 0 && st.suspect == "" {
			// The accounts the club's page links (BE-223): never from a page
			// that does not read as the club's.
			n, err := s.discoverFromPage(ctx, src, parsed.Profiles)
			if err != nil {
				return err
			}
			if src.Adapter == AdapterLinktree {
				st.run.Found, st.run.Created, st.yield = len(parsed.Profiles), n, n
			}
		}
		switch {
		case parsed.stated():
			// Fields read in code (BE-217): never sent to the extractor,
			// read even without one.
			if err := s.sinkStructured(ctx, src, parsed, &st); err != nil {
				return err
			}
		case len(parsed.Docs) > 0:
			if err := s.extractEvents(ctx, src, parsed.Docs, &st); err != nil {
				st.run.Outcome, st.run.ErrorCode = OutcomeExtractError, ptr("extractor")
				if errors.Is(err, errExtractorOff) {
					st.run.ErrorCode, st.noFault = ptr(codeExtractorOff), true
				}
				if errors.Is(err, errSpendCap) {
					st.run.ErrorCode, st.noFault = ptr(codeSpendCap), true
				}
				s.d.Log.LogAttrs(ctx, slog.LevelWarn, "ingest extraction failed", slog.String("source_id", src.ID.String()),
					slog.String("extractor", s.extractorName()), slog.String("err", err.Error()))
				return s.finish(ctx, src, st)
			}
		}
	}
	st.run.Found += parsed.Refused
	st.run.Rejected += parsed.Refused
	s.m.rejected.Add(int64(parsed.Refused))
	st.run.Outcome, st.hash, st.quiet = OutcomeOK, hash, parsed.Quiet
	st.forget = st.forget || parsed.Rolling
	return s.finish(ctx, src, st)
}

// fetchErrorCode names a fetch failure for the run log (no URL, no body).
func fetchErrorCode(err error) string {
	switch {
	case errors.Is(err, ErrTooLarge):
		return "too_large"
	case errors.Is(err, ErrContentType):
		return "content_type"
	case errors.Is(err, ErrRobotsUnreachable):
		return codeRobotsUnreachable
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	return "network"
}

// finishUnfetched records a run that fetched nothing (unsupported,
// blocked, robots), pausing the source when pause is set.
func (s *service) finishUnfetched(ctx context.Context, src Source, o Outcome, code string, pause *PausedReason) error {
	now := s.now()
	st := runState{run: Run{ID: uuid.NewV7(), SourceID: src.ID, StartedAt: now, Outcome: o}, pause: pause,
		noFault: code == codeExtractorOff || code == codeSpendCap || code == codeProviderOff || code == codeClubInactive}
	if code != "" {
		st.run.ErrorCode = &code
	}
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		cur, err := s.d.Store.LockSource(ctx, src.ID)
		if errors.Is(err, errNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		next := now.Add(max(cur.Interval(), oneOffLease))
		cur.NextRunAt = &next
		return s.finishTx(ctx, cur, st)
	})
}

// finish writes the run and the source's state in one transaction.
func (s *service) finish(ctx context.Context, src Source, st runState) error {
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		cur, err := s.d.Store.LockSource(ctx, src.ID)
		if errors.Is(err, errNotFound) {
			return nil // deleted while it ran
		}
		if err != nil {
			return err
		}
		if err := s.finishTx(ctx, cur, st); err != nil {
			return err
		}
		return s.settleMatch(ctx, src, cur)
	})
}

// finishTx applies one run to a locked source.
func (s *service) finishTx(ctx context.Context, cur Source, st runState) error {
	now := s.now()
	st.run.FinishedAt = now
	if st.run.FinishedAt.Before(st.run.StartedAt) {
		st.run.FinishedAt = st.run.StartedAt
	}
	o := st.run.Outcome
	s.m.run(o)
	code := string(o)
	cur.LastStatus = st.run.HTTPStatus
	switch {
	case !o.Failed():
		cur.FailCount, cur.LastOKAt, cur.LastError = 0, &now, nil
		switch {
		case st.forget:
			cur.ETag, cur.LastModified, cur.ContentHash = nil, nil, nil
		default:
			if st.etag != "" {
				cur.ETag = ptr(clip(st.etag, 200))
			}
			if st.lastMd != "" {
				cur.LastModified = ptr(clip(st.lastMd, 100))
			}
			if st.hash != nil {
				cur.ContentHash = st.hash
			}
		}
		switch {
		case o == OutcomeOK && (cur.Kind == KindSocial || st.quiet):
			// A quiet account yields nothing for weeks: no alarm (BE-221);
			// nor does an empty calendar (BE-225).
			cur.LastYield, cur.ZeroYieldRuns = &st.yield, 0
		case o == OutcomeOK:
			s.yieldWatch(ctx, &cur, st.yield)
		}
		if cur.IntervalSeconds == 0 && o != OutcomeUnsupported {
			cur.NextRunAt = nil // a one-off page is done
			if err := s.recheck(ctx, &cur); err != nil {
				return err
			}
		}
	case st.noFault:
		cur.LastError = &code
	case cur.oneOff() && cur.LastOKAt != nil && st.pause == nil:
		// An event's page that could be read before (recheck): its event stays
		// as it is, and the page is no broken source.
		cur.LastError, cur.NextRunAt = &code, nil
		if err := s.recheck(ctx, &cur); err != nil {
			return err
		}
	default:
		cur.FailCount++
		cur.LastError = &code
		if st.pause == nil && cur.FailCount >= s.d.Config.FailLimit {
			reason := PausedFailures
			st.pause = &reason
			s.m.pausedByFailures.Add(1)
			s.d.Log.LogAttrs(ctx, slog.LevelError, "ingest source paused after repeated failures", slog.Bool("alarm", true),
				slog.String("source_id", cur.ID.String()), slog.String("host", cur.Host), slog.String("outcome", code),
				slog.Int("fail_count", cur.FailCount))
		}
	}
	if st.notBefore != nil && cur.NextRunAt != nil && cur.NextRunAt.Before(*st.notBefore) {
		cur.NextRunAt = st.notBefore
	}
	if st.pause != nil && deref(cur.PausedReason) != PausedOptOut { // opted out while it ran: that pause stays
		cur.Enabled, cur.PausedReason = false, st.pause
	}
	if err := s.d.Store.UpdateSource(ctx, cur); err != nil {
		return err
	}
	return s.d.Store.InsertRun(ctx, st.run)
}

// recheckInterval is how often the page of an event that has not ended is read
// again (BE-250): its organiser may cancel or move it.
const recheckInterval = 24 * time.Hour

// recheck makes an event's own page due again while its event has not ended,
// unless an admin, a request or the club decided on it. An unchanged page
// costs a request (a conditional one when the site allows it), never the
// language model.
func (s *service) recheck(ctx context.Context, cur *Source) error {
	if !cur.oneOff() {
		return nil
	}
	now := s.now()
	evs, err := s.d.Store.ListEvents(ctx, EventFilter{SourceID: &cur.ID, EndsAfter: &now,
		Statuses: []Status{StatusImported, StatusPendingReview, StatusHidden}}, nil, maxItems)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(evs, func(e ImportedEvent) bool { return listed(e) || withdrawn(e) }) {
		cur.NextRunAt = ptr(now.Add(recheckInterval))
	}
	return nil
}

// yieldWatch keeps the yield of a successful run and raises the "getiri
// sıfırlandı" alarm when a source that yielded comes back empty
// ZeroYieldAlarm times in a row (the site's structure changed). A source
// that never yielded does not raise it (B-14, yieldedBefore).
func (s *service) yieldWatch(ctx context.Context, cur *Source, yield int) {
	cur.LastYield = &yield
	if yield > 0 {
		cur.ZeroYieldRuns = 0
		return
	}
	cur.ZeroYieldRuns++
	if cur.ZeroYieldRuns == s.d.Config.ZeroYieldAlarm && s.yieldedBefore(ctx, *cur) {
		s.m.zeroYieldAlarms.Add(1)
		s.d.Log.LogAttrs(ctx, slog.LevelWarn, "ingest source yields nothing anymore", slog.Bool("alarm", true),
			slog.String("source_id", cur.ID.String()), slog.String("host", cur.Host),
			slog.String("adapter", string(cur.Adapter)), slog.Int("empty_runs", cur.ZeroYieldRuns))
	}
}

// sinkChildren adds the pages a source named as sources of their own, on
// its host only: a sitemap's pages as one-off htmlpage sources, the feed a
// club's page names (Link.Adapter, BE-217) as a recurring one. A page is a
// run's yield; a known feed is not (the page names it on every run). Nothing is
// added of an account that opted out.
func (s *service) sinkChildren(ctx context.Context, src Source, links []Link, st *runState) error {
	if len(links) == 0 {
		return nil
	}
	if out, err := s.sourceOptedOut(ctx, src); err != nil || out {
		return err
	}
	for _, l := range links {
		u, host, err := ParseSourceURL(l.URL)
		if err != nil || host != src.Host || u == src.URL {
			continue
		}
		out, err := s.feedOptedOut(ctx, u)
		if err != nil {
			return err
		}
		if out {
			continue
		}
		now := s.now()
		parent := src.ID
		row := Source{
			ID: uuid.NewV7(), Kind: KindEvents, Adapter: AdapterHTMLPage, URL: u, Host: host, Label: src.Label,
			UniversityID: src.UniversityID, ClubOrgID: src.ClubOrgID, ParentID: &parent, Enabled: true, NextRunAt: &now,
			// The match of the source that named it (moveMatch).
			ClubVerified: src.ClubVerified, ClubMatchRefused: src.ClubMatchRefused,
		}
		if l.Adapter != "" && l.Adapter != AdapterHTMLPage {
			row.Adapter, row.IntervalSeconds = l.Adapter, int(s.d.Config.EventsInterval/time.Second)
		}
		_, created, err := s.d.Store.InsertSource(ctx, row)
		if err != nil {
			return err
		}
		st.run.Found++
		if created {
			st.run.Created++
		}
		if row.IntervalSeconds == 0 || created {
			st.yield++
		}
	}
	return nil
}

// extractEvents masks the documents, asks the extractor and stores its
// candidates (sinkCandidates; none when no extractor is configured:
// errExtractorOff).
func (s *service) extractEvents(ctx context.Context, src Source, docs []Document, st *runState) error {
	if s.d.Extractor == nil {
		return errExtractorOff
	}
	uni, err := s.d.Directory.GetUniversity(ctx, src.UniversityID)
	if err != nil {
		return err
	}
	docs = s.prepareDocs(src, docs)
	today := s.d.Clock.Now().In(s.loc)
	if s.d.Extractor.Publishable() {
		// Q-76: at the month's spend cap the language model is not called
		// (BE-221, fail closed); the page is read again later.
		over, err := s.overSpendCap(ctx)
		if err != nil {
			return err
		}
		if over {
			s.spendCapAlarm(ctx, FetchDueJobName)
			return errSpendCap
		}
	}
	x, err := s.d.Extractor.Extract(ctx, ExtractRequest{Docs: docs, Today: today, University: uni.Name})
	s.m.inputTokens.Add(int64(x.InputTokens))
	s.m.outputTokens.Add(int64(x.OutputTokens))
	st.run.InputTokens += x.InputTokens
	st.run.OutputTokens += x.OutputTokens
	s.recordUsage(ctx, callUsage{purpose: PurposeExtract, model: x.Model, sourceID: &src.ID, runID: &st.run.ID,
		input: x.InputTokens, output: x.OutputTokens, cacheRead: x.CacheReadTokens, cacheWrite: x.CacheWriteTokens})
	if err != nil {
		return err
	}
	modelRecords(src, docs, x.Candidates)
	return s.sinkCandidates(ctx, src, docs, x.Candidates, st, reading{publish: s.d.Extractor.Publishable(), model: true,
		reader: s.d.Extractor.Name()})
}

// reading is how the candidates of a page were read.
type reading struct {
	// publish is false for an extractor that never publishes (the fake one):
	// nothing is stored, the valid candidates are counted as withheld (BE-216).
	publish bool
	model   bool   // the language model read them
	reader  string // who read them (logs)
	// gone and series are what a structured source says no longer takes place
	// (Parsed.Gone, Parsed.Series; BE-250).
	gone   map[string]withdrawal
	series map[string]dateSpan
}

// sinkCandidates validates the candidates against their (masked)
// documents and stores the valid ones, the extractor's and the structured
// readers' alike: public (imported) when nothing holds them back, else
// pending_review with their reasons for a platform admin (Q-82,
// review.go: a structured event's 0.95 confidence does not let a
// sensitive or unreviewed club, an unverified club match, a suspect page
// or an evidence that does not show its facts through). A known event follows
// its source (BE-250, changes.go); after them all, what the source says is
// gone leaves the public list, unless the page is suspect.
func (s *service) sinkCandidates(ctx context.Context, src Source, docs []Document, cands []Candidate, st *runState, how reading) error {
	today := s.d.Clock.Now().In(s.loc)
	retention, err := s.eventRetention(ctx)
	if err != nil {
		return err
	}
	var book *recordBook
	if how.publish {
		if book, err = s.openBook(ctx, src); err != nil {
			return err
		}
	}
	withheld := 0
	for _, c := range cands {
		st.run.Found++
		ev, reason := validateCandidate(c, docs, today, s.loc, s.d.Config.MinConfidence)
		if reason != "" {
			st.run.Rejected++
			s.m.rejected.Add(1)
			if start, ok := candidateStart(c, s.loc); reason == rejectWindow && !how.model && ok {
				how.leave(c.Record, start)
			}
			continue
		}
		if !how.publish {
			withheld++
			s.m.withheld.Add(1)
			continue
		}
		ref := recordRef{id: c.Record, series: c.Series, model: how.model, text: docs[ev.Doc].Text,
			off: how.model && speaksOfChange(ev.Title+"\n"+ev.Evidence)}
		if how.model {
			ev.Title, _ = offTitle(ev.Title)
		}
		var got sunk
		e, err := s.importedEvent(ctx, src, docs[ev.Doc], ev, st.suspect, retention)
		if err == nil {
			got, err = s.sinkEvent(ctx, src, e, ref, book, s.webDedupe(src))
		}
		if err == nil && got.created && ev.PersonInTitle {
			// BE-219: a title that may name a person is never public at
			// once (person_in_title); the log carries no title.
			s.d.Log.LogAttrs(ctx, slog.LevelInfo, "ingest event held for review: its title may name a person",
				slog.String("source_id", src.ID.String()))
		}
		switch {
		case err != nil && problem.IsClientError(err):
			st.run.Rejected++
			s.m.rejected.Add(1)
		case err != nil:
			return err
		case got.created:
			st.run.Created++
			s.m.created.Add(1)
			if got.status == StatusPendingReview {
				s.m.queued.Add(1)
			}
		default:
			st.run.Updated++
		}
	}
	if how.publish && st.suspect == "" {
		if err := s.sweep(ctx, src, book, how.gone, how.series); err != nil {
			return err
		}
		if !src.oneOff() && len(cands) < maxItems { // a full list says nothing of what it left out
			if err := s.queueMoved(ctx, src, book, dayWritten(how.model, docs)); err != nil {
				return err
			}
		}
	}
	st.yield += st.run.Created + st.run.Updated + withheld
	// What an extractor that never publishes read is not remembered: a
	// publishing one must read the page again, even an unchanged one.
	st.forget = !how.publish
	if withheld > 0 {
		s.d.Log.LogAttrs(ctx, slog.LevelInfo, "ingest candidates withheld: this extractor never publishes",
			slog.String("source_id", src.ID.String()), slog.String("extractor", how.reader),
			slog.Int("withheld", withheld))
	}
	return nil
}

// leave notes that the event id is on a day outside the window.
func (r *reading) leave(id string, start time.Time) {
	if r.gone == nil {
		r.gone = map[string]withdrawal{}
	}
	r.gone[id] = withdrawal{start: start}
}

// candidateStart is the start a structured candidate states.
func candidateStart(c Candidate, loc *time.Location) (time.Time, bool) {
	day, err := time.ParseInLocation(time.DateOnly, strings.TrimSpace(c.StartDate), loc)
	if h, m, ok := clockTime(c.StartTime); ok {
		day = time.Date(day.Year(), day.Month(), day.Day(), h, m, 0, 0, loc)
	}
	return day.UTC(), err == nil
}

// dayWritten reports whether a text the language model read still writes a day
// (it may have missed an event); a structured source lists what it has.
func dayWritten(model bool, docs []Document) func(time.Time) bool {
	var texts [][]string
	return func(day time.Time) bool {
		if !model {
			return false
		}
		if texts == nil {
			for _, d := range docs {
				texts = append(texts, factTokens(d.Text))
			}
		}
		return slices.ContainsFunc(texts, func(toks []string) bool { return dayShown(day, toks) })
	}
}

// prepareDocs masks every document and keeps them within MaxTextChars (a
// document cut at the limit, the rest dropped).
func (s *service) prepareDocs(src Source, docs []Document) []Document {
	budget := s.d.Config.MaxTextChars
	out := make([]Document, 0, len(docs))
	for _, d := range docs {
		if budget <= 0 {
			break
		}
		d.Text = maskPersonalData(d.Text)
		if r := []rune(d.Text); len(r) > budget {
			d.Text = string(r[:budget])
		}
		budget -= len([]rune(d.Text))
		if src.ClubOrgID != nil && d.Organizer == "" {
			d.Organizer = src.Label
		}
		out = append(out, d)
	}
	return out
}

// eventRetention is the imported_event period (policy, else config).
func (s *service) eventRetention(ctx context.Context) (time.Duration, error) {
	if s.d.EventRetention != nil {
		d, err := s.d.EventRetention(ctx)
		if err != nil {
			return 0, err
		}
		if d > 0 {
			return d, nil
		}
	}
	return s.d.Config.EventRetention, nil
}

// dedupe is how an event without a record is compared with the known ones.
type dedupe struct {
	// near: also by its title and time, against the events of its club
	// (tekilleştirme v2): a social post's, or a club's feed's (BE-225).
	near bool
	// except: not against the events of this source (a calendar lists two
	// alike workshops of one day as two events).
	except *uuid.UUID
}

func (s *service) webDedupe(src Source) dedupe {
	if (src.Adapter == AdapterRSS || src.Adapter == AdapterFacebookEvents) && src.ClubOrgID != nil {
		return dedupe{near: true, except: &src.ID}
	}
	return dedupe{}
}

// sunk is what sinkEvent did.
type sunk struct {
	event   uuid.UUID
	status  Status // of the event now
	created bool
	changed change
	known   bool // the source had stated the event before, by this record
	poster  bool // the event has a poster
}

// sinkEvent stores one statement of a source. The event its record names
// follows it (restate). Without a record, there is one row per fingerprint (a
// second sighting completes it and keeps its status and its review reasons: a
// waiting event is the admin's to decide, a decided one stays decided); with
// how.near, the same event of the club is completed and the sighting kept, a
// near one waits (possible_duplicate). An event a source moved is still found
// by its former day. A new event is stored as built (e), held when its text
// speaks of a change. Nothing is stored once the source's account, or the
// post's owner, opted out.
func (s *service) sinkEvent(ctx context.Context, src Source, e ImportedEvent, ref recordRef, b *recordBook, how dedupe) (sunk, error) {
	var out sunk
	var rec EventRecord
	recorded := false
	err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		if ok, err := s.stillRead(ctx, src, e.OwnerKey); err != nil || !ok {
			return err
		}
		follow := func(old ImportedEvent, prev EventRecord) error {
			var err error
			rec, recorded, out.changed, err = s.restate(ctx, src, old, prev, e, ref, b)
			if err != nil || !recorded {
				return err
			}
			return s.d.Store.UpsertRecord(ctx, rec)
		}
		if prev, ok := b.known[string(b.recordKey(ref.id))]; ok && !b.stated[prev.ImportedEventID] {
			old, err := s.d.Store.LockEvent(ctx, prev.ImportedEventID)
			if err != nil && !errors.Is(err, errNotFound) {
				return err
			}
			// A club's event another club took over (shared_club.go) is not its own anymore.
			moved := src.ClubOrgID != nil && otherClub(old, e)
			if err == nil && !moved && s.sameOccasion(prev, old, e) {
				out.known = true
				return follow(old, prev)
			}
		}
		known, sim, err := s.knownAs(ctx, e, ref, b, how)
		if err != nil {
			return err
		}
		if known == nil || sim < dupMerge {
			row := e
			if known != nil && sim >= dupMaybe {
				row.Status = StatusPendingReview
				row.ReviewReasons = sortedReasons(append(slices.Clone(row.ReviewReasons), string(ReviewPossibleDuplicate)))
			}
			if ref.off {
				hold(&row, row.ReviewReasons)
			}
			if err := s.d.Store.InsertEvent(ctx, row); err != nil {
				return err
			}
			rec, recorded, out.created = b.recordOf(ref, e, row.ID), true, true
			return s.d.Store.UpsertRecord(ctx, rec)
		}
		old, err := s.d.Store.LockEvent(ctx, known.ID)
		if err != nil {
			return err
		}
		if how.near && (old.SourceID == nil || *old.SourceID != src.ID) {
			if err := s.sighting(ctx, old.ID, e); err != nil {
				return err
			}
		}
		prev, own := b.ofEvent(old.ID)
		if own && src.oneOff() && !prev.Withdrawn {
			b.stated[old.ID] = true // another page of the list has it: each page speaks of its own
		}
		if !own && old.SourceID != nil && *old.SourceID == src.ID {
			prev, own = b.recordOf(recordRef{}, old, old.ID), true // stored before the records
		}
		if sim == 1 && own && !b.stated[old.ID] && sameDay(prev.StartsAt, e.StartsAt, s.loc) {
			ref.other = ref.model && how.near
			return follow(old, prev) // the source's event under another ID
		}
		if ref.off && old.Status == StatusImported { // on another day: its own, the text names it as it was
			if !sameDay(old.StartsAt, e.StartsAt, s.loc) {
				e.StartsAt, e.AllDay, e.EndsAt = old.StartsAt, old.AllDay, old.EndsAt
			}
			return follow(old, b.recordOf(recordRef{}, old, old.ID))
		}
		rec, recorded = b.recordOf(ref, e, old.ID), true
		if err := s.d.Store.UpsertRecord(ctx, rec); err != nil {
			return err
		}
		return s.complete(ctx, old, e)
	})
	if err != nil && db.IsUnique(err) {
		return sunk{}, nil // a concurrent run stored it first
	}
	if err != nil {
		return sunk{}, err
	}
	if recorded {
		b.note(rec, out.created)
	}
	s.count(out.changed)
	if out.event = rec.ImportedEventID; out.event == uuid.Nil() {
		return out, nil
	}
	now, err := s.d.Store.GetEvent(ctx, out.event)
	out.status, out.poster = now.Status, now.ImageFileID != nil
	return out, err
}

// knownAs finds the event e may be without a record that names it, and how
// alike they are (1: the same). An event moved away from e's day is found by
// its former fingerprint, unless the source that moved it now names another
// event there.
func (s *service) knownAs(ctx context.Context, e ImportedEvent, ref recordRef, b *recordBook, how dedupe) (*ImportedEvent, float64, error) {
	var known *ImportedEvent
	sim := 0.0
	if how.near {
		var err error
		if known, sim, err = s.knownEvent(ctx, e, e.StartsAt.In(s.loc), how.except); err != nil {
			return nil, 0, err
		}
	} else if old, err := s.d.Store.EventByFingerprint(ctx, e.Fingerprint); err == nil {
		known, sim = &old, 1
	} else if !errors.Is(err, errNotFound) {
		return nil, 0, err
	}
	if known != nil && sim >= dupMerge {
		return known, sim, nil
	}
	moved, by, err := s.d.Store.EventByFormerFingerprint(ctx, e.Fingerprint)
	switch {
	case errors.Is(err, errNotFound):
		return known, sim, nil
	case err != nil:
		return nil, 0, err
	case by == b.scope && !strings.HasPrefix(ref.id, recordDay):
		return known, sim, nil
	}
	return &moved, 1, nil
}

// refreshed completes an event with a later sighting: an end, a place or
// a category it lacked and the later expiry, only from a sighting nothing
// held for review (BE-233: a doubtful page never adds a fact to a public
// event); last_seen_at always.
func refreshed(old, seen ImportedEvent) ImportedEvent {
	old.LastSeenAt = seen.LastSeenAt
	if seen.Status != StatusImported {
		return old
	}
	if old.EndsAt == nil && seen.EndsAt != nil {
		old.EndsAt = seen.EndsAt
	}
	if old.LocationText == nil {
		old.LocationText = seen.LocationText
	}
	if old.Category == CategoryOther && seen.Category != CategoryOther {
		old.Category = seen.Category
	}
	if seen.ExpiresAt.After(old.ExpiresAt) {
		old.ExpiresAt = seen.ExpiresAt
	}
	return old
}

// sinkClubs imports the entries of an official list, one transaction per
// club (a refused entry never stops the list), then marks the clubs the
// list no longer names. A field that fails (a social link) is dropped and
// the club still opens; a refused entry is logged with the field that
// refused it, the run's error_code names the field that refused the most
// ("rejected:<field>", the outcome stays ok) and more than a tenth refused
// raises an alarm (BE-215, saha testi B-01/B-02).
func (s *service) sinkClubs(ctx context.Context, src Source, clubs []ClubCandidate, st *runState) {
	seenSince := st.run.StartedAt
	refused := map[string]int{}
	for i, c := range clubs {
		st.run.Found++
		created, dropped, err := s.importClub(ctx, src, c)
		for _, f := range dropped {
			s.m.clubFieldsDropped.Add(1)
			s.d.Log.LogAttrs(ctx, slog.LevelInfo, "ingest club field dropped", slog.String("source_id", src.ID.String()),
				slog.Int("entry", i), slog.String("field", f))
		}
		switch {
		case err != nil:
			st.run.Rejected++
			s.m.clubsRejected.Add(1)
			field, reason := refusal(err)
			refused[field]++
			s.d.Log.LogAttrs(ctx, slog.LevelWarn, "ingest club entry refused", slog.String("source_id", src.ID.String()),
				slog.Int("entry", i), slog.String("field", field), slog.String("reason", reason), slog.String("err", err.Error()))
		case created:
			st.run.Created++
			s.m.clubsCreated.Add(1)
		default:
			st.run.Updated++
			s.m.clubsMatched.Add(1)
		}
	}
	st.yield += st.run.Created + st.run.Updated
	if len(refused) > 0 {
		st.run.ErrorCode = ptr(clip("rejected:"+mostRefused(refused), 64))
	}
	if st.run.Rejected*10 > st.run.Found {
		s.m.rejectedEntryAlarms.Add(1)
		s.d.Log.LogAttrs(ctx, slog.LevelWarn, "ingest list entries refused", slog.Bool("alarm", true),
			slog.String("source_id", src.ID.String()), slog.String("host", src.Host), slog.Int("found", st.run.Found),
			slog.Int("rejected", st.run.Rejected), slog.String("field", mostRefused(refused)))
	}
	if n, err := s.d.Store.MarkMissingClubs(ctx, src.ID, seenSince, s.now()); err != nil {
		s.d.Log.LogAttrs(ctx, slog.LevelWarn, "ingest missing clubs not marked", slog.String("source_id", src.ID.String()),
			slog.String("err", err.Error()))
	} else if n > 0 {
		s.d.Log.LogAttrs(ctx, slog.LevelInfo, "ingest clubs left the official list", slog.String("source_id", src.ID.String()),
			slog.Int("clubs", n))
	}
}

// refusal names why an entry was refused: the input location of a
// validation problem ("name", "social_links.twitter") and its message
// (never the input value, problem.Field), the code of another problem, or
// "internal" for a store error.
func refusal(err error) (field, reason string) {
	var pe *problem.Error
	if !errors.As(err, &pe) {
		return "internal", ""
	}
	if f := pe.Fields(); len(f) > 0 && f[0].Location != "" {
		return f[0].Location, f[0].Message
	}
	return pe.Code(), pe.Title()
}

// mostRefused is the field that refused the most entries (ties: the first
// by name).
func mostRefused(refused map[string]int) string {
	best := ""
	for f, n := range refused {
		if best == "" || n > refused[best] || (n == refused[best] && f < best) {
			best = f
		}
	}
	return best
}

// clubSocial checks a club's profile links one by one against directory's
// rule (02 §8.5): a link that fails is dropped (its field is returned)
// instead of sinking the club; at most MaxSocialLinks, by network name.
func clubSocial(in map[string]string) (map[string]string, []string) {
	out := map[string]string{}
	var dropped []string
	for _, k := range slices.Sorted(maps.Keys(in)) {
		link, err := directory.CleanSocialLink("social_links", k, in[k])
		if err != nil || len(out) >= directory.MaxSocialLinks {
			dropped = append(dropped, "social_links."+k)
			continue
		}
		out[k] = link
	}
	return out, dropped
}

// importClub opens or matches one club and keeps its imported_clubs row
// and its own site as an events source, in one transaction. A club the
// lists named before is found by its key in imported_clubs (even after its
// admin renamed it); a new name goes to directory (ClubImports: it matches
// the university's clubs by name or opens an unclaimed one). Nothing of an
// existing club's profile changes.
func (s *service) importClub(ctx context.Context, src Source, c ClubCandidate) (bool, []string, error) {
	name := clubDisplayName(c)
	key := directory.ClubNameKey(name)
	cat, review := clubCategory(c.SourceCategory, c.Name)
	social, dropped := clubSocial(c.Social)
	email, err := s.clubEmail(ctx, src.UniversityID, c.Email)
	if err != nil {
		return false, dropped, err
	}
	created := false
	err = s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		var orgID uuid.UUID
		known, err := s.d.Store.FindImportedClub(ctx, src.UniversityID, key)
		switch {
		case err == nil:
			orgID = known.ClubOrgID
		case errors.Is(err, errNotFound):
			if orgID, created, err = s.d.Directory.ImportClub(ctx, directory.ImportedClub{
				UniversityID: src.UniversityID, Name: name, Category: cat, WebsiteURL: httpsSite(c.Website),
				SocialLinks: social, Job: fetchJob,
			}); err != nil {
				return err
			}
			if created {
				if review, err = s.similarClubReview(ctx, src, orgID, key, review); err != nil {
					return err
				}
			}
		default:
			return err
		}
		now := s.now()
		row := ImportedClub{
			ClubOrgID: orgID, UniversityID: src.UniversityID, SourceID: &src.ID, NameKey: key,
			NeedsReview: review && created, FirstSeenAt: now, LastSeenAt: now, ContactEmail: email,
		}
		if l := strings.TrimSpace(c.SourceCategory); l != "" {
			row.SourceCategory = ptr(clip(l, 100))
		}
		if err := s.d.Store.UpsertImportedClub(ctx, row); err != nil {
			return err
		}
		if err := s.clubSiteSource(ctx, src, orgID, name, c.Website); err != nil {
			return err
		}
		// The accounts the official list names are the club's (BE-223
		// discovery path 1; verified).
		_, err = s.discoverAccounts(ctx, discovery{universityID: src.UniversityID, clubID: orgID, name: name,
			abbr: c.Abbr, via: FoundOfficialList, links: slices.Sorted(maps.Values(social))})
		return err
	})
	return created, dropped, err
}

// clubSiteSource adds a club's own site as an events source (a social
// profile or a URL the guard would never fetch is not one). The source of a
// claimed club starts paused (claimed): the club speaks for itself.
func (s *service) clubSiteSource(ctx context.Context, src Source, orgID uuid.UUID, name, site string) error {
	u, host, ok := fetchableSite(site)
	if !ok {
		return nil // a social profile or a URL the guard never fetches is not a source
	}
	if out, err := s.feedOptedOut(ctx, u); err != nil || out {
		return err // the club's page on a platform it left for good (BE-225)
	}
	row := s.newSource(SourceInput{
		Kind: KindEvents, Adapter: AdapterHTMLPage, URL: u, Label: clip(name, 120), UniversityID: src.UniversityID,
		ClubOrgID: &orgID, ClubVerified: true, // the official list names the site (R-006 §4.4)
	}, host)
	club, err := s.d.Directory.GetClub(ctx, orgID)
	if err != nil {
		return err
	}
	if club.ClaimStatus == directory.ClaimClaimed {
		reason := PausedClaimed
		row.Enabled, row.PausedReason, row.NextRunAt = false, &reason, nil
	}
	_, _, err = s.d.Store.InsertSource(ctx, row)
	return err
}

// fetchableSite returns a club's site as a source URL and its host, or
// ok=false for a social profile or a URL the guard never fetches.
func fetchableSite(site string) (string, string, bool) {
	if site == "" || isSocial(site) {
		return "", "", false
	}
	u, host, err := ParseSourceURL(site)
	return u, host, err == nil
}

// clubEmail keeps a club's address only when its domain is the source
// university's own (a group address of the university, not a person's
// private mailbox).
func (s *service) clubEmail(ctx context.Context, universityID uuid.UUID, addr string) (*string, error) {
	domain, ok := emailDomain(addr)
	if !ok {
		return nil, nil
	}
	uni, found, err := s.d.Directory.UniversityByEmailDomain(ctx, domain)
	if err != nil {
		return nil, err
	}
	if !found || uni != universityID {
		return nil, nil
	}
	a := strings.ToLower(strings.TrimSpace(addr))
	return &a, nil
}

// newSource builds a source row with the module's defaults: the
// interval of its kind, enabled per the environment, due now when enabled.
func (s *service) newSource(in SourceInput, host string) Source {
	now := s.now()
	interval := in.Interval
	if interval == 0 {
		switch in.Kind {
		case KindClubList:
			interval = s.d.Config.ListInterval
		case KindSocial:
			interval = s.d.Config.SocialInterval
			if in.Adapter == AdapterFacebookEvents {
				interval = eventPageInterval
			}
		default:
			interval = s.d.Config.EventsInterval
		}
	}
	src := Source{
		ID: uuid.NewV7(), Kind: in.Kind, Adapter: in.Adapter, URL: in.URL, Host: host, Label: in.Label,
		UniversityID: in.UniversityID, ClubOrgID: in.ClubOrgID, IntervalSeconds: int(interval / time.Second),
		Enabled: s.d.Config.SourceDefaultEnabled, ClubVerified: in.ClubOrgID != nil && in.ClubVerified,
	}
	if in.Enabled != nil {
		src.Enabled = *in.Enabled
	}
	if src.Enabled {
		src.NextRunAt = &now
	}
	return src
}

func ptr[T any](v T) *T { return &v }

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

// clip cuts s to n runes.
func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func round2(f float64) float64 { return float64(int(f*100+0.5)) / 100 }
