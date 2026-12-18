-- 000210_index_users_pending_created.up.sql (BE-265). The unverified account
-- cleanup reads the pending_email accounts oldest registration first
-- (identity EraseUnverified: status = 'pending_email' AND created_at <
-- cut-off ORDER BY created_at, id); partial, so it holds the unverified
-- accounts only and a sign-up flood does not grow the scan of the rest.
-- Live table: one statement, CONCURRENTLY, no BEGIN (05 §7.2).
CREATE INDEX CONCURRENTLY IF NOT EXISTS users_pending_created_idx
  ON users (created_at, id) WHERE status = 'pending_email';
