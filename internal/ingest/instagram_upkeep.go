package ingest

import (
	"context"
	"errors"
	"log/slog"
	"time"
	"uuid"

	"koro/internal/authz"
	"koro/internal/notify"
	"koro/internal/orgs"
	"koro/internal/platform/db"
)

// ingest.instagram_upkeep (BE-226), every hour: the tokens of the connected
// accounts are renewed long before they expire, a closed club's connection ends,
// so does one nobody reads (idleConnection), a data deletion request that failed
// is tried again, and the admins of a club whose connection broke are told once. A broken
// connection is found by a poll, by this job or by Meta's callback, which runs in
// the API where nothing is sent: the notice is this job's, from the row
// (told_at), so none is lost.

// InstagramUpkeepJobName is the job's name.
const InstagramUpkeepJobName = "ingest.instagram_upkeep"

// The notices to a club's admins.
const (
	templateInstagramBroken = "ingest.instagram_disconnected"
	templateInstagramMoved  = "ingest.instagram_moved"
	templateSuggestionsNew  = "ingest.suggestions_new"
)

const (
	// renewAhead: a token is renewed once it has this much left (of 60 days):
	// hourly tries for a month before it is lost.
	renewAhead = 30 * 24 * time.Hour
	// renewAge is the least age of a token Meta renews.
	renewAge = 24 * time.Hour
	// renewAlarm: not renewed with this little left is an operator's matter.
	renewAlarm = 7 * 24 * time.Hour
	// upkeepBatch is the connections read at once.
	upkeepBatch = 200
	// idleConnection: a connection whose source is not read (an admin stopped it,
	// the club is suspended, or the collection does not run here) for this long
	// ends. A check or a dispute takes
	// days; a credential nobody needs for longer is not kept, let alone renewed,
	// and the club connects again in a minute.
	idleConnection = 14 * 24 * time.Hour
	// endedConnectionRetention is the default of the instagram_connection policy:
	// an ended connection is kept while an event read through it can be
	// (futureWindow and the events' retention, with room), for Meta's data
	// deletion request.
	endedConnectionRetention = 200 * 24 * time.Hour
)

func (s *service) instagramUpkeep(ctx context.Context) error {
	// What was asked to be deleted goes before any token is used again.
	errs := []error{s.retryDeletions(ctx)}
	var after *uuid.UUID
	for {
		conns, err := s.d.Store.ActiveInstagramConnections(ctx, after, upkeepBatch)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		errs = append(errs, s.upkeep(ctx, conns))
		if len(conns) < upkeepBatch || ctx.Err() != nil {
			break
		}
		after = &conns[len(conns)-1].SourceID
	}
	return errors.Join(append(errs, s.tellBroken(ctx), ctx.Err())...)
}

// retryDeletions carries out the data deletion requests that failed before.
func (s *service) retryDeletions(ctx context.Context) error {
	pending, err := s.d.Store.PendingInstagramDeletions(ctx, upkeepBatch)
	if err != nil {
		return err
	}
	for _, d := range pending {
		if s.now().Sub(d.ReceivedAt) < deletionGrace {
			continue // it may be under way in the API
		}
		s.carryOut(ctx, d)
	}
	return nil
}

// deletionGrace is how long a request is left to the call that received it.
const deletionGrace = time.Minute

// upkeep looks after a batch of connections. A token that could not be renewed
// this time is tried again within the hour; an error is the server's.
func (s *service) upkeep(ctx context.Context, conns []InstagramConnection) error {
	if len(conns) == 0 {
		return nil
	}
	ids, sources := make([]uuid.UUID, len(conns)), make([]uuid.UUID, len(conns))
	for i, c := range conns {
		ids[i], sources[i] = c.ClubOrgID, c.SourceID
	}
	clubs, err := s.d.Orgs.GetMany(ctx, ids)
	if err != nil {
		return err
	}
	srcs, err := s.d.Store.SourcesByID(ctx, sources)
	if err != nil {
		return err
	}
	off := s.socialStop() != "" || !s.instagramOn() // nothing is read in this environment
	var errs []error
	for _, c := range conns {
		if ctx.Err() != nil {
			break
		}
		o, ok := clubs[c.ClubOrgID]
		left := c.TokenExpiresAt.Sub(s.now())
		switch {
		case !ok || o.Status == orgs.StatusClosed:
			errs = append(errs, s.dropConnection(ctx, c, EndedOrgClosed))
		case left <= 0:
			errs = append(errs, s.breakConnection(ctx, c, EndedExpired))
		case off || o.Status != orgs.StatusActive || !srcs[c.SourceID].Enabled:
			errs = append(errs, s.idle(ctx, c))
		default:
			if c.IdleSince != nil {
				errs = append(errs, s.d.Store.SetInstagramIdle(ctx, c.SourceID, nil))
			}
			if left < renewAhead && s.now().Sub(*c.TokenRenewedAt) >= renewAge {
				errs = append(errs, s.renewConnection(ctx, c))
			}
		}
	}
	return errors.Join(errs...)
}

// idle looks after a connection that is not read: its token is not used, not even
// to keep it alive, and after idleConnection it goes.
func (s *service) idle(ctx context.Context, c InstagramConnection) error {
	now := s.now()
	switch {
	case c.IdleSince == nil:
		return s.d.Store.SetInstagramIdle(ctx, c.SourceID, &now)
	case now.Sub(*c.IdleSince) >= idleConnection:
		return s.dropConnection(ctx, c, EndedIdle)
	}
	return nil
}

// dropConnection ends a connection whose token still works, and gives it back.
func (s *service) dropConnection(ctx context.Context, c InstagramConnection, why EndedReason) error {
	was, err := s.endConnection(ctx, authz.SystemActor(InstagramUpkeepJobName), c.SourceID, why, c.TokenRenewedAt)
	if was != nil {
		s.revokeSealed(ctx, *was)
	}
	return err
}

// renewConnection renews a token. The call is made outside a transaction; the
// new token is kept only beside the one it was made from, so one that ended or
// was given anew meanwhile stays as it is.
func (s *service) renewConnection(ctx context.Context, c InstagramConnection) error {
	access, err := s.openAccess(ctx, c)
	if err == nil {
		access, err = s.d.Instagram.Renew(ctx, access)
	}
	if errors.Is(err, errInstagramRefused) {
		return s.breakConnection(ctx, c, EndedRefused)
	}
	var sealed []byte
	if err == nil {
		sealed, err = s.d.Sealer.Seal(ctx, InstagramPurposePrefix+c.AccountID, []byte(access.Reveal()))
	}
	if err != nil {
		s.m.instagramEvent(instagramRenewFailed)
		last := c.TokenExpiresAt.Sub(s.now()) < renewAlarm
		level := slog.LevelWarn
		if last {
			level = slog.LevelError
		}
		s.d.Log.LogAttrs(ctx, level, "instagram token not renewed", slog.Bool("alarm", last),
			slog.String("source_id", c.SourceID.String()), slog.Time("expires_at", *c.TokenExpiresAt), slog.String("err", err.Error()))
		return nil
	}
	kept := false
	err = s.d.Tx.WithTx(ctx, func(ctx context.Context) error {
		kept = false
		cur, err := s.d.Store.LockInstagramConnection(ctx, c.SourceID)
		if errors.Is(err, errNotFound) {
			return nil
		}
		if err != nil || !cur.Active() || !cur.TokenRenewedAt.Equal(*c.TokenRenewedAt) {
			return err
		}
		now := s.now()
		cur.AccessTokenEnc, cur.TokenExpiresAt, cur.TokenRenewedAt = sealed, ptr(now.Add(access.ExpiresIn)), &now
		kept = true
		return s.d.Store.PutInstagramConnection(ctx, cur)
	})
	if err == nil && kept {
		s.m.instagramEvent(instagramRenewed)
	}
	return err
}

// tellBroken tells the active club_admins of every club whose connection broke:
// one in-app notice each. A club that has connected again since needs none.
func (s *service) tellBroken(ctx context.Context) error {
	conns, err := s.d.Store.UntoldInstagramBreaks(ctx, upkeepBatch)
	if err != nil || len(conns) == 0 {
		return err
	}
	if s.d.Sender == nil {
		return errors.New("ingest: notify is not wired")
	}
	var errs []error
	for _, c := range conns {
		if err := s.tellClub(ctx, c); err != nil {
			errs = append(errs, err)
			continue
		}
		errs = append(errs, s.d.Store.MarkInstagramBreakTold(ctx, c.SourceID, *c.EndedAt, s.now()))
	}
	return errors.Join(errs...)
}

func (s *service) tellClub(ctx context.Context, c InstagramConnection) error {
	template := templateInstagramBroken
	if *c.EndedReason == EndedMoved { // its events are gone: told whatever the club connected since
		template = templateInstagramMoved
	} else if now, err := s.d.Store.ClubInstagramConnection(ctx, c.ClubOrgID); err != nil || now.Active() {
		return err
	}
	return s.tellAdmins(ctx, c.ClubOrgID, template, c.SourceID.String()+":"+c.EndedAt.UTC().Format("20060102T150405"))
}

// tellSuggestions tells the admins of a connected club that its posts gave new
// events, which it may make its own drafts or decline (R-006 §4.9, K-11): once a
// day at most. A notice that fails is let go: the events are in the panel.
func (s *service) tellSuggestions(ctx context.Context, src Source) {
	if s.d.Sender == nil {
		return
	}
	day := s.now().In(s.loc).Format(time.DateOnly)
	if err := s.tellAdmins(ctx, deref(src.ClubOrgID), templateSuggestionsNew, src.ID.String()+":"+day); err != nil {
		s.d.Log.LogAttrs(ctx, slog.LevelWarn, "new suggestions not told", slog.String("source_id", src.ID.String()),
			slog.String("err", err.Error()))
	}
}

// tellAdmins sends a club's active club_admins a fixed in-app notice, once per
// key and admin.
func (s *service) tellAdmins(ctx context.Context, club uuid.UUID, template, key string) error {
	holders, err := s.d.Orgs.ActiveRoleHolders(ctx, []uuid.UUID{club}, authz.MemberClubAdmin)
	if err != nil {
		return err
	}
	var errs []error
	for _, to := range holders[club] {
		_, err := s.d.Sender.Send(ctx, notify.Message{
			UserID: &to, Channel: notify.ChannelInApp, Category: notify.CategoryTransactional,
			Template: template, SourceOrgID: &club, Data: map[string]any{"club_org_id": club},
			LinkPath: notify.OrgLink(club), DedupeKey: template + ":" + key + ":" + to.String(),
		})
		if err != nil && notify.IsPermanent(err) {
			s.d.Log.LogAttrs(ctx, slog.LevelWarn, "ingest notice not deliverable", slog.String("template", template),
				slog.String("org_id", club.String()), slog.String("err", err.Error()))
			continue
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// purgeInstagram deletes the connect attempts nobody finished and, past the
// instagram_connection policy, the ended connections with their sources and the
// codes of the deletion requests done (ingest.purge_expired).
func (s *service) purgeInstagram(ctx context.Context, now time.Time) (states, connections int, err error) {
	states, err = db.Batches(ctx, s.d.Tx, purgeBatch, func(ctx context.Context) (int, error) {
		return s.d.Store.DeleteInstagramStatesBefore(ctx, now, purgeBatch)
	})
	if err != nil {
		return states, 0, err
	}
	keep := endedConnectionRetention
	if s.d.ConnectionRetention != nil {
		if keep, err = s.d.ConnectionRetention(ctx); err != nil {
			return states, 0, err
		}
	}
	connections, err = db.Batches(ctx, s.d.Tx, purgeBatch, func(ctx context.Context) (int, error) {
		return s.d.Store.DeleteEndedInstagramConnections(ctx, now.Add(-keep), purgeBatch)
	})
	if err != nil {
		return states, connections, err
	}
	_, err = db.Batches(ctx, s.d.Tx, purgeBatch, func(ctx context.Context) (int, error) {
		return s.d.Store.DeleteInstagramDeletionsBefore(ctx, now.Add(-keep), purgeBatch)
	})
	return states, connections, err
}

// instagramEvents fixes the label order of
// koro_ingest_instagram_connections_total{event}.
var instagramEvents = [...]string{instagramConnected, instagramEnded, instagramBroke, instagramRenewed, instagramRenewFailed}

// Connection events (metrics).
const (
	instagramConnected   = "connected"
	instagramEnded       = "ended"
	instagramBroke       = "broke" // also counted as ended
	instagramRenewed     = "renewed"
	instagramRenewFailed = "renew_failed"
)

func (c *counters) instagramEvent(event string) {
	for i, e := range instagramEvents {
		if e == event {
			c.instagram[i].Add(1)
		}
	}
}
