-- 000196_ingest_social.down.sql (BE-221): the social sources and their rows go
-- with the tables and columns they need.
BEGIN;
SET LOCAL lock_timeout = '5s';
DROP TABLE IF EXISTS ingest_social_optouts;
DROP TABLE IF EXISTS imported_event_sources;
DROP TABLE IF EXISTS ingest_social_posts;
DELETE FROM ingest_sources WHERE kind = 'social';
UPDATE ingest_sources SET paused_reason = 'admin' WHERE paused_reason = 'optout';
DROP INDEX IF EXISTS ingest_sources_social_due_idx;
DROP INDEX IF EXISTS ingest_sources_handle_uq;
ALTER TABLE ingest_sources
  DROP CONSTRAINT ingest_sources_social_club_chk,
  DROP CONSTRAINT ingest_sources_social_adapter_chk,
  DROP CONSTRAINT ingest_sources_social_only_chk,
  DROP CONSTRAINT ingest_sources_social_handle_chk,
  DROP COLUMN cursor_at,
  DROP COLUMN provider_hint,
  DROP COLUMN handle,
  DROP CONSTRAINT ingest_sources_paused_reason_chk,
  ADD CONSTRAINT ingest_sources_paused_reason_chk CHECK (paused_reason IN ('admin','failures','claimed','robots','content_mismatch')),
  DROP CONSTRAINT ingest_sources_adapter_chk,
  ADD CONSTRAINT ingest_sources_adapter_chk CHECK (adapter IN (
    'htmlpage','jsonapi','rss','sitemap','instagram_graph','manual_paste',
    'clublist_ytu','clublist_boun','clublist_sabanci','clublist_metu','clublist_itu')),
  DROP CONSTRAINT ingest_sources_kind_chk,
  ADD CONSTRAINT ingest_sources_kind_chk CHECK (kind IN ('club_list','events'));
COMMIT;
