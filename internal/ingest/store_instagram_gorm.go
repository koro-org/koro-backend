package ingest

import (
	"context"
	"time"
	"uuid"

	"gorm.io/gorm/clause"

	"koro/internal/platform/db"
)

// The Instagram connections (000219; BE-226) on PostgreSQL. A club's row is
// reached by its club_org_id or its source, which the service took from the
// authorised club; the account's and the worker's reads say so.

const connectionCols = `source_id, club_org_id, account_id, scoped_id, username, status, ended_reason, access_token_enc,
	token_expires_at, token_renewed_at, connected_at, idle_since, ended_at, told_at, created_at, updated_at`

// InsertInstagramState implements Store.
//
// cross-org: a hash that names nobody.
func (s gormStore) InsertInstagramState(ctx context.Context, hash []byte, expiresAt time.Time) error {
	err := db.Conn(ctx, s.orm).Exec(`INSERT INTO ingest_instagram_states (state_hash, expires_at) VALUES ( ?, ?)`,
		hash, expiresAt).Error
	if err != nil {
		return wrap("insert instagram state", err)
	}
	return nil
}

// TakeInstagramState implements Store: the DELETE is the single use.
//
// cross-org: a hash that names nobody.
func (s gormStore) TakeInstagramState(ctx context.Context, hash []byte, now time.Time) (bool, error) {
	res := db.Conn(ctx, s.orm).Exec(`DELETE FROM ingest_instagram_states WHERE state_hash = ? AND expires_at > ?`, hash, now)
	if res.Error != nil {
		return false, wrap("take instagram state", res.Error)
	}
	return res.RowsAffected == 1, nil
}

// DeleteInstagramStatesBefore implements Store.
//
// cross-org: the worker's purge.
func (s gormStore) DeleteInstagramStatesBefore(ctx context.Context, before time.Time, limit int) (int, error) {
	res := db.Conn(ctx, s.orm).Exec(`DELETE FROM ingest_instagram_states WHERE state_hash IN (
		SELECT state_hash FROM ingest_instagram_states WHERE expires_at < ? LIMIT ?)`, before, limit)
	if res.Error != nil {
		return 0, wrap("delete instagram states", res.Error)
	}
	return int(res.RowsAffected), nil
}

// PutInstagramConnection implements Store.
//
// cross-org: the row's club is the one the service authorised, or its own.
func (s gormStore) PutInstagramConnection(ctx context.Context, c InstagramConnection) error {
	err := db.Conn(ctx, s.orm).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "source_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"club_org_id", "account_id", "scoped_id", "username", "status",
			"ended_reason", "access_token_enc", "token_expires_at", "token_renewed_at", "connected_at", "idle_since", "ended_at",
			"told_at"}),
	}).Omit("created_at", "updated_at").Create(&c).Error
	if err != nil {
		return wrap("put instagram connection", err)
	}
	return nil
}

// LockInstagramConnection implements Store.
//
// cross-org: a source's connection (its club's, or the worker's).
func (s gormStore) LockInstagramConnection(ctx context.Context, sourceID uuid.UUID) (InstagramConnection, error) {
	return take[InstagramConnection]("lock instagram connection", connectionCols,
		locked(db.Conn(ctx, s.orm)).Where("source_id = ?", sourceID))
}

// ClubInstagramConnection implements Store.
//
// cross-org: scoped by club_org_id, the club the service authorised.
func (s gormStore) ClubInstagramConnection(ctx context.Context, clubOrgID uuid.UUID) (InstagramConnection, error) {
	return take[InstagramConnection]("club's instagram connection", connectionCols, db.Conn(ctx, s.orm).
		Where("club_org_id = ?", clubOrgID).Order("( status = 'active') DESC, ended_at DESC, source_id DESC").Limit(1))
}

// InstagramConnectionsOf implements Store.
//
// cross-org: an account may have been another club's; Meta's callbacks name the
// account alone.
func (s gormStore) InstagramConnectionsOf(ctx context.Context, id string) ([]InstagramConnection, error) {
	var out []InstagramConnection
	err := db.Conn(ctx, s.orm).Select(connectionCols).Where("account_id = ? OR scoped_id = ?", id, id).
		Order("source_id").Find(&out).Error
	if err != nil {
		return nil, wrap("connections of an instagram account", err)
	}
	return out, nil
}

// InstagramConnected implements Store.
//
// cross-org: is the account read through any club's connection.
func (s gormStore) InstagramConnected(ctx context.Context, username string) (bool, error) {
	var out bool
	err := db.Conn(ctx, s.orm).Raw(`SELECT EXISTS (SELECT 1 FROM ingest_instagram_connections
		WHERE status = 'active' AND username = ?)`, username).Scan(&out).Error
	if err != nil {
		return false, wrap("instagram account connected", err)
	}
	return out, nil
}

// ActiveInstagramConnections implements Store.
//
// cross-org: the worker's upkeep.
func (s gormStore) ActiveInstagramConnections(ctx context.Context, after *uuid.UUID, limit int) ([]InstagramConnection, error) {
	q := db.Conn(ctx, s.orm).Select(connectionCols).Where("status = 'active'")
	if after != nil {
		q = q.Where("source_id > ?", *after)
	}
	var out []InstagramConnection
	if err := q.Order("source_id").Limit(limit).Find(&out).Error; err != nil {
		return nil, wrap("active instagram connections", err)
	}
	return out, nil
}

// UntoldInstagramBreaks implements Store.
//
// cross-org: the worker's notices.
func (s gormStore) UntoldInstagramBreaks(ctx context.Context, limit int) ([]InstagramConnection, error) {
	why := make([]string, len(brokenReasons))
	for i, r := range brokenReasons {
		why[i] = string(r)
	}
	var out []InstagramConnection
	err := db.Conn(ctx, s.orm).Select(connectionCols).
		Where("status = 'ended' AND told_at IS NULL AND ended_reason IN ?", why).
		Order("source_id").Limit(limit).Find(&out).Error
	if err != nil {
		return nil, wrap("untold instagram breaks", err)
	}
	return out, nil
}

// MarkInstagramBreakTold implements Store.
//
// cross-org: the worker's notices.
func (s gormStore) MarkInstagramBreakTold(ctx context.Context, sourceID uuid.UUID, endedAt, now time.Time) error {
	err := db.Conn(ctx, s.orm).Exec(`UPDATE ingest_instagram_connections SET told_at = ?
		WHERE source_id = ? AND status = 'ended' AND ended_at = ?`, now, sourceID, endedAt).Error
	if err != nil {
		return wrap("mark instagram break told", err)
	}
	return nil
}

// SetInstagramIdle implements Store.
//
// cross-org: the worker's upkeep.
func (s gormStore) SetInstagramIdle(ctx context.Context, sourceID uuid.UUID, since *time.Time) error {
	err := db.Conn(ctx, s.orm).Exec(`UPDATE ingest_instagram_connections SET idle_since = ?
		WHERE source_id = ? AND status = 'active'`, since, sourceID).Error
	if err != nil {
		return wrap("set instagram idle", err)
	}
	return nil
}

// DeleteEndedInstagramConnections implements Store: the source's row, the
// connection goes by its foreign key.
//
// cross-org: the worker's purge.
func (s gormStore) DeleteEndedInstagramConnections(ctx context.Context, before time.Time, limit int) (int, error) {
	res := db.Conn(ctx, s.orm).Exec(`DELETE FROM ingest_sources WHERE id IN (
		SELECT c.source_id FROM ingest_instagram_connections c WHERE c.status = 'ended' AND c.ended_at < ?
		AND NOT EXISTS (SELECT 1 FROM imported_events e WHERE e.source_id = c.source_id) ORDER BY c.source_id LIMIT ?)`,
		before, limit)
	if res.Error != nil {
		return 0, wrap("delete ended instagram connections", res.Error)
	}
	return int(res.RowsAffected), nil
}

// PutInstagramWithdrawal implements Store.
//
// cross-org: a digest that names nobody.
func (s gormStore) PutInstagramWithdrawal(ctx context.Context, w InstagramWithdrawal, others ...[]byte) error {
	if len(others) > 0 {
		if err := db.LockIndex(ctx, s.orm, append([][]byte{w.AccountKey}, others...)); err != nil {
			return wrap("lock instagram withdrawal", err)
		}
		err := db.Conn(ctx, s.orm).Exec(`UPDATE ingest_instagram_withdrawals SET account_key = ?, account_key_id = ?
			WHERE account_key IN ? AND NOT EXISTS (SELECT 1 FROM ingest_instagram_withdrawals WHERE account_key = ?)`,
			w.AccountKey, w.KeyID, others, w.AccountKey).Error
		if err != nil {
			return wrap("move instagram withdrawal", err)
		}
	}
	err := db.Conn(ctx, s.orm).Exec(`INSERT INTO ingest_instagram_withdrawals AS w (account_key, account_key_id, final, created_at)
		VALUES ( ?, ?, ?, ?) ON CONFLICT (account_key) DO UPDATE SET final = w.final OR excluded.final`,
		w.AccountKey, w.KeyID, w.Final, w.CreatedAt).Error
	if err != nil {
		return wrap("put instagram withdrawal", err)
	}
	return nil
}

// InstagramWithdrawal implements Store.
//
// cross-org: a digest that names nobody.
func (s gormStore) InstagramWithdrawal(ctx context.Context, keys ...[]byte) (InstagramWithdrawal, error) {
	return take[InstagramWithdrawal]("instagram withdrawal", "account_key, account_key_id, final, created_at",
		db.Conn(ctx, s.orm).Where("account_key IN ?", keys).Order("final DESC"))
}

// DeleteInstagramWithdrawal implements Store.
//
// cross-org: a digest that names nobody.
func (s gormStore) DeleteInstagramWithdrawal(ctx context.Context, keys ...[]byte) error {
	if err := db.Conn(ctx, s.orm).Exec(`DELETE FROM ingest_instagram_withdrawals WHERE account_key IN ?`, keys).Error; err != nil {
		return wrap("delete instagram withdrawal", err)
	}
	return nil
}

// InsertInstagramDeletion implements Store.
//
// cross-org: Meta's request names an account alone.
func (s gormStore) InsertInstagramDeletion(ctx context.Context, d InstagramDeletionRequest) error {
	if err := db.Conn(ctx, s.orm).Create(&d).Error; err != nil {
		return wrap("insert instagram deletion", err)
	}
	return nil
}

// PendingInstagramDeletions implements Store.
//
// cross-org: the worker's upkeep.
func (s gormStore) PendingInstagramDeletions(ctx context.Context, limit int) ([]InstagramDeletionRequest, error) {
	var out []InstagramDeletionRequest
	err := db.Conn(ctx, s.orm).Select("code, account_id, signed_at, received_at, done_at").Where("done_at IS NULL").
		Order("received_at, code").Limit(limit).Find(&out).Error
	if err != nil {
		return nil, wrap("pending instagram deletions", err)
	}
	return out, nil
}

// PendingInstagramDeletionsOf implements Store.
//
// cross-org: Meta's request names an account alone.
func (s gormStore) PendingInstagramDeletionsOf(ctx context.Context, ids []string) ([]InstagramDeletionRequest, error) {
	var out []InstagramDeletionRequest
	err := db.Conn(ctx, s.orm).Select("code, account_id, signed_at, received_at, done_at").
		Where("done_at IS NULL AND account_id IN ?", ids).Order("received_at, code").Find(&out).Error
	if err != nil {
		return nil, wrap("pending instagram deletions of an account", err)
	}
	return out, nil
}

// FinishInstagramDeletion implements Store.
//
// cross-org: Meta's request names an account alone.
func (s gormStore) FinishInstagramDeletion(ctx context.Context, code string, now time.Time) error {
	err := db.Conn(ctx, s.orm).Exec(`UPDATE ingest_instagram_deletions SET done_at = ?, account_id = NULL
		WHERE code = ? AND done_at IS NULL`, now, code).Error
	if err != nil {
		return wrap("finish instagram deletion", err)
	}
	return nil
}

// DeleteInstagramDeletionsBefore implements Store.
//
// cross-org: the worker's purge.
func (s gormStore) DeleteInstagramDeletionsBefore(ctx context.Context, before time.Time, limit int) (int, error) {
	res := db.Conn(ctx, s.orm).Exec(`DELETE FROM ingest_instagram_deletions WHERE code IN (
		SELECT code FROM ingest_instagram_deletions WHERE done_at < ? LIMIT ?)`, before, limit)
	if res.Error != nil {
		return 0, wrap("delete instagram deletions", res.Error)
	}
	return int(res.RowsAffected), nil
}

// RenameSource implements Store.
//
// cross-org: platform sources.
func (s gormStore) RenameSource(ctx context.Context, id uuid.UUID, handle, url, label string) error {
	res := db.Conn(ctx, s.orm).Exec(`UPDATE ingest_sources SET handle = ?, url = ?, label = ? WHERE id = ?`, handle, url, label, id)
	if res.Error != nil {
		return wrap("rename source", res.Error)
	}
	if res.RowsAffected == 0 {
		return errNotFound
	}
	return nil
}

// DeleteSource implements Store.
//
// cross-org: platform sources.
func (s gormStore) DeleteSource(ctx context.Context, id uuid.UUID) error {
	if err := db.Conn(ctx, s.orm).Exec(`DELETE FROM ingest_sources WHERE id = ?`, id).Error; err != nil {
		return wrap("delete source", err)
	}
	return nil
}

// HandOverSource implements Store.
//
// cross-org: two sources of one account.
func (s gormStore) HandOverSource(ctx context.Context, from, to uuid.UUID) error {
	for _, q := range []string{
		`UPDATE ingest_social_posts SET source_id = @to WHERE source_id = @from`,
		`UPDATE imported_event_records SET source_id = @to WHERE source_id = @from`,
		`UPDATE imported_events SET source_id = @to WHERE source_id = @from`,
		`UPDATE imported_events SET image_source_id = @to WHERE image_source_id = @from`,
	} {
		if err := db.Conn(ctx, s.orm).Exec(q, map[string]any{"from": from, "to": to}).Error; err != nil {
			return wrap("hand over a source", err)
		}
	}
	return nil
}
