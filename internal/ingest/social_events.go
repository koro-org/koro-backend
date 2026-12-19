package ingest

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"
)

// The events a platform states field by field on a club's page (BE-224; R-006
// §2.3: a Facebook page's hosted events): a social source (its account, its
// match to the club, its opt-out, its place in ingest.social_poll and under the
// spend cap are a social account's) whose answer is read like a calendar's
// (events_structured.go): no language model, one record per event, so that a
// moved event moves and a cancelled one leaves. What the page no longer lists
// is not taken for cancelled: the list is the platform's, and bounded.

// EventsRequest is one provider call: the pages of many accounts at once.
type EventsRequest struct {
	Platform Platform
	// Handles are the accounts' names, lower case.
	Handles []string
	// MaxEvents bounds the events returned per account.
	MaxEvents int
}

// EventsResult is a provider's answer.
type EventsResult struct {
	Events []HostedEvent
	// Accounts by handle; an account asked for without an entry counts as
	// AccountError.
	Accounts map[string]AccountResult
	// Usage lists the provider calls made, billed or free.
	Usage []FeedUsage
}

// HostedEvent is one event of a page (untrusted text).
type HostedEvent struct {
	// Handle is the account on whose page it is.
	Handle string
	// ExternalID is the event's key on its platform, URL its public page.
	ExternalID string
	URL        string
	Title      string
	StartsAt   time.Time
	// Place is where it takes place ("" not said); Online: on the internet.
	Place  string
	Online bool
	// Canceled: the page says that it does not take place.
	Canceled bool
	// Doubtful: the platform does not state one date for sure (an event with
	// several dates): it waits for review.
	Doubtful bool
}

// Bounds of an events call: what a page lists is billed at every read, so a
// call that starts just under the cap goes over it by little.
const (
	maxHostedEvents     = 20
	maxEventPagesAtOnce = 10
	// eventPageInterval is how often a page's events are read (a day, less
	// the drift of the poll's own time): every listed event is paid for again
	// each time.
	eventPageInterval = 20 * time.Hour
)

// pollEventPages reads one provider call's pages and stores their events.
func (s *service) pollEventPages(ctx context.Context, p Platform, feed EventFeed, claimed []Source, res *SocialResult) error {
	now := s.now()
	req := EventsRequest{Platform: p, MaxEvents: maxHostedEvents}
	for _, src := range claimed {
		req.Handles = append(req.Handles, *src.Handle)
	}
	er, err := feed.Upcoming(ctx, req)
	s.recordFeedUsage(ctx, er.Usage)
	if err != nil {
		return s.feedFailed(ctx, p, feed.Name(), claimed, nil, now, err)
	}
	for _, src := range claimed {
		res.Accounts++
		st := runState{run: Run{ID: uuid.NewV7(), SourceID: src.ID, StartedAt: now}}
		ar, ok := er.Accounts[*src.Handle]
		if !ok {
			ar.Status = AccountError
		}
		if ar.Status != AccountOK {
			st.run.Outcome, st.run.ErrorCode, st.noFault = accountOutcome(ar.Status)
		} else {
			parsed := hostedEvents(Page{URL: src.URL, At: now}, p, *src.Handle, er.Events)
			page := Page{URL: src.URL, ContentType: "text/plain"}
			if st.suspect = siteSuspicion(true, page, parsed.Docs); st.suspect != "" {
				s.d.Log.LogAttrs(ctx, slog.LevelWarn, "ingest page looks suspect: its events wait for review",
					slog.String("source_id", src.ID.String()), slog.String("host", src.Host),
					slog.String("check", string(st.suspect)))
			}
			if parsed.stated() {
				if err := s.sinkStructured(ctx, src, parsed, &st); err != nil {
					return err
				}
			}
			res.Events += st.run.Found
			st.run.Outcome = OutcomeOK
		}
		if err := s.finishSocial(ctx, src, st, "", nil); err != nil {
			return err
		}
	}
	return nil
}

// hostedEvents reads the events of one page as a structured source's: its
// fields, the start in Istanbul, are the evidence.
func hostedEvents(page Page, p Platform, handle string, events []HostedEvent) Parsed {
	set := newEventSet(page)
	for _, ev := range events {
		if strings.ToLower(ev.Handle) != handle || ev.StartsAt.IsZero() || !permalinkOK(p, ev.URL) {
			continue
		}
		record := recordID(recordItem, ev.ExternalID)
		if ev.Canceled {
			set.withdraw(record, cancellation(ev.Title, icalMoment{t: ev.StartsAt}.local().Date))
			continue
		}
		e := structuredEvent{URL: ev.URL, Title: ev.Title, Start: icalMoment{t: ev.StartsAt}.local(), Location: ev.Place,
			Category: eventCategory(ev.Title), Record: record}
		if ev.Online {
			e.Location = "online"
		}
		if ev.Doubtful {
			e.Confidence = doubtfulConfidence
		}
		e.Fields = [][2]string{{"name", ev.Title}, {"start", e.Start.String()}, {"location", e.Location}}
		set.add(e)
	}
	set.out.Quiet = true
	return set.parsed()
}

// FakeEventFeed is the in-memory EventFeed (tests, development: no network, no
// cost unless set): every page it does not know is not_found.
type FakeEventFeed struct {
	mu       sync.Mutex
	pages    map[string]fakePage
	cost     int64
	err      error
	requests []EventsRequest
}

type fakePage struct {
	status AccountStatus
	events []HostedEvent
}

var _ EventFeed = (*FakeEventFeed)(nil)

// NewFakeEventFeed returns an empty fake.
func NewFakeEventFeed() *FakeEventFeed { return &FakeEventFeed{pages: map[string]fakePage{}} }

// Name implements EventFeed.
func (*FakeEventFeed) Name() string { return "fake" }

// SetPage sets a page's status and events.
func (f *FakeEventFeed) SetPage(handle string, status AccountStatus, events ...HostedEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pages[strings.ToLower(handle)] = fakePage{status: status, events: slices.Clone(events)}
}

// SetCost sets what each call costs in micro-USD.
func (f *FakeEventFeed) SetCost(micros int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cost = micros
}

// Fail makes every call fail with err (nil: answer again).
func (f *FakeEventFeed) Fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// Requests returns the requests received so far.
func (f *FakeEventFeed) Requests() []EventsRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// Upcoming implements EventFeed.
func (f *FakeEventFeed) Upcoming(_ context.Context, req EventsRequest) (EventsResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	out := EventsResult{Accounts: map[string]AccountResult{},
		Usage: []FeedUsage{{Provider: "fake", Calls: 1, CostUSDMicros: f.cost}}}
	if f.err != nil {
		return out, f.err
	}
	for _, h := range req.Handles {
		pg, ok := f.pages[h]
		if !ok {
			pg.status = AccountNotFound
		}
		out.Accounts[h] = AccountResult{Status: pg.status, Provider: "fake"}
		for i, e := range pg.events {
			if pg.status == AccountOK && (req.MaxEvents <= 0 || i < req.MaxEvents) {
				e.Handle = h
				out.Events = append(out.Events, e)
			}
		}
	}
	return out, nil
}
