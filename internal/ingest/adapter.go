package ingest

import (
	"context"
	"errors"
	"net/url"
	"time"
)

// SourceAdapter reads the fetched body of one kind of source (05 §12.4:
// one adapter per source type, chosen by ingest_sources.adapter). Adding a
// site is a new adapter file, its name in AdapterNames and the migration
// CHECK, and one line in defaultAdapters; the adapter's fixture test proves
// it reads the site (testdata/).
type SourceAdapter interface {
	// Name is the ingest_sources.adapter value.
	Name() AdapterName
	// Kind is what the adapter yields.
	Kind() Kind
	// Accept lists the content types it reads; nil: the source is never
	// fetched (instagram_graph, manual_paste: Aşama 2/3).
	Accept() []string
	// Parse reads one page (untrusted data).
	Parse(ctx context.Context, src Source, page Page) (Parsed, error)
}

// Parsed is what an adapter read from a page.
type Parsed struct {
	// Clubs are the entries of an official club list.
	Clubs []ClubCandidate
	// Docs are the texts for the extractor (not yet masked).
	Docs []Document
	// Links are the pages a sitemap names (child sources, fetched once)
	// and the feed a club's page names (a recurring child source).
	Links []Link
	// Events are the events a structured source states field by field
	// (events_structured.go): stored without the extractor, each one's Doc
	// the index in Docs of its evidence document. A page with Events never
	// goes to the extractor.
	Events []Candidate
	// Profiles are the social accounts and Linktree pages a club's page
	// links (its own site, its Linktree; BE-223 discovery): added to the
	// club as sources waiting for their match (match_review).
	Profiles []string
	// Quiet: the source says itself that it has no event now (a calendar or
	// a channel read whole): an empty run is no sign of a changed site, so it
	// never counts towards the zero-yield alarm.
	Quiet bool
	// Rolling: the source holds later events than the pipeline takes now (a
	// series, a date after futureWindow): it is read again next time even
	// when its body did not change.
	Rolling bool
	// Refused counts the events the adapter found but could not read safely
	// (a recurring event over its bounds): the run's rejected.
	Refused int
	// Gone are the events the source names but does not list as they were
	// (BE-250), by record ID (Candidate.Record): the zero time for a cancelled
	// or private one, its day for one outside the window the pipeline takes.
	Gone map[string]time.Time
	// Series are the recurring events read whole, by Candidate.Series: the span
	// in which every occurrence the source still lists is in Events or Gone. A
	// known occurrence within it that is in neither no longer takes place. An
	// event missing without such a statement is not gone.
	Series map[string]dateSpan
}

// stated reports whether a reader found the events of the page field by
// field, the ones that are off included.
func (p Parsed) stated() bool { return len(p.Events)+len(p.Gone)+len(p.Series) > 0 }

// ClubCandidate is one entry of an official club list: the org's facts
// only. A board member's name or address is never read (Sabancı's detail
// pages carry them: they are not fetched).
type ClubCandidate struct {
	Name           string
	Abbr           string
	SourceCategory string            // the university's own category label
	Website        string            // the club's own site (absolute http(s) URL) or ""
	Email          string            // the club's address on the page or ""
	Social         map[string]string // network → profile URL (never fetched)
}

// Link is a page a sitemap names, or a feed a page names.
type Link struct {
	URL     string
	LastMod *time.Time
	// Adapter reads the linked page: "" (htmlpage) is a one-off page,
	// another adapter (rss) a recurring source of its own.
	Adapter AdapterName
}

// errParse marks a body the adapter cannot read.
var errParse = errors.New("ingest: unreadable page")

// errUnsupported marks an adapter that never fetches.
var errUnsupported = errors.New("ingest: this adapter does not fetch")

// Content types.
var (
	acceptHTML = []string{"text/html", "application/xhtml+xml"}
	acceptJSON = []string{"application/json", "text/json", "text/plain"}
	acceptFeed = []string{"application/rss+xml", "application/atom+xml", "application/xml", "text/xml"}
)

// defaultAdapters are the adapters by name.
func defaultAdapters() map[AdapterName]SourceAdapter {
	out := map[AdapterName]SourceAdapter{}
	for _, a := range []SourceAdapter{
		htmlPageAdapter{}, jsonAPIAdapter{}, rssAdapter{}, sitemapAdapter{},
		placeholderAdapter{name: AdapterInstagramGraph}, placeholderAdapter{name: AdapterManualPaste},
		ytuClubList{}, bounClubList{}, sabanciClubList{}, metuClubList{}, ituClubList{}, linktreeAdapter{},
	} {
		out[a.Name()] = a
	}
	for _, a := range socialAdapters {
		out[a.Name()] = a
	}
	return out
}

// placeholderAdapter holds the place of the adapters of Aşama 2 and 3
// (research §4): manual_paste (the club pastes its own post) and
// instagram_graph (the club's own account, Graph API after Meta's review).
// Neither fetches anything here; a source of theirs is a run "unsupported".
type placeholderAdapter struct{ name AdapterName }

func (a placeholderAdapter) Name() AdapterName { return a.name }
func (placeholderAdapter) Kind() Kind          { return KindEvents }
func (placeholderAdapter) Accept() []string    { return nil }
func (placeholderAdapter) Parse(context.Context, Source, Page) (Parsed, error) {
	return Parsed{}, errUnsupported
}

// pageURL parses the page's final URL (its links resolve against it).
func pageURL(p Page) *url.URL {
	u, err := url.Parse(p.URL)
	if err != nil {
		return nil
	}
	return u
}
