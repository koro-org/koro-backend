-- 000200_ingest_feed_optouts.down.sql (BE-225): the opt-outs of the feed
-- platforms go (their sources stay paused, reason optout).
BEGIN;
SET LOCAL lock_timeout = '5s';
DELETE FROM ingest_social_optouts WHERE platform IN ('youtube','luma','meetup');
ALTER TABLE ingest_social_optouts
  DROP CONSTRAINT ingest_social_optouts_platform_chk,
  ADD CONSTRAINT ingest_social_optouts_platform_chk CHECK (platform IN (
    'instagram','x','facebook','tiktok','linkedin'));
COMMIT;
