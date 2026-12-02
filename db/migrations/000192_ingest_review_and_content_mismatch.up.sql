-- 000192_ingest_review_and_content_mismatch.up.sql (BE-216; saha testi B-07,
-- user decision Q-82).
-- * ingest_sources.paused_reason admits content_mismatch: a club's own site
--   that no longer reads as the club's (its name missing, another script, a
--   redirect to another domain: a hijacked domain served betting spam under
--   a club's name) is not extracted and pauses until a platform admin looks
--   at it.
-- * imported_events.status admits pending_review: an event the extractor was
--   less sure of than the publication threshold (INGEST_PUBLISH_CONFIDENCE,
--   0.75) waits for a platform admin and is not public. Like every status
--   but hidden it carries no hidden_reason (the existing CHECKs hold).
-- Existing rows keep their values.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE ingest_sources
  DROP CONSTRAINT ingest_sources_paused_reason_chk,
  ADD CONSTRAINT ingest_sources_paused_reason_chk CHECK (paused_reason IN ('admin','failures','claimed','robots','content_mismatch'));
ALTER TABLE imported_events
  DROP CONSTRAINT imported_events_status_chk,
  ADD CONSTRAINT imported_events_status_chk CHECK (status IN ('imported','hidden','promoted','rejected','pending_review'));
COMMIT;
