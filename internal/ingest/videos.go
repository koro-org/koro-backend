package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"regexp"
	"sync"
	"time"
)

// A YouTube channel's source read through a VideoFeed (BE-262, Q-112). The
// source is still the rss adapter's channel feed URL (BE-225: one canonical
// address per channel, the opt-outs by channel ID); only what reads it
// changes. The uploads are the run's page (videosMediaType, JSON): the body
// hash spares an unchanged channel's parse, and youtubeEvents reads it with
// the feed's rule (videoEvents).
//
// The quota: the Data API grants a project a number of units a day (10,000
// by default), counted by Google and reset at midnight Pacific time. The
// service keeps the day's count of what its calls cost (in this process;
// Google's count stays the authority) and stops before
// Config.YouTubeDailyQuota: a source that would go over it, or that Google
// refused for the quota, is put off to the next day without a failure. A
// rate limit or a key Google refuses is not the channel's fault either; a
// channel that is gone is (http_error 404, the source pauses after
// FailLimit runs).

// UploadsRequest asks a VideoFeed for a channel's uploads.
type UploadsRequest struct {
	// ChannelID is the channel's ID (UC and 22 characters, as YouTube
	// writes it).
	ChannelID string
	// Max bounds the videos (1–maxUploads).
	Max int
}

// ChannelUploads is a channel's answer: its title (what the club checks
// read, like a feed's header) and its videos.
type ChannelUploads struct {
	Title  string  `json:"title"`
	Videos []Video `json:"videos"`
	// Units is what the call cost of the daily quota.
	Units int `json:"-"`
}

// ChannelHandle is the channel a handle names.
type ChannelHandle struct {
	// ChannelID is the channel's ID (UC and 22 characters).
	ChannelID string
	// Units is what the call cost of the daily quota.
	Units int
}

// youtubeAtHandleRe is a channel's handle as its page's path writes it:
// @ and 3–30 letters, digits, '.', '_' or '-' (YouTube's rule).
var youtubeAtHandleRe = regexp.MustCompile(`^@[\p{L}\p{N}._-]{3,30}$`)

// Video is one public upload of a channel (untrusted text).
type Video struct {
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	Description string    `json:"description"`
	PublishedAt time.Time `json:"published_at"`
}

// VideoFeed errors.
var (
	// ErrChannelNotFound: the channel, or its uploads, does not exist (or
	// is not public).
	ErrChannelNotFound = errors.New("ingest: the channel was not found")
	// ErrVideoQuota: the day's quota is spent (Google's quotaExceeded, or
	// the service's own count).
	ErrVideoQuota = errors.New("ingest: the video provider's daily quota is spent")
	// ErrVideoRateLimited: too many requests for now (not the day's quota).
	ErrVideoRateLimited = errors.New("ingest: the video provider is rate limiting")
	// ErrVideoAuth: the provider refused Koro's key or project (invalid,
	// restricted, the API not enabled): an operator's to fix.
	ErrVideoAuth = errors.New("ingest: the video provider refused the key")
)

// Bounds of a channel's read.
const (
	// videosMediaType is the content type of the uploads page.
	videosMediaType = "application/vnd.koro.youtube-uploads+json"
	// maxUploads is the videos read per run: one page of the API (50), the
	// latest uploads (a feed held 15).
	maxUploads = 50
	// maxVideoDescription bounds a description (bytes; YouTube's own limit
	// is 5,000): a video over it is not read.
	maxVideoDescription = 16 << 10
	// uploadsMaxUnits is the most one read costs (channels.list and
	// playlistItems.list, 1 unit each): the budget a run needs left.
	uploadsMaxUnits = 2
	// handleUnits is what finding a channel by its handle costs
	// (channels.list).
	handleUnits = 1
	// quotaResetMargin waits a little past Google's midnight.
	quotaResetMargin = 5 * time.Minute
)

// Run error codes of a channel read.
const (
	// codeVideoQuota: the day's quota is spent; the source runs after the
	// reset (no failure).
	codeVideoQuota = "youtube_quota"
	// codeVideoRateLimited: the provider asked to slow down (no failure).
	codeVideoRateLimited = "youtube_rate_limited"
	// codeVideoAuth: the provider refused Koro's key (no failure; an
	// alarm).
	codeVideoAuth = "youtube_key_refused"
	// codeVideoOff: a channel feed refused by robots.txt while no
	// VideoFeed is configured (INGEST_YOUTUBE_API_KEY unset): the admin's
	// hint of why the source paused.
	codeVideoOff = "youtube_api_off"
)

// videoOutcome is a VideoFeed call's outcome (koro_ingest_youtube_calls_total).
type videoOutcome string

const (
	videoOK          videoOutcome = "ok"
	videoNotFound    videoOutcome = "not_found"
	videoQuotaSpent  videoOutcome = "quota"
	videoRateLimited videoOutcome = "rate_limited"
	videoAuth        videoOutcome = "auth"
	videoFailed      videoOutcome = "failed"
	// videoBudget: not called, the service's count reached the budget.
	videoBudget videoOutcome = "budget"
)

// allVideoOutcomes fixes the metric label order.
var allVideoOutcomes = [...]videoOutcome{videoOK, videoNotFound, videoQuotaSpent, videoRateLimited, videoAuth, videoFailed,
	videoBudget}

func (c *counters) video(o videoOutcome, units int) {
	for i, x := range allVideoOutcomes {
		if x == o {
			c.videoCalls[i].Add(1)
		}
	}
	c.videoUnits.Add(int64(units))
}

// videoQuota is the day's count of the units spent (Pacific time day).
type videoQuota struct {
	mu    sync.Mutex
	day   string
	used  int
	spent bool // Google said the quota is spent
}

// pacific is the time zone of the Data API's quota day; without tzdata a
// fixed UTC-8 (its standard time: the day then ends an hour later in summer,
// never earlier).
var pacific = func() *time.Location {
	if loc, err := time.LoadLocation("America/Los_Angeles"); err == nil {
		return loc
	}
	return time.FixedZone("PST", -8*60*60)
}()

// quotaDay returns the quota day of now and the time it resets.
func quotaDay(now time.Time) (string, time.Time) {
	l := now.In(pacific)
	next := time.Date(l.Year(), l.Month(), l.Day()+1, 0, 0, 0, 0, pacific)
	return l.Format(time.DateOnly), next.UTC()
}

// take reports whether a call that costs at most need units fits the day's
// budget; false when the budget (or Google) says no.
func (q *videoQuota) take(now time.Time, budget, need int) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if day, _ := quotaDay(now); day != q.day {
		q.day, q.used, q.spent = day, 0, false
	}
	return !q.spent && q.used+need <= budget
}

// spend counts what a read cost; quota marks the day spent.
func (q *videoQuota) spend(now time.Time, units int, quota bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if day, _ := quotaDay(now); day != q.day {
		q.day, q.used, q.spent = day, 0, false
	}
	q.used += units
	q.spent = q.spent || quota
}

// videoChannel returns the channel ID of a source a VideoFeed reads: a
// YouTube channel feed of the rss adapter while one is configured ("" for
// every other source).
func (s *service) videoChannel(src Source) string {
	if s.d.Videos == nil || src.Adapter != AdapterRSS {
		return ""
	}
	p, _, feed := feedAccountOf(src.URL)
	if p != PlatformYouTube || feed == "" {
		return ""
	}
	u, err := url.Parse(feed)
	if err != nil {
		return ""
	}
	return u.Query().Get("channel_id")
}

// readChannel reads a channel's uploads as the run's page. A channel that is
// gone is a 404 page (the source's failure); the quota, a rate limit and a
// refused key are the VideoFeed errors (runSource: no failure).
func (s *service) readChannel(ctx context.Context, src Source, channel string) (Page, error) {
	if !s.videos.take(s.now(), s.d.Config.YouTubeDailyQuota, uploadsMaxUnits) {
		s.m.video(videoBudget, 0)
		return Page{}, ErrVideoQuota
	}
	up, err := s.d.Videos.Uploads(ctx, UploadsRequest{ChannelID: channel, Max: maxUploads})
	s.videoCalled(ctx, up.Units, err)
	switch {
	case errors.Is(err, ErrChannelNotFound):
		return Page{URL: src.URL, Status: 404}, nil
	case err != nil:
		return Page{}, err
	}
	if len(up.Videos) > maxUploads {
		up.Videos = up.Videos[:maxUploads]
	}
	body, err := json.Marshal(up)
	if err != nil {
		return Page{}, err
	}
	return Page{URL: src.URL, Status: 200, ContentType: videosMediaType, Body: body}, nil
}

// videoCalled counts a VideoFeed call: its units against the day's budget
// (Google's quotaExceeded spends the day), its outcome, and the log of a
// spent quota or of a refused key (an alarm).
func (s *service) videoCalled(ctx context.Context, units int, err error) {
	units = max(units, 0)
	s.videos.spend(s.now(), units, errors.Is(err, ErrVideoQuota))
	o := videoOK
	switch {
	case errors.Is(err, ErrChannelNotFound):
		o = videoNotFound
	case errors.Is(err, ErrVideoQuota):
		o = videoQuotaSpent
		s.d.Log.LogAttrs(ctx, slog.LevelWarn, "ingest video provider quota spent: channels wait for the reset",
			slog.String("provider", s.d.Videos.Name()))
	case errors.Is(err, ErrVideoRateLimited):
		o = videoRateLimited
	case errors.Is(err, ErrVideoAuth):
		o = videoAuth
		s.d.Log.LogAttrs(ctx, slog.LevelError, "ingest video provider refused the key", slog.Bool("alarm", true),
			slog.String("provider", s.d.Videos.Name()))
	case err != nil:
		o = videoFailed
	}
	s.m.video(o, units)
}

// fetchSource reads a source's page: a channel through the VideoFeed, every
// other source through the Fetcher.
func (s *service) fetchSource(ctx context.Context, src Source, adapter SourceAdapter) (Page, error) {
	if channel := s.videoChannel(src); channel != "" {
		return s.readChannel(ctx, src, channel)
	}
	return s.d.Fetcher.Fetch(ctx, FetchRequest{
		URL: src.URL, ETag: deref(src.ETag), LastModified: deref(src.LastModified), Accept: adapter.Accept(),
	})
}
