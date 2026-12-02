-- 000192_ingest_review_and_content_mismatch.down.sql (BE-216).
-- Fails while a source is paused content_mismatch or an event waits
-- pending_review: a platform admin enables or deletes the source and
-- approves, hides or deletes the event first. Roll back only together with
-- the code that writes these values.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE imported_events
  DROP CONSTRAINT imported_events_status_chk,
  ADD CONSTRAINT imported_events_status_chk CHECK (status IN ('imported','hidden','promoted','rejected'));
ALTER TABLE ingest_sources
  DROP CONSTRAINT ingest_sources_paused_reason_chk,
  ADD CONSTRAINT ingest_sources_paused_reason_chk CHECK (paused_reason IN ('admin','failures','claimed','robots'));
COMMIT;
