-- 000215_ingest_match_decided.up.sql (BE-273). The sources another source
-- named (parent_id: a sitemap's pages, the calendar of a club's page) go by its
-- club match; club_match_decided says that a platform admin decided on the
-- match of this source itself (adminUpdateIngestSource club_verified), which
-- the decision on its parent leaves alone. Until now only an admin refused a
-- match (000214), so those are decided; a verified page that differs from its
-- parent is not: before BE-273 a withdrawn parent left its pages verified. No
-- personal data: a flag.
BEGIN;
SET LOCAL lock_timeout = '5s';

ALTER TABLE ingest_sources
  ADD COLUMN club_match_decided boolean NOT NULL DEFAULT false;

UPDATE ingest_sources SET club_match_decided = true WHERE club_match_refused;

COMMIT;
