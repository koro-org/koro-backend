-- 000213_ingest_social_discovery.down.sql (BE-223): the Linktree pages go
-- (their runs with them); an account waiting for its match stays paused, by
-- a platform admin's hand; the discovery columns go.
BEGIN;
SET LOCAL lock_timeout = '5s';
DELETE FROM ingest_sources WHERE adapter = 'linktree';
UPDATE ingest_sources SET paused_reason = 'admin' WHERE paused_reason = 'match_review';
DROP INDEX IF EXISTS ingest_sources_unverified_idx;
ALTER TABLE ingest_sources
  DROP CONSTRAINT ingest_sources_linktree_chk,
  DROP CONSTRAINT ingest_sources_club_match_score_club_chk,
  DROP COLUMN club_match_score,
  DROP COLUMN found_via,
  DROP CONSTRAINT ingest_sources_paused_reason_chk,
  ADD CONSTRAINT ingest_sources_paused_reason_chk CHECK (paused_reason IN (
    'admin','failures','claimed','robots','content_mismatch','optout')),
  DROP CONSTRAINT ingest_sources_adapter_chk,
  ADD CONSTRAINT ingest_sources_adapter_chk CHECK (adapter IN (
    'htmlpage','jsonapi','rss','sitemap','instagram_graph','manual_paste',
    'clublist_ytu','clublist_boun','clublist_sabanci','clublist_metu','clublist_itu',
    'instagram_public','x_public','facebook_public','tiktok_public','linkedin_public'));
COMMIT;
