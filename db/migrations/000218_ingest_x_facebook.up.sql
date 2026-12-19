-- 000218_ingest_x_facebook.up.sql (BE-224; R-006 docs/research/
-- sosyal-medya-toplama-2026-11-20.md §2.2, §2.3, §9 row 5). X and Facebook.
-- * ingest_sources.adapter admits facebook_events: the events a club's Facebook
--   page hosts, stated field by field; a social source beside the page's posts
--   (facebook_public), by the same account name.
-- * platform_account_id: the numeric ID of a social source's account on its
--   platform. The X API reads by it and bills the lookup, so it is looked up
--   once; and the account stays the same one should its name change hands. The
--   public identifier of the club's own account, like its handle.
-- The table holds a few hundred rows: the CHECKs are validated at once.
BEGIN;
SET LOCAL lock_timeout = '5s';

ALTER TABLE ingest_sources
  DROP CONSTRAINT ingest_sources_adapter_chk,
  ADD CONSTRAINT ingest_sources_adapter_chk CHECK (adapter IN (
    'htmlpage','jsonapi','rss','sitemap','instagram_graph','manual_paste',
    'clublist_ytu','clublist_boun','clublist_sabanci','clublist_metu','clublist_itu',
    'instagram_public','x_public','facebook_public','facebook_events','tiktok_public','linkedin_public','linktree')),
  DROP CONSTRAINT ingest_sources_social_adapter_chk,
  ADD CONSTRAINT ingest_sources_social_adapter_chk CHECK (kind <> 'social' OR adapter IN (
    'instagram_public','x_public','facebook_public','facebook_events','tiktok_public','linkedin_public')),
  ADD COLUMN platform_account_id text CONSTRAINT ingest_sources_platform_account_id_chk CHECK (
    platform_account_id ~ '^[0-9]{1,19}$'),
  ADD CONSTRAINT ingest_sources_platform_account_social_chk CHECK (kind = 'social' OR platform_account_id IS NULL);

COMMIT;
