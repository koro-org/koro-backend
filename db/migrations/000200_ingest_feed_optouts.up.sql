-- 000200_ingest_feed_optouts.up.sql (BE-225; R-006 §4.8, §9 row 6). The free
-- feeds the rss adapter reads (a Luma calendar, a Meetup group, a YouTube
-- channel) have an owner who can ask that they not be read, as a social
-- account's can: ingest_social_optouts admits the three platforms. The handle
-- is the calendar or channel ID, or the group's name, lower case. The table
-- holds a handful of rows: the new CHECK is validated at once.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE ingest_social_optouts
  DROP CONSTRAINT ingest_social_optouts_platform_chk,
  ADD CONSTRAINT ingest_social_optouts_platform_chk CHECK (platform IN (
    'instagram','x','facebook','tiktok','linkedin','youtube','luma','meetup'));
COMMIT;
