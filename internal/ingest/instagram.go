package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"
	"uuid"

	"koro/internal/audit"
	"koro/internal/authz"
	"koro/internal/directory"
	"koro/internal/platform/crypto"
	"koro/internal/platform/problem"
	"koro/internal/platform/token"
)

// A club's own Instagram account (BE-226; R-006 §4.9, Q-72): the club's admin
// connects it once, and its posts are read through Meta's API with the club's
// consent instead of from its public page. It is also how a club's admin gives
// the club's account to Koro at all (R-006 §4.4, the fifth way).
//
// Connecting is OAuth's authorization code flow, with Instagram's page between
// two calls of the same admin:
//
//   - StartInstagram gives a state: 256 random bits, one use, ten minutes. What
//     is stored is a hash of the state with the session, the user and the club
//     (instagramState), so another session, another user or another club cannot
//     use it, and the row tells nothing;
//   - the owner consents on Instagram and comes back to one configured page of
//     the web (never an address from a request), which calls ConnectInstagram
//     with the code and the state. The call is the admin's own, so everything is
//     asked again: that the club is there and active, that the actor is its
//     club_admin now, then the state, and only then the code is exchanged.
//
// One account, one club: an account connected to another club is refused
// (ErrInstagramTaken). When that club's connection has ended, the account is
// free: its owner has just shown who runs it, so what it gave the former club is
// deleted, that club's admins are told (EndedMoved) and the new club starts
// afresh. An account is its ID, never its name: a name changes hands, and a source
// that only had the name keeps its events and its club, and loses the name
// (vacate). A club has one account: to change it, it disconnects first
// (ErrInstagramOtherAccount).
//
// A connection opens a source (adapter instagram_graph, verified: the consent is
// the proof) and pauses the account's public one (connected): the club's own
// takes over what that one read, so no post is read twice. Events follow every
// rule of a social source (social_post.go): the review queue, the opt-out list,
// the posters; nothing but the account's posts is asked of Meta.
//
// The token is sealed under a purpose that names the account, is opened only for
// a call, and is in no log, error, audit record, response or event. It goes in
// the statement that ends the connection, whoever ends it (endConnection): the
// club, an opt-out, the club's closure or its new admin's claim, Meta's notice that
// the owner removed Koro, a token Meta refuses, one not renewed in time, or two
// weeks in which nobody read the account (instagram_upkeep.go).
// Then Meta is asked to take it back; it documents no way to, for this login, so
// the answer says whether the owner still has to remove Koro in Instagram.
//
// When a connection ends, the public page is not read in its stead: not being
// read may be what the owner wanted (R-006 §4.9). That holds for a public source
// made later too, by the official list or an import (InstagramWithdrawal: the
// name's keyed digest), until the account is connected again or a platform admin
// enables the page; after a data deletion request only a new consent lifts it.
//
// Meta signs two callbacks with the app's secret: the owner removed the app
// (InstagramDeauthorized: the connection ends) and wants its data gone
// (InstagramDataDeletion: all that was read through it is deleted too; the request
// is stored first and tried again until it is done). Both answer alike whether the
// account is known or not. The two requests look the same: what keeps one from
// being played back, at either address, is its date (callback): not older than a
// day, nor than the consent it would end.

// InstagramPurposePrefix is the envelope purpose of a connection's token, before
// the account's ID (crypto.rewrap rebuilds it).
const InstagramPurposePrefix = "ingest.instagram_connections.access_token:"

const (
	// instagramStateLife is how long the owner has on Instagram's page.
	instagramStateLife = 10 * time.Minute
	// callbackSkew is how far Meta's clock may be behind: a callback older than
	// the consent by more is about a former one.
	callbackSkew = 5 * time.Minute
	// callbackAge is the age past which a callback is refused: Meta sends them at
	// once, and an old one is a copy.
	callbackAge = 24 * time.Hour
	// instagramCallbackJob is the actor of Meta's callbacks in the audit log.
	instagramCallbackJob = "ingest.instagram_callback"
	// instagramMoveJob is the actor of what an account's move does to the club it
	// leaves.
	instagramMoveJob = "ingest.instagram_moved"
	// maxInstagramCode bounds an authorization code.
	maxInstagramCode = 2048
	// revokeTimeout bounds the one call that asks Meta to take a token back.
	revokeTimeout = 5 * time.Second
	// WithdrawalIndexPurpose is the blind index purpose of InstagramWithdrawal.
	WithdrawalIndexPurpose = "ingest.instagram_withdrawals.account_key"
)

// instagramOn reports whether accounts can be connected and read here.
func (s *service) instagramOn() bool {
	return s.d.Instagram != nil && s.d.Sealer != nil && s.d.Indexer != nil
}

// InstagramStart is a connect attempt: where the owner consents, and until when.
type InstagramStart struct {
	AuthorizeURL string
	ExpiresAt    time.Time
}

// InstagramState is how a club's connection stands.
type InstagramState string

// Connection states, as the club sees them.
const (
	InstagramNone      InstagramState = "none"
	InstagramConnected InstagramState = "connected"
	InstagramBroken    InstagramState = "broken" // it ended without the club's doing
)

// InstagramView is a club's connection as its admins see it.
type InstagramView struct {
	Available bool // accounts can be connected in this environment
	State     InstagramState
	// The rest is empty without a connection.
	Username    string
	ConnectedAt time.Time
	EndedAt     *time.Time
	EndedReason EndedReason // broken only
	// Reading: its posts are being read; false while the collection is off here,
	// or a platform admin or the club's suspension holds the source.
	Reading    bool
	LastReadAt *time.Time
}

// instagramState binds a state to who may use it.
func instagramState(raw string, a authz.Actor, orgID uuid.UUID) []byte {
	sum := sha256.Sum256([]byte(strings.Join([]string{"ingest.instagram_state", raw, a.SessionID.String(), a.UserID.String(),
		orgID.String()}, "|")))
	return sum[:]
}

// GetInstagram implements Service.
func (s *service) GetInstagram(ctx context.Context, a authz.Actor, orgID uuid.UUID) (InstagramView, error) {
	_, res, err := s.clubOrg(ctx, orgID)
	if err != nil {
		return InstagramView{}, err
	}
	if err := authz.Can(ctx, a, authz.IngestInstagramRead, res); err != nil {
		return InstagramView{}, err
	}
	return s.instagramView(ctx, orgID)
}

func (s *service) instagramView(ctx context.Context, orgID uuid.UUID) (InstagramView, error) {
	out := InstagramView{Available: s.instagramOn(), State: InstagramNone}
	c, err := s.d.Store.ClubInstagramConnection(ctx, orgID)
	if errors.Is(err, errNotFound) {
		return out, nil
	}
	if err != nil {
		return InstagramView{}, err
	}
	switch {
	case c.Active():
		out.State = InstagramConnected
	case c.EndedReason.Broken():
		out.State, out.EndedAt, out.EndedReason = InstagramBroken, c.EndedAt, *c.EndedReason
	default:
		return out, nil
	}
	out.Username, out.ConnectedAt = c.Username, c.ConnectedAt
	src, err := s.d.Store.GetSource(ctx, c.SourceID)
	if err != nil {
		return InstagramView{}, err
	}
	o, err := s.d.Orgs.Get(ctx, orgID)
	if err != nil {
		return InstagramView{}, err
	}
	out.Reading = c.Active() && src.Enabled && out.Available && s.socialStop() == "" && clubWritable(o) == nil
	out.LastReadAt = src.LastOKAt
	return out, nil
}

// StartInstagram implements Service.
func (s *service) StartInstagram(ctx context.Context, a authz.Actor, orgID uuid.UUID) (InstagramStart, error) {
	if err := s.mayConnect(ctx, a, orgID); err != nil {
		return InstagramStart{}, err
	}
	raw, _, err := token.New()
	if err != nil {
		return InstagramStart{}, err
	}
	until := s.now().Add(instagramStateLife)
	if err := s.d.Store.InsertInstagramState(ctx, instagramState(raw, a, orgID), until); err != nil {
		return InstagramStart{}, err
	}
	return InstagramStart{AuthorizeURL: s.d.Instagram.AuthorizeURL(raw), ExpiresAt: until}, nil
}

// mayConnect is the order of the checks of both calls: the club (404), the
// actor, the club's status, the environment (503).
func (s *service) mayConnect(ctx context.Context, a authz.Actor, orgID uuid.UUID) error {
	o, res, err := s.clubOrg(ctx, orgID)
	if err != nil {
		return err
	}
	if err := authz.Can(ctx, a, authz.IngestInstagramConnect, res); err != nil {
		return err
	}
	if err := clubWritable(o); err != nil {
		return err
	}
	if !s.instagramOn() {
		return ErrInstagramOff
	}
	return nil
}

// ConnectInstagram implements Service.
func (s *service) ConnectInstagram(ctx context.Context, a authz.Actor, orgID uuid.UUID, code, state string) (InstagramView, error) {
	if err := s.mayConnect(ctx, a, orgID); err != nil {
		return InstagramView{}, err
	}
	// Instagram appends "#_" to the address; a browser may hand it on.
	code = strings.TrimSuffix(strings.TrimSpace(code), "#_")
	if code == "" || len(code) > maxInstagramCode {
		return InstagramView{}, problem.Field("body.code", "is not an authorization code")
	}
	if !token.WellFormed(state) {
		return InstagramView{}, ErrInstagramState
	}
	// Used up before the code is looked at, whatever comes of it.
	ok, err := s.d.Store.TakeInstagramState(ctx, instagramState(state, a, orgID), s.now())
	if err != nil {
		return InstagramView{}, err
	}
	if !ok {
		return InstagramView{}, ErrInstagramState
	}
	g, err := s.d.Instagram.Exchange(ctx, code)
	if err != nil {
		return InstagramView{}, s.grantRefused(ctx, orgID, err)
	}
	if !g.Account.valid() {
		return InstagramView{}, problem.ErrUnavailable.Wrap(errors.New("ingest: instagram named no usable account"))
	}
	if err := s.connectInstagram(ctx, a, orgID, g); err != nil {
		s.revokeUnused(ctx, g)
		return InstagramView{}, err
	}
	s.m.instagramEvent(instagramConnected)
	return s.instagramView(ctx, orgID)
}

// grantRefused maps a failed exchange to the API's error.
func (s *service) grantRefused(ctx context.Context, orgID uuid.UUID, err error) error {
	s.d.Log.LogAttrs(ctx, slog.LevelWarn, "instagram consent not completed", slog.String("org_id", orgID.String()),
		slog.String("err", err.Error()))
	switch {
	case errors.Is(err, errInstagramCode):
		return ErrInstagramCode.Wrap(err)
	case errors.Is(err, errInstagramScope):
		return ErrInstagramScope.Wrap(err)
	}
	return problem.ErrUnavailable.Wrap(err)
}

// connectedLabel and connectedURL name a connected source. The address is the
// account's page without "www.": a source's address is unique, and the account's
// public source has the other one.
func connectedLabel(handle string) string {
	return platformTitles[PlatformInstagram] + " @" + handle + " (bağlı)"
}
func connectedURL(handle string) string { return "https://" + connectedHost + "/" + handle + "/" }

const connectedHost = "instagram.com"

// connectInstagram stores a consent: the source, the connection, and the pause
// of the account's public source. The token is sealed first: a key service may
// be a call away.
func (s *service) connectInstagram(ctx context.Context, a authz.Actor, orgID uuid.UUID, g InstagramGrant) error {
	sealed, err := s.d.Sealer.Seal(ctx, InstagramPurposePrefix+g.Account.ID, []byte(g.Access.Reveal()))
	if err != nil {
		return err
	}
	acc := g.Account
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		former, err := s.d.Store.InstagramConnectionsOf(ctx, acc.ID)
		if err != nil {
			return err
		}
		if err := s.lockConnect(ctx, orgID, acc, former); err != nil {
			return err
		}
		out, err := s.d.Store.OptedOut(ctx, PlatformInstagram, []string{acc.Username})
		if err != nil {
			return err
		}
		if out[acc.Username] {
			return ErrAccountOptedOut
		}
		o, err := s.d.Orgs.Get(ctx, orgID) // the exchange took a while
		if err != nil {
			return err
		}
		if err := clubWritable(o); err != nil {
			return err
		}
		mine, moved, renamed, err := s.accountClaims(ctx, orgID, acc)
		if err != nil {
			return err
		}
		for _, src := range moved {
			if err := s.moveAccount(ctx, src); err != nil {
				return err
			}
		}
		if mine, err = s.settleDeletions(ctx, acc, mine); err != nil {
			return err
		}
		for _, src := range renamed {
			if err := s.vacate(ctx, src); err != nil {
				return err
			}
		}
		return s.openConnection(ctx, a, orgID, acc, mine, InstagramConnection{
			ClubOrgID: orgID, AccountID: acc.ID, Username: acc.Username, Status: ConnectionActive, AccessTokenEnc: sealed,
			TokenExpiresAt: ptr(s.now().Add(g.Access.ExpiresIn)), TokenRenewedAt: ptr(s.now()), ConnectedAt: s.now(),
		})
	})
}

// lockConnect makes everything about the club's connection, the account and the
// names it had wait: the club first, then the accounts in one order, as two
// connects of one account would otherwise block each other.
func (s *service) lockConnect(ctx context.Context, orgID uuid.UUID, acc InstagramAccount, former []InstagramConnection) error {
	club := sha256.Sum256([]byte("instagram_connection|" + orgID.String()))
	if err := s.d.Store.LockAccount(ctx, club[:]); err != nil {
		return err
	}
	keys := [][]byte{accountKey(PlatformInstagram, acc.Username)}
	for _, c := range former {
		keys = append(keys, accountKey(PlatformInstagram, c.Username))
	}
	slices.SortFunc(keys, bytes.Compare)
	for _, k := range slices.CompactFunc(keys, bytes.Equal) {
		if err := s.d.Store.LockAccount(ctx, k); err != nil {
			return err
		}
	}
	return nil
}

// accountClaims decides whose the account is: the source the club connected it
// by before (mine, nil for none); another club's ended ones of this account that
// still have what it gave (moved); and those of other accounts that had its name before it (renamed: the
// account has that name now, so they do not).
func (s *service) accountClaims(ctx context.Context, orgID uuid.UUID, acc InstagramAccount) (mine *Source,
	moved, renamed []Source, err error) {
	if cur, err := s.d.Store.ClubInstagramConnection(ctx, orgID); err == nil && cur.Active() && cur.AccountID != acc.ID {
		return nil, nil, nil, ErrInstagramOtherAccount
	} else if err != nil && !errors.Is(err, errNotFound) {
		return nil, nil, nil, err
	}
	conns, err := s.d.Store.InstagramConnectionsOf(ctx, acc.ID)
	if err != nil {
		return nil, nil, nil, err
	}
	named, err := s.accountSources(ctx, PlatformInstagram, acc.Username)
	if err != nil {
		return nil, nil, nil, err
	}
	ids := []uuid.UUID{}
	for _, c := range conns {
		ids = append(ids, c.SourceID)
	}
	for _, src := range named {
		ids = append(ids, src.ID) // the public ones too: every source is locked here, by ID
	}
	slices.SortFunc(ids, uuid.UUID.Compare)
	for _, id := range slices.Compact(ids) {
		src, err := s.d.Store.LockSource(ctx, id)
		if errors.Is(err, errNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, nil, err
		}
		if src.Adapter != AdapterInstagramGraph {
			continue
		}
		switch {
		case deref(src.PlatformAccountID) != acc.ID:
			renamed = append(renamed, src)
			continue
		case deref(src.ClubOrgID) == orgID:
			mine = &src
			continue
		}
		switch c, err := s.d.Store.LockInstagramConnection(ctx, id); {
		case err != nil && !errors.Is(err, errNotFound):
			return nil, nil, nil, err
		case err == nil && c.Active():
			return nil, nil, nil, ErrInstagramTaken
		case err == nil && *c.EndedReason == EndedMoved:
			continue // that club gave the account up before, and was told
		}
		moved = append(moved, src)
	}
	return mine, moved, renamed, nil
}

// moveAccount takes an account from the club it was connected to before: what it
// gave that club is deleted, and its ended connection says so, which its admins
// are told (tellBroken). The source stays with it until the purge, or until the
// club puts the notice away (endConnection), without the account's name. The
// records of it are the system's: the former club's admins read them, and who
// connected the account at another club is not theirs to know.
func (s *service) moveAccount(ctx context.Context, src Source) error {
	a := authz.SystemActor(instagramMoveJob)
	n, err := s.forgetEvents(ctx, a, src)
	if err != nil {
		return err
	}
	if err := s.vacate(ctx, src); err != nil {
		return err
	}
	c, err := s.d.Store.LockInstagramConnection(ctx, src.ID)
	if err == nil {
		err = s.d.Store.PutInstagramConnection(ctx, c.end(EndedMoved, s.now()))
	}
	if err != nil && !errors.Is(err, errNotFound) {
		return err
	}
	return s.auditInstagram(ctx, a, authz.IngestInstagramDisconnect, src, map[string]any{"why": string(EndedMoved),
		"events_deleted": n})
}

// settleDeletions carries out, in a connect's transaction, the data deletion
// requests of its account that failed so far (carryOut): what was read before the
// new consent goes before anything is added to it, the club's own source whole, so
// that the club starts afresh (nil). The other clubs' is gone already
// (moveAccount). Later the request would no longer tell the two apart.
func (s *service) settleDeletions(ctx context.Context, acc InstagramAccount, mine *Source) (*Source, error) {
	pending, err := s.d.Store.PendingInstagramDeletionsOf(ctx, []string{acc.ID, acc.ScopedID})
	if err != nil || len(pending) == 0 {
		return mine, err
	}
	if mine != nil {
		a := authz.SystemActor(instagramCallbackJob)
		if err := s.forgetSource(ctx, a, *mine, pending[0].Code); err != nil {
			return nil, err
		}
	}
	for _, d := range pending {
		if err := s.d.Store.FinishInstagramDeletion(ctx, d.Code, s.now()); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// vacate takes from a connected source the name it no longer has: a name that is
// no Instagram account's, its own ID's, holds the place. One whose connection is
// active reads by the account's ID and learns its new name at the next poll.
func (s *service) vacate(ctx context.Context, src Source) error {
	name := "was-" + src.ID.String()
	return s.d.Store.RenameSource(ctx, src.ID, name, "https://"+connectedHost+"/#"+name, platformTitles[PlatformInstagram]+" (eski ad)")
}

// openConnection writes the source (mine again, or a new one) and c, and pauses
// the account's public source; what the club's own public source read becomes the
// connected one's. An admin's pause and an admin's refusal of the match hold.
func (s *service) openConnection(ctx context.Context, a authz.Actor, orgID uuid.UUID, acc InstagramAccount, mine *Source,
	c InstagramConnection) error {
	if acc.ScopedID != "" {
		c.ScopedID = &acc.ScopedID
	}
	public, refused, paused, err := s.pausePublic(ctx, orgID, acc.Username)
	if err != nil {
		return err
	}
	var src Source
	if mine != nil {
		src = *mine
		if deref(src.Handle) != acc.Username {
			if err := s.d.Store.RenameSource(ctx, src.ID, acc.Username, connectedURL(acc.Username), connectedLabel(acc.Username)); err != nil {
				return err
			}
		}
		src.FailCount, src.LastError = 0, nil
		if !src.Enabled && deref(src.PausedReason) != PausedAdmin {
			src.Enabled, src.PausedReason = true, nil
		}
	} else {
		club, err := s.d.Directory.GetClub(ctx, orgID)
		if errors.Is(err, directory.ErrNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		src = s.newSource(SourceInput{Kind: KindSocial, Adapter: AdapterInstagramGraph, URL: connectedURL(acc.Username),
			Label: connectedLabel(acc.Username), UniversityID: club.UniversityID, ClubOrgID: &orgID, Enabled: ptr(true),
			ClubVerified: !refused}, connectedHost)
		src.Handle, src.PlatformAccountID, src.ClubMatchRefused = &acc.Username, &acc.ID, refused
		row, created, err := s.d.Store.InsertSource(ctx, src)
		if err != nil {
			return err
		}
		if !created {
			return ErrSourceExists
		}
		src = row
	}
	if public != nil {
		if err := s.d.Store.HandOverSource(ctx, public.ID, src.ID); err != nil {
			return err
		}
		if src.CursorAt == nil {
			src.CursorAt, src.LastOKAt = public.CursorAt, public.LastOKAt
		}
	}
	if src.Enabled {
		src.NextRunAt = ptr(s.now())
	}
	if err := s.d.Store.UpdateSource(ctx, src); err != nil {
		return err
	}
	c.SourceID = src.ID
	if err := s.d.Store.PutInstagramConnection(ctx, c); err != nil {
		return err
	}
	// The owner is back: nothing holds the account any more.
	if err := s.d.Store.DeleteInstagramWithdrawal(ctx, s.withdrawalKey(acc.Username).All()...); err != nil {
		return err
	}
	return s.auditInstagram(ctx, a, authz.IngestInstagramConnect, src, map[string]any{"again": mine != nil,
		"public_sources_paused": paused, "took_over_public_source": public != nil})
}

// pausePublic pauses the public sources of an account (connected), whichever
// club they name, and returns the club's own one, whether a platform admin had
// refused that it is the club's account (the consent shows who runs the account,
// not that the admin was wrong about the club) and how many it paused.
func (s *service) pausePublic(ctx context.Context, orgID uuid.UUID, handle string) (own *Source, refused bool, paused int, err error) {
	srcs, err := s.accountSources(ctx, PlatformInstagram, handle) // by ID: the order of the locks
	if err != nil {
		return nil, false, 0, err
	}
	for _, x := range srcs {
		if x.Adapter != AdapterInstagramPublic {
			continue
		}
		src, err := s.d.Store.LockSource(ctx, x.ID)
		if errors.Is(err, errNotFound) {
			continue
		}
		if err != nil {
			return nil, false, 0, err
		}
		if deref(src.ClubOrgID) == orgID {
			own, refused = &src, src.ClubMatchRefused
		}
		if deref(src.PausedReason) == PausedAdmin || deref(src.PausedReason) == PausedConnected {
			continue // an admin's own pause stays the admin's
		}
		src.Enabled, src.PausedReason, src.NextRunAt = false, ptr(PausedConnected), nil
		if err := s.d.Store.UpdateSource(ctx, src); err != nil {
			return nil, false, 0, err
		}
		paused++
	}
	return own, refused, paused, nil
}

// auditInstagram writes the audit record of a change of a connection: the source
// and its club, never the account's name.
func (s *service) auditInstagram(ctx context.Context, a authz.Actor, act authz.Action, src Source, meta map[string]any) error {
	id := src.ID
	return s.d.Audit.Log(ctx, audit.Event{
		Action: string(act), Outcome: audit.Success, ResourceType: resourceSource, ResourceID: &id, OrgID: src.ClubOrgID,
		Metadata: meta,
	}.By(a))
}

// ---- the end of a connection

// DisconnectInstagram implements Service. A suspended club may still leave, and
// a broken connection is cleared the same way.
func (s *service) DisconnectInstagram(ctx context.Context, a authz.Actor, orgID uuid.UUID) (revoked bool, err error) {
	_, res, err := s.clubOrg(ctx, orgID)
	if err != nil {
		return false, err
	}
	if err := authz.Can(ctx, a, authz.IngestInstagramDisconnect, res); err != nil {
		return false, err
	}
	c, err := s.d.Store.ClubInstagramConnection(ctx, orgID)
	switch {
	case errors.Is(err, errNotFound), err == nil && !c.Active() && !c.EndedReason.Broken():
		return false, ErrNotFound
	case err != nil:
		return false, err
	}
	was, err := s.endConnection(ctx, a, c.SourceID, EndedByClub, nil)
	if err != nil || was == nil {
		return false, err // was nil: it ended meanwhile, or had broken before
	}
	return s.revokeSealed(ctx, *was), nil
}

// endConnection ends the active connection of a source for why, as a: the token
// is deleted, the source pauses (disconnected), and so is marked the public
// source that waited for it. It returns the connection as it was, with its sealed
// token, nil when there was nothing to end. given, when set, is the token the
// caller met dead (TokenRenewedAt): one given since is not touched. The club may
// also clear a connection that broke before. In a transaction of its own or the
// caller's, who then holds no source before the account (LockAccount).
func (s *service) endConnection(ctx context.Context, a authz.Actor, sourceID uuid.UUID, why EndedReason,
	given *time.Time) (*InstagramConnection, error) {
	var was *InstagramConnection
	err := s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		was = nil
		src, all, err := s.lockConnected(ctx, sourceID)
		if err != nil || src == nil {
			return err
		}
		c, err := s.d.Store.LockInstagramConnection(ctx, sourceID)
		if errors.Is(err, errNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		switch {
		case !c.Active() && (why != EndedByClub || !c.EndedReason.Broken()), // ended before
			c.Active() && given != nil && !c.TokenRenewedAt.Equal(*given):
			return nil
		}
		if !c.Active() && *c.EndedReason == EndedMoved {
			// The notice is put away: the source has held nothing since the move.
			if err := s.d.Store.DeleteSource(ctx, sourceID); err != nil {
				return err
			}
		} else if err := s.d.Store.PutInstagramConnection(ctx, c.end(why, s.now())); err != nil {
			return err
		}
		if c.Active() {
			was = &c
			if err := s.pauseDisconnected(ctx, sourceID, all); err != nil {
				return err
			}
			if err := s.withdraw(ctx, deref(src.Handle), false); err != nil {
				return err
			}
		}
		return s.auditInstagram(ctx, a, authz.IngestInstagramDisconnect, *src, map[string]any{"why": string(why)})
	})
	if err != nil {
		return nil, err
	}
	if was != nil {
		s.m.instagramEvent(instagramEnded)
		if why.Broken() {
			s.m.instagramEvent(instagramBroke)
			s.d.Log.LogAttrs(ctx, slog.LevelWarn, "instagram connection broke", slog.Bool("alarm", true),
				slog.String("source_id", sourceID.String()), slog.String("org_id", was.ClubOrgID.String()), slog.String("why", string(why)))
		}
	}
	return was, nil
}

// endClaimed ends the connection of a club whose profile a new admin got at
// decided: the consent was given to the ones before. One given since stays.
func (s *service) endClaimed(ctx context.Context, clubID uuid.UUID, decided time.Time) error {
	c, err := s.d.Store.ClubInstagramConnection(ctx, clubID)
	if errors.Is(err, errNotFound) {
		return nil
	}
	if err != nil || !c.Active() || !decided.IsZero() && c.ConnectedAt.After(decided) {
		return err
	}
	was, err := s.endConnection(ctx, authz.SystemActor(PauseClaimedTaskName), c.SourceID, EndedClaimed, c.TokenRenewedAt)
	if was != nil {
		s.revokeSealed(ctx, *was)
	}
	return err
}

// ---- withdrawn accounts

// withdrawalKey is how a withdrawn account is remembered: its name's HMAC. Unlike
// accountKey it cannot be found by trying names without the key.
func (s *service) withdrawalKey(handle string) crypto.Index {
	return s.d.Indexer.BlindIndex(WithdrawalIndexPurpose, []byte(handle))
}

// withdraw records that an account is not read from its public page by itself; a
// placeholder (vacate) is no account.
func (s *service) withdraw(ctx context.Context, handle string, final bool) error {
	if s.d.Indexer == nil || !namesAccount(PlatformInstagram, handle) {
		return nil
	}
	key := s.withdrawalKey(handle)
	return s.d.Store.PutInstagramWithdrawal(ctx, InstagramWithdrawal{AccountKey: key.Sum, KeyID: key.KeyID, Final: final, CreatedAt: s.now()},
		key.Others...)
}

// withdrawal returns an account's record or errNotFound.
func (s *service) withdrawal(ctx context.Context, handle string) (InstagramWithdrawal, error) {
	if s.d.Indexer == nil {
		return InstagramWithdrawal{}, errNotFound // no account was ever connected
	}
	return s.d.Store.InstagramWithdrawal(ctx, s.withdrawalKey(handle).All()...)
}

// liftWithdrawal is a platform admin's decision that a withdrawn account's public
// page is read again; not once its owner had its data deleted.
func (s *service) liftWithdrawal(ctx context.Context, handle string) error {
	w, err := s.withdrawal(ctx, handle)
	switch {
	case errors.Is(err, errNotFound):
		return nil
	case err != nil:
		return err
	case w.Final:
		return ErrAccountWithdrawn
	}
	return s.d.Store.DeleteInstagramWithdrawal(ctx, s.withdrawalKey(handle).All()...)
}

// lockConnected locks the account of a connected source and then its sources, by
// ID; it returns the connected one, nil when it is gone, and all of them.
func (s *service) lockConnected(ctx context.Context, sourceID uuid.UUID) (src *Source, all []Source, err error) {
	seen, err := s.d.Store.GetSource(ctx, sourceID)
	if errors.Is(err, errNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	handle := deref(seen.Handle)
	if err := s.d.Store.LockAccount(ctx, accountKey(PlatformInstagram, handle)); err != nil {
		return nil, nil, err
	}
	named, err := s.accountSources(ctx, PlatformInstagram, handle)
	if err != nil {
		return nil, nil, err
	}
	ids := []uuid.UUID{sourceID} // also when it was renamed since it was read
	for _, x := range named {
		ids = append(ids, x.ID)
	}
	slices.SortFunc(ids, uuid.UUID.Compare)
	for _, id := range slices.Compact(ids) {
		cur, err := s.d.Store.LockSource(ctx, id)
		if errors.Is(err, errNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if all = append(all, cur); cur.ID == sourceID {
			src = &cur
		}
	}
	return src, all, nil
}

// pauseDisconnected pauses a connected source whose connection ended, and marks
// the account's public sources that waited for it. A pause an admin or the
// opt-out set stays.
func (s *service) pauseDisconnected(ctx context.Context, sourceID uuid.UUID, all []Source) error {
	for _, src := range all {
		waited := src.Adapter == AdapterInstagramPublic && deref(src.PausedReason) == PausedConnected
		read := src.ID == sourceID && (src.Enabled || deref(src.PausedReason) == PausedFailures)
		if !waited && !read {
			continue
		}
		src.Enabled, src.PausedReason, src.NextRunAt = false, ptr(PausedDisconnected), nil
		if err := s.d.Store.UpdateSource(ctx, src); err != nil {
			return err
		}
	}
	return nil
}

// revokeSealed opens the token of an ended connection and revokes it.
func (s *service) revokeSealed(ctx context.Context, was InstagramConnection) bool {
	if !s.instagramOn() {
		return false
	}
	a, err := s.openAccess(ctx, was)
	if err != nil {
		s.d.Log.LogAttrs(ctx, slog.LevelWarn, "instagram token not opened for revocation",
			slog.String("source_id", was.SourceID.String()), slog.String("err", err.Error()))
		return false
	}
	return s.revoke(ctx, a)
}

// revoke asks Meta to take a token back, once, after the commit that dropped it
// and whatever became of the request since; false: only the account's owner can,
// in Instagram's settings.
func (s *service) revoke(ctx context.Context, a InstagramAccess) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeTimeout)
	defer cancel()
	if err := s.d.Instagram.Withdraw(ctx, a); err != nil {
		s.d.Log.LogAttrs(ctx, slog.LevelInfo, "instagram did not take the token back", slog.String("err", err.Error()))
		return false
	}
	return true
}

// revokeUnused revokes the token of a consent that could not be kept, unless the
// account is connected all the same: the provider takes back every token of the
// account at once, and another club's connection, or this club's former consent,
// would break.
func (s *service) revokeUnused(ctx context.Context, g InstagramGrant) {
	// The request may be over: that may be why the consent was not kept.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*revokeTimeout)
	defer cancel()
	conns, err := s.d.Store.InstagramConnectionsOf(ctx, g.Account.ID)
	if err != nil || slices.ContainsFunc(conns, InstagramConnection.Active) {
		return
	}
	s.revoke(ctx, g.Access)
}

// openAccess opens the sealed token of a connection.
func (s *service) openAccess(ctx context.Context, c InstagramConnection) (InstagramAccess, error) {
	raw, err := s.d.Sealer.Open(ctx, InstagramPurposePrefix+c.AccountID, c.AccessTokenEnc)
	if err != nil {
		return InstagramAccess{}, err
	}
	defer clear(raw)
	return NewInstagramAccess(string(raw), 0), nil
}

// forgetEvents deletes everything read from a connected source, in the caller's
// transaction, which holds it: the posters, the events in whatever state (a club's
// draft made from one is the club's own), the posts, the records and the
// sightings. It returns how many events went.
func (s *service) forgetEvents(ctx context.Context, a authz.Actor, src Source) (int, error) {
	a = posterActor(a, instagramCallbackJob)
	if _, err := s.dropSourcePosters(ctx, a, []uuid.UUID{src.ID}, nil); err != nil {
		return 0, err
	}
	n := 0
	for {
		evs, err := s.d.Store.ListEvents(ctx, EventFilter{SourceID: &src.ID}, nil, purgeBatch)
		if err != nil {
			return n, err
		}
		for _, e := range evs {
			if err := s.dropPoster(ctx, a, e); err != nil {
				return n, err
			}
			if err := s.d.Store.DeleteEvent(ctx, e.ID); err != nil {
				return n, err
			}
			n++
		}
		if len(evs) < purgeBatch {
			_, err := s.d.Store.ForgetSourcePosts(ctx, src.ID)
			return n, err
		}
	}
}

// ---- Meta's callbacks

// instagramWebhook is the resource of Meta's callbacks.
var instagramWebhook = authz.Resource{Type: authz.TypeInstagramWebhook}

// callback verifies a callback of Meta. The date it was signed at is what keeps a
// copy from being played back, so one without a date, or older than callbackAge, is
// refused like one that is not signed; those two are Meta's own, so an operator is
// told.
func (s *service) callback(ctx context.Context, signed string) (InstagramSigned, error) {
	if err := authz.Can(ctx, authz.ActorOrAnonymous(ctx), authz.IngestInstagramWebhookReceive, instagramWebhook); err != nil {
		return InstagramSigned{}, err
	}
	if s.d.Instagram == nil {
		return InstagramSigned{}, ErrNotFound
	}
	req, err := s.d.Instagram.Signed(signed)
	if err != nil {
		return InstagramSigned{}, ErrInstagramSignature.Wrap(err)
	}
	if age := s.now().Sub(req.IssuedAt); req.IssuedAt.IsZero() || age > callbackAge || age < -callbackSkew {
		s.d.Log.LogAttrs(ctx, slog.LevelError, "instagram callback refused: signed by Meta, but without a date or too long ago",
			slog.Bool("alarm", true), slog.Bool("dated", !req.IssuedAt.IsZero()))
		return InstagramSigned{}, ErrInstagramSignature
	}
	return req, nil
}

// connectionsOf returns the connections of an account, but for one consented to
// after signedAt: a callback is about the consent it was signed after.
func (s *service) connectionsOf(ctx context.Context, accountID string, signedAt time.Time) ([]InstagramConnection, error) {
	conns, err := s.d.Store.InstagramConnectionsOf(ctx, accountID)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(conns, func(c InstagramConnection) bool { return c.ConnectedAt.After(signedAt.Add(callbackSkew)) }), nil
}

// InstagramDeauthorized implements Service.
func (s *service) InstagramDeauthorized(ctx context.Context, signed string) error {
	req, err := s.callback(ctx, signed)
	if err != nil {
		return err
	}
	conns, err := s.connectionsOf(ctx, req.AccountID, req.IssuedAt)
	if err != nil {
		return err
	}
	for _, c := range conns {
		if _, err := s.endConnection(ctx, authz.SystemActor(instagramCallbackJob), c.SourceID, EndedDeauthorized, givenBy(c)); err != nil {
			return err
		}
	}
	return nil
}

// givenBy is the token of the consent c was read with, for endConnection: one
// that had none, for it had ended, is no later one.
func givenBy(c InstagramConnection) *time.Time {
	if c.TokenRenewedAt == nil {
		return &time.Time{}
	}
	return c.TokenRenewedAt
}

// InstagramDeletion is the receipt of a data deletion request.
type InstagramDeletion struct {
	StatusURL string
	Code      string
}

// InstagramDataDeletion implements Service: the request is stored, then carried
// out. One that fails half way keeps its row and is tried again by
// ingest.instagram_upkeep: its receipt is true all the same. Only a request that
// could not even be stored is an error, and an alarm.
func (s *service) InstagramDataDeletion(ctx context.Context, signed string) (InstagramDeletion, error) {
	req, err := s.callback(ctx, signed)
	if err != nil {
		return InstagramDeletion{}, err
	}
	d := InstagramDeletionRequest{Code: strings.ReplaceAll(uuid.NewV4().String(), "-", ""), AccountID: &req.AccountID,
		SignedAt: req.IssuedAt, ReceivedAt: s.now()}
	if err := s.d.Store.InsertInstagramDeletion(ctx, d); err != nil {
		s.d.Log.LogAttrs(ctx, slog.LevelError, "instagram data deletion request not stored: Meta got an error",
			slog.Bool("alarm", true), slog.String("err", err.Error()))
		return InstagramDeletion{}, err
	}
	s.carryOut(ctx, d)
	return InstagramDeletion{StatusURL: s.d.Config.InstagramDeletionURL + "?code=" + d.Code, Code: d.Code}, nil
}

// carryOut deletes what a stored request asks for and marks it done; a failure is
// an alarm, and the next upkeep's.
func (s *service) carryOut(ctx context.Context, d InstagramDeletionRequest) {
	n, err := s.deleteAccount(ctx, d)
	if err == nil {
		err = s.d.Store.FinishInstagramDeletion(ctx, d.Code, s.now())
	}
	if err != nil {
		s.d.Log.LogAttrs(ctx, slog.LevelError, "instagram data deletion request not done: it is tried again",
			slog.Bool("alarm", true), slog.String("confirmation", d.Code), slog.String("err", err.Error()))
		return
	}
	s.d.Log.LogAttrs(ctx, slog.LevelInfo, "instagram data deletion request done", slog.String("confirmation", d.Code),
		slog.Int("connections", n))
}

// deleteAccount deletes every connection of an account with all that was read
// through it, and returns how many; not one consented to since the request came.
// The connection first: nothing is read any more.
func (s *service) deleteAccount(ctx context.Context, d InstagramDeletionRequest) (int, error) {
	conns, err := s.connectionsOf(ctx, deref(d.AccountID), d.SignedAt)
	if err != nil {
		return 0, err
	}
	conns = slices.DeleteFunc(conns, func(c InstagramConnection) bool { return c.ConnectedAt.After(d.ReceivedAt) })
	a := authz.SystemActor(instagramCallbackJob)
	for _, c := range conns {
		if _, err := s.endConnection(ctx, a, c.SourceID, EndedDeauthorized, givenBy(c)); err != nil {
			return 0, err
		}
		if err := s.forgetConnection(ctx, a, c, d.Code); err != nil {
			return 0, err
		}
	}
	return len(conns), nil
}

// forgetConnection deletes a connection, its source and all that was read through
// it, and remembers that the account is not to be read (final). When the club has
// connected the account anew since c was read, only what was read goes.
func (s *service) forgetConnection(ctx context.Context, a authz.Actor, c InstagramConnection, code string) error {
	return s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		src, _, err := s.lockConnected(ctx, c.SourceID)
		if err != nil || src == nil {
			return err
		}
		cur, err := s.d.Store.LockInstagramConnection(ctx, src.ID)
		if err != nil && !errors.Is(err, errNotFound) {
			return err
		}
		if err == nil && cur.Active() && !cur.ConnectedAt.Equal(c.ConnectedAt) {
			n, err := s.forgetEvents(ctx, a, *src)
			if err != nil {
				return err
			}
			return s.auditDeletion(ctx, a, *src, n, code)
		}
		if err := s.forgetSource(ctx, a, *src, code); err != nil {
			return err
		}
		return s.withdraw(ctx, deref(src.Handle), true)
	})
}

// forgetSource deletes a connected source, held by the caller's transaction, with
// its connection and all that was read from it, as the data deletion request code
// asks.
func (s *service) forgetSource(ctx context.Context, a authz.Actor, src Source, code string) error {
	n, err := s.forgetEvents(ctx, a, src)
	if err != nil {
		return err
	}
	if err := s.d.Store.DeleteSource(ctx, src.ID); err != nil {
		return err
	}
	return s.auditDeletion(ctx, a, src, n, code)
}

func (s *service) auditDeletion(ctx context.Context, a authz.Actor, src Source, events int, code string) error {
	return s.auditInstagram(ctx, a, authz.IngestInstagramDisconnect, src, map[string]any{
		"why": "data_deletion", "events_deleted": events, "confirmation": code})
}
