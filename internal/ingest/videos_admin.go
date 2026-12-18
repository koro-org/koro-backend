package ingest

import (
	"context"
	"errors"
	"log/slog"
	"uuid"

	"koro/internal/authz"
	"koro/internal/platform/problem"
)

// What an admin gives of a YouTube channel and what a key changes (BE-270).
//
// A channel's source is its feed by ID (feed_sites.go). Its page
// (youtube.com/channel/UC…) names the ID: feedSourceURL turns it into the
// feed. Its handle (youtube.com/@name) does not: only YouTube knows which
// channel has it, so channelFeedURL asks the VideoFeed (channels.list, one
// unit of the day's quota, under the same budget as the reads). Without a
// VideoFeed (no API key) a handle is a 422 that says to give the channel's
// page; nothing of YouTube is ever fetched for it.
//
// A channel source added while no VideoFeed was configured paused on its
// first run (robots, youtube_api_off: YouTube's robots.txt refuses the free
// feed). Once a key is configured, resumeChannels starts those sources again
// by itself, at the first fetch_due tick of the process: the pause only said
// that the free feed may not be read, and with a key the channel is read
// through the official API (Q-112), which robots.txt does not govern. Every
// other pause stays (an admin's, also one set on a paused channel: liftable; an
// opt-out, failures, a claim, a match under review), a channel that opted out
// stays paused, and one whose club claimed its profile meanwhile pauses for
// that instead: the club speaks for itself. Without a key nothing
// is resumed (the next run would pause it again).

// Messages of a refused handle (problem detail at body.url).
const (
	msgHandleInvalid = "not a YouTube handle (@ and 3–30 letters, digits, '.', '_' or '-')"
	msgHandleNoKey   = "a YouTube handle is found through the YouTube Data API, which has no key here: " +
		"give the channel's page instead (youtube.com/channel/UC…, under About › Share channel › Copy channel ID)"
	msgHandleUnknown = "no public YouTube channel has this handle"
	msgHandleQuota   = "the YouTube Data API's quota of the day is spent: try again after its reset, " +
		"or give the channel's page (youtube.com/channel/UC…)"
	msgHandleBusy = "the YouTube Data API did not answer: try again later, or give the channel's page " +
		"(youtube.com/channel/UC…)"
)

// channelFeedURL returns raw as it is, or the feed URL of the channel a
// YouTube handle names: 422 (ingest.url_not_allowed) for no key, an invalid
// handle or one no channel has; 503 when the quota is spent (Retry-After:
// the reset) or the API does not answer.
func (s *service) channelFeedURL(ctx context.Context, raw string) (string, error) {
	handle := youtubeHandleOf(raw)
	if handle == "" {
		return raw, nil
	}
	refuse := func(msg string) error {
		return ErrURLNotAllowed.WithFields(problem.FieldError{Location: "body.url", Message: msg})
	}
	switch {
	case !youtubeAtHandleRe.MatchString(handle):
		return "", refuse(msgHandleInvalid)
	case s.d.Videos == nil:
		return "", refuse(msgHandleNoKey)
	case !s.videos.take(s.now(), s.d.Config.YouTubeDailyQuota, handleUnits):
		s.m.video(videoBudget, 0)
		return "", s.handleUnavailable(ErrVideoQuota)
	}
	ch, err := s.d.Videos.ChannelByHandle(ctx, handle)
	s.videoCalled(ctx, ch.Units, err)
	switch {
	case errors.Is(err, ErrChannelNotFound):
		return "", refuse(msgHandleUnknown)
	case err != nil:
		return "", s.handleUnavailable(err)
	case !youtubeChannelRe.MatchString(ch.ChannelID):
		return "", refuse(msgHandleUnknown)
	}
	return channelFeedOf(ch.ChannelID), nil
}

// handleUnavailable is the 503 of a handle the VideoFeed could not resolve.
func (s *service) handleUnavailable(err error) error {
	out := errUnavailable.Wrap(err)
	if errors.Is(err, ErrVideoQuota) {
		now := s.now()
		_, reset := quotaDay(now)
		return out.WithRetryAfter(reset.Add(quotaResetMargin).Sub(now)).
			WithFields(problem.FieldError{Location: "body.url", Message: msgHandleQuota})
	}
	return out.WithFields(problem.FieldError{Location: "body.url", Message: msgHandleBusy})
}

// resumeChannels starts again, once per process with a VideoFeed, the
// channel sources that paused on robots.txt (the comment above). A failure
// is retried at the next tick.
func (s *service) resumeChannels(ctx context.Context) error {
	if s.d.Videos == nil || s.channelsResumed.Load() {
		return nil
	}
	off, n := false, 0
	domains := feedSiteFor(PlatformYouTube).domains
	var after *uuid.UUID
	for {
		srcs, err := s.d.Store.ListSources(ctx, SourceFilter{Enabled: &off, Domains: domains}, after, purgeBatch)
		if err != nil {
			return err
		}
		for _, src := range srcs {
			if !s.channelOff(src) {
				continue
			}
			ok, err := s.resumeChannel(ctx, src.ID)
			if err != nil {
				return err
			}
			if ok {
				n++
			}
		}
		if len(srcs) < purgeBatch {
			break
		}
		after = &srcs[len(srcs)-1].ID
	}
	s.channelsResumed.Store(true)
	if n > 0 {
		s.d.Log.LogAttrs(ctx, slog.LevelInfo, "ingest youtube channels resumed through the data api",
			slog.Int("sources", n), slog.String("provider", s.d.Videos.Name()))
	}
	return nil
}

// channelOff reports whether src is a channel the VideoFeed reads that
// paused on robots.txt.
func (s *service) channelOff(src Source) bool {
	return !src.Enabled && src.PausedReason != nil && *src.PausedReason == PausedRobots && s.videoChannel(src) != ""
}

// resumeChannel starts one paused channel (locked, checked again: a run or
// an admin may have changed it since the list) unless it opted out; audited
// as the system's ingest.source.update.
func (s *service) resumeChannel(ctx context.Context, id uuid.UUID) (bool, error) {
	resumed := false
	err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		src, err := s.d.Store.LockSource(ctx, id)
		if errors.Is(err, errNotFound) {
			return nil
		}
		if err != nil || !s.channelOff(src) {
			return err
		}
		if out, err := s.sourceOptedOut(ctx, src); err != nil || out {
			return err
		}
		if src.ClubOrgID != nil {
			claimed, err := s.claimedClub(ctx, *src.ClubOrgID)
			if err != nil {
				return err
			}
			if claimed {
				src.PausedReason = ptr(PausedClaimed)
				return s.d.Store.UpdateSource(ctx, src)
			}
		}
		now := s.now()
		src.Enabled, src.PausedReason, src.FailCount, src.NextRunAt = true, nil, 0, &now
		if err := s.d.Store.UpdateSource(ctx, src); err != nil {
			return err
		}
		resumed = true
		return s.auditSource(ctx, authz.SystemActor(FetchDueJobName), authz.IngestSourceUpdate, src,
			map[string]any{"enabled_before": false, "paused_reason_before": string(PausedRobots),
				"resumed_by": s.d.Videos.Name()})
	})
	return resumed, err
}

// feedSiteFor returns the feed platform p (nil: none).
func feedSiteFor(p Platform) *feedSite {
	for i := range feedSites {
		if feedSites[i].platform == p {
			return &feedSites[i]
		}
	}
	return nil
}
