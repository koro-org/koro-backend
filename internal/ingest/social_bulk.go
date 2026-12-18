package ingest

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"uuid"

	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/platform/problem"
)

// adminBulkAddSocialSources (BE-222; R-006 §4.4 discovery path 4: the
// research CSVs): many clubs' accounts at once. Each row names a
// university, the club (its ID, or its name matched within the university
// by directory.ClubNameKey) and the account (a name, @name or profile
// URL). A row whose club or account cannot be resolved is skipped and
// reported, never guessed: no club is opened, an ambiguous name matches
// nothing. A club named by its ID is the admin's own match (verified); a
// name match is not (club_verified=false: BE-233 sends what such a source
// finds to the review queue). Each row is its own transaction: a re-run
// reports the rows already added as existing.

// BulkSocialItem is one row of adminBulkAddSocialSources.
type BulkSocialItem struct {
	UniversityID uuid.UUID
	ClubID       *uuid.UUID
	ClubName     string
	// Platform: "" is Instagram; PlatformLinktree is the club's Linktree page
	// (read once for the accounts it links; BE-223).
	Platform Platform
	// Handle: the account name, @name or the profile URL.
	Handle string
	// Line and Column say where an imported CSV gave the row
	// (adminImportSocialSources; 0 and "" otherwise).
	Line   int
	Column string
}

// PlatformLinktree is a bulk or imported row's Linktree page (BE-223): no
// feed reads it, the linktree adapter reads it once for discovery.
const PlatformLinktree Platform = "linktree"

// BulkStatus is what happened to a row.
type BulkStatus string

// Row statuses.
const (
	BulkCreated  BulkStatus = "created"
	BulkExisting BulkStatus = "existing"
	BulkSkipped  BulkStatus = "skipped"
)

// Why a row was skipped (BulkSocialRow.Reason).
const (
	BulkBadHandle         = "bad_handle"
	BulkUnknownUniversity = "university_not_found"
	BulkNoClub            = "club_missing"
	BulkClubNotFound      = "club_not_found"
	BulkClubAmbiguous     = "club_ambiguous"
	BulkClubElsewhere     = "club_university_mismatch"
	BulkOptedOut          = "opted_out"
	BulkInvalid           = "invalid"
)

// BulkSkipReasons lists the reasons (OpenAPI enum).
func BulkSkipReasons() []string {
	return []string{BulkBadHandle, BulkUnknownUniversity, BulkNoClub, BulkClubNotFound, BulkClubAmbiguous,
		BulkClubElsewhere, BulkOptedOut, BulkInvalid}
}

// BulkSocialRow is the outcome of one row.
type BulkSocialRow struct {
	Index        int
	Line         int    // the CSV line (adminImportSocialSources)
	Column       string // the CSV column (adminImportSocialSources)
	Handle       string // the account read ("" when unreadable)
	Status       BulkStatus
	Reason       string // skipped only
	ClubID       *uuid.UUID
	ClubVerified bool
	SourceID     *uuid.UUID
}

// BulkSocialResult is the answer of adminBulkAddSocialSources.
type BulkSocialResult struct {
	Created, Existing, Skipped int
	Rows                       []BulkSocialRow
}

// MaxBulkSocialItems bounds the rows of one call.
const MaxBulkSocialItems = 1000

// platformProfile is the profile URL of an account name per platform.
var platformProfile = map[Platform]func(h string) string{
	PlatformInstagram: func(h string) string { return "https://www.instagram.com/" + h + "/" },
	PlatformX:         func(h string) string { return "https://x.com/" + h },
	PlatformFacebook:  func(h string) string { return "https://www.facebook.com/" + h },
	PlatformTikTok:    func(h string) string { return "https://www.tiktok.com/@" + h },
	PlatformLinkedIn:  func(h string) string { return "https://www.linkedin.com/company/" + h + "/" },
}

// platformTitles label a social source ("Instagram @name").
var platformTitles = map[Platform]string{PlatformInstagram: "Instagram", PlatformX: "X", PlatformFacebook: "Facebook",
	PlatformTikTok: "TikTok", PlatformLinkedIn: "LinkedIn"}

// adapterOf returns the social adapter of a platform.
func adapterOf(p Platform) (AdapterName, bool) {
	for _, a := range socialAdapters {
		if a.platform == p {
			return a.name, true
		}
	}
	return "", false
}

// bulkProfile reads a row's account: the adapter, the profile URL and the
// handle (ok=false: not an account of the platform). A Linktree row is its
// page and name.
func bulkProfile(p Platform, raw string) (AdapterName, string, string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > maxSocialRaw {
		return "", "", "", false
	}
	if p == PlatformLinktree {
		if !strings.Contains(raw, "/") {
			raw = "https://linktr.ee/" + strings.TrimPrefix(raw, "@")
		} else if !strings.Contains(raw, "://") {
			raw = "https://" + raw
		}
		u, err := url.Parse(raw)
		if err != nil {
			return "", "", "", false
		}
		page, name, ok := linktreePage(u)
		return AdapterLinktree, page, name, ok
	}
	adapter, ok := adapterOf(p)
	if !ok {
		return "", "", "", false
	}
	if !strings.Contains(raw, "/") {
		raw = platformProfile[p](strings.ToLower(strings.TrimPrefix(raw, "@")))
	} else if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	link, handle, ok := socialProfile(adapter, raw)
	return adapter, link, handle, ok
}

// AdminBulkAddSocialSources implements Service.
func (s *service) AdminBulkAddSocialSources(ctx context.Context, a authz.Actor, items []BulkSocialItem) (BulkSocialResult, error) {
	if err := authz.Can(ctx, a, authz.IngestSourceCreate, adminSurface); err != nil {
		return BulkSocialResult{}, err
	}
	if len(items) == 0 || len(items) > MaxBulkSocialItems {
		return BulkSocialResult{}, problem.Field("body", "must hold 1 to 1000 rows")
	}
	return s.bulkAdd(ctx, a, items)
}

// bulkAdd adds the rows' sources one by one (each its own transaction).
func (s *service) bulkAdd(ctx context.Context, a authz.Actor, items []BulkSocialItem) (BulkSocialResult, error) {
	m := clubMatcher{s: s, unis: map[uuid.UUID]*uniClubs{}, hints: map[uuid.UUID]matchHints{}}
	out := BulkSocialResult{Rows: make([]BulkSocialRow, 0, len(items))}
	for i, it := range items {
		row, err := s.bulkRow(ctx, a, &m, i, it)
		if err != nil {
			return BulkSocialResult{}, err
		}
		switch row.Status {
		case BulkCreated:
			out.Created++
		case BulkExisting:
			out.Existing++
		default:
			out.Skipped++
		}
		out.Rows = append(out.Rows, row)
	}
	return out, nil
}

// bulkRow adds one row's source; err only for a failure of the server.
func (s *service) bulkRow(ctx context.Context, a authz.Actor, m *clubMatcher, i int, it BulkSocialItem) (BulkSocialRow, error) {
	row := BulkSocialRow{Index: i, Line: it.Line, Column: it.Column, Status: BulkSkipped}
	if it.Platform == "" {
		it.Platform = PlatformInstagram
	}
	adapter, link, handle, ok := bulkProfile(it.Platform, it.Handle)
	if !ok {
		row.Reason = BulkBadHandle
		return row, nil
	}
	row.Handle = handle
	uni, err := m.university(ctx, it.UniversityID)
	if err != nil || uni == nil {
		row.Reason = BulkUnknownUniversity
		return row, err
	}
	club, verified, reason, err := m.club(ctx, uni, it)
	if err != nil || reason != "" {
		row.Reason = reason
		return row, err
	}
	row.ClubID, row.ClubVerified = &club, verified
	in := SourceInput{Kind: KindSocial, Adapter: adapter, URL: link, Label: platformTitles[it.Platform] + " @" + handle,
		UniversityID: it.UniversityID, ClubOrgID: &club}
	if adapter == AdapterLinktree {
		in.Kind, in.Label = KindEvents, "Linktree "+handle
	}
	src, err := s.checkSource(ctx, in)
	switch {
	case errors.Is(err, ErrAccountOptedOut):
		row.Reason = BulkOptedOut
		return row, nil
	case problem.IsClientError(err):
		row.Reason = BulkInvalid
		return row, nil
	case err != nil:
		return row, err
	}
	// BE-233: a name match is not verified; what the source finds waits
	// for review (unverified_club). BE-223: the path and the name's score
	// show in the admin's match queue.
	hints, err := m.clubHints(ctx, uni, club)
	if err != nil {
		return row, err
	}
	score, _ := hints.match(handle)
	via := FoundImport
	src.ClubVerified, src.FoundVia, src.ClubMatchScore = verified, &via, &score
	err = s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		stored, created, err := s.d.Store.InsertSource(ctx, src)
		if err != nil {
			return err
		}
		row.SourceID = &stored.ID
		if !created {
			row.Status, row.ClubID = BulkExisting, stored.ClubOrgID
			return nil
		}
		row.Status = BulkCreated
		return s.auditSource(ctx, a, authz.IngestSourceCreate, stored, map[string]any{"bulk": true,
			"club_verified": verified})
	})
	return row, err
}

// clubMatcher resolves the rows' universities and clubs, each university
// read once per call.
type clubMatcher struct {
	s     *service
	unis  map[uuid.UUID]*uniClubs
	hints map[uuid.UUID]matchHints // by club
}

// uniClubs is a university with its clubs by name key (nil keys: not read
// yet).
type uniClubs struct {
	uni  directory.University
	keys map[string][]uuid.UUID
}

// clubHints returns the match hints of a club of the university (its name
// read once per call).
func (m *clubMatcher) clubHints(ctx context.Context, u *uniClubs, club uuid.UUID) (matchHints, error) {
	if h, ok := m.hints[club]; ok {
		return h, nil
	}
	o, err := m.s.d.Orgs.Get(ctx, club)
	if err != nil {
		return matchHints{}, err
	}
	h := clubHints(o.Name, "")
	h.unis = universityHints(u.uni)
	m.hints[club] = h
	return h, nil
}

// university returns the university (nil: unknown).
func (m *clubMatcher) university(ctx context.Context, id uuid.UUID) (*uniClubs, error) {
	if u, ok := m.unis[id]; ok {
		return u, nil
	}
	u, err := m.s.d.Directory.GetUniversity(ctx, id)
	if errors.Is(err, directory.ErrNotFound) {
		m.unis[id] = nil
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m.unis[id] = &uniClubs{uni: u}
	return m.unis[id], nil
}

// club resolves a row's club: by ID (verified) or by name within the
// university (not verified); reason says why none.
func (m *clubMatcher) club(ctx context.Context, u *uniClubs, it BulkSocialItem) (uuid.UUID, bool, string, error) {
	if it.ClubID != nil {
		c, err := m.s.d.Directory.GetClub(ctx, *it.ClubID)
		switch {
		case errors.Is(err, directory.ErrNotFound):
			return uuid.Nil(), false, BulkClubNotFound, nil
		case err != nil:
			return uuid.Nil(), false, "", err
		case c.UniversityID != u.uni.ID:
			return uuid.Nil(), false, BulkClubElsewhere, nil
		}
		return c.OrgID, true, "", nil
	}
	name := strings.TrimSpace(it.ClubName)
	if name == "" {
		return uuid.Nil(), false, BulkNoClub, nil
	}
	if u.keys == nil {
		if err := m.readClubs(ctx, u); err != nil {
			return uuid.Nil(), false, "", err
		}
	}
	key := directory.ClubNameKey(name)
	found := append([]uuid.UUID(nil), u.keys[key]...)
	// The official lists' key of a club (imported_clubs) holds even after
	// its admin renamed it.
	ic, err := m.s.d.Store.FindImportedClub(ctx, u.uni.ID, key)
	switch {
	case err == nil:
		if !slices.Contains(found, ic.ClubOrgID) {
			found = append(found, ic.ClubOrgID)
		}
	case !errors.Is(err, errNotFound):
		return uuid.Nil(), false, "", err
	}
	switch len(found) {
	case 0:
		return uuid.Nil(), false, BulkClubNotFound, nil
	case 1:
		return found[0], false, "", nil
	}
	return uuid.Nil(), false, BulkClubAmbiguous, nil
}

// readClubs keys the university's clubs by their name.
func (m *clubMatcher) readClubs(ctx context.Context, u *uniClubs) error {
	ids, err := m.s.d.Directory.UniversityOrgs(ctx, u.uni.ID)
	if err != nil {
		return err
	}
	clubs := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if id != u.uni.OrgID {
			clubs = append(clubs, id)
		}
	}
	names, err := m.s.d.Orgs.GetMany(ctx, clubs)
	if err != nil {
		return err
	}
	u.keys = map[string][]uuid.UUID{}
	for _, id := range clubs {
		if o, ok := names[id]; ok {
			k := directory.ClubNameKey(o.Name)
			u.keys[k] = append(u.keys[k], id)
		}
	}
	return nil
}
