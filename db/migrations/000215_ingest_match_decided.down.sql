-- 000215_ingest_match_decided.down.sql (BE-273): the matches stay as they are;
-- which of them an admin decided on one by one is no longer known.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE ingest_sources
  DROP COLUMN club_match_decided;
COMMIT;
