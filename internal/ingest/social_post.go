package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"koro/internal/platform/db"
	"koro/internal/platform/problem"
	"koro/internal/platform/textx"
)

// One social post, from its caption to an imported event (BE-221; R-006
// §4.5–§4.7). Accuracy first, then cost:
//
//   - a post already processed with the same caption is skipped (the
//     ledger, by the post's key: an Instagram shortcode is the same
//     whichever provider read it);
//   - the pre-filter keeps the language model away from posts without an
//     event signal: a caption with a date goes as text only; a caption
//     without a date goes with its poster only when posters may be read
//     (INGEST_SOCIAL_IMAGES) and the caption names an event or is nearly
//     empty; anything else is filtered, never sent;
//   - a post shared with another account is read for its owner when that is a
//     source (shared_club.go), and is never read twice;
//   - the caption is masked (persons, contacts, @handles: mask.go) and
//     read with the post's date as "today" (a date without a year is the
//     nearest one after the post);
//   - every answer goes through the quick import's validation
//     (validateDraft: a verbatim quote of the caption with the event's
//     day), the date window of the pipeline ([yesterday, +180 days]) and
//     MinConfidence;
//   - a date the caption writes without a year takes it from the post's
//     own date (anchorToPost: the one day of that month and day from 7
//     days before the post to 9 months after it), at full confidence; a
//     weekday the caption writes next to it that the date does not fall on
//     rejects it (BE-218). Only an ambiguous date (no post date, or none
//     in that span) follows the pages' year rule and waits for review
//     (yearlessConfidence). A model's year the caption does not write is
//     not trusted;
//   - an event is public at once only when none of the review queue's
//     reasons holds it back (Q-82, BE-233 review.go, the masked caption as
//     the page): the extractor was at least INGEST_PUBLISH_CONFIDENCE sure
//     (the least of its fields' confidences times the provider's trust),
//     the evidence check holds (an event read from a poster alone always
//     waits: its words cannot be checked), its club is neither special nor
//     waiting for a category review, the source's club match is verified
//     (a bulk import's name match is not), its title names no person
//     (BE-219) and it is not a possible copy of a known event; else it
//     waits in pending_review with its reasons;
//   - one event seen through two channels (a club's site and its
//     Instagram) is one row (tekilleştirme v2, R-006 §4.6): same club, same
//     day, a start within 90 minutes (or an all-day one) and a title
//     trigram similarity of at least dupMerge merge into the known event
//     (it gains the missing facts, keeps its status, and the source is
//     added to imported_event_sources); between dupMaybe and dupMerge the
//     new event waits for review as a possible copy.

// Deduplication thresholds (R-006 §4.6).
const (
	dupMerge  = 0.4
	dupMaybe  = 0.25
	dupWindow = 90 * time.Minute
)

// providerTrust is how far a provider's reading of an account is trusted
// (R-006 §4.7); an unknown provider is trusted least.
var providerTrust = map[string]float64{"connected_graph": 1, "graph_discovery": 0.9, "xapi": 0.9,
	"apify": 0.85, "twitterapiio": 0.85}

const defaultTrust = 0.85

func trustOf(provider string) float64 {
	if t, ok := providerTrust[provider]; ok {
		return t
	}
	return defaultTrust
}

// postCount is a social post metric label (koro_ingest_social_posts_total).
var allPostCounts = [...]string{"unchanged", string(PostFiltered), string(PostNoEvent), string(PostImported),
	string(PostQueued), string(PostMerged), string(PostRejected), "failed", postOptedOut}

// postOptedOut counts the posts not read because their owner opted out
// (shared_posts.go): no outcome, nothing of them is kept.
const postOptedOut = "opted_out"

func (c *counters) post(label string) {
	for i, x := range allPostCounts {
		if x == label {
			c.socialPosts[i].Add(1)
		}
	}
}

// errPostExtract wraps a failed extractor call: the account stops for this
// poll and its cursor stays before the post.
var errPostExtract = errors.New("ingest: social post extraction failed")

// accountPosts processes the posts of an account's page, oldest first, each for
// the account it belongs to when that is a source (shared_club.go), and returns the
// cursor (the newest post processed, or left out because its owner opted out)
// and whether the spend cap stopped the poll. A failed extractor call stops the
// account (extract_error, not its fault); a store error stops the poll.
func (s *service) accountPosts(ctx context.Context, p Platform, src Source, posts []SocialPost, st *runState,
	res *SocialResult) (*time.Time, string, error) {
	var cursor *time.Time
	own, err := s.readerOf(ctx, src)
	if err != nil || len(posts) == 0 {
		return nil, "", err
	}
	ids := make([]string, len(posts))
	for i, post := range posts {
		ids[i] = post.ExternalID
	}
	seen, err := s.d.Store.SeenSocialPosts(ctx, p, ids)
	if err != nil {
		return nil, "", err
	}
	retention, err := s.eventRetention(ctx)
	if err != nil {
		return nil, "", err
	}
	owners := map[string]*postReader{} // the other accounts whose posts the page shows
	for _, post := range posts {
		st.run.Found++
		owner := ownerKey(src, post)
		left, err := s.ownerLeft(ctx, owner)
		if err != nil {
			return cursor, "", err
		}
		if left {
			s.m.post(postOptedOut)
			t := post.PostedAt
			cursor = &t
			continue
		}
		as := own
		if owner != nil {
			of, ok := owners[post.Owner]
			if !ok {
				if of, err = s.readerFor(ctx, src, post.Owner); err != nil {
					return cursor, "", err
				}
				owners[post.Owner] = of
			}
			if of != nil {
				as, post = of, ownPost(post)
			}
		}
		sum := sha256.Sum256([]byte(post.Caption))
		if row, ok := seen[post.ExternalID]; ok && bytes.Equal(row.CaptionSHA256, sum[:]) && !as.missed(row, post) {
			if as != own {
				if read, err := s.partnerSaw(ctx, src, as, owner, post.ExternalID); err != nil || !read {
					return cursor, "", err
				}
			}
			s.m.post("unchanged")
			t := post.PostedAt
			cursor = &t
			continue
		}
		outcome, stop, err := s.socialPost(ctx, as.src, post, st, res, retention, as.book)
		switch {
		case errors.Is(err, errPostExtract):
			s.m.post("failed")
			st.run.Outcome, st.run.ErrorCode, st.noFault = OutcomeExtractError, ptr("extractor"), true
			s.d.Log.LogAttrs(ctx, slog.LevelWarn, "ingest social extraction failed", slog.String("source_id", src.ID.String()),
				slog.String("extractor", s.extractorName()), slog.String("err", err.Error()))
			return cursor, "", nil
		case err != nil:
			return cursor, "", err
		case stop != "":
			st.run.Outcome, st.run.ErrorCode, st.noFault = OutcomeExtractError, ptr(codeSpendCap), true
			return cursor, stop, nil
		}
		s.m.post(string(outcome))
		res.Posts++
		read, err := s.keepPost(ctx, src, as, owner, SocialPostRow{Platform: p, ExternalID: post.ExternalID,
			PostedAt: post.PostedAt, CaptionSHA256: sum[:], ProcessedAt: s.now(), Outcome: outcome})
		if err != nil || !read {
			return cursor, "", err // !read: the account opted out meanwhile, its other posts are not read
		}
		t := post.PostedAt
		cursor = &t
	}
	return cursor, "", nil
}

// socialPost reads one new (or edited) post and stores its events as those of
// src, the source the post belongs to; st is the run of the page it was read on.
func (s *service) socialPost(ctx context.Context, src Source, post SocialPost, st *runState, res *SocialResult,
	retention time.Duration, book *recordBook) (PostOutcome, string, error) {
	if post.PostedAt.Before(s.d.Clock.Now().Add(-maxPostAge)) {
		return PostFiltered, "", nil
	}
	plan := planPost(post.Caption, s.d.Config.SocialImages && len(post.ImageURLs) > 0)
	if plan == planSkip {
		return PostFiltered, "", nil
	}
	var images []DraftImage
	if plan == planPoster {
		if images = s.postImages(ctx, src, post.ImageURLs); len(images) == 0 {
			return PostFiltered, "", nil
		}
	}
	// Q-76: the cap is checked before every call, fail closed.
	over, err := s.overSpendCap(ctx)
	if err != nil {
		return "", "", err
	}
	if over {
		return "", stopSpendCap, nil
	}
	masked := maskPersonalData(post.Caption)
	posted := post.PostedAt.In(s.loc)
	x, err := s.d.Extractor.Draft(ctx, DraftRequest{Text: masked, Images: images, Today: posted, Club: src.Label})
	res.Calls++
	s.m.socialInputTokens.Add(int64(x.InputTokens))
	s.m.socialOutputTokens.Add(int64(x.OutputTokens))
	st.run.InputTokens += x.InputTokens
	st.run.OutputTokens += x.OutputTokens
	s.recordUsage(ctx, callUsage{purpose: PurposeSocial, model: x.Model, sourceID: &st.run.SourceID, runID: &st.run.ID,
		input: x.InputTokens, output: x.OutputTokens, cacheRead: x.CacheReadTokens, cacheWrite: x.CacheWriteTokens})
	if err != nil {
		return "", "", errors.Join(errPostExtract, err)
	}
	if len(x.Drafts) == 0 {
		return PostNoEvent, "", nil
	}
	outcome := PostRejected
	var poster posterCache // BE-238: one download per post
	for _, c := range x.Drafts[:min(len(x.Drafts), maxDrafts)] {
		ev, verified, ok := s.socialEvent(c, masked, len(images) > 0, post, deref(src.ProviderHint))
		if !ok {
			st.run.Rejected++
			s.m.rejected.Add(1)
			continue
		}
		o, created, target, err := s.sinkSocialEvent(ctx, src, post, masked, ev, verified, len(x.Drafts) == 1, retention, book)
		switch {
		case err != nil && problem.IsClientError(err):
			st.run.Rejected++
			s.m.rejected.Add(1)
			continue
		case err != nil:
			return "", "", err
		case created:
			st.run.Created++
			s.m.created.Add(1)
			if o == PostQueued {
				s.m.queued.Add(1)
			} else {
				st.published++
			}
		default:
			st.run.Updated++
		}
		if target != uuid.Nil() {
			s.copyPoster(ctx, src, post, images, &poster, target)
		}
		outcome = betterOutcome(outcome, o)
	}
	return outcome, "", nil
}

// betterOutcome is the post's outcome of two events' (imported > queued >
// merged > rejected).
func betterOutcome(a, b PostOutcome) PostOutcome {
	rank := map[PostOutcome]int{PostRejected: 0, PostMerged: 1, PostQueued: 2, PostImported: 3}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// postPlan is what the pre-filter does with a post.
type postPlan int

const (
	planSkip   postPlan = iota // no event signal: never sent
	planText                   // the caption gives a date: the text only
	planPoster                 // no date in the caption: the text and the poster
)

// Pre-filter patterns (on the Turkish lower case caption). A day needs its
// month: a weekday or "yarın" alone can never be validated (the event's
// day must stand in the quote), so it is no date.
var (
	numericDateRe = regexp.MustCompile(`(^|[^0-9])(0?[1-9]|[12][0-9]|3[01])\s?[./]\s?(0?[1-9]|1[0-2])([^0-9]|$)|[0-9]{4}-[0-9]{2}-[0-9]{2}`)
	wordDateRe    = regexp.MustCompile(`(^|[^0-9])(0?[1-9]|[12][0-9]|3[01])(\s|-)*(ocak|şubat|mart|nisan|mayıs|haziran|temmuz|ağustos|eylül|ekim|kasım|aralık|oca|şub|mar|nis|haz|tem|ağu|eyl|eki|kas|ara|january|february|march|april|may|june|july|august|september|october|november|december|jan|feb|apr|jun|jul|aug|sep|oct|nov|dec)`)
	eventWordRe   = regexp.MustCompile(`etkinli|söyleşi|soylesi|workshop|atölye|seminer|konferans|panel|kayıt|başvur|bilet|turnuva|yarışma|gezi|konser|eğitim|buluşma|webinar|zirve|kamp|festival|gösterim|tanışma|toplantı|davet|event|register|meetup|tickets|talk|\x{1F4CD}|\x{1F5D3}|\x{1F4C5}|\x{1F4C6}|\x{23F0}|\x{1F552}`)
	hashtagRe     = regexp.MustCompile(`#[\p{L}\p{N}_]+`)
)

// shortCaption: a caption this short (hashtags aside) says little; its
// poster may carry the event.
const shortCaption = 40

// planPost is the pre-filter (R-006 §4.5): images says whether the post
// has images that may be read.
func planPost(caption string, images bool) postPlan {
	low := textx.LowerTR(caption)
	if numericDateRe.MatchString(low) || wordDateRe.MatchString(low) {
		return planText
	}
	if images && (eventWordRe.MatchString(low) ||
		utf8.RuneCountInString(strings.TrimSpace(hashtagRe.ReplaceAllString(caption, ""))) < shortCaption) {
		return planPoster
	}
	return planSkip
}

// postImageTypes are the image types the extractor reads.
var postImageTypes = []string{"image/jpeg", "image/png", "image/webp"}

// postImages reads a post's images into memory through the SSRF-guarded
// fetcher, only from the platforms' CDNs (cdnImage); nothing is written to
// disk or kept after the call. An image that fails is left out. The CDN's
// robots.txt is not asked (FetchRequest.ProviderMedia).
func (s *service) postImages(ctx context.Context, src Source, urls []string) []DraftImage {
	var out []DraftImage
	for _, u := range urls {
		if len(out) == maxPostImages || !cdnImage(u) {
			continue
		}
		page, err := s.d.Fetcher.Fetch(ctx, FetchRequest{URL: u, Accept: postImageTypes, ProviderMedia: true})
		if err != nil || page.Status < 200 || page.Status > 299 || len(page.Body) == 0 ||
			len(page.Body) > maxDraftImageBytes {
			s.d.Log.LogAttrs(ctx, slog.LevelInfo, "ingest social image not read", slog.String("source_id", src.ID.String()),
				slog.Int("status", page.Status))
			continue
		}
		out = append(out, DraftImage{MediaType: page.ContentType, Data: page.Body})
	}
	return out
}

// socialEvent validates one answer of the extractor: the quick import's
// checks with the post's date as "today", then the pipeline's window and
// MinConfidence. The confidence is the least of the confidences of the
// facts the event carries times the provider's trust. verified: the
// evidence is a quote of the caption (false: read from a poster).
func (s *service) socialEvent(c DraftCandidate, masked string, hasImages bool, post SocialPost,
	provider string) (ValidEvent, bool, bool) {
	posted := post.PostedAt.In(s.loc)
	if post.PostedAt.IsZero() {
		posted = s.d.Clock.Now().In(s.loc) // no anchor: the pages' rule from today
	}
	if start, err := time.ParseInLocation(time.DateOnly, strings.TrimSpace(c.StartDate), s.loc); err == nil {
		if c.YearStated && !yearWritten(start.Year(), c.Evidence, masked) {
			c.YearStated = false // a year the caption does not write is the model's (BE-218, B-06)
		}
		if !c.YearStated && !post.PostedAt.IsZero() {
			if day, ok := anchorToPost(start.Month(), start.Day(), posted); ok {
				if wd := weekdaysOf(c.Evidence, day.Day()); len(wd) > 0 && !wd[day.Weekday()] {
					return ValidEvent{}, false, false // the weekday is another year's (BE-218)
				}
				c.StartDate, c.EndDate, c.YearStated = day.Format(time.DateOnly), anchoredEnd(c.EndDate, day, s.loc), true
			}
		}
	}
	yearKnown := c.YearStated // written in the caption, or the post's
	d, ok := validateDraft(c, masked, hasImages, posted, s.loc)
	if !ok || d.StartsAt == nil || d.Evidence == "" {
		return ValidEvent{}, false, false
	}
	now := s.d.Clock.Now().In(s.loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, s.loc)
	if d.StartsAt.Before(today.Add(-pastWindow)) || d.StartsAt.After(today.Add(futureWindow)) {
		return ValidEvent{}, false, false
	}
	conf := min(d.Confidence.Title, d.Confidence.Start)
	if d.EndsAt != nil {
		conf = min(conf, d.Confidence.End)
	}
	if d.Location != "" || d.Online {
		conf = min(conf, d.Confidence.Location)
	}
	conf *= trustOf(provider)
	if !yearKnown {
		conf = min(conf, yearlessConfidence) // ambiguous: the review queue decides
	}
	if conf < s.d.Config.MinConfidence {
		return ValidEvent{}, false, false
	}
	ev := ValidEvent{Title: d.Title, StartsAt: *d.StartsAt, EndsAt: d.EndsAt, AllDay: d.AllDay, Location: d.Location,
		Category: d.Category, Evidence: clip(d.Evidence, maxEvidence), Confidence: conf,
		PersonInTitle: titleNamesPerson(c.Title)}
	if d.Online {
		ev.Location = "online"
	}
	return ev, d.Verified, true
}

// sinkSocialEvent stores one validated event of a club's post: the known
// event when it is the same (the post's own, the same fingerprint, or a near
// one: dupMerge), else a new row, public or waiting with its review reasons
// (socialReviewReasons, or a possible copy). The post's own event follows an
// edit of its caption; a caption that speaks of a cancellation or a change
// sends the event it is about to review (BE-250, changes.go). masked is the
// caption the extractor read; quoted: the evidence is a quote of it; only: the
// post gives no other event. poster is the event that wants the post's poster
// (BE-238): the new one (public or waiting for review), or a known public or
// waiting one without a poster; uuid.Nil() for none.
func (s *service) sinkSocialEvent(ctx context.Context, src Source, post SocialPost, masked string, ev ValidEvent,
	quoted, only bool, retention time.Duration, book *recordBook) (outcome PostOutcome, created bool, poster uuid.UUID, err error) {
	club := src.ClubOrgID
	if club == nil {
		return "", false, uuid.Nil(), ErrAdapterMismatch // a social source is a club's (000196 CHECK)
	}
	id := recordID(recordPost, post.ExternalID)
	ref := recordRef{id: id, series: id, model: true, text: masked,
		off: speaksOfChange(ev.Title + "\n" + post.Caption)}
	ev.Title, _ = offTitle(ev.Title)
	if !only {
		ref.id += "|" + recordOfDay(ev.StartsAt.Format(time.DateOnly), ev.Title)
	}
	e := ImportedEvent{
		ID: uuid.NewV7(), SourceID: &src.ID, UniversityID: src.UniversityID, ClubOrgID: club, Status: StatusImported,
		Title: ev.Title, StartsAt: ev.StartsAt.UTC(), EndsAt: db.UTCPtr(ev.EndsAt), AllDay: ev.AllDay, Category: ev.Category,
		SourceURL: clip(post.Permalink, 2048), Evidence: ev.Evidence, Confidence: round2(ev.Confidence),
		Fingerprint: fingerprint(src.UniversityID, club, ev.StartsAt, ev.Title), LastSeenAt: s.now(),
		OwnerKey: ownerKey(src, post),
	}
	if ev.Location != "" {
		e.LocationText = &ev.Location
	}
	e.ExpiresAt = e.End().Add(retention)
	// The source's facts (BE-230): an Instagram post names its account and
	// its time; its sign-up form is read from the caption as posted (the
	// mask shortens links, BE-219).
	posted := post.PostedAt
	e.SourcePublishedAt = &posted
	if h := deref(src.Handle); platformOf(src.Adapter) == PlatformInstagram && instagramAccountRe.MatchString(h) {
		e.SourceKind, e.SourceHandle = SourceKindInstagram, &h
	}
	if u := registrationURL(post.Caption); u != "" {
		e.RegistrationURL = &u
	}
	reasons, err := s.socialReviewReasons(ctx, src, e, ev, masked, quoted)
	if err != nil {
		return "", false, uuid.Nil(), err
	}
	holdFor(&e, reasons)
	clear(book.stated) // each post is a statement of its own
	got, err := s.sinkEvent(ctx, src, e, ref, book, dedupe{near: true})
	if err != nil {
		return "", false, uuid.Nil(), err
	}
	if got.created && ref.off {
		if err := s.holdAnnounced(ctx, src, e, got.event); err != nil {
			return "", false, uuid.Nil(), err
		}
	}
	outcome = PostMerged
	switch {
	case got.created && got.status == StatusPendingReview, got.changed == changeHeld:
		outcome = PostQueued
	case got.created, got.changed == changeUpdated:
		outcome = PostImported
	}
	// A poster once dropped is the one that shows the old date: the same post
	// does not give it again.
	if got.created || !got.known && got.changed == changeNone && !got.poster && wantsPoster(got.status) {
		poster = got.event
	}
	return outcome, got.created, poster, nil
}

// holdAnnounced sends to the review queue the club's public event on another
// day that a post which speaks of a change is most likely about ("12
// Aralık'taki söyleşimiz 19 Aralık'a ertelendi"): the most alike title of at
// least dupMerge. The post's own event (itself) waits too; an admin keeps the
// right one.
func (s *service) holdAnnounced(ctx context.Context, src Source, e ImportedEvent, itself uuid.UUID) error {
	now := s.now()
	evs, err := s.d.Store.ListEvents(ctx, EventFilter{ClubOrgID: e.ClubOrgID, Statuses: []Status{StatusImported},
		EndsAfter: &now}, nil, maxItems)
	if err != nil {
		return err
	}
	var best uuid.UUID
	bestSim := 0.0
	for _, x := range evs {
		if sim := titleSimilarity(x.Title, e.Title); x.ID != itself && sim >= dupMerge && sim > bestSim {
			best, bestSim = x.ID, sim
		}
	}
	if bestSim == 0 {
		return nil
	}
	return s.holdListed(ctx, src, best)
}

// knownEvent finds the event e may be a copy of: the one of its
// fingerprint (similarity 1), else the most similar event of its club on
// its local day whose start is within dupWindow (an all-day one on either
// side matches the day). Events of the source except are no near match: a
// calendar lists two alike workshops of one day as two events (BE-225).
func (s *service) knownEvent(ctx context.Context, e ImportedEvent, local time.Time, except *uuid.UUID) (*ImportedEvent, float64, error) {
	old, err := s.d.Store.EventByFingerprint(ctx, e.Fingerprint)
	switch {
	case err == nil:
		return &old, 1, nil
	case !errors.Is(err, errNotFound):
		return nil, 0, err
	}
	day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, s.loc)
	from, to := day.UTC(), day.AddDate(0, 0, 1).UTC()
	near, err := s.d.Store.ListEvents(ctx, EventFilter{ClubOrgID: e.ClubOrgID, From: &from, To: &to}, nil, 50)
	if err != nil {
		return nil, 0, err
	}
	var best *ImportedEvent
	bestSim := 0.0
	for i := range near {
		n := near[i]
		if except != nil && n.SourceID != nil && *n.SourceID == *except {
			continue
		}
		gap := n.StartsAt.Sub(e.StartsAt)
		if !n.AllDay && !e.AllDay && (gap > dupWindow || gap < -dupWindow) {
			continue
		}
		if sim := titleSimilarity(n.Title, e.Title); sim > bestSim {
			best, bestSim = &near[i], sim
		}
	}
	return best, bestSim, nil
}

// titleSimilarity is the Jaccard index of the character trigrams of two
// titles' folded words (textx.Slug: Turkish letters, case, punctuation and
// emoji out).
func titleSimilarity(a, b string) float64 {
	ta, tb := trigrams(a), trigrams(b)
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	inter := 0
	for g := range ta {
		if tb[g] {
			inter++
		}
	}
	return float64(inter) / float64(len(ta)+len(tb)-inter)
}

func trigrams(s string) map[string]bool {
	r := []rune(" " + strings.ReplaceAll(textx.Slug(s, 0), "-", " ") + " ")
	out := map[string]bool{}
	for i := 0; i+3 <= len(r); i++ {
		out[string(r[i:i+3])] = true
	}
	return out
}

// socialReviewReasons are the review queue's reasons (review.go, BE-233)
// for a social event: the masked caption is the page, the source's club
// match must be verified (Source.ClubVerified: a bulk import's name match
// is not) and the post its own (one of an account that is no source may be
// another club's, shared_club.go), no site check (a platform's page), an event read from a poster
// alone (!quoted) fails the evidence check and a title that may name a
// person waits (BE-219).
func (s *service) socialReviewReasons(ctx context.Context, src Source, e ImportedEvent, ev ValidEvent, masked string,
	quoted bool) ([]ReviewReason, error) {
	reasons, err := s.reviewReasons(ctx, e, masked, src.ClubVerified && e.OwnerKey == nil, "")
	if err != nil {
		return nil, err
	}
	if !quoted {
		reasons = withReason(reasons, ReviewEvidenceIncomplete)
	}
	if ev.PersonInTitle {
		reasons = withReason(reasons, ReviewPersonInTitle)
	}
	return reasons, nil
}

// Span of anchorToPost: a caption announces what comes (up to 9 months
// ahead) or reports what just happened (up to a week back).
const (
	anchorBefore = 7 * 24 * time.Hour
	anchorMonths = 9
)

// anchorToPost resolves a day and month a caption writes without a year
// from the post's own date: the one such day from anchorBefore before the
// post to anchorMonths after it (the span is shorter than a year, so there
// is at most one). ok=false when there is none (a day long before the
// post, or after the span): the date is ambiguous.
func anchorToPost(month time.Month, day int, posted time.Time) (time.Time, bool) {
	p := time.Date(posted.Year(), posted.Month(), posted.Day(), 0, 0, 0, 0, posted.Location())
	from, to := p.Add(-anchorBefore), p.AddDate(0, anchorMonths, 0)
	for y := p.Year() - 1; y <= p.Year()+1; y++ {
		d := time.Date(y, month, day, 0, 0, 0, 0, p.Location())
		if d.Month() == month && d.Day() == day && !d.Before(from) && !d.After(to) {
			return d, true
		}
	}
	return time.Time{}, false
}

// anchoredEnd gives a candidate's end date the anchored start's year (the
// next one when it would fall before the start); "" and an unreadable
// date stay as they are.
func anchoredEnd(end string, start time.Time, loc *time.Location) string {
	if strings.TrimSpace(end) == "" {
		return ""
	}
	p, err := time.ParseInLocation(time.DateOnly, strings.TrimSpace(end), loc)
	if err != nil {
		return end // unreadable: endOf drops it as before
	}
	d := time.Date(start.Year(), p.Month(), p.Day(), 0, 0, 0, 0, loc)
	if d.Before(start) {
		d = d.AddDate(1, 0, 0)
	}
	return d.Format(time.DateOnly)
}

// Sign-up links of a caption (BE-230 registration_url): a link on a form or
// ticket host, or any public link on a line that asks to register. A
// social or messaging profile (wa.me, t.me, an Instagram account) names a
// person or a club, never a form (registrationLink).
var (
	captionURLRe = regexp.MustCompile(`https?://[^\s<>"'\x{201C}\x{201D}]+`)
	bareFormRe   = regexp.MustCompile(`(?i)(^|[\s(])((?:forms\.gle|lu\.ma|tally\.so|forms\.office\.com|kommunity\.com|bit\.ly)/[^\s<>"']+)`)
	regWordRe    = regexp.MustCompile(`kayıt|başvur|basvur|form|bilet|katılım|register|sign ?up|apply|rsvp|tickets?`)
	regHosts     = []string{"forms.gle", "docs.google.com", "forms.office.com", "forms.microsoft.com", "tally.so",
		"typeform.com", "lu.ma", "luma.com", "kommunity.com", "eventbrite.com", "biletix.com", "passo.com.tr",
		"bubilet.com.tr", "biletinial.com"}
)

// registrationURL returns the first sign-up link of a raw caption, or "".
func registrationURL(caption string) string {
	for line := range strings.SplitSeq(caption, "\n") {
		ask := regWordRe.MatchString(textx.LowerTR(line))
		links := captionURLRe.FindAllString(line, -1)
		for _, m := range bareFormRe.FindAllStringSubmatch(line, -1) {
			links = append(links, "https://"+m[2])
		}
		for _, l := range links {
			l = strings.TrimRight(l, ".,;:!?)]}")
			if !registrationLink(l) {
				continue
			}
			u, err := url.Parse(l)
			if err != nil {
				continue
			}
			host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
			if ask || slices.ContainsFunc(regHosts, func(h string) bool { return host == h || strings.HasSuffix(host, "."+h) }) {
				return l
			}
		}
	}
	return ""
}
