package ingest

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"uuid"

	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/platform/problem"
	"koro/internal/platform/textx"
)

// Social source discovery (BE-223; R-006 §4.4): a club's public accounts
// become its social sources without a platform admin typing them in. The
// paths, most trusted first:
//
//  1. the university's official club list names the account (importClub):
//     verified, read like an admin's source;
//  2. the club's own site links it (<a href>, <link rel=me>; the htmlpage
//     adapter's Parsed.Profiles);
//  3. the club's Linktree page links it: the page is read once (a one-off
//     source of adapter linktree; R-006 §8 K-8: its robots.txt refuses every
//     robot and is knowingly not asked), only where Config.LinktreeEnabled says
//     so (off by default: Q-122, BE-273). Off, the page is a paused source;
//  4. the research CSVs (adminImportSocialSources, adminBulkAddSocialSources):
//     the admin's own import, named by club name (social_bulk.go).
//
// The fifth path of R-006, the club admin's own account, is not here: a club
// that claimed its profile speaks for itself and its sources pause (claimed);
// BE-226 connects its account instead.
//
// Accuracy first (R-006 §4.4: the wrong account on a club is the largest
// risk): an account found on a page (2, 3) starts paused (match_review) and
// is neither read nor paid for until a platform admin confirms the match
// (adminUpdateIngestSource club_verified). One whose name gives no hint of
// the club (clubMatch: a person's account, the university's, a sponsor's) is
// never added from a page. Every path skips an account that opted out
// (checkSocialSource) and never moves an account to another club: the first
// club that has it keeps it (the canonical profile URL is unique).

// maxDiscoveredLinks bounds the links read from one page or one list entry.
const maxDiscoveredLinks = 20

// discovery is one page's (or list entry's) links for one club.
type discovery struct {
	universityID uuid.UUID
	clubID       uuid.UUID
	// name and abbr are the club's (the match hints; abbr may be "").
	name, abbr string
	via        FoundVia
	links      []string
}

// verified reports whether the path vouches for the match by itself.
func (d discovery) verified() bool { return d.via == FoundOfficialList }

// trusted reports whether an account without a hint of the club is still
// added: the official list names it, or the platform admin imports it.
func (d discovery) trusted() bool { return d.verified() || d.via == FoundImport }

// discoverAccounts adds the club's accounts and Linktree pages among the
// links and returns how many sources it created. An account the club has
// already is left as it is, but the official list verifies a match that was
// waiting (verifyFound). err only for a failure of the server.
func (s *service) discoverAccounts(ctx context.Context, d discovery) (int, error) {
	if len(d.links) == 0 {
		return 0, nil
	}
	club, err := s.d.Directory.GetClub(ctx, d.clubID)
	if errors.Is(err, directory.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	hints, err := s.matchHints(ctx, d)
	if err != nil {
		return 0, err
	}
	created := 0
	seen := map[string]bool{}
	for _, raw := range d.links {
		if len(seen) >= maxDiscoveredLinks {
			break
		}
		src, ok, err := s.foundSource(ctx, d, hints, raw)
		if err != nil {
			return created, err
		}
		if !ok || seen[src.URL] {
			continue
		}
		seen[src.URL] = true
		n, err := s.insertFound(ctx, d, club, src)
		if err != nil {
			return created, err
		}
		created += n
	}
	return created, nil
}

// parseLink reads a link found on a page; ok=false for one that is too long
// or is no URL: pages carry broken links, which are skipped, not failures.
func parseLink(raw string) (u *url.URL, ok bool) {
	if len(raw) > maxSocialRaw {
		return nil, false
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	return u, err == nil
}

// foundSource builds the source of one link: a social account of a
// platform the feeds read, or a Linktree page (not from a Linktree page
// itself); ok=false for anything else, an account that opted out, one whose
// name gives no hint of the club on a page path, or an invalid row. err only
// for a failure of the server.
func (s *service) foundSource(ctx context.Context, d discovery, h matchHints, raw string) (Source, bool, error) {
	u, ok := parseLink(raw)
	if !ok {
		return Source{}, false, nil
	}
	in := SourceInput{UniversityID: d.universityID, ClubOrgID: &d.clubID, ClubVerified: d.verified()}
	var score int
	if page, name, ok := linktreePage(u); ok {
		if d.via == FoundLinktree {
			return Source{}, false, nil // one page deep: a Linktree's Linktree is not read
		}
		var hint bool
		if score, hint = h.match(name); !hint && !d.trusted() {
			return Source{}, false, nil
		}
		in.Kind, in.Adapter, in.URL, in.Label = KindEvents, AdapterLinktree, page, "Linktree "+name
	} else {
		p, ok := hostPlatform[socialHost(u)]
		if !ok {
			return Source{}, false, nil
		}
		adapter, _ := adapterOf(p)
		link, handle, ok := socialProfile(adapter, raw)
		if !ok {
			return Source{}, false, nil
		}
		var hint bool
		if score, hint = h.match(handle); !hint && !d.trusted() {
			return Source{}, false, nil
		}
		in.Kind, in.Adapter, in.URL, in.Label = KindSocial, adapter, link, platformTitles[p]+" @"+handle
	}
	src, err := s.checkSource(ctx, in)
	switch {
	case errors.Is(err, ErrAccountOptedOut), problem.IsClientError(err):
		return Source{}, false, nil
	case err != nil:
		return Source{}, false, err
	}
	return foundAs(src, d, score), true, nil
}

// foundAs stamps a discovered source: its path, its score and, when the path
// does not vouch for the match, the pause until a platform admin does.
func foundAs(src Source, d discovery, score int) Source {
	via := d.via
	src.FoundVia, src.ClubMatchScore = &via, &score
	if src.Kind == KindSocial && (d.via == FoundClubSite || d.via == FoundLinktree) {
		reason := PausedMatchReview
		src.Enabled, src.PausedReason, src.NextRunAt = false, &reason, nil
	}
	return src
}

// insertFound writes a discovered source (a claimed club's pauses: the club
// speaks for itself) and returns 1 when it is new.
func (s *service) insertFound(ctx context.Context, d discovery, club directory.Club, src Source) (int, error) {
	if club.ClaimStatus == directory.ClaimClaimed && src.Enabled {
		reason := PausedClaimed
		src.Enabled, src.PausedReason, src.NextRunAt = false, &reason, nil
	}
	row, created, err := s.d.Store.InsertSource(ctx, src)
	switch {
	case errors.Is(err, ErrSourceExists):
		return 0, nil // the account under another URL: it is someone's already
	case err != nil:
		return 0, err
	case created:
		return 1, nil
	}
	if d.verified() && row.ClubOrgID != nil && *row.ClubOrgID == d.clubID && !row.ClubVerified && !row.ClubMatchRefused {
		return 0, s.verifyFound(ctx, row.ID, club)
	}
	return 0, nil
}

// verifyFound marks a source's match verified (the official list names the
// account the club had from a page or an import) and starts one that waited
// for it (match_review), as adminUpdateIngestSource's club_verified does;
// the events that waited for the match alone are published (BE-270). A match
// an admin withdrew stays withdrawn.
func (s *service) verifyFound(ctx context.Context, id uuid.UUID, club directory.Club) error {
	src, err := s.d.Store.LockSource(ctx, id)
	if err != nil {
		return err
	}
	if src.ClubVerified || src.ClubMatchRefused {
		return nil // an admin decided on it meanwhile
	}
	before := src
	src.ClubVerified = true
	s.startMatched(&src, club)
	if err := s.d.Store.UpdateSource(ctx, src); err != nil {
		return err
	}
	// What waited for the match alone is public now (BE-270); the official
	// list never withdraws one, so no poster is unpublished (actor unused).
	moves, err := s.moveMatch(ctx, authz.SystemActor(FetchDueJobName), before, src)
	if err != nil || moves == (matchMoves{}) {
		return err
	}
	meta := moves.meta()
	meta["club_verified_before"], meta["club_verified"] = false, true
	meta["verified_by"] = string(FoundOfficialList)
	return s.auditSource(ctx, authz.SystemActor(FetchDueJobName), authz.IngestSourceUpdate, src, meta)
}

// startMatched starts a source that waited for its match (match_review),
// or pauses it as claimed when its club speaks for itself.
func (s *service) startMatched(src *Source, club directory.Club) {
	if src.PausedReason == nil || *src.PausedReason != PausedMatchReview {
		return
	}
	if club.ClaimStatus == directory.ClaimClaimed {
		reason := PausedClaimed
		src.PausedReason = &reason
		return
	}
	now := s.now()
	src.Enabled, src.PausedReason, src.FailCount, src.NextRunAt = true, nil, 0, &now
}

// discoverFromPage adds the accounts a club's page links (its own site, its
// Linktree; Parsed.Profiles): never verified by the page alone.
func (s *service) discoverFromPage(ctx context.Context, src Source, links []string) (int, error) {
	if src.ClubOrgID == nil || len(links) == 0 {
		return 0, nil
	}
	via := FoundClubSite
	if src.Adapter == AdapterLinktree {
		via = FoundLinktree
	}
	org, err := s.d.Orgs.Get(ctx, *src.ClubOrgID)
	if err != nil {
		return 0, err
	}
	return s.discoverAccounts(ctx, discovery{universityID: src.UniversityID, clubID: *src.ClubOrgID, name: org.Name,
		via: via, links: links})
}

// hostPlatform maps the social_links keys (socialHost) to the platforms a
// feed reads.
var hostPlatform = map[string]Platform{
	"instagram": PlatformInstagram, "twitter": PlatformX, "facebook": PlatformFacebook, "tiktok": PlatformTikTok,
	"linkedin": PlatformLinkedIn,
}

// linktreeNameRe is a Linktree page name.
var linktreeNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// linktreePage reads a Linktree page URL: its canonical https URL (the
// name's case kept: Linktree answers it as given) and the name; ok=false for
// another host or path.
func linktreePage(u *url.URL) (page, name string, ok bool) {
	if u == nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Port() != "" ||
		socialHost(u) != "linktree" {
		return "", "", false
	}
	name = strings.Trim(u.EscapedPath(), "/")
	if !linktreeNameRe.MatchString(name) {
		return "", "", false
	}
	return "https://linktr.ee/" + name, name, true
}

// isLinktreeURL reports whether a URL is a Linktree page (the guard fetches
// it for the linktree adapter only).
func isLinktreeURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	_, _, ok := linktreePage(u)
	return ok
}

// ---- the match hints

// matchHints are what an account's name may share with its club.
type matchHints struct {
	words []string // the club name's key words of 4+ letters (ClubNameKey)
	abbrs []string // the abbreviation and the initials, 3+ letters
	unis  []string // the university's short names, 3+ letters
}

// Match weights (clubMatch; capped at 100).
const (
	matchName  = 50
	matchAbbr  = 30
	matchUni   = 20
	matchClubW = 10
)

// clubWords in an account name say it is a club's (folded, no separators).
var clubWords = []string{"kulub", "kulup", "club", "toplulu", "society", "takim", "team", "ieee", "acm"}

// matchHints reads the hints of a discovery's club and university.
func (s *service) matchHints(ctx context.Context, d discovery) (matchHints, error) {
	h := clubHints(d.name, d.abbr)
	uni, err := s.d.Directory.GetUniversity(ctx, d.universityID)
	switch {
	case errors.Is(err, directory.ErrNotFound):
		return h, nil
	case err != nil:
		return h, err
	}
	h.unis = universityHints(uni)
	return h, nil
}

// clubHints are the name's key words, its parenthesised abbreviation, the
// given one and the initials of its words (with and without the noise
// words: "Atatürkçü Düşünce Kulübü" is adk and ad).
func clubHints(name, abbr string) matchHints {
	var h matchHints
	for w := range strings.FieldsSeq(directory.ClubNameKey(name)) {
		if len(w) >= 4 {
			h.words = append(h.words, w)
		}
	}
	add := func(a string) {
		a = compact(a)
		if len(a) >= 3 && !slices.Contains(h.abbrs, a) {
			h.abbrs = append(h.abbrs, a)
		}
	}
	add(abbr)
	if i, j := strings.IndexByte(name, '('), strings.IndexByte(name, ')'); i >= 0 && j > i {
		add(name[i+1 : j])
		name = name[:i]
	}
	var all, kept strings.Builder
	key := " " + directory.ClubNameKey(name) + " "
	for w := range strings.SplitSeq(textx.Slug(name, 0), "-") {
		if w == "" {
			continue
		}
		all.WriteByte(w[0])
		if strings.Contains(key, " "+w+" ") {
			kept.WriteByte(w[0])
		}
	}
	add(all.String())
	add(kept.String())
	return h
}

// universityHints are a university's short name and its site's first label
// (metu of www.metu.edu.tr).
func universityHints(u directory.University) []string {
	var out []string
	add := func(a string) {
		a = compact(a)
		if len(a) >= 3 && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	if u.ShortName != nil {
		add(*u.ShortName)
	}
	if u.WebsiteURL != nil {
		if p, err := url.Parse(*u.WebsiteURL); err == nil {
			label, _, _ := strings.Cut(strings.TrimPrefix(strings.ToLower(p.Hostname()), "www."), ".")
			add(label)
		}
	}
	return out
}

// match scores an account name against the hints (0–100) and reports
// whether it names the club at all (its name, its abbreviation or a club
// word): the university's name alone is no club's.
func (h matchHints) match(handle string) (int, bool) {
	c := compact(handle)
	score, club := 0, false
	if slices.ContainsFunc(h.words, func(w string) bool {
		return strings.Contains(c, w) || len(w) >= 6 && strings.Contains(c, w[:5])
	}) {
		score, club = score+matchName, true
	}
	if slices.ContainsFunc(h.abbrs, func(a string) bool { return strings.Contains(c, a) }) {
		score, club = score+matchAbbr, true
	}
	if slices.ContainsFunc(h.unis, func(u string) bool { return strings.Contains(c, u) }) {
		score += matchUni
	}
	if slices.ContainsFunc(clubWords, func(w string) bool { return strings.Contains(c, w) }) {
		score, club = score+matchClubW, true
	}
	return min(score, 100), club
}

// compact folds a name to its ASCII letters and digits (textx.Slug without
// the separators).
func compact(s string) string { return strings.ReplaceAll(textx.Slug(s, 0), "-", "") }
