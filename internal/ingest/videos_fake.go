package ingest

import (
	"context"
	"slices"
	"sync"
	"time"
)

// FakeVideoFeed is the in-memory VideoFeed (tests, development: no network):
// the channels it knows answer with their public videos, every other channel
// is ErrChannelNotFound. A read costs what the data_api adapter's first read
// costs (2 units) unless set.
type FakeVideoFeed struct {
	mu       sync.Mutex
	channels map[string]fakeChannel
	units    int
	err      error
	requests []UploadsRequest
}

// FakeVideo is a seeded video: Private or another Owner channel's video is
// never answered (the API's own rule for an uploads playlist read with a
// key).
type FakeVideo struct {
	Video
	Private bool
	Owner   string // "" the channel's own
}

type fakeChannel struct {
	title  string
	videos []FakeVideo
}

var _ VideoFeed = (*FakeVideoFeed)(nil)

// FakeVideoProvider is the provider name of FakeVideoFeed.
const FakeVideoProvider = "fake"

// NewFakeVideoFeed returns an empty fake.
func NewFakeVideoFeed() *FakeVideoFeed {
	return &FakeVideoFeed{channels: map[string]fakeChannel{}, units: uploadsMaxUnits}
}

// Name implements VideoFeed.
func (*FakeVideoFeed) Name() string { return FakeVideoProvider }

// SetChannel sets a channel's title and videos (any order).
func (f *FakeVideoFeed) SetChannel(id, title string, videos ...FakeVideo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.channels[id] = fakeChannel{title: title, videos: slices.Clone(videos)}
}

// SetUnits sets what a read costs.
func (f *FakeVideoFeed) SetUnits(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.units = n
}

// Fail makes every read fail with err (nil: answer again); it still costs.
func (f *FakeVideoFeed) Fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// Requests returns the reads asked for so far.
func (f *FakeVideoFeed) Requests() []UploadsRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// Uploads implements VideoFeed.
func (f *FakeVideoFeed) Uploads(_ context.Context, req UploadsRequest) (ChannelUploads, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	out := ChannelUploads{Units: f.units}
	if f.err != nil {
		return out, f.err
	}
	ch, ok := f.channels[req.ChannelID]
	if !ok {
		return out, ErrChannelNotFound
	}
	out.Title = ch.title
	for _, v := range ch.videos {
		if !v.Private && (v.Owner == "" || v.Owner == req.ChannelID) && !v.PublishedAt.IsZero() {
			out.Videos = append(out.Videos, v.Video)
		}
	}
	slices.SortStableFunc(out.Videos, func(a, b Video) int { return b.PublishedAt.Compare(a.PublishedAt) })
	if n := min(max(req.Max, 1), maxUploads); len(out.Videos) > n {
		out.Videos = out.Videos[:n]
	}
	for i := range out.Videos {
		out.Videos[i].PublishedAt = out.Videos[i].PublishedAt.UTC().Truncate(time.Second)
	}
	return out, nil
}
