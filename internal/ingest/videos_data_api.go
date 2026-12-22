package ingest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"koro/internal/platform/httpclient"
)

// YouTubeDataConfig configures YouTubeDataFeed (INGEST_YOUTUBE_*; BE-262).
type YouTubeDataConfig struct {
	// APIKey is Koro's API key of the YouTube Data API v3
	// (INGEST_YOUTUBE_API_KEY_FILE): a key of a Google Cloud project with
	// the API enabled, no OAuth (only public data is read).
	APIKey string
	// BaseURL replaces https://www.googleapis.com/youtube/v3 (tests).
	BaseURL string
	// HTTPClient replaces the default client (tests).
	HTTPClient *http.Client
}

// YouTubeDataFeed is the VideoFeed of the YouTube Data API v3 (Q-112;
// developers.google.com/youtube/v3): per channel, channels.list (the title
// and the uploads playlist, 1 unit; remembered in this process) and
// playlistItems.list (the latest 50 uploads, 1 unit); a handle's channel
// is channels.list by forHandle (1 unit, BE-270). search.list (100
// units) is never used. The key travels in the X-Goog-Api-Key header, never
// in a URL. Only a video that is public, of the channel asked for, within
// the bounds and with its publication time is kept. A request is not
// retried (Google counts every request, a failed one too, and the next run
// tries again): the units a call reports are the requests it sent.
// Errors (the reason of Google's answer):
//   - quotaExceeded, dailyLimitExceeded: ErrVideoQuota;
//   - rateLimitExceeded, userRateLimitExceeded, HTTP 429: ErrVideoRateLimited;
//   - channelNotFound, playlistNotFound, HTTP 404, a channel without an
//     answer: ErrChannelNotFound;
//   - another 400, 401 or 403 (a key that is invalid, restricted, or of a
//     project without the API): ErrVideoAuth.
type YouTubeDataFeed struct {
	cfg  YouTubeDataConfig
	http providerHTTP

	mu       sync.Mutex
	channels map[string]channelInfo // channel ID → its title and uploads
}

var _ VideoFeed = (*YouTubeDataFeed)(nil)

// YouTubeDataProvider is the provider name of YouTubeDataFeed.
const YouTubeDataProvider = "youtube_data_api"

// maxKnownChannels bounds the remembered channels (the map starts over
// when full).
const maxKnownChannels = 10000

// youtubeUploadsRe is a channel's uploads playlist ID.
var youtubeUploadsRe = regexp.MustCompile(`^UU[A-Za-z0-9_-]{22}$`)

type channelInfo struct{ title, uploads string }

// NewYouTubeDataFeed builds the adapter; no key is an error.
func NewYouTubeDataFeed(cfg YouTubeDataConfig) (*YouTubeDataFeed, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("ingest: the youtube data_api feed needs an API key")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://www.googleapis.com/youtube/v3"
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	client := cfg.HTTPClient
	if client == nil {
		client = httpclient.New(30*time.Second, nil)
	}
	return &YouTubeDataFeed{cfg: cfg, channels: map[string]channelInfo{},
		http: providerHTTP{client: client, token: strings.TrimSpace(cfg.APIKey), keyHeader: "X-Goog-Api-Key",
			maxBody: 2 << 20}}, nil
}

// Name implements VideoFeed.
func (*YouTubeDataFeed) Name() string { return YouTubeDataProvider }

// googleError is the part of a Google API error read.
type googleError struct {
	Error struct {
		Errors []struct {
			Reason string `json:"reason"`
		} `json:"errors"`
	} `json:"error"`
}

type ytChannels struct {
	Items []ytChannel `json:"items"`
}

type ytChannel struct {
	ID      string `json:"id"`
	Snippet struct {
		Title string `json:"title"`
	} `json:"snippet"`
	ContentDetails struct {
		RelatedPlaylists struct {
			Uploads string `json:"uploads"`
		} `json:"relatedPlaylists"`
	} `json:"contentDetails"`
}

type ytPlaylistItems struct {
	Items []struct {
		Snippet struct {
			PublishedAt         string `json:"publishedAt"`
			Title               string `json:"title"`
			Description         string `json:"description"`
			VideoOwnerChannelID string `json:"videoOwnerChannelId"`
			ResourceID          struct {
				Kind    string `json:"kind"`
				VideoID string `json:"videoId"`
			} `json:"resourceId"`
		} `json:"snippet"`
		ContentDetails struct {
			VideoID          string `json:"videoId"`
			VideoPublishedAt string `json:"videoPublishedAt"`
		} `json:"contentDetails"`
		Status struct {
			PrivacyStatus string `json:"privacyStatus"`
		} `json:"status"`
	} `json:"items"`
}

// Uploads implements VideoFeed.
func (f *YouTubeDataFeed) Uploads(ctx context.Context, req UploadsRequest) (ChannelUploads, error) {
	var out ChannelUploads
	if !youtubeChannelRe.MatchString(req.ChannelID) {
		return out, ErrChannelNotFound
	}
	n := min(max(req.Max, 1), maxUploads)
	f.mu.Lock()
	info, known := f.channels[req.ChannelID]
	f.mu.Unlock()
	if !known {
		var ch ytChannels
		out.Units++
		if err := f.get(ctx, "channels", url.Values{"part": {"snippet,contentDetails"}, "id": {req.ChannelID},
			"maxResults": {"1"}}, &ch); err != nil {
			return out, err
		}
		i := slices.IndexFunc(ch.Items, func(c ytChannel) bool { return c.ID == req.ChannelID })
		if i < 0 || !youtubeUploadsRe.MatchString(ch.Items[i].ContentDetails.RelatedPlaylists.Uploads) {
			return out, ErrChannelNotFound
		}
		info = channelInfo{title: clip(ch.Items[i].Snippet.Title, maxVideoTitle),
			uploads: ch.Items[i].ContentDetails.RelatedPlaylists.Uploads}
		f.remember(req.ChannelID, info)
	}
	// A whole page whatever req.Max (the same unit): what is dropped below
	// does not take the place of a video kept.
	var items ytPlaylistItems
	out.Units++
	err := f.get(ctx, "playlistItems", url.Values{"part": {"snippet,contentDetails,status"}, "playlistId": {info.uploads},
		"maxResults": {strconv.Itoa(maxUploads)}}, &items)
	if errors.Is(err, ErrChannelNotFound) {
		f.forget(req.ChannelID) // its uploads moved or the channel went
	}
	if err != nil {
		return out, err
	}
	out.Title = info.title
	for _, it := range items.Items {
		sn := it.Snippet
		published, perr := time.Parse(time.RFC3339, it.ContentDetails.VideoPublishedAt)
		if perr != nil {
			continue
		}
		if it.Status.PrivacyStatus != "public" || sn.ResourceID.Kind != "youtube#video" ||
			sn.VideoOwnerChannelID != req.ChannelID || !youtubeVideoRe.MatchString(sn.ResourceID.VideoID) ||
			len(sn.Title) > maxVideoTitle || len(sn.Description) > maxVideoDescription {
			continue
		}
		out.Videos = append(out.Videos, Video{ID: sn.ResourceID.VideoID, Title: sn.Title, Description: sn.Description,
			PublishedAt: published.UTC()})
	}
	slices.SortStableFunc(out.Videos, func(a, b Video) int { return b.PublishedAt.Compare(a.PublishedAt) })
	if len(out.Videos) > n {
		out.Videos = out.Videos[:n]
	}
	return out, nil
}

// ChannelByHandle implements VideoFeed: channels.list by forHandle (1
// unit); one channel of a valid ID, else ErrChannelNotFound.
func (f *YouTubeDataFeed) ChannelByHandle(ctx context.Context, handle string) (ChannelHandle, error) {
	var out ChannelHandle
	if !youtubeAtHandleRe.MatchString(handle) {
		return out, ErrChannelNotFound
	}
	var ch ytChannels
	out.Units = handleUnits
	if err := f.get(ctx, "channels", url.Values{"part": {"id"}, "forHandle": {handle}, "maxResults": {"1"}},
		&ch); err != nil {
		return out, err
	}
	if len(ch.Items) != 1 || !youtubeChannelRe.MatchString(ch.Items[0].ID) {
		return out, ErrChannelNotFound
	}
	out.ChannelID = ch.Items[0].ID
	return out, nil
}

// get sends one GET of the API and maps its error.
func (f *YouTubeDataFeed) get(ctx context.Context, resource string, q url.Values, out any) error {
	var gerr googleError
	status, err := f.http.do(ctx, http.MethodGet, f.cfg.BaseURL+"/"+resource+"?"+q.Encode(), nil, out, &gerr)
	if err == nil {
		return nil
	}
	var reasons []string
	for _, e := range gerr.Error.Errors {
		reasons = append(reasons, e.Reason)
	}
	has := func(names ...string) bool {
		return slices.ContainsFunc(reasons, func(r string) bool { return slices.Contains(names, r) })
	}
	switch {
	case has("quotaExceeded", "dailyLimitExceeded"):
		return ErrVideoQuota
	case has("rateLimitExceeded", "userRateLimitExceeded") || status == http.StatusTooManyRequests:
		return ErrVideoRateLimited
	case has("channelNotFound", "playlistNotFound") || status == http.StatusNotFound:
		return ErrChannelNotFound
	case status == http.StatusBadRequest || status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fmt.Errorf("%w (HTTP %d)", ErrVideoAuth, status)
	}
	return err
}

func (f *YouTubeDataFeed) remember(id string, info channelInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.channels) >= maxKnownChannels {
		clear(f.channels)
	}
	f.channels[id] = info
}

func (f *YouTubeDataFeed) forget(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.channels, id)
}
