package ingest

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"uuid"

	"koro/internal/authz"
)

// ConnectedGraphProvider is the provider name of connectedFeed.
const ConnectedGraphProvider = "connected_graph"

// AccountDisconnected: the club's connection to the account has ended, or ended
// with this call; final.
const AccountDisconnected AccountStatus = "disconnected"

// connectedFeed is the SocialFeed of the accounts the clubs connected (BE-226;
// adapter instagram_graph): each read with its own sealed token, at no cost, so
// it is no link of a chain. For each account it asks its name first: it may have
// changed since (renameConnected), and a connection goes by the account's ID. A
// token Meta refuses ends the connection (EndedRefused), an expired one too; any
// other failure is the provider's and changes nothing.
type connectedFeed struct{ s *service }

var _ SocialFeed = connectedFeed{}

// Name implements SocialFeed.
func (connectedFeed) Name() string { return ConnectedGraphProvider }

// Recent implements SocialFeed: an account's connection is found by its ID
// (SocialAccount.AccountID).
func (f connectedFeed) Recent(ctx context.Context, req FeedRequest) (FeedResult, error) {
	out := FeedResult{Accounts: map[string]AccountResult{}}
	usage := FeedUsage{Provider: ConnectedGraphProvider}
	for _, a := range req.Accounts {
		posts, st, err := f.account(ctx, a, req.MaxPosts, &usage)
		if err != nil {
			return out, err
		}
		out.Accounts[a.Handle] = AccountResult{Status: st, Provider: ConnectedGraphProvider}
		out.Posts = append(out.Posts, posts...)
	}
	if usage.Calls > 0 {
		out.Usage = []FeedUsage{usage}
	}
	return out, nil
}

// account reads one account; err only for a failure of the server.
func (f connectedFeed) account(ctx context.Context, a SocialAccount, limit int, usage *FeedUsage) ([]SocialPost, AccountStatus, error) {
	c, err := f.s.activeConnection(ctx, a.AccountID)
	if errors.Is(err, errNotFound) {
		return nil, AccountDisconnected, nil
	}
	if err != nil {
		return nil, "", err
	}
	if !c.TokenExpiresAt.After(f.s.now()) {
		return nil, AccountDisconnected, f.s.breakConnection(ctx, c, EndedExpired)
	}
	access, err := f.s.openAccess(ctx, c)
	if err != nil {
		st, err := f.refused(ctx, c, err)
		return nil, st, err
	}
	usage.Calls++
	acc, err := f.s.d.Instagram.Account(ctx, access)
	if err == nil && acc.ID != c.AccountID {
		err = errors.New("ingest: the token is another account's")
	}
	if err != nil {
		st, err := f.refused(ctx, c, err)
		return nil, st, err
	}
	if acc.Username != c.Username {
		left, err := f.s.renameConnected(ctx, c, acc.Username)
		if err != nil {
			return nil, "", err
		}
		if left {
			return nil, AccountDisconnected, nil
		}
	}
	usage.Calls++
	posts, err := f.s.d.Instagram.Media(ctx, access, c.AccountID, a.Since, cmp.Or(min(limit, maxPostsPerAccount), maxPostsPerAccount))
	if err != nil {
		st, err := f.refused(ctx, c, err)
		return nil, st, err
	}
	for i := range posts {
		// The poll knows the account by the name it asked for. A post of the
		// account's own names no owner, or its name now.
		posts[i].Handle = a.Handle
		if owner := accountName(posts[i].Owner); owner == "" || owner == acc.Username {
			posts[i].Owner = a.Handle
		}
	}
	return posts, AccountOK, nil
}

// refused maps a failed call to the account's status; a dead token ends the
// connection.
func (f connectedFeed) refused(ctx context.Context, c InstagramConnection, cause error) (AccountStatus, error) {
	switch {
	case errors.Is(cause, errInstagramRefused):
		return AccountDisconnected, f.s.breakConnection(ctx, c, EndedRefused)
	case errors.Is(cause, errInstagramRate):
		return AccountRateLimited, nil
	}
	f.failed(ctx, c, cause)
	return AccountError, nil
}

func (f connectedFeed) failed(ctx context.Context, c InstagramConnection, cause error) {
	f.s.d.Log.LogAttrs(ctx, slog.LevelWarn, "connected instagram account not read", slog.String("source_id", c.SourceID.String()),
		slog.String("err", cause.Error()))
}

// activeConnection returns the active connection of an account or errNotFound.
func (s *service) activeConnection(ctx context.Context, accountID string) (InstagramConnection, error) {
	conns, err := s.d.Store.InstagramConnectionsOf(ctx, accountID)
	if err != nil {
		return InstagramConnection{}, err
	}
	for _, c := range conns {
		if c.Active() && c.AccountID == accountID {
			return c, nil
		}
	}
	return InstagramConnection{}, errNotFound
}

// breakConnection ends a connection whose token is dead, unless it was renewed
// or given anew meanwhile.
func (s *service) breakConnection(ctx context.Context, c InstagramConnection, why EndedReason) error {
	_, err := s.endConnection(ctx, authz.SystemActor(InstagramUpkeepJobName), c.SourceID, why, c.TokenRenewedAt)
	return err
}

// renameConnected follows a connected account to the name it has now: its
// source and its connection. A name another connected source still has (it was
// that account's) waits for that one to move on. left: an account of the new name
// is on the opt-out list, which holds for this one too: its connection ended.
func (s *service) renameConnected(ctx context.Context, c InstagramConnection, name string) (left bool, err error) {
	out, err := s.d.Store.OptedOut(ctx, PlatformInstagram, []string{name})
	if err != nil {
		return false, err
	}
	if out[name] {
		was, err := s.endConnection(ctx, authz.SystemActor(SocialPollJobName), c.SourceID, EndedOptOut, nil)
		if was != nil {
			s.revokeSealed(ctx, *was)
		}
		return true, err
	}
	err = s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		if err := s.lockConnect(ctx, c.ClubOrgID, InstagramAccount{Username: name}, []InstagramConnection{c}); err != nil {
			return err
		}
		if _, err := s.d.Store.LockSource(ctx, c.SourceID); err != nil {
			return err
		}
		cur, err := s.d.Store.LockInstagramConnection(ctx, c.SourceID)
		if err != nil {
			return err
		}
		if !cur.Active() {
			return nil
		}
		if err := s.d.Store.RenameSource(ctx, c.SourceID, name, connectedURL(name), connectedLabel(name)); err != nil {
			return err
		}
		cur.Username = name
		return s.d.Store.PutInstagramConnection(ctx, cur)
	})
	if errors.Is(err, errNotFound) || errors.Is(err, ErrSourceExists) {
		s.d.Log.LogAttrs(ctx, slog.LevelWarn, "connected instagram account not renamed",
			slog.String("source_id", c.SourceID.String()), slog.String("err", err.Error()))
		return false, nil
	}
	return false, err
}

// readElsewhere reports why a source may not run now, "" when it may: a public
// Instagram source whose account a club connected, or had connected and withdrew
// (InstagramWithdrawal), or a connected source without its connection. It is asked
// when a source is made (checkSource) and before every run (claim): a public
// source the official list, an import or an admin adds later is caught there.
func (s *service) readElsewhere(ctx context.Context, src Source) (PausedReason, error) {
	switch src.Adapter {
	case AdapterInstagramPublic:
		on, err := s.d.Store.InstagramConnected(ctx, deref(src.Handle))
		if err != nil {
			return "", err
		}
		if on {
			return PausedConnected, nil
		}
		if _, err := s.withdrawal(ctx, deref(src.Handle)); errors.Is(err, errNotFound) {
			return "", nil
		} else if err != nil {
			return "", err
		}
		return PausedDisconnected, nil
	case AdapterInstagramGraph:
		on, err := s.connectionActive(ctx, src.ID)
		if err != nil || on {
			return "", err
		}
		return PausedDisconnected, nil
	}
	return "", nil
}

// connectionActive reports whether a connected source has its connection.
func (s *service) connectionActive(ctx context.Context, sourceID uuid.UUID) (bool, error) {
	c, err := s.d.Store.LockInstagramConnection(ctx, sourceID)
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	return err == nil && c.Active(), err
}

// activeClubs leaves out the connected sources of clubs that are suspended or
// closed (R-006 §4.9: nothing is read for them), ending their runs: no failure
// of theirs, and read again once the club is back.
func (s *service) activeClubs(ctx context.Context, claimed []Source) ([]Source, error) {
	ids := make([]uuid.UUID, len(claimed))
	for i, src := range claimed {
		ids[i] = deref(src.ClubOrgID)
	}
	found, err := s.d.Orgs.GetMany(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]Source, 0, len(claimed))
	for _, src := range claimed {
		if o, ok := found[deref(src.ClubOrgID)]; ok && clubWritable(o) == nil {
			out = append(out, src)
			continue
		}
		if err := s.finishUnfetched(ctx, src, OutcomeUnsupported, codeClubInactive, nil); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// codeClubInactive is the run error code of a connected source whose club is
// suspended or closed.
const codeClubInactive = "club_inactive"
