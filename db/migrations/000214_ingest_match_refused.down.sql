-- 000214_ingest_match_refused.down.sql (BE-270): the matches stay not
-- verified; that an admin withdrew them is no longer known.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE ingest_sources
  DROP CONSTRAINT ingest_sources_club_match_refused_chk,
  DROP COLUMN club_match_refused;
COMMIT;
