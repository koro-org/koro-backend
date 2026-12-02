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
//   - the caption is masked (persons, contacts, @handles: mask.go) and
//     read with the post's date as "today" (a date without a year is the
//     nearest one after the post);
//   - every answer goes through the quick import's validation
//     (validateDraft: a verbatim quote of the caption with the event's
//     day), the date window of the pipeline ([yesterday, +180 days]) and
//     MinConfidence;
//   - an event is public at once only when the extractor was at least
//     INGEST_PUBLISH_CONFIDENCE sure (the least of its fields' confidences
//     times the provider's trust), its evidence is a quote of the caption
//     (an event read from a poster alone always waits: its words cannot be
//     checked), its club is neither special nor waiting for a category
//     review, and it is not a possible copy of a known event (Q-82); else
//     it waits in pending_review;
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
var providerTrust = map[string]float64{"connected_graph": 1, "graph_discovery": 0.9, "apify": 0.85}

const defaultTrust = 0.85

func trustOf(provider string) float64 {
	if t, ok := providerTrust[provider]; ok {
		return t
	}
	return defaultTrust
}

// postCount is a social post metric label (koro_ingest_social_posts_total).
var allPostCounts = [...]string{"unchanged", string(PostFiltered), string(PostNoEvent), string(PostImported),
	string(PostQueued), string(PostMerged), string(PostRejected), "failed"}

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

// accountPosts processes an account's posts, oldest first, and returns the
// cursor (the newest post processed) and whether the spend cap stopped the
// poll. A failed extractor call stops the account (extract_error, not its
// fault); a store error stops the poll.
func (s *service) accountPosts(ctx context.Context, p Platform, src Source, posts []SocialPost, st *runState,
	res *SocialResult) (*time.Time, string, error) {
	var cursor *time.Time
	if len(posts) == 0 {
		return nil, "", nil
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
	for _, post := range posts {
		st.run.Found++
		sum := sha256.Sum256([]byte(post.Caption))
		if h, ok := seen[post.ExternalID]; ok && bytes.Equal(h, sum[:]) {
			s.m.post("unchanged")
			t := post.PostedAt
			cursor = &t
			continue
		}
		outcome, stop, err := s.socialPost(ctx, src, post, st, res, retention)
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
		if err := s.d.Store.UpsertSocialPost(ctx, SocialPostRow{Platform: p, ExternalID: post.ExternalID, SourceID: src.ID,
			PostedAt: post.PostedAt, CaptionSHA256: sum[:], ProcessedAt: s.now(), Outcome: outcome}); err != nil {
			return cursor, "", err
		}
		t := post.PostedAt
		cursor = &t
	}
	return cursor, "", nil
}

// socialPost reads one new (or edited) post and stores its events.
func (s *service) socialPost(ctx context.Context, src Source, post SocialPost, st *runState, res *SocialResult,
	retention time.Duration) (PostOutcome, string, error) {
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
	s.recordUsage(ctx, callUsage{purpose: PurposeSocial, model: x.Model, sourceID: &src.ID, runID: &st.run.ID,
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
		o, created, target, err := s.sinkSocialEvent(ctx, src, post, ev, verified, retention)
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
// disk or kept after the call. An image that fails is left out.
func (s *service) postImages(ctx context.Context, src Source, urls []string) []DraftImage {
	var out []DraftImage
	for _, u := range urls {
		if len(out) == maxPostImages || !cdnImage(u) {
			continue
		}
		page, err := s.d.Fetcher.Fetch(ctx, FetchRequest{URL: u, Accept: postImageTypes})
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
	d, ok := validateDraft(c, masked, hasImages, post.PostedAt.In(s.loc), s.loc)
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
	if conf < s.d.Config.MinConfidence {
		return ValidEvent{}, false, false
	}
	ev := ValidEvent{Title: d.Title, StartsAt: *d.StartsAt, EndsAt: d.EndsAt, AllDay: d.AllDay, Location: d.Location,
		Category: d.Category, Evidence: clip(d.Evidence, maxEvidence), Confidence: conf}
	if d.Online {
		ev.Location = "online"
	}
	return ev, d.Verified, true
}

// sinkSocialEvent stores one validated event of a club's post: the known
// event when it is the same (same fingerprint, or a near one: dupMerge),
// else a new row, public or waiting (socialHold, or a possible copy).
// poster is the event that wants the post's poster (BE-238): the new one,
// or a known public or waiting one without a poster; uuid.Nil() for none.
func (s *service) sinkSocialEvent(ctx context.Context, src Source, post SocialPost, ev ValidEvent, verified bool,
	retention time.Duration) (outcome PostOutcome, created bool, poster uuid.UUID, err error) {
	club := src.ClubOrgID
	if club == nil {
		return "", false, uuid.Nil(), ErrAdapterMismatch // a social source is a club's (000196 CHECK)
	}
	e := ImportedEvent{
		ID: uuid.NewV7(), SourceID: &src.ID, UniversityID: src.UniversityID, ClubOrgID: club, Status: StatusImported,
		Title: ev.Title, StartsAt: ev.StartsAt.UTC(), EndsAt: db.UTCPtr(ev.EndsAt), AllDay: ev.AllDay, Category: ev.Category,
		SourceURL: clip(post.Permalink, 2048), Evidence: ev.Evidence, Confidence: round2(ev.Confidence),
		Fingerprint: fingerprint(src.UniversityID, club, ev.StartsAt, ev.Title), LastSeenAt: s.now(),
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
	hold, err := s.socialHold(ctx, e, verified)
	if err != nil {
		return "", false, uuid.Nil(), err
	}
	outcome, created, poster = PostMerged, false, uuid.Nil()
	err = s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		known, sim, err := s.knownEvent(ctx, e, ev.StartsAt)
		if err != nil {
			return err
		}
		if known != nil && sim >= dupMerge {
			if err := s.d.Store.RefreshEvent(ctx, refreshed(*known, e)); err != nil {
				return err
			}
			if known.ImageFileID == nil && wantsPoster(known.Status) {
				poster = known.ID
			}
			if known.SourceID != nil && *known.SourceID == src.ID {
				return nil
			}
			return s.d.Store.AddEventSource(ctx, ImportedEventSource{ImportedEventID: known.ID, SourceID: src.ID,
				URL: e.SourceURL, SeenAt: e.LastSeenAt})
		}
		if hold || (known != nil && sim >= dupMaybe) {
			e.Status = StatusPendingReview
		}
		outcome, created, poster = PostImported, true, e.ID
		if e.Status == StatusPendingReview {
			outcome = PostQueued
		}
		return s.d.Store.InsertEvent(ctx, e)
	})
	if err != nil && db.IsUnique(err) {
		return PostMerged, false, uuid.Nil(), nil // a concurrent run stored it first
	}
	if err != nil {
		poster = uuid.Nil()
	}
	return outcome, created, poster, err
}

// knownEvent finds the event e may be a copy of: the one of its
// fingerprint (similarity 1), else the most similar event of its club on
// its local day whose start is within dupWindow (an all-day one on either
// side matches the day).
func (s *service) knownEvent(ctx context.Context, e ImportedEvent, local time.Time) (*ImportedEvent, float64, error) {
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

// socialHold reports whether a social event waits for a platform admin
// (Q-82): the extractor was less sure than PublishConfidence, its evidence
// is not a quote of the caption (a poster's words cannot be checked), or
// its club is of a special category or still waits for a category review.
func (s *service) socialHold(ctx context.Context, e ImportedEvent, verified bool) (bool, error) {
	if e.Confidence < s.d.Config.PublishConfidence || !verified {
		return true, nil
	}
	c, err := s.d.Directory.GetClub(ctx, *e.ClubOrgID)
	if err != nil {
		return true, err
	}
	if c.IsSensitive {
		return true, nil
	}
	ic, err := s.d.Store.GetImportedClub(ctx, *e.ClubOrgID)
	switch {
	case err == nil:
		return ic.NeedsReview, nil
	case errors.Is(err, errNotFound):
		return false, nil
	}
	return true, err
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
