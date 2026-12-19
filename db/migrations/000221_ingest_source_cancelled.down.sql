-- Keep events hidden and restorable by their source.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE imported_events DROP CONSTRAINT imported_events_hidden_reason_chk;
UPDATE imported_events SET hidden_reason = 'source_withdrawn' WHERE hidden_reason = 'source_cancelled';
ALTER TABLE imported_events
  ADD CONSTRAINT imported_events_hidden_reason_chk CHECK (hidden_reason IN ('admin','removal_request','source_withdrawn'));
COMMIT;
