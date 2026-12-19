-- 000218_ingest_x_facebook.down.sql (BE-224): the Facebook event pages go (their
-- runs with them; the events they gave stay, without a source); the accounts'
-- platform IDs go and are looked up again.
BEGIN;
SET LOCAL lock_timeout = '5s';
DELETE FROM ingest_sources WHERE adapter = 'facebook_events';
ALTER TABLE ingest_sources
  DROP CONSTRAINT ingest_sources_platform_account_social_chk,
  DROP COLUMN platform_account_id,
  DROP CONSTRAINT ingest_sources_social_adapter_chk,
  ADD CONSTRAINT ingest_sources_social_adapter_chk CHECK (
    kind <> 'social' OR adapter IN ('instagram_public','x_public','facebook_public','tiktok_public','linkedin_public')),
  DROP CONSTRAINT ingest_sources_adapter_chk,
  ADD CONSTRAINT ingest_sources_adapter_chk CHECK (adapter IN (
    'htmlpage','jsonapi','rss','sitemap','instagram_graph','manual_paste',
    'clublist_ytu','clublist_boun','clublist_sabanci','clublist_metu','clublist_itu',
    'instagram_public','x_public','facebook_public','tiktok_public','linkedin_public','linktree'));
COMMIT;
