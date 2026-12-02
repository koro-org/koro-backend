-- 000194_ingest_review_queue.down.sql (BE-233).
-- The reasons, the reject reasons and the club match go with their columns;
-- the events stay in their status (000192 still admits pending_review).
-- Roll back only together with the code that writes these columns.
BEGIN;
SET LOCAL lock_timeout = '5s';
DROP INDEX imported_events_review_idx;
ALTER TABLE imported_events
  DROP CONSTRAINT imported_events_review_has_reason_chk,
  DROP CONSTRAINT imported_events_reject_reason_only_rejected_chk,
  DROP COLUMN review_reasons,
  DROP COLUMN reject_reason;
ALTER TABLE ingest_sources DROP COLUMN club_verified;
COMMIT;
