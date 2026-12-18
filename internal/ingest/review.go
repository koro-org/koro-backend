package ingest

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"

	"koro/internal/directory"
	"koro/internal/platform/db"
	"koro/internal/platform/textx"
)

// The review queue of Q-82 (DOC-004 Ç-2, BE-233), accuracy before cost and
// speed: a valid event is public at once only when nothing holds it back;
// otherwise it waits in pending_review with its ReviewReasons until a
// platform admin approves or rejects it (review_admin.go). It is held when
//
//   - low_confidence: the extractor was less sure than
//     INGEST_PUBLISH_CONFIDENCE;
//   - evidence_incomplete: the evidence check fails: the quote does not
//     show the title (two thirds of its words) or the date (the day with
//     its month), or the time, the end or the place the extractor gave is
//     nowhere on the page (made up);
//   - sensitive_club, club_unreviewed: the club is of a special category,
//     or its category, never set to a special one automatically (BE-210,
//     BE-218), still waits for a platform admin (imported_clubs.needs_review);
//   - unverified_club: the source's match to its club is not verified
//     (Source.ClubVerified, R-006 §4.7), or the organizer an event of a
//     university page was matched to a club by is not written on the page, or
//     the post belongs to another account than the club's (shared_club.go);
//   - site_suspect: the page reads like spam (two kinds of gambling, adult
//     or pharmacy words: the injection hacked sites carry) or a club's own
//     site is partly in another script (a site that may have changed hands;
//     the hard cases pause the source before extraction, health.go);
//   - person_in_title: the title may name a person (BE-219,
//     ValidEvent.PersonInTitle: a name the mask could not see, or the mask
//     the extractor copied);
//   - possible_duplicate: a social post's event is near a known event of
//     its club without being surely the same (social_post.go, BE-221).
//
// A social post's event (sinkSocialEvent) goes through the same rules with
// its masked caption as the page: its source's club match must be verified
// (the bulk import's name match is not), and an event read from a poster
// alone always fails the evidence check (its words are not the caption's).

// importedEvent builds the row of a validated event of doc: its club (the
// source's, else the imported club the page names as its organizer), its
// facts and, by the rules above, its status and review reasons. suspect
// is the page's siteSuspicion.
func (s *service) importedEvent(ctx context.Context, src Source, doc Document, ev ValidEvent, suspect siteCheck,
	retention time.Duration) (ImportedEvent, error) {
	club, verified, err := s.eventClub(ctx, src, doc, ev)
	if err != nil {
		return ImportedEvent{}, err
	}
	e := ImportedEvent{
		ID: uuid.NewV7(), SourceID: &src.ID, UniversityID: src.UniversityID, ClubOrgID: club, Status: StatusImported,
		Title: ev.Title, StartsAt: ev.StartsAt.UTC(), EndsAt: db.UTCPtr(ev.EndsAt), AllDay: ev.AllDay, Category: ev.Category,
		SourceURL: clip(doc.URL, 2048), Evidence: ev.Evidence, Confidence: round2(ev.Confidence),
		Fingerprint: fingerprint(src.UniversityID, club, ev.StartsAt, ev.Title), LastSeenAt: s.now(),
	}
	if ev.Location != "" {
		e.LocationText = &ev.Location
	}
	e.ExpiresAt = e.End().Add(retention)
	reasons, err := s.reviewReasons(ctx, e, doc.Text, verified, suspect)
	if err != nil {
		return ImportedEvent{}, err
	}
	if ev.PersonInTitle {
		reasons = withReason(reasons, ReviewPersonInTitle)
	}
	holdFor(&e, reasons)
	return e, nil
}

// holdFor sends e to the review queue for reasons (none: e stays as it is).
func holdFor(e *ImportedEvent, reasons []ReviewReason) {
	for _, r := range reasons {
		e.Status, e.ReviewReasons = StatusPendingReview, append(e.ReviewReasons, string(r))
	}
}

// withReason adds r to rs in ReviewReasons order, once.
func withReason(rs []ReviewReason, r ReviewReason) []ReviewReason {
	if slices.Contains(rs, r) {
		return rs
	}
	rs = append(rs, r)
	order := ReviewReasons()
	slices.SortStableFunc(rs, func(a, b ReviewReason) int {
		return slices.Index(order, a) - slices.Index(order, b)
	})
	return rs
}

// eventClub returns the club of an event and whether that match is
// verified: a club source's own club (Source.ClubVerified); else the
// imported club of the university whose name key the organizer has,
// verified when the page writes the organizer as the extractor gave it;
// else none.
func (s *service) eventClub(ctx context.Context, src Source, doc Document, ev ValidEvent) (*uuid.UUID, bool, error) {
	if src.ClubOrgID != nil {
		return src.ClubOrgID, src.ClubVerified, nil
	}
	if ev.Organizer == "" {
		return nil, true, nil
	}
	ic, err := s.d.Store.FindImportedClub(ctx, src.UniversityID, directory.ClubNameKey(ev.Organizer))
	switch {
	case errors.Is(err, errNotFound):
		return nil, true, nil
	case err != nil:
		return nil, false, err
	}
	return &ic.ClubOrgID, verifyEvidence(ev.Organizer, doc.Text), nil
}

// reviewReasons returns the reasons that hold e for review (none: public
// at once), in ReviewReasons order. page is the text e was read from.
func (s *service) reviewReasons(ctx context.Context, e ImportedEvent, page string, clubVerified bool,
	suspect siteCheck) ([]ReviewReason, error) {
	var out []ReviewReason
	// The stored (two-decimal) confidence decides: what the admin sees.
	if e.Confidence < s.d.Config.PublishConfidence {
		out = append(out, ReviewLowConfidence)
	}
	if !evidenceHolds(e, page, s.loc) {
		out = append(out, ReviewEvidenceIncomplete)
	}
	if e.ClubOrgID != nil {
		club, err := s.clubReasons(ctx, *e.ClubOrgID, clubVerified)
		if err != nil {
			return nil, err
		}
		out = append(out, club...)
	}
	if suspect != "" {
		out = append(out, ReviewSiteSuspect)
	}
	return out, nil
}

// clubReasons are the reasons that are about the club, not the event.
var clubReasons = []ReviewReason{ReviewSensitiveClub, ReviewClubUnreviewed, ReviewUnverifiedClub}

// clubReasons returns the ones that hold back an event of club.
func (s *service) clubReasons(ctx context.Context, club uuid.UUID, verified bool) ([]ReviewReason, error) {
	var out []ReviewReason
	c, err := s.d.Directory.GetClub(ctx, club)
	if err != nil {
		return nil, err
	}
	if c.IsSensitive {
		out = append(out, ReviewSensitiveClub)
	}
	ic, err := s.d.Store.GetImportedClub(ctx, club)
	switch {
	case err == nil && ic.NeedsReview:
		out = append(out, ReviewClubUnreviewed)
	case err != nil && !errors.Is(err, errNotFound):
		return nil, err
	}
	if !verified {
		out = append(out, ReviewUnverifiedClub)
	}
	return out, nil
}

// ---- the evidence check

// Evidence fields: the names (as in the admin list's DTO) of the facts an
// evidence quote may show; evidence_missing lists the ones it does not
// (WEB-101: a yellow border on the field).
const (
	fieldTitle    = "title"
	fieldStartsAt = "starts_at"
	fieldEndsAt   = "ends_at"
	fieldLocation = "location_text"
)

// shown says which facts of an event a text shows.
type shown struct{ title, date, clock, end, location bool }

// showsFacts checks the facts of e against text (folded words, textx.Slug):
// the title (two thirds of its words), the start's day with its month and
// its time (unless all day), the end's day (when it ends on another day)
// and time (unless the end of the day), the place (two thirds of its
// words; "online" by an online word). A fact e lacks is shown.
func showsFacts(e ImportedEvent, text string, loc *time.Location) shown {
	toks := factTokens(text)
	start := e.StartsAt.In(loc)
	sh := shown{
		title:    wordsShown(e.Title, toks),
		date:     dayShown(start, toks),
		clock:    e.AllDay || clockShown(start, toks),
		end:      true,
		location: e.LocationText == nil || placeShown(*e.LocationText, toks),
	}
	if e.EndsAt != nil {
		end := e.EndsAt.In(loc)
		if end.YearDay() != start.YearDay() || end.Year() != start.Year() {
			sh.end = dayShown(end, toks)
		}
		if sh.end && (end.Hour() != 23 || end.Minute() != 59) {
			sh.end = clockShown(end, toks)
		}
	}
	return sh
}

// evidenceHolds is the evidence check of the queue: the quote shows the
// title and the date (the extractor's contract: "the event's name and its
// date as written"), and the page shows every other fact it gave.
func evidenceHolds(e ImportedEvent, page string, loc *time.Location) bool {
	q, p := showsFacts(e, e.Evidence, loc), showsFacts(e, page, loc)
	return q.title && q.date && p.clock && p.end && p.location
}

// evidenceGaps lists the fields of e its evidence quote does not show,
// never nil (the admin list's evidence_missing).
func evidenceGaps(e ImportedEvent, loc *time.Location) []string {
	sh := showsFacts(e, e.Evidence, loc)
	out := []string{}
	if !sh.title {
		out = append(out, fieldTitle)
	}
	if !sh.date || !sh.clock {
		out = append(out, fieldStartsAt)
	}
	if !sh.end {
		out = append(out, fieldEndsAt)
	}
	if !sh.location {
		out = append(out, fieldLocation)
	}
	return out
}

// factTokens folds text into the words the checks compare: textx.Slug's
// words, a run of letters and a run of digits apart ("21t14" of an ISO
// time), a compact date "20261121" as 2026, 11, 21 and a compact time
// after "t" ("140000", "1400") as 14, 00(, 00): the structured readers'
// evidence quotes the source's own fields (BE-217).
func factTokens(text string) []string {
	var out []string
	for _, w := range strings.Split(textx.Slug(text, 0), "-") {
		start := 0
		for i := 1; i <= len(w); i++ {
			if i < len(w) && isDigits(w[i-1:i]) == isDigits(w[i:i+1]) {
				continue
			}
			part := w[start:i]
			start = i
			switch {
			case len(part) == 8 && isDigits(part) && (part[:2] == "19" || part[:2] == "20"):
				out = append(out, part[:4], part[4:6], part[6:])
			case (len(part) == 4 || len(part) == 6) && isDigits(part) && len(out) > 0 && out[len(out)-1] == "t":
				for j := 0; j < len(part); j += 2 {
					out = append(out, part[j:j+2])
				}
			default:
				out = append(out, part)
			}
		}
	}
	return out
}

// wordsShown reports whether at least two thirds of the words of phrase
// (three letters or more, or a number) are among toks, a Turkish suffix
// allowed on either side ("sergi" and "sergisi"). A phrase without such a
// word cannot be checked and passes.
func wordsShown(phrase string, toks []string) bool {
	var words []string
	for _, w := range factTokens(phrase) {
		if len(w) >= 3 || w != "" && isDigits(w) {
			words = append(words, w)
		}
	}
	if len(words) == 0 {
		return true
	}
	found := 0
	for _, w := range words {
		if slices.ContainsFunc(toks, func(t string) bool { return sameWord(w, t) }) {
			found++
		}
	}
	return 3*found >= 2*len(words)
}

// sameWord reports whether two folded words are one, a suffix allowed on
// a word of four letters or more.
func sameWord(a, b string) bool {
	if a == b {
		return true
	}
	if len(a) < 4 || len(b) < 4 {
		return false
	}
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// onlineWords show an online place ("online" is the extractor's word for
// it, the page may say çevrimiçi or name the service).
var onlineWords = []string{"online", "cevrimici", "uzaktan", "zoom", "teams", "meet", "youtube", "webinar", "twitch",
	"discord"}

// placeShown reports whether toks show a place.
func placeShown(place string, toks []string) bool {
	if textx.Slug(place, 0) == "online" {
		return slices.ContainsFunc(toks, func(t string) bool {
			return slices.ContainsFunc(onlineWords, func(w string) bool { return sameWord(w, t) })
		})
	}
	return wordsShown(place, toks)
}

// monthWords are the folded month names (extractor_fake.go's, Turkish and
// English) and the Turkish short forms.
var monthWords = func() map[string]int {
	out := map[string]int{"oca": 1, "sub": 2, "nis": 4, "haz": 6, "tem": 7, "agu": 8, "agt": 8, "eyl": 9, "eki": 10,
		"kas": 11, "ara": 12, "sept": 9}
	for name, m := range months {
		out[textx.Slug(name, 0)] = m
	}
	return out
}()

// dayShown reports whether toks write the day of t with its month within
// two words ("7 Kasım", "Kasım 7", "28 - 29 Kasım", "07.11", "2026-11-07");
// the month by its name (a suffix allowed on a full name), a short form
// or its number.
func dayShown(t time.Time, toks []string) bool {
	d, m := t.Day(), int(t.Month())
	for i, tok := range toks {
		if !isNumber(tok, d) {
			continue
		}
		for j := max(0, i-2); j <= min(len(toks)-1, i+2); j++ {
			if j != i && monthToken(toks[j], m) {
				return true
			}
		}
	}
	return false
}

// monthToken reports whether a folded word is month m.
func monthToken(tok string, m int) bool {
	if isNumber(tok, m) {
		return true
	}
	if v, ok := monthWords[tok]; ok {
		return v == m
	}
	for name, v := range monthWords {
		if v == m && len(name) >= 4 && strings.HasPrefix(tok, name) {
			return true
		}
	}
	return false
}

// clockShown reports whether toks write the time of t: "18:00", "18.00",
// "saat 18" (on the hour), "6 pm", "6:30 pm", "6pm".
func clockShown(t time.Time, toks []string) bool {
	h, mi := t.Hour(), t.Minute()
	h12, half := h%12, "am"
	if h12 == 0 {
		h12 = 12
	}
	if h >= 12 {
		half = "pm"
	}
	at := func(i int) string {
		if i >= 0 && i < len(toks) {
			return toks[i]
		}
		return ""
	}
	for i, tok := range toks {
		switch {
		case isNumber(tok, h) && isMinute(at(i+1), mi),
			mi == 0 && isNumber(tok, h) && at(i-1) == "saat",
			isNumber(tok, h12) && (mi == 0 && at(i+1) == half || isMinute(at(i+1), mi) && at(i+2) == half),
			mi == 0 && tok == strconv.Itoa(h12)+half:
			return true
		}
	}
	return false
}

// isNumber reports whether tok is n written with one or two digits.
func isNumber(tok string, n int) bool {
	v, err := strconv.Atoi(tok)
	return err == nil && len(tok) <= 2 && v == n
}

func isMinute(tok string, m int) bool { return len(tok) == 2 && isNumber(tok, m) }

// ---- site suspicion

// Suspicion checks of a page (logged, never shown): weaker signs than
// health.go's; the page is read, but its events wait for review.
const (
	checkSpam  siteCheck = "spam"         // two kinds of spam words or more
	checkMixed siteCheck = "mixed_script" // a club's own site partly in another script
)

// suspectLatinShare: a club page whose Latin share is below it (but not
// below minLatinShare, where it pauses) is suspect.
const suspectLatinShare = 0.85

// spamTerms are folded (textx.Slug) words and phrases of the spam a hacked
// or changed-hands site serves (Turkish betting spam is the commonest
// injection on Turkish university hosts). One alone proves nothing (a
// "Casino Night"); two different ones are a sign. A word of four letters
// or more may carry a suffix ("bahisler").
var spamTerms = []string{"bahis", "casino", "kumarhane", "slot", "rulet", "jackpot", "iddaa", "deneme-bonusu",
	"bonus-veren", "freespin", "free-spin", "betting", "sportsbook", "escort", "eskort", "porno", "viagra", "cialis",
	"hacklink", "takipci-satin"}

// siteSuspicion returns the suspicion check a fetched page raises, "" when
// none: spam words on any page, another script on a club's own site.
func siteSuspicion(club bool, p Page, docs []Document) siteCheck {
	text := pageText(p, docs)
	if spamKinds(text) >= 2 {
		return checkSpam
	}
	if share, letters := latinShare(text); club && letters >= minScriptLetters && share < suspectLatinShare {
		return checkMixed
	}
	return ""
}

// spamKinds counts the spamTerms text contains.
func spamKinds(text string) int {
	folded := "-" + textx.Slug(text, 0) + "-"
	n := 0
	for _, term := range spamTerms {
		if strings.Contains(folded, "-"+term+"-") || !strings.Contains(term, "-") && len(term) >= 4 &&
			strings.Contains(folded, "-"+term) {
			n++
		}
	}
	return n
}
