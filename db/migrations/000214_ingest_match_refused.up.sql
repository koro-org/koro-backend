-- 000214_ingest_match_refused.up.sql (BE-270). A platform admin's "wrong
-- match" on a club's source (adminUpdateIngestSource club_verified=false) is
-- kept, so that the official club list, read again with the same mistake, does
-- not verify the match anew and publish its events. A verified match is not a
-- refused one. No personal data: a flag.
BEGIN;
SET LOCAL lock_timeout = '5s';

ALTER TABLE ingest_sources
  ADD COLUMN club_match_refused boolean NOT NULL DEFAULT false,
  ADD CONSTRAINT ingest_sources_club_match_refused_chk CHECK (NOT (club_match_refused AND club_verified));

COMMIT;
