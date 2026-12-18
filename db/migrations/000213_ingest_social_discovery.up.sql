-- 000213_ingest_social_discovery.up.sql (BE-223; R-006 docs/research/
-- sosyal-medya-toplama-2026-11-20.md §4.4, §8 K-8). Social source discovery:
-- a club's accounts are found on the official club list (verified), on the
-- club's own site (<a href>, <link rel=me>), on its Linktree page (read once)
-- and in the research CSVs (adminImportSocialSources).
-- * ingest_sources.adapter admits linktree: a club's Linktree page, a one-off
--   events source (interval 0) of a club that yields accounts, never events.
-- * paused_reason admits match_review: an account found on a page waits for
--   a platform admin to confirm it is the club's before it is read (and paid
--   for).
-- * found_via says how discovery found a source (NULL: a platform admin added
--   it one by one, or it predates BE-223); club_match_score how much the
--   account's name says it is the club's (0-100, a club source only). Neither
--   is personal data: the club's public account and a number.
-- The table holds a few hundred rows: the CHECKs are validated at once.
BEGIN;
SET LOCAL lock_timeout = '5s';

ALTER TABLE ingest_sources
  DROP CONSTRAINT ingest_sources_adapter_chk,
  ADD CONSTRAINT ingest_sources_adapter_chk CHECK (adapter IN (
    'htmlpage','jsonapi','rss','sitemap','instagram_graph','manual_paste',
    'clublist_ytu','clublist_boun','clublist_sabanci','clublist_metu','clublist_itu',
    'instagram_public','x_public','facebook_public','tiktok_public','linkedin_public','linktree')),
  DROP CONSTRAINT ingest_sources_paused_reason_chk,
  ADD CONSTRAINT ingest_sources_paused_reason_chk CHECK (paused_reason IN (
    'admin','failures','claimed','robots','content_mismatch','optout','match_review')),
  ADD COLUMN found_via text CONSTRAINT ingest_sources_found_via_chk CHECK (
    found_via IN ('official_list','club_site','linktree','import')),
  ADD COLUMN club_match_score smallint CONSTRAINT ingest_sources_club_match_score_chk CHECK (
    club_match_score BETWEEN 0 AND 100),
  ADD CONSTRAINT ingest_sources_club_match_score_club_chk CHECK (club_match_score IS NULL OR club_org_id IS NOT NULL),
  ADD CONSTRAINT ingest_sources_linktree_chk CHECK (
    adapter <> 'linktree' OR (kind = 'events' AND interval_seconds = 0 AND club_org_id IS NOT NULL));

-- The platform admin's match queue: the club sources not verified yet.
CREATE INDEX ingest_sources_unverified_idx ON ingest_sources (id) WHERE club_org_id IS NOT NULL AND NOT club_verified;

COMMIT;
